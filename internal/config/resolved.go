package config

// ResolvedAgentConfig holds all config sections pre-merged and dereferenced
// via the agent→global cascade. Computed once per agent at startup via
// Resolve(). All fields have defaults baked in — consumers read directly
// without DerefBool/DerefStr/DerefInt.
type ResolvedAgentConfig struct {
	Loop         ResolvedLoop
	Behavior     ResolvedBehavior
	Voice        ResolvedVoice
	Nudge        ResolvedNudge
	System       ResolvedSystem
	Tools        ResolvedTool
	Summary      ResolvedSummary
	Compaction   ResolvedCompaction
	Debug        ResolvedDebug
	Environment  ResolvedEnvironment
	Groups       GroupsConfig
	Keepalive    ResolvedKeepalive
	Background   ResolvedBackground
	MemorySearch ResolvedMemorySearch
	Reflection   ResolvedReflection
	Scheduler    ResolvedScheduler
	Maintenance  ResolvedMaintenance
	Browser      ResolvedBrowser
	Depth        ResolvedDepth
	JITMemory    ResolvedJITMemory
	VoiceCall    ResolvedVoiceCall
	BatchModel   ResolvedBatchModels // the batch_model keys of foci's own background jobs (#3440)
	Display      ResolvedDisplay
	Notify       ResolvedNotify

	// TelegramLongPollTimeout is the getUpdates HTTP-client timeout — genuinely
	// Telegram-only (table settings live in Display, shared across platforms).
	TelegramLongPollTimeout string

	Sandbox     SandboxConfig
	Permissions ResolvedPermissions

	// Webhooks is the merged System.Webhooks map (global base + agent overlay).
	Webhooks map[string]WebhookConfig

	// Per-platform 4-layer resolved display and notify.
	platformDisplay map[string]ResolvedDisplay
	platformNotify  map[string]ResolvedNotify
}

// PlatformDisplay returns the 4-layer resolved display config for a platform.
// Zero-value fields mean "not configured at any cascade level".
func (r *ResolvedAgentConfig) PlatformDisplay(name string) ResolvedDisplay {
	if d, ok := r.platformDisplay[name]; ok {
		return d
	}
	return ResolvedDisplay{}
}

// DisplayFor returns the display config in effect for a chat on platform: that
// platform's own cascade (PlatformDisplay) when it is configured, else (no
// platform, or one that is not in the config) the general Display.
func (r *ResolvedAgentConfig) DisplayFor(platform string) ResolvedDisplay {
	if d, ok := r.platformDisplay[platform]; ok {
		return d
	}
	return r.Display
}

// StatuslineFor returns the statusline template for a turn arriving via
// platform (#2185). A configured platform uses its 4-layer cascade
// (agent-platform → agent → global-platform → global); anything else (cron,
// keepalive, a platform that set nothing) falls back to Display, which ends
// with every platform's value. "" means the built-in default.
func (r *ResolvedAgentConfig) StatuslineFor(platform string) string {
	if s := r.PlatformDisplay(platform).Statusline; s != "" {
		return s
	}
	return r.Display.Statusline
}

// PlatformNotify returns the 4-layer resolved notify config for a platform.
// Defaults (e.g. StartupNotify=true) are baked in.
func (r *ResolvedAgentConfig) PlatformNotify(name string) ResolvedNotify {
	if n, ok := r.platformNotify[name]; ok {
		return n
	}
	return ResolvedNotify{}
}

