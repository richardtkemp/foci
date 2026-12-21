package main

// Depth mode wiring (#2588): builds an agent's tools.DepthManager from the
// gateway's pieces (forking, injected turns, the ask router, the ledger, the
// app surface) and registers its four tools when the app platform is
// configured and the backend can fork a session. [depth] enabled is a live
// gate on top (#2603): the tools are always registered then, and the switch
// hides and refuses them (DepthManager.Enabled), so a config edit turns depth
// mode on or off with no restart.

import (
	"context"
	"errors"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/platform"
	"foci/internal/route"
	"foci/internal/tools"
	"foci/internal/turnevent"
	"foci/shared/prompts"
)

// depthEnabled gates the depth_* rows on what cannot change without a
// restart: an app platform to show the feed on, and a backend that can fork
// (always on the API path). The [depth] enabled switch is NOT read here: it is
// live, through DepthDeps.Enabled (#2603).
func depthEnabled(d *toolDeps) bool {
	if d.p.cfg == nil || d.p.cfg.Platform("app") == nil {
		return false
	}
	if d.path == pathAPI {
		return true
	}
	s, ok := delegator.SpecFor(d.p.acfg.Backend)
	return ok && s.Supports(delegator.CapBranch)
}

// getDepth builds the path's DepthManager once.
func (d *toolDeps) getDepth() *tools.DepthManager {
	if d.depth != nil {
		return d.depth
	}
	acfg := d.p.acfg
	agentID := acfg.ID
	orientPath := config.DerefStr(config.First(acfg.Sessions.BranchOrientationDepthPrompt, d.p.cfg.Sessions.BranchOrientationDepthPrompt))
	ag := func() *agent.Agent {
		if d.agLazy == nil {
			return nil
		}
		return d.agLazy()
	}
	var store tools.SpawnStore
	if d.p.sessionIndex != nil {
		store = d.p.sessionIndex
	}
	live := d.p.resolvedLive
	enabled := func() bool { return live.Load().Depth.Enabled }
	if live == nil { // direct-constructed setupParams (tests): the startup value
		on := d.p.resolved.Depth.Enabled // static-cfg:ignore: fallback only when there is no live snapshot
		enabled = func() bool { return on }
	}
	d.depth = tools.NewDepthManager(tools.DepthDeps{
		AgentID:             agentID,
		Enabled:             enabled,
		Store:               store,
		Surface:             app.DepthSurface{},
		Sessions:            &sessionBranchAdapter{store: d.p.sessions, ag: d.agLazy},
		OrientationTemplate: prompts.ResolveDepthOrientationTemplate(orientPath, d.promptSearchDirs...),
		CanBranch: func() bool {
			a := ag()
			return a != nil && (a.DelegatedManager == nil || a.DelegatedManager.BackendCanBranch())
		},
		SetNoCompact: func(sk string, v bool) {
			if a := ag(); a != nil {
				a.SetSessionNoCompact(sk, v)
			}
		},
		RunTurn:  newDepthRunTurn(ag, d.p.ctx, d.connMgr, agentID),
		Notifier: d.notifier,
		// #2998: task leaves run their task turns within the spawn limit.
		MaxConcurrent: func() int {
			if live == nil {
				return d.p.resolved.Tools.MaxConcurrentSpawns // static-cfg:ignore: fallback only when there is no live snapshot
			}
			return live.Load().Tools.MaxConcurrentSpawns
		},
		// #2998: a resumed task turn carries what its backend never consumed.
		TakeUndelivered: func(bk string) []string {
			if a := ag(); a != nil && a.DelegatedManager != nil {
				return a.DelegatedManager.TakeUndelivered(bk)
			}
			return nil
		},
		CancelAsk: func(sk string, tell bool) {
			if r := d.out.askRouter; r != nil && r.CloseSession != nil {
				r.CloseSession(sk, tell)
			}
		},
		StopTurn: func(sk string) {
			a := ag()
			if a == nil {
				return
			}
			a.CancelSession(sk)
			if a.DelegatedManager != nil {
				_ = a.DelegatedManager.StopSession(context.Background(), sk)
			}
		},
		CostUSD: func(sk string) (float64, bool) {
			l := accounting.Live()
			if l == nil {
				return 0, false
			}
			st, err := l.SessionStats(sk)
			if err != nil || st == nil {
				return 0, false
			}
			return st.TotalCost, true
		},
		ContextTokens: func(sk string) int {
			l := accounting.Live()
			if l == nil {
				return 0
			}
			st, err := l.SessionStats(sk)
			if err != nil || st == nil {
				return 0
			}
			return st.ContextTokens
		},
		CanResume: func(bk string) bool {
			a := ag()
			return a != nil && a.HasResumableSession(bk)
		},
		Approve: newDepthApproveFn(agentID, d.connMgr),
		// #3256, #3214: a leaf's turn waits for a usage hold's lift.
		UsageHold: func(sk string) (bool, time.Time) {
			a := ag()
			if a == nil || !a.UsageHoldActive(sk) {
				return false, time.Time{}
			}
			return true, a.UsageHoldLiftAt(sk)
		},
		// #2624, #3206: a spawn's owner may have changed; the spawner
		// re-reads the owners, moves the app's view of each moved spawn,
		// and delivers the results of reported leaves' spawns it held.
		// Read at call time: the spawner may be built after the depth
		// manager.
		OnHandover: func() {
			if sp := d.spawner; sp != nil {
				sp.Reown()
			}
			// #2647: a closed leaf's pending wakes now belong to the node
			// it handed over to; move their chat indicators with them.
			// (Held wakes re-resolve through DepthManager.HandoverSignal.)
			app.NotifyRemindersChanged(agentID)
		},
		// #3447: spawn results held for a fan-in go inside its
		// [DEPTH RESULTS], after their leaf's report.
		TakeHeld: func(fanParent string) ([]tools.HeldFanInResult, func()) {
			if sp := d.spawner; sp != nil {
				return sp.TakeHeldForFanIn(fanParent)
			}
			return nil, func() {}
		},
		// #3417: a leaf may not report while a shell job of its own waits
		// for the user's approval in its chat.
		// #3504 rule 9: nor while a scheduled check it created waits
		// for approval there.
		AwaitingApproval: func(sk string) []string {
			var waiting []string
			if sp := d.spawner; sp != nil {
				waiting = sp.ShellJobsAwaitingApproval(sk)
			}
			if d.agLazy != nil {
				if ag := d.agLazy(); ag != nil && ag.Checks != nil {
					waiting = append(waiting, ag.Checks.AwaitingApproval(sk)...)
				}
			}
			return waiting
		},
	})
	app.SetDepthController(tools.DepthDispatch{})
	if d.out != nil {
		d.out.depth = d.depth
	}
	if live != nil {
		m := d.depth
		live.OnChange(func(old, fresh *config.ResolvedAgentConfig) {
			switch {
			case !old.Depth.Enabled && fresh.Depth.Enabled:
				go m.OnEnable() // restores trees skipped while off; OnChange callbacks must not block
			case old.Depth.Enabled && !fresh.Depth.Enabled:
				go m.OnDisable() // #2628: held spawn results go up the tree now
			}
		})
	}
	return d.depth
}

