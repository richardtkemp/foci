package command

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/agent"
	"foci/internal/delegator"
	"foci/internal/tools"
)

// StopCommand returns a /stop command that cancels the current agent turn.
// An argument picks what to stop instead (#2138, #2140):
//   - "subagents" stops only the running Agent-tool subagents;
//   - "commands" stops only the agent's own shell commands, foreground and
//     background;
//   - "all" stops the subagents, the commands and the turn.
//
// Neither "subagents" nor "commands" ends the turn. Plain /stop ends the turn,
// and on Claude Code that also stops the subagents and the foreground command
// but NOT a background command (verified live, CC 2.1.285, #2140).
func StopCommand() *Command {
	return &Command{
		Name:        "stop",
		Description: "Cancel the current agent turn (or: subagents, commands, all)",
		Category:    "operations",
		Immediate:   true, // must run in polling goroutine to cancel a live turn
		// Declared for /help and the operator gate only (non_operator_commands
		// can name "stop all"); Execute below parses the modes itself, so
		// Register does not auto-wire dispatch from this list.
		Subcommands: []Subcommand{
			{Name: "subagents", Description: "Stop only the running subagents; the turn goes on"},
			{Name: "commands", Description: "Stop only the agent's shell commands; the turn goes on"},
			{Name: "all", Description: "Stop the subagents, the commands and the turn"},
			{Name: "foreground", Description: "Stop only the agent's foreground shell commands; the turn goes on"},
			{Name: "item", Description: "Stop one running subagent or command by its id; everything else goes on"},
		},
		Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			// An item id is case-sensitive, so it is read before the mode is lowered.
			if fields := strings.Fields(req.Args); len(fields) == 2 && strings.EqualFold(fields[0], "item") {
				return stopItem(ctx, cc, fields[1])
			}
			switch mode := strings.ToLower(strings.TrimSpace(req.Args)); mode {
			case "":
				return stopTurn(ctx, cc, true)
			case "subagents", "commands", "foreground":
				k := subagentTasks
				switch mode {
				case "commands":
					k = commandTasks
				case "foreground":
					k = foregroundTasks
				}
				n, err := stopTasks(ctx, cc, k)
				if err != nil {
					return Response{}, err
				}
				return Response{Text: k.stoppingText(n)}, nil
			case "all":
				// The tasks first, each by its own stop, then the turn: an interrupt
				// sent first would already have stopped the subagents, and their
				// stop count would name tasks that were no longer running. A backend
				// that cannot stop tasks on their own still gets its turn stopped.
				var parts []string
				for _, k := range []taskKind{subagentTasks, commandTasks} {
					n, err := stopTasks(ctx, cc, k)
					if err != nil && !errors.Is(err, k.unsupported) {
						return Response{}, err
					}
					if n > 0 {
						parts = append(parts, k.stoppingText(n))
					}
				}
				turn, err := stopTurn(ctx, cc, false)
				if err != nil {
					return Response{}, err
				}
				return Response{Text: strings.Join(append(parts, turn.Text), " ")}, nil
			default:
				return Response{}, fmt.Errorf("unknown /stop argument %q: use subagents, commands, foreground, all or item <id>", mode)
			}
		},
	}
}

// stopConfirmTimeout bounds how long /stop waits for the interrupted turn to
// end before it replies (#3120 Q59). A backend answers its interrupt within
// milliseconds (codex ~10 ms) and ends the turn soon after.
var stopConfirmTimeout = 10 * time.Second

// stillRunningText is /stop's reply when the interrupted turn has not ended
// within stopConfirmTimeout: the stop was sent, but saying "Stopped." would
// be false.
const stillRunningText = "Stop sent, but the turn is still running: the backend has not ended it yet. Send /stop again."