// Resolve computes a ResolvedAgentConfig by merging all config sections
// (per-agent → global), dereferencing pointer fields, and applying defaults.
// Call once per agent at startup; the result is treated as immutable.
func Resolve(cfg *Config, acfg AgentConfig) *ResolvedAgentConfig {
	// Merge groups: agent groups overlay global groups (per-key map merge).
	gc := GroupsConfig{
		Groups:    MergeMaps(cfg.Groups.Groups, acfg.Groups.Groups),
		Calls:     MergeMaps(cfg.Groups.Calls, acfg.Groups.Calls),
		Fallbacks: MergeMaps(cfg.Groups.Fallbacks, acfg.Groups.Fallbacks),
	}

	// Multi-platform fallback display: agent → global → all platform defaults.
	displayLayers := []DisplayConfig{acfg.Display, cfg.Display}
	for _, p := range cfg.Platforms {
		displayLayers = append(displayLayers, p.Display)
	}

	// Per-platform resolution for display and notify. Merge picks the first
	// non-nil field across these four layers, most-specific first:
	//
	//   per-agent-platform → per-agent → global-platform → global
	//   acfg.Platform(name) → acfg → cfg.Platform(name) → cfg
	//
	// The 5th cascade tier (code default) is applied by the resolveX accessors
	// below. SafeDisplay/SafeNotify return a zero (all-nil) struct when the
	// platform isn't defined at that level, so an absent layer contributes
	// nothing rather than overriding. See docs/CONFIG.md "Per-agent platform
	// overrides" for the full 5-level cascade.
	platformNames := make(map[string]bool)
	for _, p := range acfg.Platforms {
		platformNames[p.ID] = true
	}
	for _, p := range cfg.Platforms {
		platformNames[p.ID] = true
	}

	platformDisplay := make(map[string]ResolvedDisplay, len(platformNames))
	platformNotify := make(map[string]ResolvedNotify, len(platformNames))
	for name := range platformNames {
		platformDisplay[name] = resolveDisplay(Merge(
			acfg.Platform(name).SafeDisplay(),
			acfg.Display,
			cfg.Platform(name).SafeDisplay(),
			cfg.Display,
		))
		platformNotify[name] = resolveNotify(Merge(
			acfg.Platform(name).SafeNotify(),
			acfg.Notify,
			cfg.Platform(name).SafeNotify(),
			cfg.Notify,
		))
	}

	// LongPollTimeout: agent-platform overrides global-platform (mirrors the
	// acfg.Platform(name) → cfg.Platform(name) cascade tier used for
	// Display/Notify above; Load()'s ApplyDefaults already does this cascade for
	// the production path, but Resolve() must not depend on that having run —
	// e.g. tests construct Config/AgentConfig directly without calling Load()).
	var tlpt string
	if gtg := cfg.Platform("telegram"); gtg != nil && gtg.Telegram != nil {
		tlpt = gtg.Telegram.LongPollTimeout
	}
	if atg := acfg.Platform("telegram"); atg != nil && atg.Telegram != nil && atg.Telegram.LongPollTimeout != "" {
		tlpt = atg.Telegram.LongPollTimeout
	}

	tools := resolveTool(Merge(acfg.Tools.ToolConfig, cfg.Tools.ToolConfig))
	resolveToolAccess(&tools, acfg.Tools.ToolConfig, cfg.Tools.ToolConfig)

	return &ResolvedAgentConfig{
		Sandbox:                 Merge(acfg.Sandbox, cfg.Sandbox),
		Loop:                    resolveLoop(Merge(acfg.Loop, cfg.AgentLoop)),
		Behavior:                resolveBehavior(Merge(acfg.Behavior, cfg.Behavior)),
		Voice:                   resolveVoice(Merge(acfg.Voice, cfg.Voice)),
		Nudge:                   resolveNudge(Merge(acfg.Nudge, cfg.Nudge)),
		System:                  resolveSystem(Merge(acfg.System, cfg.System)),
		Tools:                   tools,
		Summary:                 resolveSummary(Merge(acfg.Tools.SummaryConfig, cfg.Tools.SummaryConfig)),
		Compaction:              resolveCompaction(Merge(acfg.Sessions.CompactionConfig, cfg.Sessions.CompactionConfig)),
		Debug:                   resolveDebug(Merge(acfg.Debug, cfg.Debug)),
		Environment:             resolveEnvironment(Merge(acfg.Environment, cfg.Environment)),
		Groups:                  gc,
		Keepalive:               ResolveKeepaliveFor(cfg, acfg),
		Background:              resolveBackground(Merge(acfg.Background, cfg.Background)),
		Scheduler:               resolveScheduler(Merge(acfg.Scheduler, cfg.Scheduler)),
		MemorySearch:            resolveMemorySearch(Merge(acfg.Memory, cfg.Memory)),
		Reflection:              resolveReflection(Merge(acfg.Reflection, cfg.Reflection)),
		Maintenance:             resolveMaintenance(Merge(acfg.Maintenance, cfg.Maintenance)),
		Browser:                 resolveBrowser(Merge(acfg.Browser, cfg.Browser)),
		Depth:                   resolveDepth(Merge(acfg.Depth, cfg.Depth)),
		JITMemory:               resolveJITMemory(Merge(acfg.JITMemory, cfg.JITMemory)),
		VoiceCall:               resolveVoiceCall(Merge(acfg.VoiceCall, cfg.VoiceCall)),
		BatchModel:              resolveBatchModels(cfg, acfg),
		Display:                 resolveDisplay(Merge(displayLayers...)),
		Notify:                  resolveNotify(Merge(acfg.Notify, cfg.Notify)),
		TelegramLongPollTimeout: tlpt,
		Permissions:             resolvePermissions(acfg.Permissions, cfg.Permissions),
		Webhooks:                MergeMaps(cfg.System.Webhooks, acfg.System.Webhooks),
		platformDisplay:         platformDisplay,
		platformNotify:          platformNotify,
	}
}
