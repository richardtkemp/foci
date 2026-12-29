package config

import (
	"reflect"
	"testing"
	"time"
)

func TestResolve_AgentOverridesGlobal(t *testing.T) {
	// Proves that per-agent values take priority over global defaults
	// for every standard 2-layer config section.
	cfg := &Config{
		AgentLoop: AgentLoopConfig{MaxToolLoops: Ptr(10)},
		Behavior:  BehaviorConfig{SteerMode: Ptr(false)},
		Tools: ToolsConfig{
			ToolConfig:    ToolConfig{ExecAutoBackground: Ptr(30)},
			SummaryConfig: SummaryConfig{MaxResultChars: Ptr(5000)},
		},
		Sessions: SessionsConfig{
			CompactionConfig: CompactionConfig{CompactionThreshold: ptrFloat(0.8)},
		},
		Keepalive: KeepaliveConfig{Enabled: Ptr(false)},
		Browser:   BrowserConfig{Headless: Ptr(true)},
	}
	acfg := AgentConfig{
		Loop:      AgentLoopConfig{MaxToolLoops: Ptr(50)},
		Behavior:  BehaviorConfig{SteerMode: Ptr(true)},
		Tools:     AgentToolsOverride{ToolConfig: ToolConfig{ExecAutoBackground: Ptr(60)}},
		Sessions:  AgentSessionsOverride{CompactionConfig: CompactionConfig{CompactionThreshold: ptrFloat(0.5)}},
		Keepalive: KeepaliveConfig{Enabled: Ptr(true)},
		Browser:   BrowserConfig{Headless: Ptr(false)},
	}

	rc := Resolve(cfg, acfg)

	if got := rc.Loop.MaxToolLoops; got != 50 {
		t.Errorf("Loop.MaxToolLoops = %d, want 50 (agent override)", got)
	}
	if got := rc.Behavior.SteerMode; got != true {
		t.Errorf("Behavior.SteerMode = %v, want true (agent override)", got)
	}
	if got := rc.Tools.ExecAutoBackground; got != 60 {
		t.Errorf("Tools.ExecAutoBackground = %d, want 60 (agent override)", got)
	}
	if got := rc.Compaction.CompactionThreshold; got != 0.5 {
		t.Errorf("Compaction.CompactionThreshold = %v, want 0.5 (agent override)", got)
	}
	if got := rc.Keepalive.Enabled; got != true {
		t.Errorf("Keepalive.Enabled = %v, want true (agent override)", got)
	}
	if got := rc.Browser.Headless; got == nil || *got {
		t.Errorf("Browser.Headless = %v, want false (agent override)", got)
	}
}

func TestResolve_FallsBackToGlobal(t *testing.T) {
	// Proves that global defaults are used when per-agent values are nil.
	cfg := &Config{
		AgentLoop: AgentLoopConfig{MaxToolLoops: Ptr(10)},
		Voice:     VoiceConfig{TTS: Ptr("groq-playai")},
		Nudge:     NudgeConfig{NudgeEnable: Ptr(true)},
		Debug:     DebugConfig{MessagesInLog: Ptr(true)},
	}
	acfg := AgentConfig{
		Loop: AgentLoopConfig{MaxToolLoops: Ptr(50)}, // override only MaxToolLoops
	}

	rc := Resolve(cfg, acfg)

	if got := rc.Loop.MaxToolLoops; got != 50 {
		t.Errorf("Loop.MaxToolLoops = %d, want 50 (agent)", got)
	}
	if got := rc.Voice.TTS; got != "groq-playai" {
		t.Errorf("Voice.TTS = %q, want \"groq-playai\" (global fallback)", got)
	}
	if got := rc.Nudge.NudgeEnable; got != true {
		t.Errorf("Nudge.NudgeEnable = %v, want true (global fallback)", got)
	}
	if got := rc.Debug.MessagesInLog; got != true {
		t.Errorf("Debug.MessagesInLog = %v, want true (global fallback)", got)
	}
}

