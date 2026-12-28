package main

import (
	"context"
	"strings"
	"sync"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/procx"
	"foci/internal/relogin"
	"foci/internal/resources"
	"foci/internal/telemetry"
	"foci/internal/tools/tmux"
	"foci/internal/warnings"
)

// warningHook wires log warnings into agent warning queues: it pushes to
// both agent session queues and chat notification queues when configured.
// The hook is installed once some agent enables injection — at boot, or when
// a hot-added agent (#963) is the first to — and it reads the registry on
// every warning, so a hot-added agent receives warnings too.
type warningHook struct {
	agents *agentRegistry
	cfg    *config.Config

	mu        sync.Mutex
	installed bool
}

// setupWarningHooks builds the warning hook and installs it if any agent
// enables warning injection.
func setupWarningHooks(agents *agentRegistry, cfg *config.Config) *warningHook {
	h := &warningHook{agents: agents, cfg: cfg}
	h.install()
	return h
}

// install installs the log warning hook unless it already is, or no agent
// enables agent or chat warning injection.
func (h *warningHook) install() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.installed {
		return
	}
	anyInjection := false
	for _, inst := range h.agents.All() {
		if anyNotifyEnabled(inst.LiveConfig(), h.cfg, func(n config.ResolvedNotify) bool { return n.InjectAgentWarnings.Enabled() }) ||
			anyNotifyEnabled(inst.LiveConfig(), h.cfg, func(n config.ResolvedNotify) bool { return n.InjectChatWarnings.Enabled() }) {
			anyInjection = true
			break
		}
	}
	if !anyInjection {
		return
	}
	agents := h.agents
	log.SetWarnHook(func(level log.Level, component string, msg string) {
		for _, inst := range agents.All() {
			pushLogWarning(inst.ag, level, component, msg)
		}
	})
	h.installed = true
	mainLog.Infof("warning injection enabled")
}

// pushLogWarning queues one WARN/ERROR log line on ag's agent and chat
// warning queues. The Claude Code login's own warnings ("relogin",
// "relogin/<agent>") go only to agents on that login (#3014): those hold them
// while it is pending and drop them when it succeeds (periodic_setup.go). An
// agent on another backend is not held by the login and cannot act on them.
// A cache bust of an agent whose [notify] cache_bust_notify is off reaches no
// chat queue (#3161); it still reaches the agent queues.
func pushLogWarning(ag *agent.Agent, level log.Level, component, msg string) {
	if !ag.UsesCCLogin() && isReloginComponent(component) {
		return
	}
	if w := ag.Warnings(); w != nil {
		w.Push(level.String(), component, msg)
	}
	if cacheBustChatMuted(component) {
		return
	}
	if w := ag.ChatWarnings(); w != nil {
		w.Push(level.String(), component, msg)
	}
}

// isReloginComponent reports whether a log component is the Claude Code
// login's: "relogin" or "relogin/<agent>", the same match as the drop on
// success (warnings.Queue.DropComponent).
func isReloginComponent(component string) bool {
	return component == relogin.LogComponent || strings.HasPrefix(component, relogin.LogComponent+"/")
}

// setupTmuxMemoryMonitor starts the tmux memory monitor if tmux is available.
// Returns a stop function (may be nil). It reads the registry on every
// check, so it covers a hot-added agent too.
func setupTmuxMemoryMonitor(
	agents *agentRegistry,
	cfg *config.Config,
	connMgr platform.ConnectionManager,
	ctx context.Context,
) func() {
	// Operator: asks about the PATH the Tmux TOOL will actually resolve on.
	if _, err := procx.LookPath(procx.Operator, "tmux"); err != nil {
		return nil
	}
	if cfg.Tools.TmuxMemoryCheckInterval == "0" {
		return nil
	}
	checkInterval, _ := time.ParseDuration(cfg.Tools.TmuxMemoryCheckInterval)
	if checkInterval <= 0 {
		return nil
	}
	tmuxMemMon := tmux.NewTmuxMemoryMonitor(
		tmux.TmuxMemoryConfig{
			CheckInterval: checkInterval,
			WarnStr:       cfg.Tools.TmuxMemoryWarn,
			CriticalStr:   cfg.Tools.TmuxMemoryCritical,
			KillStr:       cfg.Tools.TmuxMemoryKill,
		},
		func(msg string) {
			for _, inst := range agents.All() {
				if anyNotifyEnabled(inst.LiveConfig(), cfg, func(n config.ResolvedNotify) bool { return n.InjectAgentWarnings.Enabled() }) {
					continue
				}
				deliverTmuxMemoryNotice(connMgr, inst.id, inst.ag.ChatWarnings(), msg)
			}
		},
		func() {
			for _, inst := range agents.All() {
				if fn := inst.tmuxClearAll; fn != nil {
					fn()
				}
			}
		},
	)
	tmuxMemMon.Start(ctx)
	return tmuxMemMon.Stop
}