// stopTurn cancels the agent's current turn. With cancelQuestion, a pending
// AskUserQuestion is cancelled INSTEAD of the turn (plain /stop); /stop all
// passes false, since it asked to stop everything.
func stopTurn(ctx context.Context, cc CommandContext, cancelQuestion bool) (Response, error) {
	// Delegated mode: send Escape×2 + Ctrl-C to CC's TUI.
	if cc.Agent != nil && cc.Agent.DelegatedManager != nil {
		sk := tools.SessionKeyFromContext(ctx)
		if sk == "" {
			return Response{}, fmt.Errorf("no active session")
		}

		// If there's a pending AskUserQuestion, cancel it
		// instead of stopping the entire CC session.
		if cancelQuestion {
			if cancelled := cc.Agent.CancelPendingQuestion(ctx, sk); cancelled {
				return Response{Text: "Question cancelled."}, nil
			}
		}

		// The turn running now, user or system (#3120 Q59: "/stop
		// interrupts whatever turn runs, system turns included"), so the
		// reply can say whether IT ended.
		running := cc.Agent.DelegatedManager.BackendTurnInFlight(sk)
		turnID := cc.Agent.LiveTurnID(sk)

		// A turn stop takes the session's background spawns with it, as
		// Claude Code's interrupt takes its subagents: the app shows spawns
		// as subagents and labels this "Stop turn and subagents" (#2139).
		tools.Spawns.Stop(sk)
		// A compaction waiting now is reported as stopped, whatever its
		// backend reads in the gap before CancelSession ends the wait
		// (#3172).
		cc.Agent.MarkCompactionStopping(sk)
		if err := cc.Agent.DelegatedManager.StopSession(ctx, sk); err != nil {
			return Response{}, fmt.Errorf("stop delegated: %w", err)
		}
		// Cancel foci's per-session turn ctx (TODO #743 — was a
		// single bot.cancelTurn field; now precise per session via
		// Agent.CancelSession). It reaches an injection's turn too.
		cc.Agent.CancelSession(sk)
		// "Stopped." only when it is true (#3120 Q59): a backend that
		// ignores its interrupt (codex before #3117) left the turn running
		// while the reply said it had stopped.
		if running && !cc.Agent.WaitTurnStopped(ctx, sk, turnID, stopConfirmTimeout) {
			return Response{Text: stillRunningText}, nil
		}
		return Response{Text: "Stopped."}, nil
	}

	// Traditional mode (API backend): per-session cancel via the
	// inbox.
	if sk := tools.SessionKeyFromContext(ctx); sk != "" && cc.Agent != nil {
		tools.Spawns.Stop(sk) // spawns end with the turn, as above (#2139)
		cc.Agent.CancelSession(sk)
	} else if cc.StopFunc != nil {
		// Fallback for callers without a session key in context.
		cc.StopFunc()
	}
	return Response{Text: "Stopped."}, nil
}

// taskKind is one kind of task /stop can stop on its own, leaving the turn.
type taskKind struct {
	singular, plural string
	unsupported      error
	stop             func(m *agent.DelegatedManager, ctx context.Context, sessionKey string) (int, error)
	// spawns: this kind also stops the session's background foci spawns,
	// which the app lists as subagents (#2139).
	spawns bool
}

var (
	subagentTasks = taskKind{"subagent", "subagents", agent.ErrStopSubagentsUnsupported, (*agent.DelegatedManager).StopSubagents, true}
	commandTasks  = taskKind{"command", "commands", agent.ErrStopCommandsUnsupported, (*agent.DelegatedManager).StopCommands, false}
	// foregroundTasks is what a stop on the app's "Running now" entry sends: the
	// agent's foreground command, not its background ones (#2901).
	foregroundTasks = taskKind{"foreground command", "foreground commands", agent.ErrStopTaskUnsupported, (*agent.DelegatedManager).StopForegroundCommands, false}
)

// stopItem stops the one running spawn, subagent or command with this id (an
// entry of the app's running list), leaving everything else (#2901). An id
// that is no longer running gets a plain reply, since the user can stop an entry
// just as it ends.
func stopItem(ctx context.Context, cc CommandContext, id string) (Response, error) {
	const stopping, gone = "Stopping it.", "That is no longer running."
	sk := tools.SessionKeyFromContext(ctx)
	if sk != "" {
		// A spawn: the first stop is gentle, a second while it is still
		// being stopped kills it (#3372).
		if acted, killed := tools.Spawns.StopOne(sk, id); killed {
			return Response{Text: "Killing it: it was still being stopped."}, nil
		} else if acted {
			return Response{Text: "Stopping it (stop it again to kill it)."}, nil
		}
	}
	if cc.Agent == nil || cc.Agent.DelegatedManager == nil {
		return Response{Text: gone}, nil
	}
	if sk == "" {
		return Response{}, fmt.Errorf("no active session")
	}
	stopped, err := cc.Agent.DelegatedManager.StopTask(ctx, sk, id)
	if err != nil {
		return Response{}, fmt.Errorf("stop item: %w", err)
	}
	if !stopped {
		return Response{Text: gone}, nil
	}
	return Response{Text: stopping}, nil
}

// stopTasks stops the session's running tasks of one kind without touching
// its turn, returning how many stop requests were sent. A delegated backend
// runs subagents and commands; any agent with the spawn tool runs spawns.
func stopTasks(ctx context.Context, cc CommandContext, k taskKind) (int, error) {
	sk := tools.SessionKeyFromContext(ctx)
	spawns := 0
	if k.spawns && sk != "" {
		spawns = tools.Spawns.Stop(sk)
	}
	if cc.Agent == nil || cc.Agent.DelegatedManager == nil {
		return spawns, nil
	}
	if sk == "" {
		return 0, fmt.Errorf("no active session")
	}
	n, err := k.stop(cc.Agent.DelegatedManager, ctx, sk)
	if errors.Is(err, k.unsupported) {
		if spawns > 0 {
			return spawns, nil
		}
		return 0, err
	}
	if err != nil && n == 0 {
		return spawns, fmt.Errorf("stop %s: %w", k.plural, err)
	}
	return n + spawns, nil
}