func TestResolve_GroupsMergeMaps(t *testing.T) {
	// Proves Groups.Calls and Groups.Fallbacks use per-key merge (agent
	// overlay on global base) rather than whole-map replacement.
	cfg := &Config{
		Groups: GroupsConfig{
			Groups:    map[string]string{"powerful": "claude"},
			Calls:     map[string]string{"search": "fast", "code": "powerful"},
			Fallbacks: map[string]string{"claude": "gpt4"},
		},
	}
	acfg := AgentConfig{
		Groups: GroupsConfig{
			Calls:     map[string]string{"code": "cheap"}, // override "code", keep "search"
			Fallbacks: map[string]string{"gpt4": "llama"}, // add new key
		},
	}

	rc := Resolve(cfg, acfg)

	if got := rc.Groups.Groups["powerful"]; got != "claude" {
		t.Errorf("Groups.Groups[powerful] = %q, want \"claude\" (global)", got)
	}
	// Calls: agent overrides "code", global's "search" remains
	if got := rc.Groups.Calls["code"]; got != "cheap" {
		t.Errorf("Groups.Calls[code] = %q, want \"cheap\" (agent overlay)", got)
	}
	if got := rc.Groups.Calls["search"]; got != "fast" {
		t.Errorf("Groups.Calls[search] = %q, want \"fast\" (global base)", got)
	}
	// Fallbacks: both global and agent keys present
	if got := rc.Groups.Fallbacks["claude"]; got != "gpt4" {
		t.Errorf("Groups.Fallbacks[claude] = %q, want \"gpt4\" (global)", got)
	}
	if got := rc.Groups.Fallbacks["gpt4"]; got != "llama" {
		t.Errorf("Groups.Fallbacks[gpt4] = %q, want \"llama\" (agent)", got)
	}
}

func TestResolve_BehaviorMaxConcurrentTurns(t *testing.T) {
	// Proves the #2281 per-agent turn cap resolves through the standard
	// behavior cascade: agent override beats [behavior], global applies when
	// the agent leaves it unset, and unset resolves to 0 (no limit).
	cfg := &Config{
		Behavior: BehaviorConfig{MaxConcurrentTurns: Ptr(4)},
	}
	overriding := AgentConfig{Behavior: BehaviorConfig{MaxConcurrentTurns: Ptr(2)}}
	if got := Resolve(cfg, overriding).Behavior.MaxConcurrentTurns; got != 2 {
		t.Errorf("MaxConcurrentTurns = %d, want 2 (agent override)", got)
	}
	inheriting := AgentConfig{}
	if got := Resolve(cfg, inheriting).Behavior.MaxConcurrentTurns; got != 4 {
		t.Errorf("MaxConcurrentTurns = %d, want 4 (global fallback)", got)
	}
	if got := Resolve(&Config{}, AgentConfig{}).Behavior.MaxConcurrentTurns; got != 0 {
		t.Errorf("MaxConcurrentTurns = %d, want 0 when unset (no limit)", got)
	}
}

func TestResolve_WebhooksMerge(t *testing.T) {
	// Proves Webhooks uses MergeMaps with global defaults as base and agent
	// as overlay — agent keys override global, global-only keys are kept.
	cfg := &Config{
		System: SystemConfig{
			Webhooks: map[string]WebhookConfig{"on_start": {Prompt: "/shared/start.md"}, "on_error": {Prompt: "/shared/error.md"}},
		},
	}
	acfg := AgentConfig{
		System: SystemConfig{
			Webhooks: map[string]WebhookConfig{"on_start": {Prompt: "/agent/start.md"}}, // override on_start
		},
	}

	rc := Resolve(cfg, acfg)

	if got := rc.Webhooks["on_start"].Prompt; got != "/agent/start.md" {
		t.Errorf("Webhooks[on_start] = %q, want \"/agent/start.md\" (agent overlay)", got)
	}
	if got := rc.Webhooks["on_error"].Prompt; got != "/shared/error.md" {
		t.Errorf("Webhooks[on_error] = %q, want \"/shared/error.md\" (global base)", got)
	}
}