// newDepthRunTurn runs a depth-mode turn (a task leaf's task, the feed's Ack,
// an approval answer) as an injection on the session's inbox, its output
// rendered to the session's own app binding: for a leaf, its feed item.
func newDepthRunTurn(ag func() *agent.Agent, ctx context.Context, connMgr platform.ConnectionManager, agentID string) func(sk, text, trigger string, started func(), done func(bool)) {
	return func(sk, text, trigger string, started func(), done func(bool)) {
		a := ag()
		if a == nil {
			done(false)
			return
		}
		enqueueInject(a, sk, trigger, "", func() {
			if started != nil {
				started()
			}
			var err error
			defer func() { done(!errors.Is(err, agent.ErrShuttingDown)) }()
			turnCtx := agent.WithTrigger(ctx, trigger)
			// Strict: a leaf's output belongs in its own item, never in the
			// agent's default chat.
			if conn, _ := route.ConnFor(connMgr, agentID, sk, route.PolicyStrict); conn != nil {
				sink, cleanup := turnSinkForConn(a, conn, sk, trigger)
				if cleanup != nil {
					defer cleanup()
				}
				turnCtx = turnevent.WithSink(turnCtx, sink)
			}
			if err = a.HandleMessage(turnCtx, sk, []string{text}, nil); err != nil {
				logInjectionError(trigger, err, "depth turn on %s", sk)
			}
		}, onInjectRefused(func() { done(false) }))
	}
}

// newDepthApproveFn shows the level-5+ fan-out approval as a two-button prompt
// in the requesting node's chat (its feed item). An approval left unanswered
// until the prompt expires counts as a denial.
func newDepthApproveFn(agentID string, connMgr platform.ConnectionManager) func(sk, promptID, text string, cb func(bool)) error {
	return func(sk, promptID, text string, cb func(bool)) error {
		resolve := func() platform.Connection {
			c, _ := route.ConnFor(connMgr, agentID, sk, route.PolicyStrict)
			return c
		}
		_, err := platform.SendInteractiveMessageWithID(resolve, promptID, "Depth fan-out", text,
			[]platform.ButtonChoice{{Label: "Approve", Data: "approve"}, {Label: "Deny", Data: "deny"}},
			func(ch platform.ButtonChoice) string {
				ok := ch.Data == "approve"
				go cb(ok)
				if ok {
					return "✅ Fan-out approved"
				}
				return "❌ Fan-out denied"
			},
			func() { go cb(false) })
		return err
	}
}