// deliverTmuxMemoryNotice sends a tmux memory notice to the agent's primary
// connection. The monitor fires once per threshold crossing, so a skipped
// notice is never repeated, and a KILL notice is the only record of which
// sessions died. With no connection the notice joins the chat warning queue,
// whose dispatcher holds it until a connection exists (#2769). ERROR gets it
// past an errors-only queue: a direct send has no severity filter either.
func deliverTmuxMemoryNotice(connMgr platform.ConnectionManager, agentID string, chat *warnings.Queue, msg string) {
	if conn := connMgr.Primary(agentID); conn != nil {
		conn.SendNotification(msg)
		return
	}
	if chat != nil && chat.Enabled() {
		mainLog.Infof("[%s] no live connection, queued tmux memory notice: %s", agentID, msg)
		chat.Push("ERROR", "tmux-memory", msg)
		return
	}
	mainLog.Warnf("[%s] no live connection and chat warnings are off, tmux memory notice not delivered: %s", agentID, msg)
}

// memoryGuardConfig is the memory guard's settings in cfg.
func memoryGuardConfig(cfg *config.Config) resources.MemoryGuardConfig {
	r := cfg.Resources
	interval, _ := time.ParseDuration(r.MemoryGuardInterval) // checked at load
	killAfter, _ := time.ParseDuration(r.MemoryKillAfter)
	return resources.MemoryGuardConfig{
		Enabled:           config.DerefBool(r.MemoryGuardEnabled),
		Interval:          interval,
		WarnPercent:       config.DerefInt(r.MemoryWarnPercent),
		KillPercent:       config.DerefInt(r.MemoryKillPercent),
		KillAfter:         killAfter,
		KillMinPercent:    config.DerefInt(r.MemoryKillMinPercent),
		PressureThreshold: config.DerefFloat(r.MemoryPressureThreshold),
	}
}

// setupMemoryGuard starts the system memory guard and returns its stop
// function. The guard runs even when it is disabled, so every setting applies
// live (the applier is registered here because the guard is built after
// registerLiveAppliers). It reads the registry on every warning, so it covers
// a hot-added agent too. secretValues gives the current secret values, to
// redact from a killed process's command line.
func setupMemoryGuard(agents *agentRegistry, cfg *config.Config, secretValues func() []string, ctx context.Context) func() {
	memGuard := resources.NewMemoryGuard(memoryGuardConfig(cfg),
		func(msg string) {
			for _, inst := range agents.All() {
				if w := inst.ag.Warnings(); w != nil {
					w.Push("WARN", "memory_guard", msg)
				}
			}
		},
		func(s string) string {
			// Each agent's own redaction first: it covers what that agent holds.
			for _, inst := range agents.All() {
				s = inst.ag.RedactUserCommand(s)
			}
			s, _ = telemetry.NewRedactor(secretValues()).Redact(s)
			return s
		},
	)
	memGuard.Start(ctx)
	if gwLiveApply != nil {
		gwLiveApply.register(liveApplyMemoryGuardAddrs, func(fresh *config.Config) error {
			memGuard.Configure(memoryGuardConfig(fresh))
			return nil
		})
	}
	return memGuard.Stop
}

// countTelegramBots returns the total number of Telegram bots that will be
// started: one primary bot per agent with a telegram token, plus all shared
// and per-agent facet bots.
func countTelegramBots(cfg *config.Config) int {
	count := 0
	if tg := cfg.Platform("telegram"); tg != nil {
		count += len(tg.FacetBots) // shared facet pool
	}
	for _, acfg := range cfg.Agents {
		// Each agent with a resolvable telegram token gets a primary bot.
		// We approximate by counting all enabled agents — the token check
		// happens later, and missing tokens just mean the bot won't start.
		count++ // primary bot
		if tg := acfg.Platform("telegram"); tg != nil {
			count += len(tg.FacetBots) // per-agent facet bots
		}
	}
	return count
}