func TestResolve_AllFieldsPopulated(t *testing.T) {
	// Proves every field of ResolvedAgentConfig is populated when Resolve()
	// is called with non-zero agent and global configs. This catches new
	// fields being added to the struct without updating Resolve().
	cfg := &Config{
		Sandbox:   SandboxConfig{WritableRoots: []string{"/test-root"}},
		AgentLoop: AgentLoopConfig{MaxToolLoops: Ptr(1), Streaming: Ptr(true)},
		Behavior:  BehaviorConfig{SteerMode: Ptr(true), GroupThrottle: Ptr("1s"), EnableStopAliases: Ptr(true), StopAliases: []string{"stop"}, MaxConcurrentTurns: Ptr(2)},
		Voice:     VoiceConfig{TTS: Ptr("test")},
		Nudge:     NudgeConfig{NudgeEnable: Ptr(true), NudgeCooldown: Ptr(1)},
		System:    SystemConfig{SystemFiles: []string{"a.md"}, Webhooks: map[string]WebhookConfig{"hook": {Prompt: "path"}}},
		Display:   DisplayConfig{StreamOutput: Ptr(true)},
		Notify:    NotifyConfig{StartupNotify: Ptr(true)},
		Tools: ToolsConfig{
			ToolConfig:    ToolConfig{ExecAutoBackground: Ptr(1)},
			SummaryConfig: SummaryConfig{MaxResultChars: Ptr(1), AutoSummarise: Ptr(true)},
		},
		Sessions: SessionsConfig{
			CompactionConfig: CompactionConfig{CompactionThreshold: ptrFloat(0.5)},
		},
		Debug:       DebugConfig{MessagesInLog: Ptr(true)},
		Environment: EnvironmentConfig{Enabled: Ptr(true), DocsPath: Ptr("docs")},
		Groups:      GroupsConfig{Groups: map[string]string{"powerful": "x"}},
		Keepalive:   KeepaliveConfig{Enabled: Ptr(true)},
		Background:  BackgroundConfig{Enabled: Ptr(true)},
		Memory:      MemoryConfig{SearchBackend: Ptr("bleve")},
		Reflection:  ReflectionConfig{IntervalEnabled: Ptr(true)},
		Scheduler:   SchedulerConfig{TickInterval: Ptr("30s")},
		Maintenance: MaintenanceConfig{ConsolidationEnabled: Ptr(true), ConsolidationTime: Ptr("20h"), ResetTime: Ptr("04:20"), ResetIdleGuard: Ptr("55m")},
		Browser:     BrowserConfig{Enabled: Ptr(true)},
		Depth:       DepthConfig{Enabled: Ptr(true)},
		Platforms: []PlatformConfig{
			{ID: "telegram", Display: DisplayConfig{TableWrapLines: Ptr(7), TableStyle: Ptr("markdown")}, Telegram: &TelegramSpecific{LongPollTimeout: "45s"}},
		},
	}
	acfg := AgentConfig{Backend: "codex", BackendConfig: BackendConfig{BatchModel: Ptr("gpt-5-mini")}}

	rc := Resolve(cfg, acfg)

	rv := reflect.ValueOf(*rc)
	rt := rv.Type()
	for i := 0; i < rv.NumField(); i++ {
		f := rv.Field(i)
		if f.IsZero() {
			t.Errorf("ResolvedAgentConfig.%s is zero — Resolve() may not be setting it", rt.Field(i).Name)
		}
	}
}

func TestResolve_PlatformDisplayNotify(t *testing.T) {
	// Proves per-platform 4-layer resolution for Display and Notify:
	// agent-platform → agent → global-platform → global-defaults.
	tcd := ToolCallFull
	cfg := &Config{
		Display: DisplayConfig{StreamOutput: Ptr(true)},
		Notify:  NotifyConfig{StartupNotify: Ptr(true)},
		Platforms: []PlatformConfig{
			{ID: "telegram", Display: DisplayConfig{ShowToolCalls: &tcd}},
		},
	}
	acfg := AgentConfig{
		Display: DisplayConfig{DisplayWidth: Ptr(80)},
		Platforms: []PlatformConfig{
			{ID: "telegram", Notify: NotifyConfig{CompactionNotify: Ptr(true)}},
		},
	}

	rc := Resolve(cfg, acfg)

	// Base display: agent → global → all platform defaults
	if got := rc.Display.StreamOutput; got != true {
		t.Error("Display.StreamOutput should be true (global)")
	}
	if got := rc.Display.DisplayWidth; got != 80 {
		t.Error("Display.DisplayWidth should be 80 (agent)")
	}

	// Per-platform display: agent-telegram → agent → global-telegram → global
	pd := rc.PlatformDisplay("telegram")
	if pd.ShowToolCalls != "full" {
		t.Errorf("PlatformDisplay(telegram).ShowToolCalls = %q, want \"full\" (global-platform)", pd.ShowToolCalls)
	}
	if pd.DisplayWidth != 80 {
		t.Errorf("PlatformDisplay(telegram).DisplayWidth = %d, want 80 (agent fallback)", pd.DisplayWidth)
	}

	// Per-platform notify: agent-telegram → agent → global-telegram → global
	pn := rc.PlatformNotify("telegram")
	if !pn.CompactionNotify {
		t.Error("PlatformNotify(telegram).CompactionNotify should be true (agent-platform)")
	}
	if !pn.StartupNotify {
		t.Error("PlatformNotify(telegram).StartupNotify should be true (default)")
	}

	// Unknown platform returns zero ResolvedNotify (defaults baked in by resolveNotify).
	pnUnk := rc.PlatformNotify("unknown")
	if pnUnk.StartupNotify {
		t.Error("PlatformNotify(unknown).StartupNotify should be false (zero value, no cascade)")
	}
}