// stoppingText is the reply for n stop requests sent.
func (k taskKind) stoppingText(n int) string {
	switch n {
	case 0:
		return "No " + k.plural + " to stop."
	case 1:
		return "Stopping 1 " + k.singular + "."
	default:
		return fmt.Sprintf("Stopping %d %s.", n, k.plural)
	}
}

// DoneCommand returns a /done command that detaches a secondary bot from its session.
func DoneCommand() *Command {
	return &Command{
		Name:        "done",
		Description: "Detach a secondary bot from its session",
		Category:    "operations",
		Hidden:      true,
		Execute: func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
			if !cc.IsSecondaryBot {
				return Response{Text: "Nothing to detach — this is the main session."}, nil
			}
			if tools.SessionKeyFromContext(ctx) == "" {
				return Response{Text: "Already idle."}, nil
			}
			if cc.StopFunc != nil {
				cc.StopFunc()
			}
			if cc.ReleaseFunc != nil {
				cc.ReleaseFunc()
			}
			return Response{Text: "Session ended."}, nil
		},
	}
}

// ResetCommand returns a /reset command that clears session history.
//
// Default (`/reset`) saves memories before clearing and refuses while the
// agent is processing — see Agent.ResetSession.
//
// `/reset hard` cancels the in-flight turn (if any), skips memory formation,
// destroys the backend, and rotates the key. Marked Immediate at the
// subcommand level so it runs inline in the polling goroutine and can
// actually cancel a live turn (the worker is blocked while a turn runs).
func ResetCommand() *Command {
	softExec := func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
		sk := tools.SessionKeyFromContext(ctx)
		if sk == "" {
			return Response{}, fmt.Errorf("no active session to reset")
		}
		outcome, err := cc.Agent.ResetSession(ctx, sk)
		if err != nil {
			return Response{}, err
		}
		if cc.Agent.DelegatedManager != nil {
			switch outcome {
			case agent.ResetMemoryAlreadySaved:
				return Response{Text: "Session reset — fresh session ready. Memories from the previous session have already been saved."}, nil
			case agent.ResetMemoryReflecting:
				return Response{Text: "Session reset — fresh session ready. Memories from the previous session are being saved in the background."}, nil
			default:
				return Response{Text: "Session reset — fresh session ready."}, nil
			}
		}
		return Response{Text: "Session cleared."}, nil
	}

	hardExec := func(ctx context.Context, _ Request, cc CommandContext) (Response, error) {
		sk := tools.SessionKeyFromContext(ctx)
		if sk == "" {
			return Response{}, fmt.Errorf("no active session to reset")
		}
		if err := cc.Agent.ResetSessionHard(ctx, sk); err != nil {
			return Response{}, err
		}
		return Response{Text: "Session reset (hard) — turn cancelled, no memories saved."}, nil
	}

	cmd := &Command{
		Name:        "reset",
		Aliases:     []string{"clear"}, // Dick 2026-12-05: "make clear as an alias for reset"
		Description: "Clear session history",
		Category:    "operations",
		Subcommands: []Subcommand{
			{
				Name:        "hard",
				Description: "Reset immediately, cancel in-flight turn, skip memory formation",
				Immediate:   true, // must run inline to cancel a live turn
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					return hardExec(ctx, req, cc)
				},
			},
		},
		DefaultExecute: softExec,
		// Suppress the auto-wired keyboard: bare /reset must execute the soft
		// reset directly via DefaultExecute, not prompt the user to pick from
		// a one-option `[hard]` keyboard. `/reset hard` is still discoverable
		// from /help and the subcommand usage string.
		KeyboardOptions: func(_ context.Context, _ CommandContext) []KeyboardOption { return nil },
	}
	cmd.buildSubcommandDispatch()
	return cmd
}

// compactRefusal is the /compact reply while background work runs (#1539).
func compactRefusal(running string) string {
	return "Not compacting: background work is running (" + running + "). " +
		"The system prompt has changed, so compaction would restart Claude Code and kill it. Wait for it to finish, " +
		"or use /compact force to compact now (if the restart happens it kills that work)."
}

