package main

import (
	"context"
	"foci/internal/account"
	"time"

	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/memory"
	"foci/internal/modelinfo"
	"foci/internal/periodic"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/relogin"
	"foci/internal/route"
	"foci/internal/session"
	"foci/internal/usagehold"
	"foci/internal/warnings"
	"foci/internal/workspace"
	"foci/shared/prompts"
)

type periodicParams struct {
	cfg                   *config.Config
	sessions              *session.Store
	connMgr               platform.ConnectionManager
	sessionIndex          *session.SessionIndex
	todoStore             *memory.TodoStore
	ctx                   context.Context
	resolveEndpointClient func(endpoint, format string) provider.Client
	// endpoints returns the live [endpoints] config (the client registry's,
	// replaced by the [endpoints] live applier). nil = cfg.Endpoints.
	endpoints func() map[string]config.EndpointConfig
}

// setupPeriodic creates and starts a periodic runner for an agent instance.
// Returns the runner (also set on inst.kaRunner), or nil if not needed.
func setupPeriodic(inst *agentInstance, acfg config.AgentConfig, p periodicParams) *periodic.Runner {
	// The chat-call model resolution exists ONLY to find the API client + model
	// for keepalive cache-warming pings, which is an API-agent concern. Delegated
	// backends (claude-code, etc.) manage their own caching and route everything
	// through the backend — they need no resolver, no API client, and resolving
	// one would reach for anthropic credentials that don't exist on a
	// keyless/login-only deployment. So skip resolution entirely for them and
	// leave `resolved` nil; the `if resolved != nil` guards below handle it.
	var resolved *config.ResolvedModel
	if inst.ag.DelegatedManager == nil {
		groupResolver := config.NewGroupResolver(inst.LiveConfig().Groups, inst.modelsOf(p.cfg), p.cfg.HasAPIAgent())
		resolved = groupResolver.ResolveCall(config.CallChat)
	}

	var client provider.Client
	if resolved != nil {
		client = p.resolveEndpointClient(resolved.Endpoint, resolved.Format)
	}

	// Check if keepalive should be enabled. Per-model keepalive config can force
	// it on (cachingOverride); otherwise caching is assumed available — see the
	// FIXME(#848) block below for why the old client-probe was removed.
	var cachingOverride *bool
	var modelKAInterval time.Duration
	ka := inst.LiveConfig().Keepalive
	if resolved != nil {
		var modelKAEnabled bool
		modelKAEnabled, modelKAInterval = config.ResolveModelKeepalive(resolved)
		if modelKAEnabled {
			// Model config says keepalive is appropriate — override client check
			t := true
			cachingOverride = &t
			if modelKAInterval > 0 {
				ka.Interval = modelKAInterval.String() // override on local copy, not the resolved config
			}
		}
	}

	bg := inst.LiveConfig().Background
	refl := inst.LiveConfig().Reflection
	maint := inst.LiveConfig().Maintenance

	// Caching availability gates keepalive cache-warming. It's a STATIC model
	// capability, so we read it from the registry (#848) rather than forcing an
	// API client to be instantiated just to ask — which for delegated/claude-code
	// agents would reach for anthropic credentials that don't exist.
	//   - Delegated agents (resolved == nil): default true. The cache-warming is
	//     agent.Branch(), which runs a real turn through their backend (CC) and
	//     warms ITS prompt cache. So keepalive applies; it's gated purely by the
	//     existing [keepalive] enabled toggle below.
	//   - API agents (resolved != nil): derive from model metadata. Only Anthropic
	//     models have the explicit, TTL-bounded cache that pings warm.
	//   - Per-model keepalive config (cachingOverride) still wins, applied last.
	cachingAvailable := true
	if resolved != nil {
		cachingAvailable = modelinfo.Caching(resolved.ModelID)
	}
	if cachingOverride != nil {
		cachingAvailable = *cachingOverride
	}
	kaEnabled := ka.Enabled && cachingAvailable

	// cacheTTL is the backend's static prompt-cache lifetime, resolved once: it
	// bounds the keepalive window [interval, cacheTTL) and never varies at
	// runtime. It must come from the STATIC backend constant, not a per-session
	// lookup — at startup no session is live, and DelegatedManager.CacheTTL
	// returns 0 for a non-running backend (0 = unknown → no expiry ceiling).
	// It comes from agent.CacheTTL, the resolution the warmth indicator also
	// uses ([models.*] cache_ttl, then the backend's constant), for the agent's
	// default model; the runner re-resolves per session via CacheTTLFor.
	cacheTTL, _ := inst.ag.CacheTTL(inst.ag.DefaultModel())

	// Warn on a self-defeating config: if the interval is >= the cache TTL the
	// window is empty and keepalive can never fire, so warming is silently off.
	if kaEnabled && cacheTTL > 0 {
		if kaInterval, err := time.ParseDuration(ka.Interval); err == nil && kaInterval >= cacheTTL {
			keepaliveLog.Warnf("agent %q keepalive interval %s >= backend cache TTL %s: warming can never fire (interval must be shorter than the cache lifetime)", acfg.ID, kaInterval, cacheTTL)
		}
	}

	// Pre-cold compaction (#1066) runs only where foci can trigger a
	// compaction itself — the same reach as /compact and quiet-hours
	// compaction (an API compactor or a delegated backend). The setting is
	// still accepted elsewhere; warn once at startup that it does nothing.
	if inst.LiveConfig().Compaction.Precold.Enabled && inst.ag.Compactor == nil && inst.ag.DelegatedManager == nil {
		keepaliveLog.Warnf("agent %q compaction_precold is enabled, but foci does not control compaction for this agent: it will never fire", acfg.ID)
	}

	// Every agent gets a runner even when nothing is currently enabled: the
	// live config-apply path (liveapply.go) can switch these features on at
	// runtime, and an idle runner is one goroutine ticking every 30s.

	// periodicRederive recomputes the runner's live-tunable settings from a
	// freshly loaded config, preserving the static model-derived keepalive
	// adjustments made above. Called by the live config-apply path.
	inst.periodicRederive = func(freshCfg *config.Config, freshAcfg config.AgentConfig) periodic.Settings {
		rc := config.Resolve(freshCfg, freshAcfg)
		freshKA := rc.Keepalive
		if cachingOverride != nil && modelKAInterval > 0 {
			freshKA.Interval = modelKAInterval.String()
		}
		freshKA.Enabled = freshKA.Enabled && cachingAvailable
		return periodic.Settings{
			Keepalive:              freshKA,
			Background:             rc.Background,
			Reflection:             rc.Reflection,
			Maintenance:            rc.Maintenance,
			QuietCompaction:        rc.Compaction.Quiet,
			PrecoldCompaction:      rc.Compaction.Precold,
			TickInterval:           rc.Scheduler.TickInterval,
			EphemeralRetentionDays: freshAcfg.Sessions.EffectiveEphemeralRetentionDays(freshCfg.Sessions.EphemeralRetentionDays),
		}
	}

	kaOrientPrompt := config.DerefStr(config.First(acfg.Sessions.BranchOrientationHeadlessPrompt, p.cfg.Sessions.BranchOrientationHeadlessPrompt))
	orientTemplate := prompts.ResolveOrientationTemplate(kaOrientPrompt, false, inst.promptSearchDirs...)
	branchFn := buildBranchFunc(
		acfg.ID, inst.ag, p.sessions,
		orientTemplate, p.ctx,
		func(branchType, branchKey string) {
			if branchType != "background" {
				return
			}
			// Fire memory formation on the completed background branch.
			// skipMetaCheck=true because background branches set NoResetHook
			// but should still get memory formation on completion.
			inst.ag.FireSessionEndMemory(p.ctx, branchKey, orientTemplate, true)
		},
	)

	// Shared timing config for warning dispatchers
	warningActiveInterval, _ := time.ParseDuration(p.cfg.Logging.WarningProactiveActiveInterval)
	warningInactiveInterval, _ := time.ParseDuration(p.cfg.Logging.WarningProactiveInactiveInterval)
	warningActivityThreshold, _ := time.ParseDuration(p.cfg.Logging.WarningProactiveActivityThreshold)
	agentID := acfg.ID
	// The dispatcher's active/inactive cadence keys off genuine human attention,
	// so it reads the same lookup as the runner's idle gates
	// (Runner.LastUserActivity: persisted last_user_activity_at + in-process
	// receipts) — NOT lastMessageTime, which any system-initiated turn
	// (keepalive/reflection/cron) advances, making keepalive agents look
	// permanently user-active. No record → zero → the inactive cadence, as
	// before. `runner` is assigned below, before Start; the dispatchers are
	// only ticked from the runner's loop, so it is always set by the time this
	// runs.
	var runner *periodic.Runner
	lastUserMsgFn := func() time.Time {
		if runner == nil {
			return time.Time{}
		}
		last, _ := runner.LastUserActivity()
		return last
	}

	// Proactive warning dispatcher (agent session injection).
	// PeerQueues: the warn hook pushes every WARN/ERROR to both queues. Without
	// cross-queue suppression, a failed dispatch here (e.g. "no default session")
	// generates a WARN that enters the ChatWarnings queue, whose dispatch also
	// fails and re-enters this queue — an infinite cross-queue feedback loop.
	// Both dispatchers are always constructed; a dispatcher whose queue is
	// disabled (injection level off) no-ops on MaybeFire, so an off→on level
	// change applies live without spinning up a goroutine (#1225).
	warningDispatcher := warnings.NewDispatcher(warnings.DispatcherConfig{
		Name:       "agent",
		AgentID:    agentID,
		Queue:      inst.ag.Warnings(),
		PeerQueues: []*warnings.Queue{inst.ag.ChatWarnings()},
		// Defer proactive warnings only while the session they'd be injected
		// into (the most recent one) is mid-turn — not agent-wide.
		IsProcessingFn: func() bool {
			sk := defaultSessionKeyFor(inst.ag, agentID)
			return sk != "" && inst.ag.IsTurnInFlight(sk)
		},
		// A dispatch runs a turn; none may begin once shutdown drains (#2059),
		// nor on an agent on a CC login while its login is pending (#2384):
		// the turn would 401 and start another attempt. Warnings stay queued.
		// Agents on other backends do not use the login (#3014).
		// The dispatch goes to the default session, so its account's login
		// is the one asked.
		HoldFn: func() bool {
			if inst.ag.ShuttingDown() {
				return true
			}
			return inst.ag.UsesCCLogin() && inst.ag.AccountFor(defaultSessionKeyFor(inst.ag, agentID)).Login().Pending()
		},
		FormatFn: func(body string) string {
			return prompts.FormatInjectedMessage("PROACTIVE WARNINGS", time.Now(), body)
		},
		DispatchFn: func(warningText string) {
			sk := defaultSessionKeyFor(inst.ag, agentID)
			if sk == "" {
				warningLog.Warnf("[%s] no active session for proactive warning dispatch", agentID)
				return
			}
			deliverToSessionChat(inst.ag, p.ctx, "proactive_warning", p.connMgr, agentID, sk, warningText, nil, "")
		},
		ActiveInterval:        warningActiveInterval,
		InactiveInterval:      warningInactiveInterval,
		ActivityThreshold:     warningActivityThreshold,
		LastUserMessageTimeFn: lastUserMsgFn,
		LastDispatchStore:     p.sessionIndex.PersistedTime(agentID, "warnings_dispatch_last:agent"),
	})

	// Once the login succeeds, the held re-login abort errors are moot: drop
	// them, and let every other held warning dispatch as normal (Dick's
	// ruling on #2384). Only agents on the CC login hold, so only they
	// register (#3014), with the gate of each account in their pool (#3104).
	if inst.ag.UsesCCLogin() {
		for _, acct := range inst.ag.Accounts().Accounts() {
			acct.Login().OnComplete(func() {
				if q := inst.ag.Warnings(); q != nil {
					if n := q.DropComponent(relogin.LogComponent); n > 0 {
						warningLog.Infof("[%s] dropped %d held re-login warning(s): login completed", agentID, n)
					}
				}
			})
		}
	}

	// Chat warning dispatcher (platform notifications).
	chatWarningCfg := chatWarningConfig(p.connMgr, agentID, inst.ag.ChatWarnings(), inst.ag.Warnings())
	chatWarningCfg.ActiveInterval = warningActiveInterval
	chatWarningCfg.InactiveInterval = warningInactiveInterval
	chatWarningCfg.ActivityThreshold = warningActivityThreshold
	chatWarningCfg.LastUserMessageTimeFn = lastUserMsgFn
	chatWarningCfg.LastDispatchStore = p.sessionIndex.PersistedTime(agentID, "warnings_dispatch_last:chat")
	chatWarningDispatcher := warnings.NewDispatcher(chatWarningCfg)

	ka.Enabled = kaEnabled
	runner = periodic.New(periodic.RunnerConfig{
		AgentID:         acfg.ID,
		Client:          client,
		CachingOverride: cachingOverride,
		Keepalive:       ka,
		Background:      bg,
		Reflection:      refl,
		TickInterval:    inst.LiveConfig().Scheduler.TickInterval,
		CacheTTL:        cacheTTL,
		CacheTTLFor: func(sk string) time.Duration {
			d, _ := inst.ag.SessionCacheTTL(sk)
			return d
		},
		KeepaliveOffFor: endpointKeepaliveOffFor(inst, p),
		// A fork of the session missed its cache: keepalive waits for the
		// session's next own call (#3089).
		KeepaliveStoppedFor: inst.ag.KeepaliveStopped,
		Maintenance:         maint,
		PromptSearchDirs:    inst.promptSearchDirs,
		TodoStore:           p.todoStore,
		SessionIndex:        p.sessionIndex,

		EphemeralRetentionDays: acfg.Sessions.EffectiveEphemeralRetentionDays(p.cfg.Sessions.EphemeralRetentionDays),

		// The schedulers' single dependency: branch dispatch, in-flight checks,
		// rate-limit/can_run_background gating, reset, etc. (see background_agent.go). Test
		// overrides and the consolidation RunBatch/Branch and reset_time feature
		// flags are resolved inside the adapter / by IsDelegatedAgent + ResetTime.
		Agent: &backgroundAgent{inst: inst, connMgr: p.connMgr, agentID: agentID, branch: branchFn},

		// Wired unconditionally: quiet-hours compaction (#2218) takes ALL open
		// sessions, and keepalive takes them while the LIVE
		// warm_open_app_chats is on (#2641), so the flag hot-reloads.
		OpenChatSessionsFn: func() []string { return app.OpenSessionsForAgent(agentID) },
		// A depth leaf is viewed inside its root chat, so it is never on the
		// open-chat list (#3529).
		OpenLeavesFn: func() map[string]time.Time { return openDepthLeaves(agentID) },

		QuietCompaction:   inst.LiveConfig().Compaction.Quiet,
		PrecoldCompaction: inst.LiveConfig().Compaction.Precold,

		// Clock stays nil (the real wall clock) in production; tests inject
		// a fake through RunnerConfig.

		// The quiet-compaction note is the only sign of an unprompted action,
		// posted to the compacted session's chat exactly like the skill-change
		// text below (#2218).
		NotifyQuietCompact: func(sessionKey, text string) {
			route.NotifySessionChat(p.connMgr, agentID, sessionKey, text)
		},

		WarningDispatcher:     warningDispatcher,
		ChatWarningDispatcher: chatWarningDispatcher,
		IsDelegatedAgent:      inst.ag.DelegatedManager != nil,
		CharacterSystemPromptFunc: func() string {
			fileOrder := acfg.System.SystemFiles
			if len(fileOrder) == 0 {
				fileOrder = workspace.DefaultFileOrder
			}
			return workspace.CharacterSystemPrompt(acfg.Workspace, fileOrder)
		},
		SkillDirs: inst.skillsDirs,
		NotifySkillChange: func(sessionKey, skillName, markdown string) {
			sendSkillGitReport(p.connMgr, agentID, sessionKey, skillName, markdown)
		},
		// Non-git-repo skill dirs keep the exact pre-#1404 plain-text path —
		// see skills.SplitByGitRepo / detectAndNotifySkillChanges.
		NotifySkillChangeText: func(sessionKey, text string) {
			route.NotifySessionChat(p.connMgr, agentID, sessionKey, text)
		},
	})
	// At a usage hold start (#2491) the runner reflects and compacts the
	// sessions worth it before the hold (requirement 8): those on the held
	// account only (#3186).
	holdRunner := runner
	inst.ag.UsageHoldChangeFunc = append(inst.ag.UsageHoldChangeFunc, func(acct *account.Account, c usagehold.Change) {
		if c.From == usagehold.Open && c.To.Phase == usagehold.Hold {
			holdRunner.UsageHoldStarted(c.To.LiftAt, func(sk string) bool { return inst.ag.AccountFor(sk) == acct })
		}
	})
	// The {human_gap} statusline field reads the same human-activity answer
	// as the idle gates (#3390): the persisted stamp plus this process's
	// receipts. Set before Start, like the hooks above.
	inst.ag.LastUserActivityFn = runner.LastUserActivity
	runner.Start(p.ctx)
	inst.kaRunner = runner

	mainLog.Infof("agent %q periodic runner started (ka=%v bg=%v)", acfg.ID, kaEnabled, bg.Enabled)
	return runner
}