func TestResolve_PermissionsUnionRules(t *testing.T) {
	// Proves auto_approve rules are combined (union) from global + agent,
	// not first-non-nil. Also proves the bool follows standard cascade.
	cfg := &Config{
		Permissions: PermissionsConfig{
			AutoApprove:               []string{"Bash:git *", "Read"},
			AutoApproveCommonReadonly: Ptr(true),
		},
	}
	acfg := AgentConfig{
		Permissions: PermissionsConfig{
			AutoApprove: []string{"Bash:make *", "Read"}, // "Read" is a duplicate
		},
	}

	rc := Resolve(cfg, acfg)

	// Agent rules come first, then global, deduped.
	want := []string{"Bash:make *", "Read", "Bash:git *"}
	if len(rc.Permissions.AutoApproveRules) != len(want) {
		t.Fatalf("AutoApproveRules = %v, want %v", rc.Permissions.AutoApproveRules, want)
	}
	for i, w := range want {
		if rc.Permissions.AutoApproveRules[i] != w {
			t.Errorf("AutoApproveRules[%d] = %q, want %q", i, rc.Permissions.AutoApproveRules[i], w)
		}
	}
	if !rc.Permissions.AutoApproveCommonReadonly {
		t.Error("AutoApproveCommonReadonly should be true")
	}
}

func TestResolve_PermissionsBoolCascade(t *testing.T) {
	// Proves agent-level auto_approve_common_readonly overrides global.
	cfg := &Config{
		Permissions: PermissionsConfig{
			AutoApproveCommonReadonly: Ptr(true),
		},
	}
	acfg := AgentConfig{
		Permissions: PermissionsConfig{
			AutoApproveCommonReadonly: Ptr(false),
		},
	}

	rc := Resolve(cfg, acfg)

	if rc.Permissions.AutoApproveCommonReadonly {
		t.Error("AutoApproveCommonReadonly should be false (agent override)")
	}
}

func TestResolve_PermissionsDefaultTrue(t *testing.T) {
	// Proves auto_approve_common_readonly defaults to true when neither
	// agent nor global set it.
	cfg := &Config{}
	acfg := AgentConfig{}

	rc := Resolve(cfg, acfg)

	if !rc.Permissions.AutoApproveCommonReadonly {
		t.Error("AutoApproveCommonReadonly should default to true")
	}
}

func TestResolve_PermissionsSafeWriteDefaultFalse(t *testing.T) {
	// Proves auto_approve_common_safe_write defaults to false — the list is
	// opt-in because the built-in rules aren't path-scoped.
	cfg := &Config{}
	acfg := AgentConfig{}

	rc := Resolve(cfg, acfg)

	if rc.Permissions.AutoApproveCommonSafeWrite {
		t.Error("AutoApproveCommonSafeWrite should default to false")
	}
}

func TestResolve_PermissionsSafeWriteCascade(t *testing.T) {
	// Proves agent-level auto_approve_common_safe_write overrides global, so
	// an operator can enable safe-write for a single trusted agent without
	// flipping the global flag.
	cfg := &Config{
		Permissions: PermissionsConfig{
			AutoApproveCommonSafeWrite: Ptr(false),
		},
	}
	acfg := AgentConfig{
		Permissions: PermissionsConfig{
			AutoApproveCommonSafeWrite: Ptr(true),
		},
	}

	rc := Resolve(cfg, acfg)

	if !rc.Permissions.AutoApproveCommonSafeWrite {
		t.Error("AutoApproveCommonSafeWrite should be true (agent override)")
	}
}