// compactNoticeConfirmsInApp reports whether a /compact the app sent has
// already been confirmed in that chat by the completion notice (the ⏳ row
// edited to ✅, with its summary chit), so a reply would only repeat it (#2891).
// It asks the same questions as the CompactionNotifyFunc hook in
// wireAgentPlatformCallbacks. Any "no" keeps the reply, which is then the only
// sign that the command worked: compaction_notify off, or a session that
// another platform owns. Other platforms and the CLI always get the reply.
func compactNoticeConfirmsInApp(req Request, cc CommandContext, sessionKey string) bool {
	if req.Source != "app" || cc.ConnMgr == nil || cc.ResolvedLive == nil {
		return false
	}
	c := cc.ConnMgr.ForSessionOrPrimary(sessionKey, cc.AgentConfig.ID)
	if c == nil || c.PlatformName() != "app" {
		return false
	}
	return cc.ResolvedLive.Load().PlatformNotify("app").CompactionNotify
}

// CompactCommand creates a /compact command that triggers manual session compaction.
func CompactCommand() *Command {
	compactExec := func(ctx context.Context, req Request, cc CommandContext, dryRun, force bool) (Response, error) {
		sk := tools.SessionKeyFromContext(ctx)
		var result agent.CompactResult
		var err error
		if force {
			result, err = cc.Agent.CompactSessionForce(ctx, sk)
		} else {
			result, err = cc.Agent.CompactSession(ctx, sk, dryRun)
		}
		var bw *agent.BackgroundWorkError
		if errors.As(err, &bw) {
			// The post-compaction restart would kill it (#1539).
			return Response{Text: compactRefusal(bw.Running)}, nil
		}
		// A decline or a failure that already resolved the ⏳ notice (to
		// "nothing to compact" or ❌) is told once, by that notice, where it
		// shows in the app (#2891, #2947). Elsewhere the reply stays.
		noticeTold := agent.CompactionNoticeShown(err) && compactNoticeConfirmsInApp(req, cc, sk)
		if errors.Is(err, delegator.ErrCompactionNoBoundary) {
			// Backend declined to compact (e.g. too few messages). Not an
			// error to surface — report the no-op plainly (#1267).
			if noticeTold {
				return Response{}, nil
			}
			return Response{Text: "Nothing to compact — session too short."}, nil
		}
		if errors.Is(err, delegator.ErrCompactionStopped) {
			// /stop ended it (#3172): told by the ⏹️ notice where it shows.
			if noticeTold {
				return Response{}, nil
			}
			return Response{Text: "Compaction stopped."}, nil
		}
		if err != nil {
			if noticeTold {
				commandLog.Warnf("session=%s /compact failed (told by the ❌ notice): %v", sk, err)
				return Response{}, nil
			}
			return Response{}, err
		}
		if compactNoticeConfirmsInApp(req, cc, sk) {
			return Response{}, nil
		}
		// Delegated agents: CC owns the session file, so there's no
		// foci-side message count to report.
		if cc.Agent.DelegatedManager != nil {
			return Response{Text: "Context compacted (delegated)."}, nil
		}
		if dryRun {
			return Response{Text: fmt.Sprintf("Dry-run complete — %d messages would be summarised. Summary sent.", result.OldMessageCount)}, nil
		}
		return Response{Text: fmt.Sprintf("Context compacted — %d messages summarised.", result.OldMessageCount)}, nil
	}

	cmd := &Command{
		Name:        "compact",
		Description: "Trigger manual context compaction",
		Category:    "operations",
		Subcommands: []Subcommand{
			{
				Name:        "run",
				Label:       "compact",
				Description: "Run context compaction",
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					return compactExec(ctx, req, cc, false, false)
				},
			},
			{
				// Ignores background work: compacts, and restarts CC at once
				// if the prompt changed, killing running subagents (#1539).
				// Shown on the keyboard only while there is work to override.
				Name:        "force",
				Description: "Compact even while subagents run (the restart kills them)",
				Visible: func(ctx context.Context, cc CommandContext) bool {
					return cc.Agent != nil && cc.Agent.BackgroundWorkRunning(tools.SessionKeyFromContext(ctx))
				},
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					return compactExec(ctx, req, cc, false, true)
				},
			},
			{
				Name:        "dry-run",
				Description: "Preview compaction without applying",
				Execute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
					return compactExec(ctx, req, cc, true, false)
				},
			},
		},
		// Fallback for non-empty args that match no subcommand (e.g. `/compact foo`):
		// run compaction rather than print usage. Bare `/compact` (no args) does NOT
		// reach here — it shows the run/dry-run confirmation keyboard instead (unlike
		// /reset, which suppresses its keyboard to run directly).
		DefaultExecute: func(ctx context.Context, req Request, cc CommandContext) (Response, error) {
			return compactExec(ctx, req, cc, false, false)
		},
	}
	cmd.buildSubcommandDispatch()
	return cmd
}