// chatWarningConfig builds the addressing half of an agent's chat warning
// dispatcher; the caller adds the cadence.
//
// With no connection the warnings stay queued (HoldFn), because a drained one
// could not be sent again (#2769). They go out once a connection exists, such
// as a platform still connecting in the background. The queue caps itself, so
// an agent that never has a connection keeps only its newest warnings.
//
// PeerQueues: same cross-queue feedback prevention as the agent dispatcher — a
// failed SendNotification (e.g. "no channel ID") must not enter the agent queue.
func chatWarningConfig(connMgr platform.ConnectionManager, agentID string, chat, peer *warnings.Queue) warnings.DispatcherConfig {
	return warnings.DispatcherConfig{
		Name:       "chat",
		AgentID:    agentID,
		Queue:      chat,
		PeerQueues: []*warnings.Queue{peer},
		FormatFn: func(body string) string {
			return "[system diagnostics]\n" + body
		},
		HoldFn: func() bool { return connMgr.Primary(agentID) == nil },
		DispatchFn: func(warningText string) {
			conn := connMgr.Primary(agentID)
			if conn == nil {
				// The connection went between HoldFn and here, and the queue is
				// already drained. Both queues are suppressed, so this cannot loop.
				warningLog.Warnf("[%s] connection lost during dispatch, chat warnings not delivered: %s", agentID, warningText)
				return
			}
			conn.SendNotification(warningText)
		},
	}
}

// endpointKeepaliveOffFor returns the runner's per-session endpoint keepalive
// gate (#3020): true when the session's model runs on an endpoint whose
// keepalive.enabled is false. It reads the session's endpoint (its own model
// override, else its root's, else the agent default: SessionModelTuple) and
// the live [endpoints] config at every check, so an endpoint edit and a
// /model switch both apply on the next tick. nil for a delegated agent: its
// backend (Claude Code, opencode, codex) runs the model itself, not through a
// foci [endpoints] entry.
func endpointKeepaliveOffFor(inst *agentInstance, p periodicParams) func(string) bool {
	if inst.ag.DelegatedManager != nil {
		return nil
	}
	endpoints := p.endpoints
	if endpoints == nil {
		static := p.cfg.Endpoints
		endpoints = func() map[string]config.EndpointConfig { return static }
	}
	return func(sk string) bool {
		return config.EndpointKeepaliveOff(endpoints(), inst.ag.SessionModelTuple(sk).Endpoint)
	}
}