func TestResolve_ReloadOnCompactDefaultTrue(t *testing.T) {
	// Proves reload_on_compact defaults to true when neither agent nor global
	// set it (#828 Part B — default on).
	rc := Resolve(&Config{}, AgentConfig{})
	if !rc.Compaction.ReloadOnCompact {
		t.Error("ReloadOnCompact should default to true")
	}
}

func TestResolve_ReloadOnCompactAgentOverride(t *testing.T) {
	// Proves an agent can opt OUT even when global leaves it on (default).
	cfg := &Config{}
	acfg := AgentConfig{Sessions: AgentSessionsOverride{
		CompactionConfig: CompactionConfig{ReloadOnCompact: Ptr(false)},
	}}
	rc := Resolve(cfg, acfg)
	if rc.Compaction.ReloadOnCompact {
		t.Error("ReloadOnCompact should be false (agent override)")
	}
}

func TestResolve_ReloadOnCompactGlobalFalseInherits(t *testing.T) {
	// Proves a global reload_on_compact=false is inherited by an agent that
	// doesn't set it (nil = inherit, not = default-true).
	cfg := &Config{Sessions: SessionsConfig{
		CompactionConfig: CompactionConfig{ReloadOnCompact: Ptr(false)},
	}}
	rc := Resolve(cfg, AgentConfig{})
	if rc.Compaction.ReloadOnCompact {
		t.Error("ReloadOnCompact should be false (inherited from global)")
	}
}

func ptrFloat(v float64) *float64 { return &v }

// behavior.prompt_suggestion_max_usage (#2931): 0 (off) by default (#2951), a
// global value applies, and an agent's value overrides it (0 included).
func TestResolve_PromptSuggestionMaxUsage(t *testing.T) {
	if got := Resolve(&Config{}, AgentConfig{}).Behavior.PromptSuggestionMaxUsage; got != 0 {
		t.Errorf("default = %d, want 0 (off, #2951)", got)
	}
	var loaded Config
	ApplyTagDefaults(&loaded)
	if p := loaded.Behavior.PromptSuggestionMaxUsage; p != nil && *p != 0 {
		t.Errorf("tag default = %d, want 0 (off, #2951)", *p)
	}
	if got := Resolve(&loaded, AgentConfig{}).Behavior.PromptSuggestionMaxUsage; got != 0 {
		t.Errorf("resolved after tag defaults = %d, want 0 (off, #2951)", got)
	}
	cfg := &Config{Behavior: BehaviorConfig{PromptSuggestionMaxUsage: Ptr(70)}}
	if got := Resolve(cfg, AgentConfig{}).Behavior.PromptSuggestionMaxUsage; got != 70 {
		t.Errorf("global 70 = %d, want 70", got)
	}
	if got := Resolve(cfg, AgentConfig{Behavior: BehaviorConfig{PromptSuggestionMaxUsage: Ptr(0)}}).Behavior.PromptSuggestionMaxUsage; got != 0 {
		t.Errorf("agent 0 over global 70 = %d, want 0", got)
	}
}

// #3112: behavior.stay_busy_wait_threshold defaults to 1h, a global value
// applies to every agent, and an agent's own value wins.
func TestResolve_StayBusyWaitThreshold(t *testing.T) {
	if got := Resolve(&Config{}, AgentConfig{ID: "a"}).Behavior.StayBusyWaitThresholdDuration(); got != time.Hour {
		t.Fatalf("unset: %s, want 1h", got)
	}
	global := &Config{Behavior: BehaviorConfig{StayBusyWaitThreshold: Ptr("30m")}}
	if got := Resolve(global, AgentConfig{ID: "a"}).Behavior.StayBusyWaitThresholdDuration(); got != 30*time.Minute {
		t.Fatalf("global 30m: %s", got)
	}
	agent := AgentConfig{ID: "a", Behavior: BehaviorConfig{StayBusyWaitThreshold: Ptr("10m")}}
	if got := Resolve(global, agent).Behavior.StayBusyWaitThresholdDuration(); got != 10*time.Minute {
		t.Fatalf("agent 10m over global 30m: %s", got)
	}
	bad := &Config{Behavior: BehaviorConfig{StayBusyWaitThreshold: Ptr("soon")}}
	if got := Resolve(bad, AgentConfig{ID: "a"}).Behavior.StayBusyWaitThresholdDuration(); got != time.Hour {
		t.Fatalf("unparseable: %s, want the 1h default", got)
	}
}