// countDiscordBots returns the number of Discord bots that will be started:
// one primary bot per agent whose discord platform config names a bot. Discord
// has no facet pool, so it is one bot per configured agent (mirrors the guard
// in setupDiscordBots, which bails when dc == nil || dc.Bot == "").
func countDiscordBots(cfg *config.Config) int {
	count := 0
	for _, acfg := range cfg.Agents {
		if dc := acfg.Platform("discord"); dc != nil && dc.Bot != "" {
			count++
		}
	}
	return count
}

// setupGoroutineMonitor starts the goroutine count monitor. Returns a stop function (may be nil).
// The warn check is off unless resources.goroutine_monitor_enabled is set (#2649); the monitor
// runs either way so that key applies live (applier registered here, not in registerLiveAppliers,
// because the monitor is built after that call). An interval <= 0 still means no monitor at all.
func setupGoroutineMonitor(cfg *config.Config, numAgents int, ctx context.Context) func() {
	interval, _ := time.ParseDuration(cfg.Resources.GoroutineMonitorInterval)
	if interval <= 0 {
		return nil
	}
	threshold := cfg.Resources.GoroutineMonitorThreshold
	if threshold <= 0 {
		// 30 base (global infra + tool-execution headroom)
		// + 25 per agent (DB pools, bleve, housekeeping goroutines)
		// + 5 per telegram bot (poll loop, worker, HTTP/2 read/write)
		// + 5 per discord bot (gateway ws read/write, heartbeat, event worker)
		numBots := countTelegramBots(cfg)
		numDiscord := countDiscordBots(cfg)
		threshold = 30 + 25*numAgents + 5*numBots + 5*numDiscord
	}
	mon := resources.NewGoroutineMonitor(resources.GoroutineMonitorConfig{
		Enabled:   config.DerefBool(cfg.Resources.GoroutineMonitorEnabled),
		Interval:  interval,
		Threshold: threshold,
		// App (FAP) sockets are dynamic — phones connect/disconnect at will, so
		// the static formula cannot budget them. Each live socket runs a
		// writePump goroutine + its accept goroutine (readPump inline), plus
		// transient per-turn goroutines: budget 5 each, recomputed per tick.
		DynamicExtra: func() int { return 5 * app.ActiveConnCount() },
	})
	mon.Start(ctx)
	if gwLiveApply != nil {
		gwLiveApply.register(liveApplyGoroutineMonitorAddrs, func(fresh *config.Config) error {
			mon.SetEnabled(config.DerefBool(fresh.Resources.GoroutineMonitorEnabled))
			return nil
		})
	}
	return mon.Stop
}

// setupInteractiveCleanup starts periodic cleanup of expired interactive message
// callbacks (unanswered button presses) and of the app's batched ask forms, which
// live in the app hub rather than imStore. Runs every hour; prompts older than
// maxAge are expired (resolved as a denial/cancel, see CleanupExpiredInteractive
// and app.ExpireBatchPrompts).
func setupInteractiveCleanup(ctx context.Context, maxAge time.Duration) {
	go func() {
		ticker := time.NewTicker(1 * time.Hour)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				platform.CleanupExpiredInteractive(maxAge)
				app.ExpireBatchPrompts(maxAge)
			}
		}
	}()
}

// setupToolDetailCleanup runs tool-detail expiry + incremental vacuum once a day
// at 03:00 local time, unconditionally. Previously gated on all agents being idle
// >10 min, which never fired for a permanently-active agent; 03:00 is quiet enough
// that the vacuum's DB lock doesn't matter.
func setupToolDetailCleanup(toolDetailStore platform.ToolDetailStore, ctx context.Context) {
	if toolDetailStore == nil {
		return
	}
	const vacuumHour = 3 // 03:00 local — low-traffic, so the incremental vacuum's lock is harmless
	go func() {
		for {
			now := time.Now()
			next := time.Date(now.Year(), now.Month(), now.Day(), vacuumHour, 0, 0, 0, now.Location())
			if !next.After(now) {
				// Rebuild via time.Date (not Add(24h)) so 03:00 stays stable across DST.
				next = time.Date(now.Year(), now.Month(), now.Day()+1, vacuumHour, 0, 0, 0, now.Location())
			}
			timer := time.NewTimer(next.Sub(now))
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				// Unconditional: run daily regardless of activity, so a
				// permanently-busy agent still gets its tool_call_details pruned.
				toolDetailStore.ExpireAndVacuum()
			}
		}
	}()
}