// #3175: [jit_memory] defaults, the agent override and the query strategy.
func TestResolve_JITMemory(t *testing.T) {
	r := resolveJITMemory(JITMemoryConfig{})
	if r.Enabled || r.SkipChars != 10 || r.ContextChars != 80 || r.ContextMessages != 4 || r.TopN != 5 ||
		r.Wait != DefaultJITMemoryWait || r.DedupeCompactions != 3 || r.InjectMaxChars != 3000 ||
		r.SectionMaxChars != 1200 || r.QueryStrategy != "both" || r.QueryModel != "" || r.JudgeModel != "" {
		t.Fatalf("defaults = %+v", r)
	}
	cfg := &Config{JITMemory: JITMemoryConfig{Enabled: Ptr(true), Wait: Ptr("5s"), QueryStrategy: Ptr("raw")}}
	acfg := AgentConfig{JITMemory: JITMemoryConfig{Enabled: Ptr(false), JudgeModel: Ptr("x/y")}}
	got := Resolve(cfg, acfg).JITMemory
	if got.Enabled || got.Wait != 5*time.Second || got.QueryStrategy != "raw" || got.JudgeModel != "x/y" {
		t.Fatalf("resolved = %+v", got)
	}
	if s := resolveJITMemory(JITMemoryConfig{QueryStrategy: Ptr("bogus")}).QueryStrategy; s != "both" {
		t.Fatalf("bogus strategy resolved to %q", s)
	}
}

// #3304: the judge call's settings. Unset = the fast summary call's own
// (no effort override, 40 tokens, no provider override, fallbacks on); a
// global value is overridden per agent.
func TestResolve_JITMemoryJudgeCall(t *testing.T) {
	r := resolveJITMemory(JITMemoryConfig{})
	if r.JudgeReasoningEffort != "" || r.JudgeMaxTokens != 40 || r.JudgeProvider != "" || !r.JudgeAllowFallbacks {
		t.Fatalf("defaults = %+v", r)
	}
	cfg := &Config{JITMemory: JITMemoryConfig{JudgeReasoningEffort: Ptr(" Low "), JudgeMaxTokens: Ptr(2000),
		JudgeProvider: Ptr("groq"), JudgeAllowFallbacks: Ptr(false)}}
	got := Resolve(cfg, AgentConfig{}).JITMemory
	if got.JudgeReasoningEffort != "low" || got.JudgeMaxTokens != 2000 || got.JudgeProvider != "groq" || got.JudgeAllowFallbacks {
		t.Fatalf("global = %+v", got)
	}
	acfg := AgentConfig{JITMemory: JITMemoryConfig{JudgeReasoningEffort: Ptr("off"), JudgeProvider: Ptr("any"), JudgeAllowFallbacks: Ptr(true)}}
	got = Resolve(cfg, acfg).JITMemory
	if got.JudgeReasoningEffort != "off" || got.JudgeMaxTokens != 2000 || got.JudgeProvider != "any" || !got.JudgeAllowFallbacks {
		t.Fatalf("agent override = %+v", got)
	}
}

// #3348: run_timeout. Unset, unparsable or not positive = 60s (the old fixed
// limit); a global value is overridden per agent.
func TestResolve_JITMemoryRunTimeout(t *testing.T) {
	for _, v := range []*string{nil, Ptr("bogus"), Ptr("0"), Ptr("-5s")} {
		if got := resolveJITMemory(JITMemoryConfig{RunTimeout: v}).RunTimeout; got != 60*time.Second {
			t.Fatalf("run_timeout %v resolved to %s, want 60s", v, got)
		}
	}
	cfg := &Config{JITMemory: JITMemoryConfig{RunTimeout: Ptr("2m")}}
	if got := Resolve(cfg, AgentConfig{}).JITMemory.RunTimeout; got != 2*time.Minute {
		t.Fatalf("global = %s", got)
	}
	acfg := AgentConfig{JITMemory: JITMemoryConfig{RunTimeout: Ptr("3m")}}
	if got := Resolve(cfg, acfg).JITMemory.RunTimeout; got != 3*time.Minute {
		t.Fatalf("agent override = %s", got)
	}
}
