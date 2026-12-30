package config

import (
	"fmt"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"

	"foci/internal/delegator/pretool"
	"foci/internal/delegator/stoprule"
	"foci/internal/provider"
)

// CONFIG KEYS MUST BE HOT-RELOADABLE IF AT ALL POSSIBLE (Dick, 2026-10-28,
// #2603). A key added to this package, to any struct reachable from Config, or
// to a [[...]] rule list, should take effect on a foci.toml edit or /config set
// without a foci restart. This covers an EXISTING key too (Dick, 2026-11-11:
// "anytime we touch a config value, we convert it to hot-reloaded"): a change
// that adds a value, a format, an entry kind or a consumer to a restart-only
// key makes that key live in the same change (#3018 → #3042). How:
//   - tag the field hot:"<when>" (immediate | turn | session | event: how soon
//     a change is seen) and give it a desc: (an undescribed field has no
//     registry row, so the hot tag is not seen);
//   - read it live at the point of use (resolvedLive.Load() / LiveConfig() /
//     a getter), never a copy taken at startup;
//   - cover its registry address(es) with an applier in cmd/foci-gw/liveapply.go
//     (liveApplyResolvedAddrs for a value read from the resolved snapshot; a
//     dedicated applier when a subsystem holds its own copy).
//     TestLiveApplyCoversHotFields keeps tags and appliers in lockstep and
//     prints the exact addresses to list.
// A key that decides something built once (a registered tool, a listener, a
// semaphore size) can usually still be live: build it unconditionally and gate
// its behaviour on the live value ([depth] enabled is the worked example:
// cmd/foci-gw/depth_setup.go, tools.Tool.Available). Leave a key restart-only
// only when it genuinely cannot be live, and say why beside the field.
// Walkthrough: the foci-add-live-config-field skill.

// ToolCallDisplay controls how tool calls are shown: Telegram and Discord
// render them as messages; the app (#999) receives them as structured tool.call
// frames labelled with the mode, and its client renders them.
type ToolCallDisplay string

const (
	ToolCallOff     ToolCallDisplay = "off"     // hidden
	ToolCallPreview ToolCallDisplay = "preview" // shown then overwritten by reply
	ToolCallFull    ToolCallDisplay = "full"    // shown and kept; reply is a separate message
)

// UnmarshalTOML accepts "off"/"false"/"none"/"no", "preview", or "full"/"true" (plus bool).
func (d *ToolCallDisplay) UnmarshalTOML(v any) error {
	var val string
	switch tv := v.(type) {
	case string:
		val = strings.ToLower(tv)
	case bool:
		if tv {
			*d = ToolCallFull
		} else {
			*d = ToolCallOff
		}
		return nil
	default:
		return fmt.Errorf("show_tool_calls must be a string or bool")
	}
	switch val {
	case "off", "false", "none", "no":
		*d = ToolCallOff
		return nil
	case "preview", "medium":
		*d = ToolCallPreview
		return nil
	case "full", "true":
		*d = ToolCallFull
		return nil
	default:
		return fmt.Errorf("invalid show_tool_calls value %q (must be off/false/none/no, preview/medium, full/true)", val)
	}
}

// ShowThinking controls how thinking blocks are displayed in Telegram.
type ShowThinking string

const (
	ShowThinkingOff     ShowThinking = "off"     // thinking stripped, not shown
	ShowThinkingCompact ShowThinking = "compact" // response with "Show thinking" toggle button
	ShowThinkingTrue    ShowThinking = "true"    // thinking prepended to every response
)

// UnmarshalTOML accepts "off"/"false"/"none"/"no", "compact", or "true"/"full" (plus bool).
func (s *ShowThinking) UnmarshalTOML(v any) error {
	var val string
	switch tv := v.(type) {
	case string:
		val = strings.ToLower(tv)
	case bool:
		if tv {
			*s = ShowThinkingTrue
		} else {
			*s = ShowThinkingOff
		}
		return nil
	default:
		return fmt.Errorf("show_thinking must be a string or bool")
	}
	switch val {
	case "off", "false", "none", "no":
		*s = ShowThinkingOff
		return nil
	case "compact", "medium":
		*s = ShowThinkingCompact
		return nil
	case "true", "full":
		*s = ShowThinkingTrue
		return nil
	default:
		return fmt.Errorf("invalid show_thinking value %q (must be off/false/none/no, compact/medium, true/full)", val)
	}
}

// InjectionLevel controls whether and what severity of log warnings are injected.
type InjectionLevel string

const (
	InjectionAll    InjectionLevel = "all"    // inject WARN + ERROR
	InjectionErrors InjectionLevel = "errors" // inject ERROR only
	InjectionOff    InjectionLevel = "off"    // disabled
)

// UnmarshalTOML accepts "off"/"false"/"none"/"no", "errors", or "all"/"true"/"full" (plus bool).
func (il *InjectionLevel) UnmarshalTOML(v any) error {
	var val string
	switch tv := v.(type) {
	case string:
		val = strings.ToLower(tv)
	case bool:
		if tv {
			*il = InjectionAll
		} else {
			*il = InjectionOff
		}
		return nil
	default:
		return fmt.Errorf("injection level must be a string or bool")
	}
	switch val {
	case "off", "false", "none", "no":
		*il = InjectionOff
		return nil
	case "errors", "errors only", "medium":
		*il = InjectionErrors
		return nil
	case "all", "true", "full":
		*il = InjectionAll
		return nil
	case "":
		*il = ""
		return nil
	default:
		return fmt.Errorf("invalid injection level %q (must be off/false/none/no, errors/medium, all/true/full)", val)
	}
}

// Enabled returns true if injection is active (all or errors).
func (il InjectionLevel) Enabled() bool {
	return il == InjectionAll || il == InjectionErrors
}

// IncludeWarnings returns true if WARN-level entries should be included.
func (il InjectionLevel) IncludeWarnings() bool {
	return il == InjectionAll
}

// ContextWindow represents a model's context window size in tokens.
// Accepts plain integers or strings with k/K suffix (1k = 1000 tokens).
type ContextWindow int

// UnmarshalTOML accepts both int (context = 131072) and string (context = "262k").
func (c *ContextWindow) UnmarshalTOML(v any) error {
	switch val := v.(type) {
	case int64:
		*c = ContextWindow(val)
		return nil
	case string:
		return c.parse(val)
	default:
		return fmt.Errorf("context: expected int or string, got %T", v)
	}
}

func (c *ContextWindow) parse(s string) error {
	s = strings.TrimSpace(s)
	if s == "" {
		*c = 0
		return nil
	}
	multiplier := 1
	if strings.HasSuffix(s, "k") || strings.HasSuffix(s, "K") {
		multiplier = 1000
		s = s[:len(s)-1]
	} else if strings.HasSuffix(s, "m") || strings.HasSuffix(s, "M") {
		multiplier = 1000000
		s = s[:len(s)-1]
	}
	n, err := strconv.Atoi(strings.TrimSpace(s))
	if err != nil {
		return fmt.Errorf("context: invalid value %q", s)
	}
	*c = ContextWindow(n * multiplier)
	return nil
}

// ThinkingMode controls whether model thinking/reasoning is enabled.
type ThinkingMode string

// UnmarshalTOML accepts "off"/"false"/"none"/"no" or "adaptive"/"true" (plus bool).
func (t *ThinkingMode) UnmarshalTOML(v any) error {
	var val string
	switch tv := v.(type) {
	case string:
		val = strings.ToLower(tv)
	case bool:
		if tv {
			*t = "adaptive"
		} else {
			*t = "off"
		}
		return nil
	default:
		return fmt.Errorf("thinking must be a string or bool")
	}
	switch val {
	case "off", "false", "none", "no":
		*t = "off"
		return nil
	case "adaptive", "true":
		*t = "adaptive"
		return nil
	case "":
		*t = ""
		return nil
	default:
		return fmt.Errorf("invalid thinking value %q (must be off/false/none/no, adaptive/true)", val)
	}
}

// ModelConfig defines a named model with its settings.
// Used in [models.*] TOML sections.
type ModelConfig struct {
	Model           string        `toml:"model"`                     // "developer/model_id" (required)
	Endpoint        string        `toml:"endpoint"`                  // explicit endpoint override (optional; empty = auto-select from developer)
	Thinking        ThinkingMode  `toml:"thinking"`                  // "adaptive", "off", or bool via UnmarshalTOML
	Effort          string        `toml:"effort"`                    // "low", "medium", "high"
	Speed           string        `toml:"speed"`                     // "fast" or ""
	Context         ContextWindow `toml:"context"`                   // context window size in tokens (e.g. 262000 or "262k")
	EnableKeepalive *bool         `toml:"enable_keepalive"`          // nil=auto-detect, true/false=explicit
	CacheTTL        string        `toml:"cache_ttl" type:"duration"` // cache TTL: Go duration, empty=auto-detect (Anthropic: "5m"/"1h"; Gemini: any duration); checked at load like every type:"duration" field
	CacheStrategy   string        `toml:"cache_strategy"`            // cache marker strategy: "auto" or "explicit" (Anthropic only, default "auto")
	// Provider carries OpenRouter provider-routing preferences (order, sort,
	// ignore, max_price, ...) from a [models.*.provider] sub-table. Only
	// meaningful when this model resolves to the openrouter endpoint; a
	// nil/empty value means "let OpenRouter load-balance normally".
	Provider *provider.ProviderRouting `toml:"provider" desc:"OpenRouter provider-routing preferences (order, sort, ignore, quantizations, max_price, ...). Only applies when this model resolves to the openrouter endpoint"`
}

// ModelInfoEntry holds user-supplied model registry attributes from
// [[modelinfo]] array-of-tables sections. Pointer fields distinguish "not set"
// (nil → keep existing for overrides, or default for new models) from explicit
// zero/false.
type ModelInfoEntry struct {
	ID              string   `toml:"id"                 desc:"Bare model ID matching the modelinfo registry (e.g. 'claude-haiku-4-5'). Overrides existing entry if present, creates new one if not"`
	ContextWindow   *int     `toml:"context_window"     desc:"Context window size in tokens. Required for new models; optional for overrides"`
	CanEffort       *bool    `toml:"can_effort"         desc:"Whether the model supports output_config.effort. Defaults to false for new models"`
	CanThinking     *bool    `toml:"can_thinking"       desc:"Whether the model supports thinking/reasoning. Defaults to false for new models"`
	CanSpeed        *bool    `toml:"can_speed"          desc:"Whether the model supports fast mode (speed: 'fast'). Defaults to false for new models"`
	CanCaching      *bool    `toml:"can_caching"        desc:"Whether the model supports explicit TTL-bounded prompt caching. Defaults to false for new models"`
	InputPer1M      *float64 `toml:"input_per_1m"       desc:"Cost per 1M input tokens in USD. Required for new models; optional for overrides"`
	OutputPer1M     *float64 `toml:"output_per_1m"      desc:"Cost per 1M output tokens in USD. Required for new models; optional for overrides"`
	CacheReadPer1M  *float64 `toml:"cache_read_per_1m"  desc:"Cost per 1M cache-read tokens in USD. Defaults to 0.0"`
	CacheWritePer1M *float64 `toml:"cache_write_per_1m" desc:"Cost per 1M cache-write tokens in USD. Defaults to 0.0"`
}

// CCBackendConfig holds defaults for the Claude Code delegator backend
// (ccstream). Per-agent [agents.backend_config] values
// still apply; scalar values there override, and DefaultAllowedTools is
// merged with any per-agent allowed_tools rather than replaced.
type CCBackendConfig struct {
	// DefaultAllowedTools is a list of Claude Code permission rules (same
	// syntax as settings.json permissions.allow — e.g. "Edit(/tmp/**)",
	// "Bash(git:*)") that every CC-backed agent receives via --allowedTools.
	// Merged with per-agent backend_config.allowed_tools before launch.
	// Factory default grants /tmp file writes so agents don't prompt for
	// scratch-file access. Set to an empty list in TOML to disable.
	DefaultAllowedTools []string `toml:"default_allowed_tools" desc:"Claude Code permission rules (e.g. Edit(/tmp/**)) pre-approved for all CC-backed agents. Merged with per-agent backend_config.allowed_tools"`

	// Binary overrides the path/name of the `claude` executable foci spawns
	// for CC-backed agents. Default "" → falls back to "claude" (resolved via
	// $PATH). Used by integration tests to point at a stub binary (bin/cc-stub)
	// that mimics the CC stream-json protocol. Per-agent
	// backend_config.binary takes precedence if set.
	Binary string `toml:"binary" desc:"Path or name of the backend executable (default: claude via $PATH)"`

	// BackgroundTaskMaxAge bounds how long a spawned background task (an
	// Agent-tool subagent or a run_in_background Bash) stays tracked without a
	// completion signal before the prune drops it. The prune is the unwedge
	// backstop for the pending-work gate that holds system injects while
	// background work is outstanding (spec §4): a task whose completion
	// notification is missed can't hold injects forever. Empty → 2h. Set well
	// beyond any real background job's runtime.
	BackgroundTaskMaxAge string `toml:"background_task_max_age" desc:"Max time a background task can run before being dropped from tracking if no completion signal arrives, freeing up any reminders waiting on it. Empty = 2h" type:"duration"`

	// PreToolRules are global PreToolUse rules for every CC-backed agent
	// (#2028), layered over the preinstalled pretool.Defaults by name and
	// under each agent's backend_config.pretool_rules. See internal/delegator/pretool.
	// TOML-only ([[cc_backend.pretool_rules]]): not in the app editor's
	// objectFieldSpecs registry, whose sub-fields can't express the input map.
	PreToolRules []pretool.Rule `toml:"pretool_rules"`

	// StopRules are global Stop-hook rules for every CC-backed agent (#3124),
	// merged by name under each agent's backend_config.stop_rules. See
	// internal/delegator/stoprule. TOML-only ([[cc_backend.stop_rules]]),
	// like PreToolRules. Live without a hot tag: the gateway re-reads the
	// config file at every CC launch (cmd/foci-gw liveStopRules), the same
	// way as the pretool rules.
	StopRules []stoprule.Rule `toml:"stop_rules"`

	// BatchModel is the model foci's own small background jobs (foci_summary,
	// the /prompts diff summary) run on for every CC-backed agent, passed to
	// Claude Code as written. Per-agent backend_config.batch_model wins. When
	// the key is absent the jobs go to foci's fast model, with haiku
	// (ccstream's Spec.FallbackBatchModel) only when no fast model can be
	// called (#3440); set to "" for the agent's own model.
	// No tag default: a tag would re-apply over an explicit "".
	BatchModel string `toml:"batch_model" hot:"turn" desc:"Model for foci's own small background jobs (foci_summary, the /prompts diff summary) on Claude Code agents, passed to Claude Code as written; set \"\" for the agent's own model. Per-agent backend_config.batch_model wins (default: unset, foci's fast model answers the job directly, outside Claude Code: platforms.app.pin_summary_model, which unset is the [groups] fast model; haiku when no fast model can be called)"`
}

// SandboxConfig holds extra filesystem grants for delegated backend sandboxes.
// Nil inherits the global list; an explicit empty list removes inherited grants.
// It never changes the sandbox mode, approval rules, or network policy.
type SandboxConfig struct {
	WritableRoots []string `toml:"writable_roots" desc:"Extra absolute writable paths for delegated filesystem sandboxes. Per-agent list replaces global; empty list clears it. Codex workspace-write only today; restart required"`
}

// BackendConfig holds per-agent settings for delegated backends
// (claude-code, opencode, etc.). All fields are optional — nil means
// "use the backend's default". Used in [agents.backend_config].
// Pointer types are required for the config cascade (Merge[T] uses
// reflect.Value.IsNil to distinguish "not set" from zero).
//
// Env and Accounts stay restart-only, with no hot tag (Dick 2026-11-14, #3104
// Q17): an agent's accounts are read when the agent is set up.
type BackendConfig struct {
	// Backend policy is captured by long-lived shared app-server/facade instances;
	// changing this field requires a restart, like the existing sandbox setting.
	ApprovalsReviewer *string           `toml:"approvals_reviewer" desc:"Codex approval reviewer: auto_review (default) or user; applied on launch, thread creation and resume; requires restart"`
	Sandbox           *string           `toml:"sandbox" desc:"Codex sandbox: read-only, workspace-write (default), or danger-full-access"`
	Model             *string           `toml:"model"              desc:"Model ID for the delegated backend (e.g. opus, sonnet)"`
	AllowedTools      []string          `toml:"allowed_tools"      desc:"Claude Code permission rules (e.g. Edit(/tmp/**)). Merged with global [cc_backend] defaults"`
	PreToolRules      []pretool.Rule    `toml:"pretool_rules"` // per-agent PreToolUse deny rules, merged by name over [cc_backend] pretool_rules (#2028)
	StopRules         []stoprule.Rule   `toml:"stop_rules"`    // per-agent Stop-hook rules: block the end of a turn whose final reply matches (#2089); merged by name over [cc_backend] stop_rules (#3124)
	Binary            *string           `toml:"binary"             desc:"Path to the backend executable (default: resolved via $PATH)"`
	IdleTimeout       *string           `toml:"idle_timeout"       desc:"How long a delegated session can sit idle before shutdown. Empty = 3h" type:"duration"`
	SkipPermissions   *bool             `toml:"skip_permissions"   desc:"Skip all permission prompts (CC --dangerously-skip-permissions). For unattended agents only"`
	Env               map[string]string `toml:"env"                desc:"Environment variables passed to the backend subprocess. Restart required. CLAUDE_CONFIG_DIR and CLAUDE_SECURESTORAGE_CONFIG_DIR are not accepted here (ignored with a startup warning): name a Claude Code agent's account with accounts"`
	// Accounts (#3186): the agent's Claude Code accounts, one CC config
	// folder each. NormalizeAccounts keeps at most one until phase 2.
	Accounts          []string `toml:"accounts" desc:"Claude Code only: the agent's Claude Code accounts, as a list of Claude Code config folders (absolute paths), e.g. [\"/home/foci/.claude-b\"]. Each folder holds its own transcripts and settings.json and has its own Claude Code login (send /login in the agent's chat once). Unset = the host's folder and account. One entry for now: a longer list uses its first entry, with a startup warning. A relative path is ignored with a startup warning. Restart required. After a change the agent's existing chats cannot resume (their transcripts stay in the old folder) and start fresh; foci moves and copies nothing"`
	Hostname          *string  `toml:"hostname"           desc:"Bind address for the opencode serve subprocess (default 127.0.0.1)"`
	ServerAuth        *string  `toml:"server_auth"        desc:"HTTP basic auth password for the opencode server (empty = no auth)"`
	LogLevel          *string  `toml:"log_level"          desc:"opencode serve --log-level (empty = INFO)"`
	Port              *int     `toml:"port"               desc:"TCP port for the opencode serve subprocess (0 = auto-pick)"`
	DefaultPermission *string  `toml:"default_permission" desc:"opencode permission mode applied at Start to the session's own ruleset: ask, allow, or deny"`
	BatchModel        *string  `toml:"batch_model"        hot:"turn" desc:"Model for foci's own small background jobs on this agent (foci_summary, the /prompts diff summary), passed to the backend as written (e.g. haiku for Claude Code); \"\" = the agent's own model. Overrides the [cc_backend] / [opencode_backend] batch_model (default: the global batch_model; unset there too, foci's fast model answers the job directly, outside the backend: platforms.app.pin_summary_model, which unset is the [groups] fast model; when no fast model can be called, haiku on Claude Code and the agent's own model elsewhere)"`
	// AddDirs (#3123): foci passes one --add-dir per entry to every Claude
	// Code launch of the agent (chat sessions, branches, forks, spawns; not a
	// restricted batch). Re-read from the config file at each CC launch.
	AddDirs []string `toml:"add_dirs" hot:"session" desc:"Claude Code only: extra working directories for the agent's Claude Code sessions, as absolute paths. foci passes each as --add-dir to every Claude Code launch (chat sessions, branches, forks, spawns; a restricted spawn or explore keeps only its own folder), so Bash, Read, Edit and Write treat them as working directories, e.g. a folder a workspace symlink points into. A relative path is ignored with one startup warning. Read at each Claude Code session launch, so a change reaches the next new or resumed session"`
	// ClaudeAISkills (#2953): foci passes syncClaudeAiSkills=<this> in the
	// --settings of every Claude Code launch, so the account's claude.ai
	// ("anthropic-skills:*") skills are hidden on every host unless an agent
	// opts in. Nil = false. Re-read from the config file at each CC launch.
	ClaudeAISkills *bool `toml:"claude_ai_skills" hot:"session" desc:"Claude Code only: list the Anthropic skills synced from the claude.ai account (anthropic-skills:*, e.g. pdf, docx, xlsx) in the agent's skill listing. Default false: foci starts Claude Code with syncClaudeAiSkills=false, which hides them whatever ~/.claude/settings.json says. A false in any settings source wins, so true lists them only where ~/.claude/settings.json does not set false. Plugin skills (e.g. Cloudflare's) are not affected. Read at each Claude Code session launch, so a change reaches the next new or resumed session"`
}

// ToMap converts the struct to the map[string]any shape the delegator
// interface expects (Constructor still takes map[string]any to avoid a
// circular import between config and delegator). Nil pointers are omitted.
// AllowedTools is comma-joined because the CC backends read it as a string.
func (bc BackendConfig) ToMap() map[string]any {
	m := map[string]any{}
	if bc.ApprovalsReviewer != nil {
		m["approvals_reviewer"] = *bc.ApprovalsReviewer
	}
	if bc.Sandbox != nil {
		m["sandbox"] = *bc.Sandbox
	}
	if bc.Model != nil {
		m["model"] = *bc.Model
	}
	if len(bc.AllowedTools) > 0 {
		m["allowed_tools"] = strings.Join(bc.AllowedTools, ",")
	}
	if bc.Binary != nil {
		m["binary"] = *bc.Binary
	}
	if bc.IdleTimeout != nil {
		m["idle_timeout"] = *bc.IdleTimeout
	}
	if bc.SkipPermissions != nil {
		m["skip_permissions"] = *bc.SkipPermissions
	}
	if len(bc.Env) > 0 {
		m["env"] = bc.Env
	}
	if bc.Hostname != nil {
		m["hostname"] = *bc.Hostname
	}
	if bc.ServerAuth != nil {
		m["server_auth"] = *bc.ServerAuth
	}
	if bc.LogLevel != nil {
		m["log_level"] = *bc.LogLevel
	}
	if bc.Port != nil {
		m["port"] = *bc.Port
	}
	if bc.DefaultPermission != nil {
		m["default_permission"] = *bc.DefaultPermission
	}
	return m
}

// SetKeys returns the TOML keys this backend_config sets: a non-nil pointer or
// a non-empty slice or map. The gateway warns about the ones the agent's
// backend does not read (delegator.IgnoredConfigKeys, #2178).
func (bc BackendConfig) SetKeys() []string {
	v := reflect.ValueOf(bc)
	var out []string
	for i := range v.NumField() {
		f := v.Field(i)
		var set bool
		switch f.Kind() {
		case reflect.Pointer, reflect.Interface:
			set = !f.IsNil()
		case reflect.Slice, reflect.Map:
			set = f.Len() > 0
		default:
			set = !f.IsZero()
		}
		if set {
			out = append(out, backendConfigKey(v.Type().Field(i)))
		}
	}
	return out
}

func backendConfigKey(f reflect.StructField) string {
	key, _, _ := strings.Cut(f.Tag.Get("toml"), ",")
	return key
}

// GroupsConfig assigns named models to groups and call sites.
// Groups is populated from top-level string keys in [groups] by load.go
// (not decoded by TOML directly since the section mixes string keys with sub-tables).
// Users can define arbitrary groups; "powerful" is required, "fast"/"cheap" default to it.
type GroupsConfig struct {
	Groups    map[string]string `toml:"-"`         // group name → model (populated by load.go from TOML metadata)
	Calls     map[string]string `toml:"calls"`     // call site → group overrides
	Fallbacks map[string]string `toml:"fallbacks"` // model → fallback model
}

// AgentConfig is one [[agents]] entry. New keys here follow the hot-reload
// rule at the top of this file (#2603): hot:"<when>" tag + live read + applier.
type AgentConfig struct {
	ID              string `toml:"id" desc:"Unique agent identifier (e.g. clutch, scout)"`
	Name            string `toml:"name"             desc:"Human-readable name shown in the app and voice endpoint"`
	Emoji           string `toml:"emoji"            desc:"Emoji for this agent (e.g. 🥔)"`
	DefaultPlatform string `toml:"default_platform" desc:"Platform preferred for this agent (e.g. telegram); empty = most-recently-active"`
	Workspace       string `toml:"workspace"       desc:"Working directory for this agent's files and character docs"`
	// Avatar is an image file for the agent, served to the native app. An
	// absolute path, or a path relative to the foci home dir, is used as-is
	// (resolved via ResolvePath). When empty, it is auto-detected at load from
	// $workspace/avatar.{png,jpg,jpeg,webp,gif} then $workspace/.data/avatar.{ext}.
	// After Load() this holds "" (no avatar) or an absolute path to an existing file.
	Avatar string `toml:"avatar" desc:"Image file for the agent (absolute or relative to foci home); empty = auto-detect from workspace/avatar.*"`

	Memory    MemoryConfig     `toml:"memory"`    // per-agent memory overrides (sources combined with global [memory])
	Platforms []PlatformConfig `toml:"platforms"` // per-agent platform configurations

	// Per-agent overrides — resolved via Merge at use time
	// (e.g. config.Merge(acfg.Nudge, cfg.Nudge)).
	Notify   NotifyConfig    `toml:"notify"`   // overrides from [notify]
	Display  DisplayConfig   `toml:"display"`  // overrides from [display]
	Nudge    NudgeConfig     `toml:"nudge"`    // overrides from [nudge]
	Voice    VoiceConfig     `toml:"voice"`    // overrides from [voice]
	Loop     AgentLoopConfig `toml:"loop"`     // overrides from [agent_loop]
	Behavior BehaviorConfig  `toml:"behavior"` // overrides from [behavior]
	System   SystemConfig    `toml:"system"`   // overrides from [system]

	Sessions    AgentSessionsOverride `toml:"sessions"`    // overrides from [sessions]
	Tools       AgentToolsOverride    `toml:"tools"`       // overrides from [tools]
	Debug       DebugConfig           `toml:"debug"`       // overrides from [debug]
	Environment EnvironmentConfig     `toml:"environment"` // overrides from [environment]
	Browser     BrowserConfig         `toml:"browser"`     // overrides from [browser]
	Depth       DepthConfig           `toml:"depth"`       // overrides from [depth]
	JITMemory   JITMemoryConfig       `toml:"jit_memory"`  // overrides from [jit_memory]
	VoiceCall   VoiceCallConfig       `toml:"voice_call"`  // overrides from [voice_call]
	Keepalive   KeepaliveConfig       `toml:"keepalive"`   // overrides from [keepalive]
	Background  BackgroundConfig      `toml:"background"`  // overrides from [background]
	Reflection  ReflectionConfig      `toml:"reflection"`  // overrides from [reflection]
	Scheduler   SchedulerConfig       `toml:"scheduler"`   // overrides from [scheduler]
	Maintenance MaintenanceConfig     `toml:"maintenance"` // overrides from [maintenance]
	Groups      GroupsConfig          `toml:"groups"`      // overrides from [groups]
	Permissions PermissionsConfig     `toml:"permissions"` // overrides from [permissions]

	// Backend selection: empty or "api" = traditional agent loop.
	// A coding agent name (e.g. "claude-code", "codex", "opencode") delegates
	// entire turns to an external agent subprocess.
	Backend       string        `toml:"backend"       desc:"Backend type: empty or api = traditional agent loop; claude-code, opencode, etc. delegates turns to an external agent"`
	Sandbox       SandboxConfig `toml:"sandbox"`        // overrides global sandbox grants
	BackendConfig BackendConfig `toml:"backend_config"` // backend-specific settings

	// Per-agent skills and message transforms (empty = use global)
	SkillsDir         string             `toml:"skills_dir"`         // per-agent skills directory (default: $workspace/skills/)
	Skills            AgentSkillsConfig  `toml:"skills"`             // [agents.skills]: extra skill dirs added to the global ones (#2657)
	MessageTransforms []MessageTransform `toml:"message_transforms"` // regex find/replace rules (empty = use global)
	BlockedPaths      []BlockedPath      `toml:"blocked_paths"`      // path prefixes that write/edit tools refuse (empty = use global)
}

// AgentSessionsOverride groups the config from [sessions] that can be overridden per-agent.
type AgentSessionsOverride struct {
	CompactionConfig
	BranchOrientationFacetPrompt    *string `toml:"branch_orientation_facet_prompt"    desc:"Overrides the global sessions value for this agent"`
	BranchOrientationDepthPrompt    *string `toml:"branch_orientation_depth_prompt"    desc:"Overrides the global sessions value for this agent"`
	BranchOrientationHeadlessPrompt *string `toml:"branch_orientation_headless_prompt" desc:"Overrides the global sessions value for this agent"`
	MaxSystemPromptFile             *int    `toml:"max_system_prompt_chars_file"  desc:"Logs a server-side warning if any single system prompt file, eg a character file, exceeds this many characters. Overrides the global sessions value for this agent"`
	MaxSystemPromptTotal            *int    `toml:"max_system_prompt_chars_total" desc:"Logs a server-side warning if this agent's combined system prompt exceeds this many characters total. Overrides the global sessions value for this agent"`
	EphemeralRetentionDays          *int    `toml:"ephemeral_retention_days"      hot:"event" desc:"Auto-deletes old transcripts from short-lived internal sessions, eg reflection, keepalive, background tasks, after this many days. Normal chat history is untouched. 0 = never delete" min:"0"`
	// MaxLiveSessions is this agent's own live-session cap (#2280). It shares
	// the [sessions] key name but NOT its meaning: the global value is the
	// gateway total, so the agent value never inherits it (inherit:"no").
	// Restart required: read once into the agent's DelegatedManager.
	MaxLiveSessions *int `toml:"max_live_sessions" inherit:"no" desc:"Per-agent cap: the most conversations THIS agent keeps open at once, counting its live backend processes (delegated agents only). It does not inherit [sessions] max_live_sessions, which is the gateway total; unset means no per-agent cap. When it is full, this agent's conversation that has been idle longest is closed and later resumes where it left off; if none is idle, a new user message waits and its sender gets a note that it is queued, while system work goes ahead. 0 means no cap. Restart required" min:"0"`
}

// EffectiveEphemeralRetentionDays returns the per-agent ephemeral-session
// retention (days) if the agent overrides it, else the global [sessions] value.
func (a AgentSessionsOverride) EffectiveEphemeralRetentionDays(global int) int {
	if a.EphemeralRetentionDays != nil {
		return *a.EphemeralRetentionDays
	}
	return global
}

// EffectiveMaxSystemPromptFile returns the per-agent per-file char warning
// threshold if the agent overrides it, else the global [sessions] value.
func (a AgentSessionsOverride) EffectiveMaxSystemPromptFile(global int) int {
	if a.MaxSystemPromptFile != nil {
		return *a.MaxSystemPromptFile
	}
	return global
}

// EffectiveMaxSystemPromptTotal returns the per-agent total system-prompt char
// warning threshold if the agent overrides it, else the global [sessions] value.
func (a AgentSessionsOverride) EffectiveMaxSystemPromptTotal(global int) int {
	if a.MaxSystemPromptTotal != nil {
		return *a.MaxSystemPromptTotal
	}
	return global
}

// AgentToolsOverride groups the config groups whose global home is [tools].
type AgentToolsOverride struct {
	ToolConfig
	SummaryConfig
}

// CompactionConfig holds compaction settings. Embed in SessionsConfig (global) and AgentConfig (per-agent).
type CompactionConfig struct {
	CompactionThreshold        *float64 `toml:"compaction_threshold"  hot:"immediate" desc:"Fraction of the context window (0 to 1) that must fill before old messages are summarized. Leave unset for a curve that waits longer on larger windows" min:"0" max:"1"`
	CompactionHandoffMsg       *string  `toml:"compaction_handoff_msg"                hot:"immediate" desc:"Path to a file containing the message shown to the model right after compaction to help it pick back up"`
	CompactionPreserveMessages *int     `toml:"compaction_preserve_messages"          hot:"immediate" desc:"Number of most recent messages kept word-for-word instead of being summarized when compaction runs. 0 = summarize everything. Default 25" min:"0"`
	FacetNoCompact             *bool    `toml:"facet_no_compact"                      desc:"Facets are short-lived side sessions branched off the main chat. When true, they are never compacted since they do not last long (default true)"`
	ReloadOnCompact            *bool    `toml:"reload_on_compact"                     hot:"immediate" desc:"For Claude Code-backed agents, restarts the session after compaction so edits to character or skill files since it started take effect (default true)"`
	CompactionQuietHours       *string  `toml:"compaction_quiet_hours"     hot:"event" default:"23:00-07:00" desc:"Daily quiet-hours window \"HH:MM-HH:MM\" in the process timezone (may wrap midnight, e.g. \"23:00-07:00\") during which an idle open session whose context usage is at or above compaction_quiet_threshold is compacted once per window, so keepalive stops re-warming a full context nobody is using. Default \"23:00-07:00\"; set \"\" to turn it off"`
	CompactionQuietThreshold   *float64 `toml:"compaction_quiet_threshold" hot:"event" default:"0.5" desc:"Fraction of the session's usable context (0 to 1) — the size at which foci auto-compacts it, or the model's context window when auto-compaction is off — at or above which an idle session is compacted during compaction_quiet_hours" min:"0" max:"1"`
	CompactionQuietMinIdle     *string  `toml:"compaction_quiet_min_idle"  hot:"event" default:"30m" desc:"How long a session must have had no user activity and no turn of any kind before quiet-hours compaction may compact it; shorter than the default keepalive interval and the cache lifetime so the compaction reads a still-warm cache" type:"duration"`
	CompactionPrecold          *bool    `toml:"compaction_precold"           hot:"event" default:"false" desc:"Compact an idle open session shortly before its prompt cache goes cold, when keepalive will not warm it again (keepalive off, or its max_user_idle has run out), so the next turn writes a smaller cache. Off by default"`
	CompactionPrecoldThreshold *float64 `toml:"compaction_precold_threshold" hot:"event" default:"0.5" desc:"Fraction of the session's usable context (0 to 1), with the same meaning as compaction_quiet_threshold, at or above which compaction_precold compacts an idle session" min:"0" max:"1"`
	CompactionPrecoldLead      *string  `toml:"compaction_precold_lead"      hot:"event" default:"10m" desc:"How long before the session's prompt cache expires compaction_precold may compact it. Capped at half the cache lifetime, so it never acts in the first half of a cache's life" type:"duration"`
	ContextWindowTTL           *string  `toml:"context_window_ttl"     hot:"event" default:"24h" desc:"How long foci reuses the context window size a backend last reported for an account and model before a turn's end asks again. 0 = ask once in every session" type:"duration"`
	ContextWindowTimeout       *string  `toml:"context_window_timeout" hot:"event" default:"30s" desc:"How long foci waits for a backend to report its context window size. On a timeout foci uses the last size it knows for the model" type:"duration"`
}

// NudgeConfig holds nudge system settings.
// Global: [nudge], per-agent: [[agents]].nudge.*
type NudgeConfig struct {
	NudgeEnable                     *bool   `toml:"nudge_enable"                      default:"true"  hot:"turn" desc:"Turns on nudges, short reminder messages injected while the agent is working to help keep it on track"`
	NudgeAutoExtract                *bool   `toml:"nudge_auto_extract"                default:"false" hot:"turn" desc:"Has an LLM automatically scan character files for behavioral rules to turn into nudges, instead of writing them by hand (default: off; rules come from a hand-kept nudge-rules.json)"`
	NudgeCooldown                   *int    `toml:"nudge_cooldown"                                    hot:"turn" desc:"Minimum number of tool calls that must pass before the same nudge reminder can fire again, so it does not repeat every batch. Default 5"`
	NudgeMaxPerBatch                *int    `toml:"nudge_max_per_batch"                               hot:"turn" desc:"Maximum number of different nudge reminders that can be injected after a single batch of tool calls. Default 1"`
	NudgeMaxPerTurn                 *int    `toml:"nudge_max_per_turn"                                hot:"turn" desc:"Maximum total nudge reminders injected across a whole turn, summed over every trigger. 0 (default) = unlimited"`
	NudgeExtractionModel            *string `toml:"nudge_extraction_model"                            hot:"turn" desc:"Model used for the one-shot LLM call that extracts nudge rules from character files, passed to the agent's backend as written (default: unset or empty, foci's fast model answers the call directly, outside the backend: platforms.app.pin_summary_model, which unset is the [groups] fast model; the agent's own model when no fast model can be called)"`
	NudgePreAnswerGate              *bool   `toml:"nudge_pre_answer_gate"                             hot:"turn" desc:"Before ending a turn, gives the agent one chance to reconsider against pre-answer reminders once it has made a few tool calls. Off by default"`
	NudgePreAnswerMinTools          *int    `toml:"nudge_pre_answer_min_tools"          default:"2"   hot:"turn" desc:"Minimum tool calls in the current turn before the pre-answer verification gate is allowed to trigger"`
	NudgeDefaultEnable              *bool   `toml:"nudge_default_enable"              default:"true"  hot:"turn" desc:"Turns on the built-in reminders that tell the agent which tools and skills are available"`
	NudgeDefaultFrequency           *int    `toml:"nudge_default_frequency"             default:"50"  hot:"turn" desc:"Number of turns between built-in tool and skill reminders"`
	NudgeDefaultScratchpadFrequency *int    `toml:"nudge_default_scratchpad_frequency"                hot:"turn" desc:"Number of turns between reminders to review the agent's scratchpad notes. 0 disables it. Default 20"`
	NudgeDefaultBraindeadThreshold  *int    `toml:"nudge_default_braindead_threshold"                 hot:"turn" desc:"Number of tool calls in a row within one turn before the agent is warned to stop and check it is still on track. 0 disables this check"`
	NudgeDefaultBraindeadPrompt     *string `toml:"nudge_default_braindead_prompt" hot:"turn" desc:"Custom text for the braindead warning. Leave unset for the built-in prompt"`
}

// SummaryConfig holds tool result summarisation settings.
// Embed in ToolsConfig (global) and AgentToolsOverride (per-agent).
type SummaryConfig struct {
	MaxResultChars       *int  `toml:"max_result_chars"                       hot:"immediate" desc:"When a tool result, eg command output or a fetched page, exceeds this many characters, the full result is saved to a file instead of sent to the model. Default 15000"`
	MaxSummaryChars      *int  `toml:"max_summary_chars"                      hot:"immediate" desc:"Oversized tool results up to this many characters get an automatic AI summary instead of just a link to the saved file; larger ones skip it. Default 300000"`
	AutoSummarise        *bool `toml:"auto_summarise"         default:"true"  hot:"immediate" desc:"Automatically generates a short AI summary of oversized tool results instead of leaving just a pointer to the saved file"`
	SummaryContextTurns  *int  `toml:"summary_context_turns"                  hot:"immediate" desc:"Number of recent conversation turns included as context when auto-summarizing an oversized tool result. Default 5"`
	SummaryContextChars  *int  `toml:"summary_context_chars"                  hot:"immediate" desc:"Maximum characters of conversation context sent to the model when auto-summarizing an oversized tool result. Default 6000"`
	MaxSummaryInputChars *int  `toml:"max_summary_input_chars"                hot:"immediate" desc:"Maximum characters of the oversized tool result itself fed into the summarizer; the full result is still saved to disk regardless. Default 100000"`
	MaxImagePixels       *int  `toml:"max_image_pixels"                       hot:"immediate" desc:"Images larger than this many total pixels, width times height, are resized down before being sent to the model. 0 disables downscaling; default is roughly 1920x1080"`
}

// Voice WebSocket resource limits (P1-10). Defaults live in the VoiceConfig
// `default:` tags; these consts are the single source the runtime falls back to
// when a config value is absent (e.g. a config built without ApplyTagDefaults).
const (
	DefaultVoiceMaxFrameBytes = 1 << 20  // 1 MiB — max single inbound WS frame
	DefaultVoiceMaxAudioBytes = 50 << 20 // 50 MiB — max accumulated audio buffer

	// DefaultVoiceMaxConcurrentTurns bounds in-flight STT→agent→TTS goroutines
	// per WebSocket connection so a client can't spawn unbounded goroutines by
	// flooding audio_end/text frames. Turns serialise on turnMu anyway; this
	// just caps how many may queue.
	DefaultVoiceMaxConcurrentTurns = 4

	// DefaultVoiceHTTPMaxResponseBytes caps an STT/TTS HTTP response body
	// (TTS audio is the larger side). Guards io.ReadAll against an
	// unbounded/malicious upstream.
	DefaultVoiceHTTPMaxResponseBytes = 64 << 20 // 64 MiB
)

// DefaultVoiceHTTPTimeout is the fallback timeout for STT/TTS HTTP calls when
// [voice] http_timeout is unset (mirrors the VoiceConfig default tag).
const DefaultVoiceHTTPTimeout = "60s"

// DefaultMaxFileReadBytes is the fallback cap the read/edit tools apply to a
// file's size before loading it, when [tools] max_file_read_bytes is unset
// (mirrors the ToolConfig default tag). Guards against large-file OOM.
const DefaultMaxFileReadBytes int64 = 50 << 20 // 50 MiB

// DefaultWebFetchMaxBytes is the fallback limit on the response bytes web_fetch
// reads, when [tools] web_fetch_max_bytes is unset or 0 (mirrors the ToolConfig
// default tag).
const DefaultWebFetchMaxBytes int64 = 1 << 20 // 1 MiB

// VoiceConfig holds TTS/STT settings.
// Global: [voice], per-agent: [[agents]].voice.*
type VoiceConfig struct {
	TTS             *string           `toml:"tts"      hot:"event" desc:"Text-to-speech voice to try first for voice replies, by [[tts]] id. If it is skipped or fails, the others follow in priority order"`
	STT             *string           `toml:"stt"      hot:"event" desc:"Which speech-to-text provider to use for transcribing voice messages"`
	TTSRate         *float64          `toml:"tts_rate"  hot:"event" desc:"Speeds up or slows down text-to-speech playback. 1.0 is normal speed, higher is faster, lower is slower. 0 is treated as 1.0"`
	TTSOrder        []string          `toml:"tts_order" hot:"event" desc:"Text-to-speech voices to try first, by [[tts]] id, in this order. Voices not listed follow, highest priority first. A voice named by tts comes before all of them"`
	TTSReplacements map[string]string `toml:"tts_replacements"`
	STTReplacements map[string]string `toml:"stt_replacements"`
	// Hands-free voice input (#3018): the end-of-turn settings of a streaming
	// [[stt]] entry (deepgram-flux), read when each stream opens. Unset leaves
	// the provider's default (Flux: 0.7 and 5s).
	StreamEOTThreshold   *float64 `toml:"stream_eot_threshold"   hot:"event" min:"0.5" max:"1" desc:"Hands-free voice input: how sure the speech service must be that you have finished speaking before it sends your words, from 0.5 to 1. Higher waits for clearer pauses. Unset uses the service's default (0.7 for Deepgram Flux). Applies from the next time you start talking"`
	StreamEOTTimeout     *string  `toml:"stream_eot_timeout"     hot:"event" desc:"Hands-free voice input: after you stop speaking, the longest wait before your words are sent anyway, as a duration from 500ms to 60s. Unset uses the service's default (5s for Deepgram Flux). Applies from the next time you start talking" type:"duration"`
	StreamSilenceTimeout *string  `toml:"stream_silence_timeout" default:"15s" hot:"event" desc:"Hands-free voice input: the microphone stream closes when no words are heard for this long, so the speech service (billed per open minute) stops. Applies from the next time you start talking" type:"duration"`
	MaxFrameBytes        *int     `toml:"max_frame_bytes" default:"1048576"  scope:"global" desc:"Maximum size in bytes of a single incoming voice websocket message; larger frames are rejected (1 MiB)"`
	MaxAudioBytes        *int     `toml:"max_audio_bytes" default:"52428800" scope:"global" desc:"Maximum total bytes of audio buffered for one voice turn before it is cut off (50 MiB)"`
	MaxConcurrentTurns   *int     `toml:"max_concurrent_turns" default:"4" scope:"global" desc:"Maximum number of voice turns, speech-to-text plus agent reply plus text-to-speech, that can be in progress at once on one connection"`
	HTTPTimeout          *string  `toml:"http_timeout" default:"60s" scope:"global" desc:"How long to wait for the speech-to-text or text-to-speech provider to respond before giving up"`
	HTTPMaxResponseBytes *int     `toml:"http_max_response_bytes" default:"67108864" scope:"global" desc:"Maximum size in bytes of a response from the speech-to-text or text-to-speech provider before it is rejected (64 MiB)"`
}

// AgentLoopConfig holds settings consumed by agent.HandleTurn().
// Global: [agent_loop], per-agent: [[agents]].loop.*
type AgentLoopConfig struct {
	MaxOutputTokens               *int    `toml:"max_output_tokens"                hot:"turn" desc:"Maximum number of tokens the model may generate in a single reply. Higher allows longer replies but costs more and takes longer. Default 16384"`
	MaxToolLoops                  *int    `toml:"max_tool_loops"                   default:"100" hot:"turn" desc:"Maximum tool calls allowed in a single turn; once reached, further tool calls are refused and the turn is forced to end. Default 100"`
	DuplicateMessages             *bool   `toml:"duplicate_messages"               hot:"turn" desc:"Repeats your message text twice in the prompt sent to the model, a technique that can improve instruction-following on some models. Off by default"`
	BatchPartialAssistantMessages *bool   `toml:"batch_partial_assistant_messages"  hot:"turn" desc:"When the agent sends text between tool calls, combine it all into one message at the end of the turn instead of sending each piece right away. Off by default"`
	BatchPartialJoiner            *string `toml:"batch_partial_joiner"             hot:"turn" desc:"Text inserted between chunks when batch_partial_assistant_messages combines them into one message. Empty joins them with nothing in between"`
	Streaming                     *bool   `toml:"streaming"                        hot:"turn" desc:"Call the model's streaming API so tokens arrive incrementally, rather than waiting for the full response in one call; separate from display.stream_output, which controls whether the chat message itself is live-edited"` // use streaming API
}

// BehaviorConfig holds agent behavioral settings.
// Global: [behavior], per-agent: [[agents]].behavior.*
type BehaviorConfig struct {
	SteerMode                   *bool    `toml:"steer_mode"                   default:"true"  hot:"immediate" desc:"Lets a message you send while the agent is mid-turn redirect it at the next tool call, instead of waiting for the turn to finish. opencode agents cannot be redirected mid-turn: there a message always waits for the turn to finish"`
	GroupThrottle               *string  `toml:"group_throttle"                                hot:"event" desc:"In group chats, buffers messages that do not mention the agent for this long, then delivers them together. A mention flushes the buffer immediately. Empty disables it" type:"duration"`
	TurnLockWarnThreshold       *string  `toml:"turn_lock_warn_threshold"     default:"3m"    hot:"turn" desc:"Writes a warning to the server log if a turn waits longer than this for the previous turn on the same session to finish. Diagnostic only, not shown to users" type:"duration"`
	EnableStopAliases           *bool    `toml:"enable_stop_aliases"          default:"true"  desc:"Lets extra words such as wait also work as aliases for stop, which cancels the agent's current turn"`
	StopAliases                 []string `toml:"stop_aliases"                 desc:"Extra words that also cancel the agent's current turn, in addition to the built-in stop. One entry per word or phrase"`
	MaxConcurrentTurns          *int     `toml:"max_concurrent_turns"         default:"0"     desc:"Maximum user conversations this agent works on at once, across all its sessions (system injections are not counted). Further messages wait for a free turn and their sender is told the message is queued. 0 means no limit. Not the same as [voice] max_concurrent_turns. Restart required"`
	PromptSuggestionMaxUsage    *int     `toml:"prompt_suggestion_max_usage"  default:"0"     hot:"turn" min:"0" max:"100" desc:"Percent of the Claude Code plan's usage limit above which the agent stops predicting your next message (the suggestion chip in the app). Below it, suggestions run even when Claude Code warns the limit is near; at or above it, none. The highest window reported (five-hour or weekly) counts. 0, the default, turns suggestions off; set a limit such as 90 to turn them on"`
	StayBusyWaitThreshold       *string  `toml:"stay_busy_wait_threshold"     default:"1h"    hot:"immediate" desc:"How far ahead a scheduled wake, and how old a background shell command or a pending async tool result, still counts as the agent working rather than waiting for you. The app's stay-busy alert stays quiet while the agent works and alerts once it waits for you. A wake due later than this, or a command or result older than this, does not keep the chat busy" type:"duration"`
	MaxConcurrentTurnsAllAgents *int     `toml:"max_concurrent_turns_all_agents" default:"0"  scope:"global" desc:"Maximum user conversations all agents on this gateway work on at once (system injections are not counted). Further messages wait for a free turn and their sender is told the message is queued. 0 means no limit. Not the same as [voice] max_concurrent_turns. Restart required"`
}

// SystemConfig holds system-level agent settings.
// Global: [system], per-agent: [[agents]].system.*
type SystemConfig struct {
	SystemFiles []string                 `toml:"system_files"  desc:"Character/instruction files loaded into the system prompt, in order. Paths relative to the agent's working directory"`
	Webhooks    map[string]WebhookConfig `toml:"webhooks"` // hook ID → entry; see WebhookConfig
}

// ToolConfig holds per-agent tool behavioral overrides.
// Embed in ToolsConfig (global home) and AgentConfig (per-agent).
type ToolConfig struct {
	ExecAutoBackground  *int    `toml:"exec_auto_background"  default:"10"        hot:"immediate" desc:"Seconds an exec command runs before it's automatically moved to the background so the agent isn't blocked waiting on it"`
	MaxConcurrentSpawns *int    `toml:"max_concurrent_spawns" default:"20"        hot:"immediate" desc:"Maximum number of spawned subagent sessions that can run at once; further spawn requests queue until a slot frees up. A live edit applies to the next spawns: a raise starts queued ones at once, a lower stops no running spawn"`
	ExploreMaxDepth     *int    `toml:"explore_max_depth"     default:"100"       hot:"immediate" desc:"Maximum tool-call iterations an explore-type spawned subagent can make before it's forced to stop and return results"`
	ExploreConfineReads *bool   `toml:"explore_confine_reads" default:"false"     hot:"immediate" desc:"Confine an API agent's explore spawn's read tool to the agent's workspace, /tmp and file_allowed_paths, as foci's other file tools are. Off by default: an explore spawn may read any file the foci user can read, except the secrets file. Applies to the next read"`
	SpawnReservePercent *int    `toml:"spawn_reserve_percent" default:"10"        hot:"immediate" desc:"Percent of a backend's plan allowance a spawn leaves untouched: a spawn whose backend has less than this left in its 5-hour or weekly window is refused, unless the caller passes use_reserve. 0 turns the check off. Backends with no usage data (opencode, API agents) are never checked"`
	MaxUploadFileSize   *int64  `toml:"max_upload_file_size"  default:"52428800"  hot:"immediate" desc:"Maximum file size, in bytes, the upload tool will accept (default 50 MiB); larger files are rejected"`                                                                                                           // 50MB
	MaxFileReadBytes    *int64  `toml:"max_file_read_bytes"   default:"52428800"  hot:"immediate" desc:"Maximum file size, in bytes, the read and edit tools will load (default 50 MiB); larger files must be read with an offset/limit range"`                                                                          // 50MB
	HTTPMaxSpillBytes   *int64  `toml:"http_max_spill_bytes"  default:"52428800"  hot:"immediate" desc:"Maximum bytes of an http_request response body kept at all (default 50 MiB): text past the inline preview (capped at max_result_chars) is saved to a file on disk, and anything beyond this ceiling is dropped"` // 50MB
	WebFetchMaxBytes    *int64  `toml:"web_fetch_max_bytes"   default:"1048576"   hot:"immediate" desc:"Maximum bytes of a response the builtin web_fetch reads (default 1 MiB, 0 means the default); a longer response is cut there and the result says so"`
	TmuxAutopilot       *bool   `toml:"tmux_autopilot"        default:"true"      desc:"Automatically watch a tmux pane's output after you send it input, and stop watching once it goes quiet, without needing manual watch/unwatch calls"`
	TmuxWatchThreshold  *string `toml:"tmux_watch_threshold"  default:"30s"       desc:"How long a tmux pane must produce no new output before a watch is considered idle and reports back (default 30s)" type:"duration"`
	TmuxSessionTTL      *string `toml:"tmux_session_ttl"      default:"24h"       desc:"Idle tmux sessions are automatically killed after being inactive this long (default 24h); set to 0 to disable auto-kill" type:"duration"`
	SearchProvider      *string `toml:"search_provider"       default:"brave"     desc:"Backend used for web search: brave calls the Brave Search API, anthropic uses Anthropic's built-in web search" choices:"brave,anthropic"`
	FetchProvider       *string `toml:"fetch_provider"        default:"builtin"   desc:"Backend used to fetch web pages: builtin fetches directly from this server, anthropic uses Anthropic's hosted fetch tool" choices:"anthropic,builtin"`
	TodoFormat          *string `toml:"todo_format"                                hot:"immediate" desc:"How the agent's todo list is rendered in chat: lines shows a simple bullet list, table shows a formatted table" choices:"lines,table"`
	RemindDefaultTime   *string `toml:"remind_default_time"   default:"08:00"     hot:"immediate" desc:"Clock time (HH:MM, 24-hour, in foci's timezone) at which a reminder is due when it names a day but no time: a date such as 2026-02-26, or tomorrow. A change applies to reminders set after it, not to those already stored" type:"clock"`
	// Tool access (#2278). Slices, not pointers: Merge takes the first
	// non-nil, so an agent's allow_tools (even an empty one) replaces the
	// global list; deny_tools is unioned in Resolve instead.
	AllowTools []string `toml:"allow_tools" desc:"The only foci tools the agent may have (names like shell, browser, send_to_session). The agent's list replaces the global one; an empty or unset list means every tool. Covers foci tools on every backend, not Claude Code or opencode built-in tools. Needs a restart"`
	DenyTools  []string `toml:"deny_tools"  desc:"Foci tools the agent must never have, applied after allow_tools. The global and the agent's lists add up, so an agent cannot lift a globally denied tool. Covers foci tools on every backend, not Claude Code or opencode built-in tools. Needs a restart"`
	// FileAllowedPaths (#3076): extra directories foci's file tools may touch,
	// beyond the agent's workspace and /tmp. A union like DenyTools, so a
	// global entry reaches every agent and an agent's list adds to it.
	FileAllowedPaths []string `toml:"file_allowed_paths" hot:"immediate" desc:"Extra directories foci's own file tools (http_request body_file, files and save_to, summary, send_to_chat file, and the read, write and edit tools of API agents) may read or write, beyond the agent's workspace and /tmp. The global and the agent's lists add up. ~ is your home dir; relative paths resolve against the foci home dir. Symlinks are resolved before the check, and the secrets file stays refused inside every area. An ask grader may also run from these directories. Empty by default. Applies to the next tool call"`
}

type AnthropicConfig struct {
}

// DisplayConfig holds display-related settings that can be set at any level
// of the configuration cascade. All fields are pointer types so Merge can
// distinguish "not set" from "set to zero value".
type DisplayConfig struct {
	ShowToolCalls         *ToolCallDisplay `toml:"show_tool_calls"         hot:"turn" desc:"How tool-call activity appears in chat: off hides it, preview shows it then replaces it with the final reply, full keeps it visible as a separate message" choices:"off,preview,full"`              // tool call display: off, preview, full
	ShowThinking          *ShowThinking    `toml:"show_thinking"           desc:"How the model's reasoning is shown: off hides it, compact adds a Show thinking toggle button, true prepends it to every reply" choices:"off,compact,true"`                                                     // thinking display: off, compact, true
	StreamOutput          *bool            `toml:"stream_output"           hot:"turn" desc:"Edit the chat message in place as the reply is generated, instead of sending it only once it's complete"`                                                                                           // stream model output in real-time
	StreamInterval        *string          `toml:"stream_interval"         desc:"How often the in-progress reply is updated on screen while streaming; lower values look smoother but send more edits to the chat platform" type:"duration"`                                                    // duration between message edits during streaming
	DisplayWidth          *int             `toml:"display_width"           desc:"Character width used for divider lines and to wrap tables and thinking blocks in chat messages"`                                                                                                               // display width for dividers
	TableWrapLines        *int             `toml:"table_wrap_lines"        hot:"turn" desc:"Maximum number of lines a single table cell wraps to before its content is truncated (default 5). Applies to text-rendering platforms (Telegram, Discord)"`                                         // default 5
	TableStyle            *string          `toml:"table_style"             hot:"turn" desc:"How tables are rendered in chat: pretty uses box-drawing characters, markdown uses plain markdown table syntax. Applies to text-rendering platforms (Telegram, Discord)" choices:"pretty,markdown"` // default "pretty"
	ReceivedFilesDir      *string          `toml:"received_files_dir"      desc:"Local directory where files received from users, such as photos or documents, are saved; leave empty to not save them"`                                                                                        // save received files to this directory
	InjectedMessageHeader *string          `toml:"injected_message_header" desc:"Text prepended to system-injected messages, such as warnings, so you can tell them apart from normal replies; empty adds no header"`                                                                           // header prepended to injected messages
	Statusline            *string          `toml:"statusline"              hot:"turn" desc:"Template for the small header shown above each reply, such as model name and timing; leave empty to use the built-in default format"`                                                               // per-message header template (#831)
}

// AccessConfig holds access control settings that can be set at any level
// of the configuration cascade.
type AccessConfig struct {
	AllowedUsersOnly    *bool    `toml:"allowed_users_only" default:"true" desc:"When enabled (default), only user IDs in allowed_users may message this agent - an empty list blocks everyone. When disabled, an empty list allows anyone; a non-empty list still filters"`
	AllowedUsers        []string `toml:"allowed_users"  desc:"Platform-specific user IDs allowed to interact with this agent. Empty means no allow-list restriction"`                                                                                                                                                                                                                                                                                                                                                                      // platform-specific user IDs allowed to interact
	OperatorUsers       []string `toml:"operator_users" desc:"User IDs of this agent's operators on this platform, who can run every slash command. Everyone else allowed to talk to the agent can only run the commands in non_operator_commands. Agent and global operators add up. Empty means no restriction: every allowed user can run every command"`                                                                                                                                                                               // user IDs of this agent's operators; empty = no restriction
	NonOperatorCommands []string `toml:"non_operator_commands" desc:"Slash commands a non-operator may run (names or aliases, any case, leading / optional). An entry may name a subcommand (reset hard); a bare command name permits the command without its subcommands, so reset permits /reset but not /reset hard. The agent's list replaces the global one. Unset means help, reset and stop; an explicitly empty list means non-operators can run no command. Only takes effect when operator_users is not empty. Needs a restart"` // nil = default list, empty = none
	RequireMention      *bool    `toml:"require_mention" desc:"Require @mention in group chats to trigger this agent"`
}

// NotifyConfig holds notification/warning settings that can be configured at
// any scope level. Resolution follows the 5-level cascade via Merge.
// All fields are nillable so nil means "not set, inherit from wider scope."
type NotifyConfig struct {
	InjectAgentWarnings *InjectionLevel `toml:"inject_agent_warnings"                   hot:"event" desc:"Whether internal warnings are fed directly into the agent's own conversation, as if said by the system, so it can see and react: all, errors only, or off"`                                                                                                                                                                                                                                                                                                                                     // inject warnings/errors into agent session
	InjectChatWarnings  *InjectionLevel `toml:"inject_chat_warnings"                    hot:"event" desc:"Whether internal warnings are sent to you as chat notification messages: all, errors only, or off"`                                                                                                                                                                                                                                                                                                                                                                                             // send warnings/errors as chat notifications
	StartupNotify       *bool           `toml:"startup_notify"           default:"true" hot:"event" desc:"Send a chat notification each time this agent starts up"`                                                                                                                                                                                                                                                                                                                                                                                                                                       // send startup notification
	CompactionNotify    *bool           `toml:"compaction_notify"        default:"true" hot:"event" desc:"Send a chat notification whenever the conversation history is compacted (summarized to free up context space)"`                                                                                                                                                                                                                                                                                                                                                                                 // send notification on compaction
	TaskListNotify      *bool           `toml:"task_list_notify"         default:"true" hot:"event" desc:"Send a chat notification whenever the agent's todo list changes"`                                                                                                                                                                                                                                                                                                                                                                                                                               // send notification on task list changes
	CompactionDebug     *bool           `toml:"compaction_debug"                        hot:"event" desc:"Attach the full compaction summary as a file whenever compaction runs, to inspect what got summarized"`                                                                                                                                                                                                                                                                                                                                                                                         // send compaction summary as file attachment
	WarningMaxPerWindow *int            `toml:"warning_max_per_window"   default:"3"    hot:"event" scope:"global,agent" desc:"Maximum identical warning notifications sent within a time window before further repeats are suppressed, to avoid spamming chat (default 3)"`                                                                                                                                                                                                                                                                                                                              // max identical warnings per window before suppression (default 3)
	RateLimitNotifyTo   *string         `toml:"rate_limit_notify_to" default:"all" hot:"event" scope:"global,agent" choices:"all,session,default,both" desc:"Where a usage-limit warning goes: all sends it once to every open chat of the agent on the login the warning is about, and to the chat that hit the limit; session only to the chat that hit it (else the default chat); default only to the default chat; both to the session chat and the default chat. all and both never copy it into or out of a chat whose platform confines replies (Slack)"`                                         // #1857, #3137
	CacheBustNotify     *bool           `toml:"cache_bust_notify"    default:"true" hot:"event" scope:"global,agent" desc:"Send a chat notification when a model call reads less of the prompt cache than it should have (a cache bust), naming the session, the tokens lost, the likely cause and the cost. Sent to the session's chat, else the nearest visible chat above it, else the agent's default chat. A cache that expired after its time-to-live is not reported"`                                                                                                                             // #2933
	UsageResetWarnHours *int            `toml:"usage_reset_warning_hours" default:"48" hot:"event" scope:"global,agent" desc:"How many hours before a banked usage reset expires a warning is sent, once for each reset. A usage reset is a free refill of the plan's limits that the provider keeps for you until you use it (Codex). It goes where rate_limit_notify_to sends usage warnings. 0 sends no such warning"`                                                                                                                                                                                 // #3519
	UsageWarningLevels  *string         `toml:"usage_warning_levels" default:"50,60,70,80,90,95,96,97,98,99" hot:"event" scope:"global,agent" desc:"The usage levels, in percent of a usage window (Claude Code's 5-hour and weekly windows, Codex's windows), at which a usage warning is sent: comma-separated whole numbers from 1 to 99, each sent once per window, and only while the window's use is greater than the share of the window already gone (50% used with 82% of the window gone is not sent). none sends no level warnings. A reached limit is always announced, whatever the levels"` // #3145
}

// Rate-limit notice delivery targets for [notify] rate_limit_notify_to.
const (
	RateLimitNotifyAll     = "all"     // every open chat of the agent + the triggering session (default, #3137)
	RateLimitNotifySession = "session" // the session that crossed the limit, else the default chat
	RateLimitNotifyDefault = "default" // always the agent's default chat (pre-#1857 behaviour)
	RateLimitNotifyBoth    = "both"    // the session chat AND the default chat when they differ
)

// ValidRateLimitNotifyTargets lists the accepted rate_limit_notify_to values.
var ValidRateLimitNotifyTargets = []string{RateLimitNotifyAll, RateLimitNotifySession, RateLimitNotifyDefault, RateLimitNotifyBoth}

// RateLimitNotifyTarget returns the resolved delivery target for usage-limit
// notices (default: "all", Dick 2026-11-16, #3137).
func (n NotifyConfig) RateLimitNotifyTarget() string {
	if n.RateLimitNotifyTo != nil && *n.RateLimitNotifyTo != "" {
		return *n.RateLimitNotifyTo
	}
	return RateLimitNotifyAll
}

// InjectAgentWarningsLevel returns the resolved injection level (default: off).
func (n NotifyConfig) InjectAgentWarningsLevel() InjectionLevel {
	if n.InjectAgentWarnings != nil {
		return *n.InjectAgentWarnings
	}
	return InjectionOff
}

// InjectChatWarningsLevel returns the resolved injection level (default: off).
func (n NotifyConfig) InjectChatWarningsLevel() InjectionLevel {
	if n.InjectChatWarnings != nil {
		return *n.InjectChatWarnings
	}
	return InjectionOff
}

// StartupNotifyEnabled returns the resolved value (default: true).
func (n NotifyConfig) StartupNotifyEnabled() bool {
	if n.StartupNotify != nil {
		return *n.StartupNotify
	}
	return true
}

// CompactionNotifyEnabled returns the resolved value (default: true).
func (n NotifyConfig) CompactionNotifyEnabled() bool {
	if n.CompactionNotify != nil {
		return *n.CompactionNotify
	}
	return true
}

// DefaultUsageWarningLevels is the default [notify] usage_warning_levels
// (#3145, Dick 2026-11-16: "Levels I specified [50, 60, 70, 80, 90], plus
// Claude code's default of 95 95 97 98 99 to be the default").
const DefaultUsageWarningLevels = "50,60,70,80,90,95,96,97,98,99"

// UsageWarningLevelsNone is the usage_warning_levels value that turns level
// warnings off.
const UsageWarningLevelsNone = "none"

// ParseUsageWarningLevels parses a usage_warning_levels value: whole numbers
// from 1 to 99, comma-separated, any order, spaces allowed. "none" is no
// levels. It returns the levels sorted and without repeats.
func ParseUsageWarningLevels(s string) ([]int, error) {
	s = strings.TrimSpace(s)
	if strings.EqualFold(s, UsageWarningLevelsNone) {
		return []int{}, nil
	}
	if s == "" {
		return nil, fmt.Errorf("empty (use %q for no level warnings)", UsageWarningLevelsNone)
	}
	seen := map[int]bool{}
	out := []int{}
	for _, part := range strings.Split(s, ",") {
		part = strings.TrimSpace(part)
		v, err := strconv.Atoi(part)
		if err != nil {
			return nil, fmt.Errorf("%q is not a whole number", part)
		}
		if v < 1 || v > 99 {
			return nil, fmt.Errorf("%d is not between 1 and 99", v)
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Ints(out)
	return out, nil
}

// UsageWarningLevelList returns the resolved usage warning levels, sorted
// (default DefaultUsageWarningLevels, #3145). An unparsable value (validation
// rejects one at load) falls back to the default.
func (n NotifyConfig) UsageWarningLevelList() []int {
	if n.UsageWarningLevels != nil && strings.TrimSpace(*n.UsageWarningLevels) != "" {
		if l, err := ParseUsageWarningLevels(*n.UsageWarningLevels); err == nil {
			return l
		}
	}
	l, _ := ParseUsageWarningLevels(DefaultUsageWarningLevels)
	return l
}

// DefaultUsageResetWarnHours is the default [notify] usage_reset_warning_hours.
const DefaultUsageResetWarnHours = 48

// UsageResetWarnBefore is how long before a banked usage reset expires its
// warning is sent; 0 = never (#3519).
func (n NotifyConfig) UsageResetWarnBefore() time.Duration {
	h := DefaultUsageResetWarnHours
	if n.UsageResetWarnHours != nil {
		h = max(*n.UsageResetWarnHours, 0)
	}
	return time.Duration(h) * time.Hour
}

// CacheBustNotifyEnabled returns the resolved value (default: true, #2933).
func (n NotifyConfig) CacheBustNotifyEnabled() bool {
	if n.CacheBustNotify != nil {
		return *n.CacheBustNotify
	}
	return true
}

// TaskListNotifyEnabled returns the resolved value (default: true).
func (n NotifyConfig) TaskListNotifyEnabled() bool {
	if n.TaskListNotify != nil {
		return *n.TaskListNotify
	}
	return true
}

// CompactionDebugEnabled returns the resolved value (default: false).
func (n NotifyConfig) CompactionDebugEnabled() bool {
	if n.CompactionDebug != nil {
		return *n.CompactionDebug
	}
	return false
}

// PlatformConfig is the unified platform configuration used for both global
// [[platforms]] entries and per-agent [[agents.platforms]] overrides.
type PlatformConfig struct {
	ID string `toml:"id" desc:"Platform type: telegram, discord, slack, or app"`

	// Config groups (cascade via Merge)
	Notify  NotifyConfig  `toml:"notify"`
	Debug   DebugConfig   `toml:"debug"`
	Display DisplayConfig `toml:"display"`
	Access  AccessConfig  `toml:"access"`

	// Shared platform fields
	Bot             string   `toml:"bot" desc:"Bot name for this platform (resolved to telegram.<bot> or discord.<bot> secret)"`
	BotSecret       string   `toml:"bot_secret" desc:"Override the secret key used to look up the bot token (default: telegram.<bot> or discord.<bot>)"`
	FacetBots       []string `toml:"facet_bots"  desc:"Bot names used as short-lived facet side-sessions branched off the main chat"`
	FacetSessionTTL string   `toml:"facet_session_ttl"  desc:"How long a /facet session, a temporary secondary bot split off from this chat, can sit idle before its slot is reclaimed for reuse (default 60m)" type:"duration"`

	// Platform-specific subsections (at most one non-nil, must match ID).
	// Slack lives on the GLOBAL entry only — its channel→agent mapping spans
	// agents, so a per-agent [[agents.platforms]] slack entry carries only
	// access/notify/display overrides.
	Telegram *TelegramSpecific `toml:"telegram"`
	Discord  *DiscordSpecific  `toml:"discord"`
	Slack    *SlackSpecific    `toml:"slack"`
	App      *AppSpecific      `toml:"app"`
}

// Platform returns the PlatformConfig with the given ID, or nil.
func (c *Config) Platform(id string) *PlatformConfig {
	for i := range c.Platforms {
		if c.Platforms[i].ID == id {
			return &c.Platforms[i]
		}
	}
	return nil
}

// Platform returns the PlatformConfig with the given ID from agent platforms, or nil.
func (a *AgentConfig) Platform(id string) *PlatformConfig {
	for i := range a.Platforms {
		if a.Platforms[i].ID == id {
			return &a.Platforms[i]
		}
	}
	return nil
}

// SafeNotify returns the NotifyConfig from a *PlatformConfig, or zero if nil.
func (p *PlatformConfig) SafeNotify() NotifyConfig {
	if p == nil {
		return NotifyConfig{}
	}
	return p.Notify
}

// SafeDebug returns the DebugConfig from a *PlatformConfig, or zero if nil.
func (p *PlatformConfig) SafeDebug() DebugConfig {
	if p == nil {
		return DebugConfig{}
	}
	return p.Debug
}

// SafeDisplay returns the DisplayConfig from a *PlatformConfig, or zero if nil.
func (p *PlatformConfig) SafeDisplay() DisplayConfig {
	if p == nil {
		return DisplayConfig{}
	}
	return p.Display
}

// TelegramSpecific holds Telegram-only config fields.
type TelegramSpecific struct {
	LongPollTimeout string `toml:"long_poll_timeout"  hot:"event" desc:"HTTP-client timeout for getUpdates; the Telegram-side long-poll timeout is derived as this minus 5s (default 30s)" type:"duration"`

	// APIBase overrides the Telegram Bot API base URL (default
	// "https://api.telegram.org"). Used by integration tests to point bots
	// at a local httptest stub. Empty = library default. The trailing
	// slash, if present, is trimmed by gotgbot.
	APIBase string `toml:"api_base" desc:"Override the Telegram Bot API base URL (default https://api.telegram.org; for integration tests)"`
}

// DiscordSpecific holds Discord-only config fields.
type DiscordSpecific struct {
	AutoThread *bool  `toml:"auto_thread" desc:"Automatically create a Discord thread for each conversation (default true)"`
	GuildID    string `toml:"guild_id"    desc:"Discord guild (server) ID to restrict this bot to"`
}

// SlackChannel maps one Slack channel to the one agent that answers @mentions
// in it. A channel mapped twice is a config error (validateSlack).
type SlackChannel struct {
	ID    string `toml:"id"    desc:"Slack conversation ID of the channel, e.g. C0123456789"`
	Agent string `toml:"agent" desc:"The one agent that answers @mentions in this channel"`
}

// SlackSpecific holds Slack-only config, read from the GLOBAL [[platforms]]
// id="slack" entry only: the channel → agent mapping spans agents, so a
// per-agent slack entry carries only the cascading groups (access, notify,
// display), never this block.
type SlackSpecific struct {
	DefaultAgent string `toml:"default_agent"    desc:"Agent that answers Slack direct messages; empty means DMs start no turn"`
	// Channels is a slice of tables — set in the TOML file, not via
	// /config set, so no desc tag (mirrors AccessConfig.AllowedUsers).
	Channels          []SlackChannel `toml:"channels"`
	BotTokenSecret    string         `toml:"bot_token_secret" desc:"Secret key holding the bot token xoxb-… (default slack.bot_token)"`
	AppTokenSecret    string         `toml:"app_token_secret" desc:"Secret key holding the app-level token xapp-… for Socket Mode (default slack.app_token)"`
	APIBase           string         `toml:"api_base"           desc:"Override the Slack Web API base URL (default https://slack.com/api; for tests)"`
	RequestTimeout    string         `toml:"request_timeout"    desc:"HTTP timeout for every Slack Web API call, including the Socket Mode apps.connections.open (default 30s)" type:"duration"`
	ConnectTimeout    string         `toml:"connect_timeout"    desc:"Timeout for the Socket Mode WebSocket dial and handshake (default 10s)" type:"duration"`
	UnmappedReplyHold string         `toml:"unmapped_reply_hold" desc:"How long the one \"not set up here\" reply silences an unmapped channel's thread before it may be sent again (default 10m)" type:"duration"`
}

// AppSpecific holds app-provider-only config (the native-app WebSocket platform,
// FAP v1). All tuning knobs are optional pointers so the agent→global→code
// cascade can resolve them; nil falls back to the code default.
type AppSpecific struct {
	Host            string `toml:"host"             desc:"Public hostname the FOCI app should use to reconnect to this server, sent to the app during the initial connection handshake"`
	Push            *bool  `toml:"push"             desc:"Send a Firebase Cloud Messaging push notification to wake the app when it's offline and a message arrives; requires the app.fcm_credentials secret"`
	ReplayBuffer    *int   `toml:"replay_buffer"    desc:"Number of recent server messages kept in memory per conversation so the app can catch up on anything missed after reconnecting (default 1000)"`
	ReplayTTL       string `toml:"replay_ttl"       desc:"Maximum age of a message kept in the in-memory reconnect-replay buffer before it's discarded (default 24h)" type:"duration"`
	ReplayStoreTTL  string `toml:"replay_store_ttl" desc:"Maximum age of a message kept in the on-disk replay database used to backfill longer gaps after reconnecting (default 30 days)" type:"duration"`
	ReplayStorePath string `toml:"replay_store_path" desc:"File path, relative to the server's data directory, of the database that durably stores replay messages (default app-frames.db)"`
	MaxBlobMB       *int   `toml:"max_blob_mb"      desc:"Maximum size, in megabytes, of a file the app can upload via the /app/blob endpoint (default 50)"`
	BlobTTL         string `toml:"blob_ttl"         desc:"How long an uploaded blob is kept on the server before it's deleted (default 24h)" type:"duration"`
	PushCoalesce    string `toml:"push_coalesce"    desc:"Minimum time between wake-up push notifications to one device for the same conversation, to avoid a flurry of pushes when several messages arrive close together (default 15s)" type:"duration"`
	FCMCredentials  string `toml:"fcm_credentials"  desc:"Path to a Firebase Cloud Messaging service-account JSON key file, used instead of the app.fcm_credentials secret for sending wake pushes"`
	DevicesPath     string `toml:"devices_path"     desc:"File path, relative to the server's data directory, where paired app devices are stored (default app-devices.json)"`
	// Checkbox tick-state mirror (#1360): the markdown-checkbox store's
	// deployment knobs, resolved like every sibling app-store setting.
	CheckboxStorePath  string `toml:"checkbox_store_path"  desc:"File path, relative to the server's data directory, of the database that durably stores markdown-checkbox tick state (default app-checkboxes.db)"`
	CheckboxReplayTTL  string `toml:"checkbox_replay_ttl"  desc:"Maximum age of a checkbox document still replayed to a device after it reconnects, so an offline device catches up on ticks (default 90 days)" type:"duration"`
	CheckboxReplayDocs *int   `toml:"checkbox_replay_docs" desc:"How many most-recently-updated checkbox documents one post-reconnect replay sends at most (default 200)"`
	CheckboxRetention  string `toml:"checkbox_retention"   desc:"How long a checkbox document is kept after its last update before the startup sweep deletes it (default 365 days)" type:"duration"`
	CheckboxMaxDocs    *int   `toml:"checkbox_max_docs"    desc:"Maximum number of checkbox documents stored on the server; a document already stored can always be updated (default 10000)"`
	MermaidCmd         string `toml:"mermaid_cmd"      desc:"Command that renders mermaid diagrams, for the app and for the image send_to_chat sends with a .mmd/.mermaid file: mermaid-cli's mmdc, by name or path (default mmdc; set to off to disable). Without it the app shows the diagram's source and send_to_chat sends the source alone"`
	MermaidBrowser     string `toml:"mermaid_browser"  desc:"Path to the Chrome or Chromium that renders mermaid diagrams (default: the first of chromium, chromium-browser, google-chrome-stable, google-chrome on PATH, else puppeteer's own download)"`
	// Pin label summary (#2956): when the user pins a message, the app asks
	// the server for a short summary to prefill the label field. Unset, the
	// model, endpoint and provider resolve through the fast model group
	// (#3437): nothing is hard-coded.
	PinSummaryModel    string `toml:"pin_summary_model"    hot:"event" desc:"Model, as pin_summary_endpoint knows it, that writes the suggested label when a message is pinned in the app, the six-word summary of each subagent's current step in the app's Stop view, the one sentence spoken in voice mode in place of each diagram, table and code block, the six-word description that replaces a running shell command with no description of its own on the app's activity line, and (unless auto_name_model / chat_sections_model are set) the automatic chat name and the chat sections. A [models] key or a model id. /status shows the load these calls put on each model (default: the model of the [groups] fast group, which is the powerful group's when fast is unset; set to off to disable them)"`
	PinSummaryProvider string `toml:"pin_summary_provider" hot:"event" desc:"OpenRouter provider(s) the pin label and Stop-view summaries are sent to first, comma-separated, falling back to others if they fail (default: the provider order of the model's [models] entry, else none; any lets OpenRouter choose). Sent only when the endpoint is OpenRouter"`
	// #3012: the endpoint the fast-summary model is called on, and a model and
	// endpoint of their own for the automatic chat name and the chat sections.
	PinSummaryEndpoint string `toml:"pin_summary_endpoint" hot:"event" desc:"The [endpoints] entry pin_summary_model is called on; it must speak the OpenAI chat format, e.g. a local Ollama at http://localhost:11434/v1. A model id is sent as written; a [models] key sends that entry's model. An endpoint other than OpenRouter that sets http_timeout gives each call that time limit instead of the task's own (15 s for the pin label and Stop-view summaries, 45 s for the chat name and sections) (default: the endpoint the model resolves to, as for any model group: a [models] entry's endpoint, else the one its developer selects)"`
	// Automatic chat name (#2962): an open app chat without a name set by the
	// user or an agent is named from its conversation by the fast-summary
	// model (auto_name_model, else pin_summary_model, #3012).
	AutoName         *bool  `toml:"auto_name"       hot:"event" desc:"Name open app chats that have no name set by the user or an agent, from the conversation, with auto_name_model (default pin_summary_model); the name is checked again as the chat goes on and changed only when it no longer fits. Runs only when that model can be called (not off, its endpoint known and its key set) (default true)"`
	AutoNameFirst    *int   `toml:"auto_name_first" hot:"event" min:"1" desc:"How many messages a chat has before its first automatic name (default 10)"`
	AutoNameEvery    *int   `toml:"auto_name_every" hot:"event" min:"1" desc:"How many new messages after the last automatic name until the name is checked again; also the most messages the model reads (default 50)"`
	AutoNameWords    *int   `toml:"auto_name_words" hot:"event" min:"1" desc:"The most words the model is asked to use for an automatic chat name; an answer longer than 1.5 times this is not used (default 6)"`
	AutoNameModel    string `toml:"auto_name_model"    hot:"event" desc:"Model for the automatic chat name, as the endpoint knows it (set to off to turn the automatic name off) (default: pin_summary_model)"`
	AutoNameEndpoint string `toml:"auto_name_endpoint" hot:"event" desc:"The [endpoints] entry auto_name_model is called on, OpenAI chat format; set it with auto_name_model (default: pin_summary_endpoint)"`
	// Chat sections (#2993): each app chat's table of contents, found by the
	// fast-summary model (chat_sections_model, else pin_summary_model, #3012)
	// as the chat goes.
	ChatSections           *bool  `toml:"chat_sections"             hot:"event" desc:"Find the sections of each app chat (a table of contents, shown from the chat's menu) with chat_sections_model (default pin_summary_model) as the chat goes; only messages sent after this is on are sectioned. Runs only when that model can be called (not off, its endpoint known and its key set) (default true)"`
	ChatSectionsEvery      *int   `toml:"chat_sections_every"       hot:"event" min:"1" desc:"How many new messages between two checks of a chat's sections (default 5)"`
	ChatSectionsAfterBreak *int   `toml:"chat_sections_after_break" hot:"event" min:"1" desc:"How many new messages must pass after a check that found a new section before the next check (default 10)"`
	ChatSectionsModel      string `toml:"chat_sections_model"    hot:"event" desc:"Model for the chat sections, as the endpoint knows it (set to off to turn the sections off) (default: pin_summary_model)"`
	ChatSectionsEndpoint   string `toml:"chat_sections_endpoint" hot:"event" desc:"The [endpoints] entry chat_sections_model is called on, OpenAI chat format; set it with chat_sections_model (default: pin_summary_endpoint)"`
	// AllowedDevices: if non-empty, only these device IDs may pair (empty allows
	// any). A slice → set in the TOML file, not via /config set, so no desc tag
	// (mirrors AccessConfig.AllowedUsers).
	AllowedDevices []string `toml:"allowed_devices"  desc:"Device IDs permitted to pair with this agent over the app protocol. Empty means no device allow-list"`
	// TrustedProxies (#3078): the peers whose X-Forwarded-For the app's login
	// lockout honours. Unset = the built-in private/loopback defaults
	// (internal/app/trustedproxy.go); ["none"] trusts no peer.
	TrustedProxies []string `toml:"trusted_proxies" hot:"immediate" desc:"Proxies, as IPs or CIDR ranges, whose X-Forwarded-For header the app's login lockout trusts to name the real client; a request from any other address is locked out by its own address. Set to [\"none\"] to trust no proxy (default: loopback and private ranges — 127.0.0.0/8, ::1, 10.0.0.0/8, 172.16.0.0/12, 192.168.0.0/16, fc00::/7)"`
}

// ApplyDefaults fills zero-value fields from the given defaults.
func (p *PlatformConfig) ApplyDefaults(defaults PlatformConfig) {
	p.Notify = Merge(p.Notify, defaults.Notify)
	p.Debug = Merge(p.Debug, defaults.Debug)
	p.Display = Merge(p.Display, defaults.Display)
	p.Access = Merge(p.Access, defaults.Access)
	if p.FacetSessionTTL == "" {
		p.FacetSessionTTL = defaults.FacetSessionTTL
	}
	// Platform-specific: agent inherits the entire sub-block if not set.
	if p.Telegram == nil && defaults.Telegram != nil {
		copy := *defaults.Telegram
		p.Telegram = &copy
	} else if p.Telegram != nil && defaults.Telegram != nil {
		if p.Telegram.LongPollTimeout == "" {
			p.Telegram.LongPollTimeout = defaults.Telegram.LongPollTimeout
		}
		if p.Telegram.APIBase == "" {
			p.Telegram.APIBase = defaults.Telegram.APIBase
		}
	}
	if p.Discord != nil && defaults.Discord != nil {
		if p.Discord.AutoThread == nil {
			p.Discord.AutoThread = defaults.Discord.AutoThread
		}
		if p.Discord.GuildID == "" {
			p.Discord.GuildID = defaults.Discord.GuildID
		}
	}
	if p.App == nil && defaults.App != nil {
		cp := *defaults.App
		p.App = &cp
	} else if p.App != nil && defaults.App != nil {
		if p.App.Host == "" {
			p.App.Host = defaults.App.Host
		}
		if p.App.Push == nil {
			p.App.Push = defaults.App.Push
		}
		if p.App.ReplayBuffer == nil {
			p.App.ReplayBuffer = defaults.App.ReplayBuffer
		}
		if p.App.ReplayTTL == "" {
			p.App.ReplayTTL = defaults.App.ReplayTTL
		}
		if p.App.ReplayStoreTTL == "" {
			p.App.ReplayStoreTTL = defaults.App.ReplayStoreTTL
		}
		if p.App.ReplayStorePath == "" {
			p.App.ReplayStorePath = defaults.App.ReplayStorePath
		}
		if p.App.MaxBlobMB == nil {
			p.App.MaxBlobMB = defaults.App.MaxBlobMB
		}
		if p.App.BlobTTL == "" {
			p.App.BlobTTL = defaults.App.BlobTTL
		}
		if p.App.PushCoalesce == "" {
			p.App.PushCoalesce = defaults.App.PushCoalesce
		}
		if p.App.FCMCredentials == "" {
			p.App.FCMCredentials = defaults.App.FCMCredentials
		}
		if p.App.DevicesPath == "" {
			p.App.DevicesPath = defaults.App.DevicesPath
		}
		if p.App.CheckboxStorePath == "" {
			p.App.CheckboxStorePath = defaults.App.CheckboxStorePath
		}
		if p.App.CheckboxReplayTTL == "" {
			p.App.CheckboxReplayTTL = defaults.App.CheckboxReplayTTL
		}
		if p.App.CheckboxReplayDocs == nil {
			p.App.CheckboxReplayDocs = defaults.App.CheckboxReplayDocs
		}
		if p.App.CheckboxRetention == "" {
			p.App.CheckboxRetention = defaults.App.CheckboxRetention
		}
		if p.App.CheckboxMaxDocs == nil {
			p.App.CheckboxMaxDocs = defaults.App.CheckboxMaxDocs
		}
		if p.App.MermaidCmd == "" {
			p.App.MermaidCmd = defaults.App.MermaidCmd
		}
		if p.App.MermaidBrowser == "" {
			p.App.MermaidBrowser = defaults.App.MermaidBrowser
		}
		if p.App.PinSummaryModel == "" {
			p.App.PinSummaryModel = defaults.App.PinSummaryModel
		}
		if p.App.PinSummaryProvider == "" {
			p.App.PinSummaryProvider = defaults.App.PinSummaryProvider
		}
		if p.App.PinSummaryEndpoint == "" {
			p.App.PinSummaryEndpoint = defaults.App.PinSummaryEndpoint
		}
		if p.App.AutoName == nil {
			p.App.AutoName = defaults.App.AutoName
		}
		if p.App.AutoNameFirst == nil {
			p.App.AutoNameFirst = defaults.App.AutoNameFirst
		}
		if p.App.AutoNameEvery == nil {
			p.App.AutoNameEvery = defaults.App.AutoNameEvery
		}
		if p.App.AutoNameWords == nil {
			p.App.AutoNameWords = defaults.App.AutoNameWords
		}
		if p.App.ChatSections == nil {
			p.App.ChatSections = defaults.App.ChatSections
		}
		if p.App.ChatSectionsEvery == nil {
			p.App.ChatSectionsEvery = defaults.App.ChatSectionsEvery
		}
		if p.App.ChatSectionsAfterBreak == nil {
			p.App.ChatSectionsAfterBreak = defaults.App.ChatSectionsAfterBreak
		}
		if p.App.AllowedDevices == nil {
			p.App.AllowedDevices = defaults.App.AllowedDevices
		}
	}
}

type SessionsConfig struct {
	Dir string `toml:"dir" desc:"Directory for session transcript storage (default: data/sessions)"`

	CompactionConfig          // compaction settings (global defaults, overridable per-agent)
	CompactionMaxTokens   int `toml:"compaction_max_tokens"         default:"4096"  desc:"Max tokens the model can generate for the summary when compaction trims old conversation history to fit the context window" min:"0"` // max output tokens for summary
	CompactionMinMessages int `toml:"compaction_min_messages"       default:"4"     desc:"Minimum number of messages a session needs before compaction (automatic history trimming) is allowed to run" min:"0"`                // min messages before compacting
	MaxSystemPromptFile   int `toml:"max_system_prompt_chars_file"  default:"20000" desc:"Warn at startup if any single system prompt file (character, skill, etc) exceeds this many characters; does not block anything"`     // per-file char threshold for warnings
	MaxSystemPromptTotal  int `toml:"max_system_prompt_chars_total" default:"80000" desc:"Warn at startup if the combined size of all system prompt files exceeds this many characters; does not block anything"`              // total system prompt char threshold

	BranchOrientationFacetPrompt    *string `toml:"branch_orientation_facet_prompt"    desc:"Path to prompt file for user-attached facet branch orientation"`
	BranchOrientationDepthPrompt    *string `toml:"branch_orientation_depth_prompt"    desc:"Path to prompt file for depth-mode leaf branch orientation"`
	BranchOrientationHeadlessPrompt *string `toml:"branch_orientation_headless_prompt" desc:"Path to prompt file for headless branch orientation (cron, spawn, keepalive)"`

	ArchiveAfter string `toml:"archive_after" default:"24h"  desc:"How long a session sits idle before its transcript is gzip-archived (default 24h)" type:"duration"`
	FileMode     string `toml:"file_mode"     default:"0600" desc:"Octal file permissions for session files (default 0600)"`

	EphemeralRetentionDays int `toml:"ephemeral_retention_days" default:"7" hot:"event" desc:"Days to keep ephemeral branch and fork session transcripts before automatic daily cleanup deletes them; 0 disables cleanup" min:"0"` // daily GC of stale ephemeral session files

	// Live delegated sessions (#2280). Both are restart-required: the cap is
	// held by the gateway's one LiveSessionLimiter, built at start-up, and the
	// timeout is read once into each agent's DelegatedManager idle reaper.
	MaxLiveSessions int    `toml:"max_live_sessions" default:"0" desc:"Gateway total, not a per-agent default: the most conversations kept open at once across ALL agents together, counting every live backend process of a delegated agent (Claude Code, opencode, codex). When it is full, the conversation that has been idle longest is closed and later resumes where it left off; if none is idle, a new user message waits and its sender gets a note that it is queued, while system work goes ahead. 0 means no cap. Each agent can also have its own cap, [[agents]].sessions.max_live_sessions. Restart required" min:"0"`
	IdleTimeout     string `toml:"idle_timeout" desc:"How long a conversation of a delegated agent can sit idle before its backend process is closed (the next message resumes it), for every agent. An agent's backend_config.idle_timeout overrides it. Empty = 3h. Restart required" type:"duration"`
}

type MemorySource struct {
	Name   string  `toml:"name"`   // unique identifier (e.g., "canonical", "code", "docs")
	Dir    string  `toml:"dir"`    // directory path to index
	Weight float64 `toml:"weight"` // weight multiplier: 0.0-1.0 (1.0 = highest priority)
	// Kind is "" (memory notes) or "wiki" (#3335): a wiki holds current
	// facts; its pages get no recency boost, and an agent with one has JIT
	// memory offer the wiki, its recent dated files and conversation
	// history only.
	Kind string `toml:"kind"`
}

// MemorySourceKindWiki is MemorySource.Kind for a wiki of current facts.
const MemorySourceKindWiki = "wiki"

// ReplacesDefaultMemorySource reports whether an agent's listed memory
// sources replace its default one (its workspace memory/ dir, named after
// the agent id): any source does, except a wiki, which is additive (#3335).
func ReplacesDefaultMemorySource(sources []MemorySource) bool {
	for _, s := range sources {
		if s.Kind != MemorySourceKindWiki {
			return true
		}
	}
	return false
}

// MemoryConfig holds memory system settings. Used both at global ([memory])
// and per-agent ([[agents]].memory) scope. All non-source fields are pointer
// types for Merge-based resolution (per-agent → global).
// Sources are combined additively (not merged) — see load.go.
type MemoryConfig struct {
	Sources            []MemorySource `toml:"sources"`
	SearchBackend      *string        `toml:"search_backend"      default:"bleve" hot:"immediate" desc:"Which engine powers memory search: both index memory files and conversation history; bleve adds richer relevance ranking and highlighting"` // search backend: "fts5" or "bleve"
	ReindexDebounce    *string        `toml:"reindex_debounce"    desc:"How long to wait after a memory file changes before reindexing it, so rapid edits do not trigger repeated reindexing; 0s reindexes immediately" type:"duration"`            // delay before reindex (e.g., "500ms", "2s"), default "0s"
	ConversationWeight *float64       `toml:"conversation_weight" default:"0.1"   desc:"Relevance multiplier for conversation-history hits in memory search, relative to memory-file hits; 0 excludes them, 1 weighs them equally" min:"0" max:"1"` // weight multiplier for conversation search results (default 0.1)
	SearchLimit        *int           `toml:"search_limit"        default:"20"    desc:"Maximum number of results the memory search tool returns for a single query"`                                                                               // max search results to return (default 20)
	SweepInterval      *string        `toml:"sweep_interval"      default:"0"     desc:"How often to fully rebuild the memory search index from scratch; 0 disables periodic rebuilds since file-watching already catches changes" type:"duration"` // periodic full reindex interval (default "0"=disabled; fsnotify watch already catches file changes). Set e.g. "1h" to re-enable.
	// Temporal decay (#352, bleve backend): boost recent results in relevance
	// search. Recency-boost only — old results are never penalised.
	TemporalDecay *bool    `toml:"temporal_decay"     default:"true" desc:"Boost more recently modified memory files higher in search relevance ranking; applies to both search backends"`
	DecayHalfLife *float64 `toml:"decay_half_life"    default:"10"   desc:"Number of days after which the recency boost from temporal_decay has halved in strength" min:"0"`
	DecayBoost    *float64 `toml:"decay_boost"        default:"1"    desc:"Strength of the recency boost from temporal_decay: a brand-new file's score is multiplied by up to 1+this value" min:"0"`
	// Basename globs never recency-boosted (default MEMORY.md, research-*). A slice
	// field, so no desc tag (the /config-set registry only handles scalars).
	EvergreenPatterns []string `toml:"evergreen_patterns"  desc:"Glob patterns marking memory files that are always kept in context (never aged out)"`
	// DailyDigest (#2827): put the headings of today's and yesterday's
	// memory/YYYY-MM-DD.md at the end of a user chat session's system prompt,
	// snapshotted at session start. On by default (Dick 2026-11-03: "Set the digest on by default"); an agent opts out.
	DailyDigest *bool `toml:"daily_digest" default:"true" hot:"session" desc:"At the start of each chat session with a person (not spawns, branches, background or batch sessions), add the section headings of today's and yesterday's daily memory files (memory/YYYY-MM-DD.md) to the end of the system prompt. Fixed for the session; a new session or a compaction takes a fresh copy"`
}

type HTTPConfig struct {
	Port                    int    `toml:"port" default:"18791" desc:"TCP port the foci HTTP server listens on" min:"1" max:"65535"`
	Bind                    string `toml:"bind" default:"127.0.0.1" desc:"Network address the HTTP server binds to; 127.0.0.1 only accepts local connections, 0.0.0.0 accepts connections from other machines"`
	GracefulShutdownTimeout string `toml:"graceful_shutdown_timeout" default:"30s" desc:"How long to wait for in-flight HTTP requests before forcing shutdown (default 30s)" type:"duration"`
	WSEnabled               bool   `toml:"ws_enabled" desc:"Enable the /voice WebSocket endpoint for real-time speech (default false)"`
	SocketPath              string `toml:"socket_path" desc:"Unix socket path for same-user authentication (default: auto-resolved to data dir)"`
}

type LoggingConfig struct {
	Level           string `toml:"level"      default:"INFO" hot:"immediate" desc:"Minimum severity written to the log file: DEBUG is most verbose, ERROR is least; each level also includes all levels above it" choices:"DEBUG,INFO,WARN,ERROR"`
	EventFile       string `toml:"event_file" default:"logs/foci.log" desc:"Path to the main foci event log file"`
	APIFile         string `toml:"api_file"   default:"logs/api.jsonl" desc:"Path to the API call log (JSONL format)"`
	APIDB           string `toml:"api_db" default:"api.db" desc:"SQLite database for durable API call history across restarts (relative to data_dir)"`
	APIShadowDB     string `toml:"api_shadow_db" desc:"Scratch SQLite cost ledger a backend's new cost adapter books into beside the live one while it is verified (relative to data_dir); empty disables. Operator verification only"`
	ConversationLog *bool  `toml:"conversation_log" default:"true" desc:"Log each agent's conversation turns to disk; turn this off to avoid persisting conversation content"`

	FullPayload bool   `toml:"full_payload"                         desc:"Write the complete raw request and response sent to the model API to logs/api-payload.jsonl, useful for debugging"` // write full API payloads to api-payload.jsonl
	PayloadFile string `toml:"payload_file"             default:"logs/api-payload.jsonl" desc:"Path for the full API payload log when full_payload is enabled"`

	WarningWindowDuration             string `toml:"warning_window_duration"              default:"5m"  hot:"event" desc:"Time window used to group and rate-limit repeated warnings so identical ones are not injected into the agent repeatedly" type:"duration"` // time window for warning dedup (default "5m")
	WarningProactiveActiveInterval    string `toml:"warning_proactive_active_interval"    default:"5m"  desc:"Minimum time between unprompted warning notifications sent while you have been recently active" type:"duration"`                                      // min interval between proactive warning turns when user is active (default "5m")
	WarningProactiveInactiveInterval  string `toml:"warning_proactive_inactive_interval"  default:"1h"  desc:"Minimum time between unprompted warning notifications sent while you have not been recently active" type:"duration"`                                  // min interval when user is inactive (default "1h")
	WarningProactiveActivityThreshold string `toml:"warning_proactive_activity_threshold" default:"10m" desc:"How recently you must have sent a message to count as active for the proactive warning intervals above" type:"duration"`                              // user is "active" if last message within this window (default "10m")

	LogRotation         *bool  `toml:"log_rotation"            default:"true" desc:"Automatically rotate and gzip-archive log files instead of letting them grow forever"`                                                        // enable built-in log rotation (default true)
	RotationPeriod      string `toml:"rotation_period"        default:"24h"   desc:"How often the log rotation check runs, archiving old log content" type:"duration"`                                                            // how often to rotate (default "24h")
	RetentionPeriod     string `toml:"retention_period"       default:"48h"   desc:"How long log lines stay in the live log file before being archived; older lines are moved into gzip files under archive_dir" type:"duration"` // keep lines newer than this (default "48h")
	RotationMaxLineSize string `toml:"rotation_max_line_size" default:"64MB"  desc:"Largest single log line the rotator can read; a longer line is skipped instead of crashing the rotation process"`                             // max line size for scanner buffer (default "64MB")
	ArchiveDir          string `toml:"archive_dir" desc:"Directory for gzip-archived log files (default: log_dir/archive/)"`
	LogFileMode         string `toml:"log_file_mode"          default:"0600"  desc:"Unix file permissions (octal, e.g. 0600) applied to log files"` // octal file permissions for log files (default "0600")
}

// TTSConfig describes a text-to-speech provider entry.
// Multiple entries are supported via [[tts]]. A speech request tries them by
// Priority, highest first (TTSOrder, #2974).
type TTSConfig struct {
	ID             string            `toml:"id"`              // lookup key for agent overrides
	Format         string            `toml:"format"`          // "openai", "google" or "edge-tts"
	Endpoint       string            `toml:"endpoint"`        // API URL (ignored for edge-tts)
	Model          string            `toml:"model"`           // model name (ignored for edge-tts)
	Voice          string            `toml:"voice"`           // voice name (format-specific)
	Rate           float64           `toml:"rate"`            // speed multiplier: 1.0 = normal, 0 = omit
	Secret         string            `toml:"secret"`          // secret name in secrets.toml (optional, fallback: hostname)
	Command        string            `toml:"command"`         // binary for edge-tts (default: "edge-tts")
	ResponseFormat string            `toml:"response_format"` // audio format: "mp3", "wav", etc. (default: "wav")
	Replacements   map[string]string `toml:"replacements"`    // word replacements applied before synthesis (e.g. "foci" = "foki")
	// Priority orders the voices: a speech request tries the highest first, and
	// on a skip or a failure goes straight to the next (#2974). Equal priorities
	// keep config order. Unset is 0; a negative value is allowed.
	Priority int `toml:"priority"`
	// Fallback is no longer read (#2974): the voices are tried by Priority. The
	// key is still accepted, so a config that sets it still loads (a removed
	// key would fail check-config and abort a deploy); validateTTSFallback
	// warns at load that it does nothing.
	Fallback *string `toml:"fallback"`
	// MaxChars is the longest text this voice takes, in characters, counted on the
	// text it would receive. A longer text skips the voice with no provider call.
	// 0 or unset means no limit.
	MaxChars int `toml:"max_chars"`
	// LocalSpeedControl makes foci apply the speech rate itself, for a voice
	// whose endpoint ignores the speed it is sent (Groq Orpheus, #2937). foci
	// then omits speed from the request and time-stretches the returned WAV,
	// keeping pitch. Unset: the endpoint gets the speed, the rule (#2940).
	// openai format with a wav response only.
	LocalSpeedControl bool `toml:"local_speed_control"`
}

// GoogleTTSEncodings maps a google-format [[tts]] response_format to Google
// Text-to-Speech's audioEncoding (#2921). "" is MP3: about a tenth the size of
// LINEAR16, which matters for a long clip. LINEAR16 comes back as a WAV file.
var GoogleTTSEncodings = map[string]string{
	"":         "MP3",
	"mp3":      "MP3",
	"wav":      "LINEAR16",
	"linear16": "LINEAR16",
	"ogg":      "OGG_OPUS",
	"opus":     "OGG_OPUS",
	"ogg_opus": "OGG_OPUS",
}

// STTConfig describes a speech-to-text provider entry.
// Multiple entries are supported via [[stt]]; first entry is the default.
type STTConfig struct {
	ID           string            `toml:"id"`           // lookup key for agent overrides
	Format       string            `toml:"format"`       // "openai" (batch) or "deepgram-flux" (streaming, #3018)
	Endpoint     string            `toml:"endpoint"`     // API URL
	Model        string            `toml:"model"`        // model name
	Secret       string            `toml:"secret"`       // secret name in secrets.toml (optional, fallback: hostname)
	Replacements map[string]string `toml:"replacements"` // word replacements applied after transcription (e.g. "foki" = "foci")
}

// STTFormatDeepgramFlux is the [[stt]] format of a Deepgram Flux entry: a
// streaming provider for the app's hands-free voice input (#3018). Endpoint
// and model may be left empty (Flux's own wss URL and flux-general-en); the
// key is secret, or deepgram.api_key by the hostname convention.
const STTFormatDeepgramFlux = "deepgram-flux"

// STTFluxDefaultEndpoint is the Flux endpoint a deepgram-flux entry with no
// endpoint uses.
const STTFluxDefaultEndpoint = "wss://api.deepgram.com/v2/listen"

// Streaming reports whether the entry is a streaming provider. A streaming
// entry never transcribes an uploaded recording: it is not a batch provider
// and is never the batch default.
func (e STTConfig) Streaming() bool { return e.Format == STTFormatDeepgramFlux }

// SecretEndpoint is the endpoint the hostname secret convention reads: the
// entry's own, or Flux's default for a deepgram-flux entry that leaves it
// empty.
func (e STTConfig) SecretEndpoint() string {
	if e.Endpoint == "" && e.Format == STTFormatDeepgramFlux {
		return STTFluxDefaultEndpoint
	}
	return e.Endpoint
}

// BitwardenConfig says where the user's Bitwarden vault is (#3570). The login
// itself is not configuration: the user enters it in the app (/bitwarden setup)
// and only the helper process keeps it.
type BitwardenConfig struct {
	ServerURL string `toml:"server_url" hot:"immediate" desc:"Address of your Bitwarden or Vaultwarden server, https:// included. /bitwarden setup logs in to it; a change needs a new setup"`
}

// PermissionsConfig controls foci-level auto-approval of delegated backend
// permission requests. Rules from global [permissions] and per-agent
// [[agents]].permissions are combined (union) — both sets apply.
// All fields are pointer/slice types for Merge-based resolution.
type PermissionsConfig struct {
	AutoApprove                []string `toml:"auto_approve"  desc:"Tool-call patterns auto-approved without prompting, e.g. \"Bash:git *\". Composable with && || ; per entry"`                                                                       // glob patterns (e.g. "Bash:git *") to auto-approve without prompting
	AutoApproveCommonReadonly  *bool    `toml:"auto_approve_common_readonly"  default:"true"  desc:"Automatically approve a built-in list of safe, read-only tools and shell commands (ls, cat, git status, etc) without prompting"`                   // enable built-in read-only tool/command allowlist
	AutoApproveCommonSafeWrite *bool    `toml:"auto_approve_common_safe_write" default:"false" desc:"Automatically approve a built-in list of commonly-safe but side-effecting commands like curl, wget, mkdir and touch; not restricted to any path"` // enable built-in safe-write allowlist (default false — not path-scoped)
	// PromptTTL is how long an unanswered interactive prompt (permission
	// request, AskUserQuestion) stays live before it auto-expires. On expiry
	// the prompt is resolved as a denial/cancel so the waiting backend doesn't
	// orphan, and its message is edited to show it expired. The effective TTL
	// is capped at the delegated-backend idle timeout — min(prompt_ttl,
	// idle_timeout) — since a prompt can't outlive the backend that's waiting
	// on it (the idle reaper clears it). Parsed via time.ParseDuration.
	PromptTTL string `toml:"prompt_ttl" default:"24h" scope:"global" desc:"How long a permission request or question can sit unanswered before it is automatically denied so the agent is not stuck waiting"`
	// SubstitutabilityCheck controls execguard's veto of auto-approve rules
	// whose executable foci could replace (see execguard.Resolve). "auto"
	// turns it off when foci can replace its own binary — a single-user
	// install, where the agent could rewrite the allowlist anyway.
	SubstitutabilityCheck *string `toml:"substitutability_check" default:"auto" scope:"global" choices:"auto,on,off" desc:"Whether auto-approved commands stop auto-approving when foci could replace their program file: auto turns this off when foci can replace its own program (agents run as you, as on a Mac), on always checks, off never checks"`
}

// AutoApproveCommonReadonlyEnabled returns the resolved value (default: true).
func (p PermissionsConfig) AutoApproveCommonReadonlyEnabled() bool {
	if p.AutoApproveCommonReadonly != nil {
		return *p.AutoApproveCommonReadonly
	}
	return true
}

// AutoApproveCommonSafeWriteEnabled returns the resolved value (default: false).
func (p PermissionsConfig) AutoApproveCommonSafeWriteEnabled() bool {
	if p.AutoApproveCommonSafeWrite != nil {
		return *p.AutoApproveCommonSafeWrite
	}
	return false
}

type EnvironmentConfig struct {
	Enabled  *bool   `toml:"enabled"    default:"true"         hot:"session" desc:"Include an Environment section in the agent's system prompt describing the platform, active tools and docs it has access to"`                // inject environment block as first system block (default true)
	DocsPath *string `toml:"docs_path"  default:"shared/docs"  hot:"session" desc:"Directory of platform documentation the agent can reference, listed in the Environment block; relative paths resolve against your home dir"` // path to platform docs directory; relative paths resolve against $HOME
}

type SkillsConfig struct {
	Dir string `toml:"dir" desc:"Directory containing shared skills (default: $home/shared/skills/)"`
	// ExtraDirs are loaded IN ADDITION to the shared and per-agent dirs, for
	// every agent (#2657). Load order: shared, these, the agent's own
	// [agents.skills] extra_dirs, the per-agent dir; a later dir wins a name
	// clash (WARN). Paths: ~ is $HOME, relative is against foci's install
	// root (ResolveAllPaths). A missing dir is a WARN, not a startup failure.
	ExtraDirs []string `toml:"extra_dirs" hot:"session" desc:"Additional skill directories loaded for every agent, after the shared dir and before each agent's own; on a name clash the later directory wins. An entry may also be one skill folder (SKILL.md at its root). ~ is your home dir; relative paths resolve against the foci home dir"`
}

// AgentSkillsConfig is [agents.skills]: per-agent additions to [skills].
// ExtraDirs ADD to the global [skills] extra_dirs (after them), never replace.
type AgentSkillsConfig struct {
	ExtraDirs []string `toml:"extra_dirs" hot:"session" desc:"Additional skill directories for this agent only, loaded after the global extra_dirs and before the agent's own skills dir; on a name clash the later directory wins"`
}

type ResourcesConfig struct {
	MemoryGuardEnabled        *bool    `toml:"memory_guard_enabled"        default:"true" hot:"immediate" scope:"global" desc:"Watch system RAM use and warn or kill runaway processes when memory runs critically low"`
	MemoryGuardInterval       string   `toml:"memory_guard_interval"       default:"60s"  hot:"immediate" scope:"global" desc:"How often the memory guard checks RAM usage, as a duration like 60s. 0 turns the guard off" type:"duration"`
	MemoryWarnPercent         *int     `toml:"memory_warn_percent"         default:"25"   hot:"immediate" scope:"global" desc:"RAM usage, as a percent of total system memory, above which the memory guard starts warning (if memory pressure is also high)"`
	MemoryKillPercent         *int     `toml:"memory_kill_percent"         default:"40"   hot:"immediate" scope:"global" desc:"RAM usage, as a percent of total system memory, above which the memory guard may kill the largest process (if memory pressure is also high, for memory_kill_after, and the process is at least memory_kill_min_percent)"`
	MemoryKillAfter           string   `toml:"memory_kill_after"           default:"60s"  hot:"immediate" scope:"global" desc:"How long RAM usage and memory pressure must both stay above their thresholds before the memory guard kills a process, as a duration like 60s. 0 kills at the first reading" type:"duration"`
	MemoryKillMinPercent      *int     `toml:"memory_kill_min_percent"     default:"10"   hot:"immediate" scope:"global" desc:"Smallest process the memory guard kills, as a percent of total system memory, swapped and compressed memory included. When no process is this large it warns instead"`
	MemoryPressureThreshold   *float64 `toml:"memory_pressure_threshold"   default:"10"   hot:"immediate" scope:"global" desc:"Memory pressure that must also be reached before the warn or kill percent thresholds take effect: the PSI avg10 value on Linux; on macOS normal counts as 0, warning as 5 and critical as 100"`
	GoroutineMonitorEnabled   *bool    `toml:"goroutine_monitor_enabled"   default:"false" hot:"immediate" scope:"global" desc:"Log a warning when the running goroutine count goes above a threshold, as a possible leak indicator. Off by default"` // enable goroutine count warnings (default false, #2649)
	GoroutineMonitorInterval  string   `toml:"goroutine_monitor_interval"  default:"60s"  desc:"How often to check the running goroutine count for possible leaks, as a duration like 60s" type:"duration"`                                           // goroutine count check interval (default "60s")
	GoroutineMonitorThreshold int      `toml:"goroutine_monitor_threshold"                desc:"Log a warning if the goroutine count exceeds this. 0 auto-calculates a threshold from the number of agents and telegram bots configured"`             // warn when goroutine count exceeds this (0 = auto: 30 + 25×agents + 5×telegram_bots)
}

// BrowserConfig holds configuration for the browser automation tool.
// All fields are pointer types for Merge-based resolution (per-agent → global).
// TOML: [browser] globally, [[agents]].browser per-agent.
type BrowserConfig struct {
	Enabled        *bool    `toml:"enabled"         default:"true" desc:"Enable the browser automation tool, letting the agent open and control a Chrome browser"`                                                                                                                                        // enable browser tool
	Headless       *bool    `toml:"headless"                       desc:"Leave empty: on Linux the browser has a window on a virtual screen that nobody sees (needs Xvfb), and on macOS it is headless. True: always headless, which some sites refuse. False: a window on your own screen, to watch it"` // run headless
	TimeoutSec     *int     `toml:"timeout_sec"     default:"30"   desc:"Seconds to wait for a browser page operation, like a click or navigation, before it times out"`                                                                                                                                  // page operation timeout in seconds
	ExecutablePath *string  `toml:"executable_path"                desc:"Path to the Chrome binary to launch. Leave empty to use a Chromium foci downloads, which cannot play H.264 or AAC video; set Chrome or Chrome for Testing to play it"`                                                           // Chrome executable path (empty = go-rod's pinned Chromium, downloaded if absent)
	DOMStableSec   *float64 `toml:"dom_stable_sec"  default:"1"    desc:"Seconds between page snapshots when waiting for a webpage to stop changing before treating it as loaded"`                                                                                                                        // DOM stability wait interval in seconds
	Logins         *bool    `toml:"logins"          default:"false" hot:"immediate" desc:"Let the agent log in, sign up and pay on websites with your Bitwarden vault (/bitwarden setup). You approve each saved login and each card in the foci app; the agent never sees a password or a card number"`
	// LoginApprovalTimeout is how long an approval for Logins waits.
	LoginApprovalTimeout *string  `toml:"login_approval_timeout" default:"30m" hot:"immediate" type:"duration" desc:"How long a login approval in the foci app waits for your answer, as a duration like 30m"`
	DOMStableDiff        *float64 `toml:"dom_stable_diff" default:"0.2"  desc:"How much a page may differ between snapshots, as a fraction from 0 to 1, and still count as stable"` // DOM stability diff threshold
}

// DepthConfig holds configuration for depth mode (#2588): the experimental
// foci_depth_* tools that fan a conversation out into leaf branches whose
// chats surface one at a time inside the root's app conversation (#2605).
type DepthConfig struct {
	Enabled *bool `toml:"enabled" default:"false" hot:"turn" desc:"Give the agent the depth-mode tools (foci_depth_fanout and friends), which fan an app conversation out into leaf branches that you work through one at a time inside it. Needs the app platform and a backend that can branch"`
}

// JITMemoryConfig is just-in-time memory search (#3175): on each chat message
// (the user's, and the agent's on a backend that steers mid-turn) foci searches
// the agent's memory, a judge picks among the hits, and the relevant
// ones are given to the agent. Global: [jit_memory]; per agent:
// [agents.jit_memory]. Every key applies at the next message.
type JITMemoryConfig struct {
	Enabled           *bool   `toml:"enabled"            default:"false" hot:"turn" desc:"Search the agent's memory on each chat message and give the agent the notes a fast model or a fork of the session judges relevant: attached to a user message, or sent to the agent after one of its own messages (only on a backend that can take a message mid-turn). Invisible to the user. Every run is logged to jit_memory.db"`
	SkipChars         *int    `toml:"skip_chars"         default:"10"    hot:"turn" min:"0" desc:"A message shorter than this many characters is not searched (default 10)"`
	ContextChars      *int    `toml:"context_chars"      default:"80"    hot:"turn" min:"0" desc:"A message shorter than this many characters is searched with the messages before it (context_messages of them, from both sides) as context (default 80)"`
	ContextMessages   *int    `toml:"context_messages"   default:"4"     hot:"turn" min:"0" desc:"How many earlier messages a short message is searched with (default 4)"`
	TopN              *int    `toml:"top_n"              default:"5"     hot:"turn" min:"1" desc:"How many hits of each query go to the judge (default 5)"`
	Wait              *string `toml:"wait"               default:"3s"    hot:"turn" type:"duration" desc:"How long a user message waits for the result before it goes to the agent alone; a later result is sent to the agent as for its own messages (default 3s)"`
	RunTimeout        *string `toml:"run_timeout"        default:"60s"   hot:"turn" type:"duration" desc:"The longest one run may take: query model call, searches, judge model call, and any time a call waits behind others on the endpoint (default 60s). A run past it is cut and gives no notes. Raise it for a slow endpoint, e.g. a local model; separate from wait, which only decides whether a user message waits for the result"`
	DedupeCompactions *int    `toml:"dedupe_compactions" default:"3"     hot:"turn" min:"0" desc:"A memory section already sent to the judge in a session is not sent again until this many compactions of the session have passed (default 3). Also the own-material window of the memory search, JIT and memory_search alike: conversation rows and notes of the asking session and its branches newer than its Nth-last compaction are left out (0 = none left out)"`
	InjectMaxChars    *int    `toml:"inject_max_chars"   default:"3000"  hot:"turn" min:"200" desc:"The most characters one message's injected notes carry (default 3000). Not applied to a fork judge's picks"`
	SectionMaxChars   *int    `toml:"section_max_chars"  default:"1200"  hot:"turn" min:"100" desc:"The most characters of the section around one hit, as the judge sees it and as it is injected (default 1200)"`
	QueryStrategy     *string `toml:"query_strategy"     default:"both"  hot:"turn" choices:"raw,model,both" desc:"What is searched: raw (the message itself), model (1 to 3 keyword queries the query model writes) or both, hits merged (default both)"`
	QueryModel        *string `toml:"query_model"                        hot:"turn" desc:"Model that writes the search queries (default: the [groups] fast model, powerful when fast is unset, on that model's own endpoint). A [models] key uses that entry's endpoint; any other name is sent as written to the fast model's endpoint. The platforms.app.pin_summary_* keys do not affect it"`
	JudgeModel        *string `toml:"judge_model"                        hot:"turn" desc:"Model that judges which hits are relevant (default: the [groups] fast model, powerful when fast is unset, on that model's own endpoint). A [models] key uses that entry's endpoint; any other name is sent as written to the fast model's endpoint. The platforms.app.pin_summary_* keys do not affect it"`
	// The judge call's own settings (#3304): a reasoning model as judge
	// needs reasoning control and a larger answer cap. Unset = the call
	// every fast call gets (reasoning_effort none, 40 tokens, the model's
	// own provider order with fallbacks).
	JudgeReasoningEffort *string `toml:"judge_reasoning_effort"            hot:"turn" choices:"off,none,minimal,low,medium,high,xhigh,max" desc:"Reasoning effort of the judge call. On OpenRouter it is sent as reasoning.effort (off sends reasoning.enabled = false); on another endpoint as reasoning_effort (off sends none). Unset: reasoning_effort none, as for every fast summary call"`
	JudgeMaxTokens       *int    `toml:"judge_max_tokens"   default:"40"   hot:"turn" min:"1" desc:"The judge's answer cap in tokens, reasoning included (default 40; a reasoning judge needs far more, e.g. 2000)"`
	JudgeProvider        *string `toml:"judge_provider"                     hot:"turn" desc:"OpenRouter provider(s) the judge call is sent to, comma-separated, or any to let OpenRouter choose (default: the provider order of the model's [models] entry, else none). Sent only when the endpoint is OpenRouter"`
	JudgeAllowFallbacks  *bool   `toml:"judge_allow_fallbacks" default:"true" hot:"turn" desc:"Let OpenRouter send the judge call to other providers when judge_provider's fail (default true; false pins the call to them)"`
	// #3335: an agent with a wiki source offers JIT the wiki, the dated
	// memory files of this many days, and conversation history.
	// #3402: who judges the candidates. fork = an ephemeral fork of the
	// session itself (it sees the conversation), external = the fast model.
	JudgeMode       *string `toml:"judge_mode"        hot:"turn" choices:"fork,external" desc:"Who judges which hits are useful: fork (an ephemeral fork of the session judges its own candidates; it sees the whole conversation, runs no tool and is stopped and deleted as soon as it answers) or external (judge_model, which sees only the message). Unset: fork on a backend that can fork a session and block its tools (Claude Code), external otherwise"`
	CheapJudgeFirst *string `toml:"cheap_judge_first" default:"auto" hot:"turn" choices:"true,false,auto" desc:"In fork mode, run the external judge (judge_model) first and give the fork only the notes it picks; its none means no fork at all. auto: true if and only if the external judge can be called: its model (judge_model, else the [groups] fast model) resolves, the endpoint is known and speaks the OpenAI chat format, and its key is set (default auto)"`
	ForkScope       *string `toml:"fork_scope"        default:"all" hot:"turn" choices:"all,new_turn" desc:"In fork mode, which results the fork judges: all, or new_turn (only an agent-message result found while no turn runs, which would start a turn of its own; the others, which fold into a running turn, are judged by the external judge alone) (default all)"`
	RecentDatedDays *int    `toml:"recent_dated_days" default:"2" hot:"turn" min:"1" desc:"For an agent with a wiki memory source (kind = \"wiki\"): how many days of dated memory files (YYYY-MM-DD*.md, today counted) JIT memory searches besides the wiki and conversation history; its older dated files and other memory files are left out of JIT (memory_search still searches them). Default 2: today and yesterday"`
}

// VoiceCallConfig is live voice calls (#3465): the app streams the caller's
// microphone to foci, and a realtime speech-to-speech model (Fish Audio's
// Realtime1-Mini) is the agent in the call; it runs a few quick tools itself
// and hands slower work to the chat's normal agent. Calls are available when
// the realtime service's key is in secrets.toml. Global: [voice_call]; per
// agent: [agents.voice_call]. Every key applies from the next call.
type VoiceCallConfig struct {
	Endpoint        *string `toml:"endpoint"         default:"wss://api.fish.audio/v1/realtime" hot:"event" desc:"Live voice calls: the realtime service's WebSocket address (Fish Audio Realtime). Applies from the next call"`
	Model           *string `toml:"model"            default:"realtime-1-mini" hot:"event" desc:"Live voice calls: the realtime model that is the agent in the call. Applies from the next call"`
	Secret          *string `toml:"secret"           hot:"event" desc:"Live voice calls: the name of the realtime service's API key in secrets.toml. Unset: the key named after the endpoint's host (fish.api_key for api.fish.audio). Calls are offered only when the key is present. Applies from the next call"`
	Voice           *string `toml:"voice"            hot:"event" desc:"Live voice calls: the voice the agent speaks with, a Fish Audio voice id (32 hex characters). Unset: the service's default voice. Applies from the next call"`
	Instructions    *string `toml:"instructions"     hot:"event" desc:"Live voice calls: a file with the voice instructions, added after the agent's character files. Unset: voice-call.md from the prompts folders, else the built-in instructions; none for no voice instructions. Applies from the next call"`
	SilenceTimeout  *string `toml:"silence_timeout"  default:"5m" hot:"event" type:"duration" desc:"Live voice calls: hang up after this long with no speech from you. Applies from the next call"`
	ShellWait       *string `toml:"shell_wait"       default:"5s" hot:"event" type:"duration" desc:"Live voice calls: how long a shell command the voice agent runs may take before it moves to the background; its result is then spoken when it ends. Applies from the next call"`
	ShellTimeout    *string `toml:"shell_timeout"    default:"10m" hot:"event" type:"duration" desc:"Live voice calls: the longest a shell command the voice agent runs may take before it is stopped. Applies from the next call"`
	MaxToolCalls    *int    `toml:"max_tool_calls"   default:"3" hot:"event" min:"1" desc:"Live voice calls: the most tool calls the voice agent may make for one thing you say (handing a task off is not counted); past it, it must answer or hand off. Applies from the next call"`
	ContextMessages *int    `toml:"context_messages" default:"20" hot:"event" min:"0" desc:"Live voice calls: how many of the chat's latest messages the voice agent is given when a call starts, earlier calls included. Applies from the next call"`
	MaxResultChars  *int    `toml:"max_result_chars" default:"6000" hot:"event" min:"200" desc:"Live voice calls: the most characters of a tool result, a handed-off task's reply or the start-of-call chat messages given to the voice agent. Applies from the next call"`
	TranscriptHold  *string `toml:"transcript_hold"  default:"4s" hot:"event" type:"duration" desc:"Live voice calls: the longest the voice agent's line waits for the transcript of what you said before it, so the chat shows the two in speaking order; past it the agent's line is written first. Applies from the next call"`
	JIT             *bool   `toml:"jit"              default:"true" hot:"event" desc:"Live voice calls: run JIT memory on the call's lines when [jit_memory] is on for the agent; false keeps JIT memory out of calls only. Applies from the next call"`

	// Fish Realtime session settings (https://docs.fish.audio/api-reference/endpoint/websocket/realtime.md,
	// "Session configuration"). Unset: not sent, the service's default.
	Eagerness             *string `toml:"eagerness"              hot:"event" choices:"auto,low,medium,high" desc:"Live voice calls: how soon the agent answers when you stop talking. low waits longer, so a pause mid-thought does not end your turn; auto, medium and high answer as soon as the model decides you have finished. Unset: the service's default (auto). Applies from the next call"`
	Thinking              *bool   `toml:"thinking"               hot:"event" desc:"Live voice calls: whether the voice model thinks before it answers (Fish fish.thinking). Fish strongly advises keeping it on: the model starts thinking before you finish, so it adds little delay. Unset: the service's default (on). Applies from the next call"`
	Language              *string `toml:"language"               hot:"event" desc:"Live voice calls: the language the agent speaks, a BCP-47 tag such as en, en-GB or el (Fish fish.language). Unset: the service's default, auto (detected per sentence). Applies from the next call"`
	TranscriptionLanguage *string `toml:"transcription_language" hot:"event" desc:"Live voice calls: the language of your words for their transcript in the chat, a two-letter ISO 639-1 code such as en or el. Unset: detected. Applies from the next call"`
	AudioLeadMs           *int    `toml:"audio_lead_ms"          hot:"event" min:"0" max:"500" desc:"Live voice calls: how many milliseconds ahead of its play time the service sends each piece of the agent's audio, 0 to 500 (Fish fish.audio_lead_ms). More absorbs network jitter; it does not delay the answer. Unset: the service's default (100). Applies from the next call"`
	NoBackchannel         *bool   `toml:"no_backchannel"         hot:"event" desc:"Live voice calls: true turns off the conversational backchannel style of the agent's English speech and uses standard speech synthesis (Fish fish.no_backchannel). Unset: the service's default (false). Applies from the next call"`
}

type ToolsConfig struct {
	SummaryConfig // global summary/tool-result defaults (resolved via Merge with per-agent)
	ToolConfig    // global tool behavioral defaults (resolved via Merge with per-agent)

	TempDir                 string   `toml:"temp_dir"                   default:"/var/tmp/foci/tool-results" desc:"Where to write large tool result files (default /var/tmp/foci/tool-results: survives a reboot; foci removes files it wrote here after 14 days)"`
	TmuxCols                int      `toml:"tmux_cols"                  default:"300"       desc:"Number of columns for the tmux terminal window created for running shell commands"`    // tmux window columns on start (default 300)
	TmuxRows                int      `toml:"tmux_rows"                  default:"30"        desc:"Number of rows for the tmux terminal window created for running shell commands"`       // tmux window rows on start (default 30)
	ExecDefaultTimeout      int      `toml:"exec_default_timeout"       default:"30"        desc:"Default number of seconds a shell command may run before it is timed out"`             // default timeout for exec commands in seconds (default 30)
	ToolCallPreviewChars    int      `toml:"tool_call_preview_chars"    default:"450"       desc:"Maximum characters of a tool call's parameters shown in the Telegram preview message"` // max chars for tool call param preview in Telegram (default 450)
	UserCommandTimeout      string   `toml:"user_command_timeout"       default:"15m" hot:"event" type:"duration" desc:"How long a shell command the user runs from chat (a \"!\" message or a code block's run button) may run before it is stopped, on every backend. A Go duration such as 15m or 2h; must be positive. Applies to the next command"`
	MaxSpawnDepth           int      `toml:"max_spawn_depth"            default:"2" hot:"immediate" min:"1" desc:"How deep spawns may nest, for every spawn mode, backend and agent: a chat is depth 0, its spawn depth 1, that spawn's spawn depth 2. A session may start a spawn only if the new spawn's depth is at most this, and a session that may not is not given the spawn tools. A foreground (direct) spawn starts no spawn at any depth. Depth-mode fan-out trees are not counted. A value below 1 counts as 1. Applies to the next spawn call and the next session start"`
	TmuxMemoryCheckInterval string   `toml:"tmux_memory_check_interval" default:"5m" desc:"How often to check tmux RSS for memory limits (default 5m, 0 disables)" type:"duration"`
	TmuxMemoryWarn          string   `toml:"tmux_memory_warn"           default:"10%" desc:"RSS threshold to warn about tmux memory use (percentage of RAM or absolute like 2gb; default 10%)"`
	TmuxMemoryCritical      string   `toml:"tmux_memory_critical"       default:"20%" desc:"RSS threshold for critical tmux memory warning (default 20%)"`
	TmuxMemoryKill          string   `toml:"tmux_memory_kill"           default:"30%" desc:"RSS threshold to kill the tmux process (default 30%)"`
	WebSearchMaxUses        int      `toml:"web_search_max_uses" desc:"Maximum web searches per API call (0 = unlimited)"`
	WebSearchAllowedDomains []string `toml:"web_search_allowed_domains"  desc:"If set, web search results are restricted to these domains (mutually exclusive with the blocked list)"` // domain whitelist (mutually exclusive with blocked)
	WebSearchBlockedDomains []string `toml:"web_search_blocked_domains"  desc:"Domains excluded from web search results (mutually exclusive with the allowed list)"`                   // domain blacklist
	WebFetchMaxUses         int      `toml:"web_fetch_max_uses" desc:"Maximum web fetches per API call (0 = unlimited)"`
	WebFetchAllowedDomains  []string `toml:"web_fetch_allowed_domains"  desc:"If set, web fetch is restricted to these domains (mutually exclusive with the blocked list)"` // domain whitelist
	WebFetchBlockedDomains  []string `toml:"web_fetch_blocked_domains"  desc:"Domains excluded from web fetch (mutually exclusive with the allowed list)"`                  // domain blacklist
}

type MessageTransform struct {
	Find    string `toml:"find"`    // regex pattern to match
	Replace string `toml:"replace"` // replacement string (supports $1, $2, etc.)
}

type BlockedPath struct {
	Path   string `toml:"path"`   // directory or file prefix to block
	Rebuke string `toml:"rebuke"` // message returned when write/edit is attempted
}

type CommandConfig struct {
	Name        string `toml:"name"`
	Description string `toml:"description"`
	Script      string `toml:"script"`
	Timeout     int    `toml:"timeout"` // seconds, default 10
}

// EndpointConfig describes a model API endpoint.
type EndpointConfig struct {
	// Single-format endpoints:
	Format string `toml:"format"` // "anthropic", "openai", or "gemini"
	URL    string `toml:"url"`    // base URL (empty = SDK/library default)

	// Multi-format endpoints (overrides Format+URL when set):
	AnthropicURL string `toml:"anthropic_url"`
	OpenAIURL    string `toml:"openai_url"`
	GeminiURL    string `toml:"gemini_url"`

	// Shared:
	APIKey      string `toml:"api_key"`      // secret name in secrets store (e.g. "openrouter.api_key")
	HTTPTimeout string `toml:"http_timeout"` // Go duration (default "120s")

	// InstructionRole is the OpenAI-format message role that carries the
	// composed system prompt: "developer" (default) or "system". An endpoint
	// capability: some OpenAI-compatible servers (Ollama's Qwen renderer)
	// silently drop the "developer" role, so the model runs with no system
	// prompt and the call still succeeds (#2987). Ignored by the anthropic
	// and gemini formats.
	InstructionRole string `toml:"instruction_role"`

	// MaxInFlight opts a local model server into priority dispatch (#3019,
	// internal/epdispatch): at most this many of foci's calls to the endpoint
	// run at once, and the rest wait in foci in priority order. 0 (the
	// default) = not dispatched: no cap, no priority, no holds. Ignored for
	// OpenRouter. Set it to the server's parallel slots
	// (OLLAMA_NUM_PARALLEL), which Ollama does not report over its API.
	MaxInFlight int `toml:"max_in_flight"`

	// ZeroCost marks every model on this endpoint as free (#3035): a local
	// model server, which bills nothing. Its calls are booked at $0 in the
	// cost ledger (rate group modelinfo.ZeroCostRateModel), not as unpriced,
	// and the no-pricing warning and invModelNotInTable do not fire for
	// them. Applies to the direct-API calls foci itself sends to the
	// endpoint; the delegated backends do not use [endpoints].
	ZeroCost bool `toml:"zero_cost"`

	// Keepalive is the endpoint's keepalive switch (#3020), a
	// [endpoints.<name>.keepalive] sub-table (or a "keepalive.enabled" key
	// in [endpoints.<name>]). Its one key has the same name as the
	// agent/global [keepalive] enabled.
	Keepalive EndpointKeepaliveConfig `toml:"keepalive"`
}

// EndpointKeepaliveConfig is an endpoint's keepalive setting (#3020).
type EndpointKeepaliveConfig struct {
	// Enabled = false turns keepalive off for every session whose model
	// runs on this endpoint, whatever the agent and global [keepalive]
	// settings say (and whatever [models.*] enable_keepalive says): for a
	// local model server, which has no billed prompt cache to keep warm.
	// Unset or true = the agent/global settings decide; true does not turn
	// keepalive on.
	Enabled *bool `toml:"enabled"`
}

// KeepaliveOff reports whether the endpoint turns keepalive off (#3020):
// keepalive.enabled is set to false.
func (e EndpointConfig) KeepaliveOff() bool {
	return e.Keepalive.Enabled != nil && !*e.Keepalive.Enabled
}

// EndpointKeepaliveOff reports whether the named endpoint in endpoints turns
// keepalive off (#3020). An unknown or empty name does not.
func EndpointKeepaliveOff(endpoints map[string]EndpointConfig, name string) bool {
	if name == "" {
		return false
	}
	ep, ok := endpoints[name]
	return ok && ep.KeepaliveOff()
}

// Instruction roles accepted by EndpointConfig.InstructionRole.
const (
	InstructionRoleDeveloper = "developer"
	InstructionRoleSystem    = "system"
)

// EffectiveInstructionRole returns the endpoint's instruction role, with the
// empty value meaning the default ("developer").
func (e EndpointConfig) EffectiveInstructionRole() string {
	if e.InstructionRole == "" {
		return InstructionRoleDeveloper
	}
	return e.InstructionRole
}

// SupportsFormat reports whether this endpoint supports the given wire format.
func (e EndpointConfig) SupportsFormat(f string) bool {
	switch f {
	case "anthropic":
		return e.AnthropicURL != "" || e.Format == "anthropic"
	case "openai":
		return e.OpenAIURL != "" || e.Format == "openai"
	case "gemini":
		return e.GeminiURL != "" || e.Format == "gemini"
	}
	return false
}

// URLForFormat returns the base URL for the given wire format, or empty for SDK default.
func (e EndpointConfig) URLForFormat(f string) string {
	switch f {
	case "anthropic":
		if e.AnthropicURL != "" {
			return e.AnthropicURL
		}
	case "openai":
		if e.OpenAIURL != "" {
			return e.OpenAIURL
		}
	case "gemini":
		if e.GeminiURL != "" {
			return e.GeminiURL
		}
	}
	return e.URL
}

// KeepaliveConfig controls the cache keepalive timer.
// All fields are pointer types for Merge-based resolution (per-agent → global).
type KeepaliveConfig struct {
	Enabled          *bool   `toml:"enabled"                  hot:"event" desc:"Enable the keepalive timer, which sends periodic no-op prompts to keep the model provider's prompt cache warm"` // enable keepalive timer
	Interval         *string `toml:"interval" default:"55m"   hot:"event" desc:"How long since the prompt cache was last warmed before the keepalive timer fires again" type:"duration"`        // time since cache last warmed before firing
	Prompt           *string `toml:"prompt"                   hot:"event" desc:"Path to a custom keepalive prompt file. Leave unset for the built-in default, or set to none to disable it"`    // prompt file path (nil = embedded default, "none" = disabled, "default" = embedded)
	WarmOpenAppChats *bool   `toml:"warm_open_app_chats"      hot:"event" desc:"When true, keepalive warms every chat currently open in the app instead of just the main session, and every fanout leaf that has not reported yet, so their caches stay warm too"`
	MaxUserIdle      *string `toml:"max_user_idle" default:"96h" hot:"event" desc:"Only keep a session's cache warm if a human interacted with it within this window. Sessions idle longer than this are left to expire. For a fanout leaf the window starts no earlier than when the leaf was created. Set to 0 to disable the gate" type:"duration"`
	Timeout          *string `toml:"timeout" default:"2m"     hot:"event" desc:"Cancel a keepalive turn that has not completed this long after it starts. A healthy keepalive ends in seconds; one that hangs (for example on a rejected usage limit) is stopped so the session can be warmed again" type:"duration"`
	ForceInSession   *bool   `toml:"force_in_session"          hot:"event" desc:"Force keepalive to run in the existing session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for keepalive only"`
}

// ReflectionConfig controls the periodic reflection pass, which captures both
// factual memory (memory files) and procedural knowledge (autogenerated skills)
// from recent session activity. All fields are pointer types for Merge-based
// resolution (per-agent → global).
type ReflectionConfig struct {
	IntervalEnabled       *bool   `toml:"interval_enabled"       default:"true" hot:"event" desc:"Run a reflection pass on a timer to capture memories and skills from recent activity, alongside any other reflection triggers"`                                                                                                           // periodic reflection on timer
	Interval              *string `toml:"interval"               default:"1h"   hot:"event" desc:"The longest a session's activity waits for timer-triggered reflection: each session is reflected no later than this after its oldest unreflected activity, and earlier, just before keepalive would next warm its cache" type:"duration"` // per-session cap (#3315)
	IntervalPrompt        *string `toml:"interval_prompt"                       hot:"event" desc:"Path to a custom prompt for timer-triggered reflection. Leave unset for the built-in default, or set to none to disable this trigger"`                                                                                                    // prompt override (nil = embedded, "none" = disabled)
	SessionEndEnabled     *bool   `toml:"session_end_enabled"    default:"true" hot:"event" desc:"Run a reflection pass whenever a session is reset or reclaimed, to capture memories and skills before it ends"`                                                                                                                           // reflect on /reset and reclaim
	SessionEndPrompt      *string `toml:"session_end_prompt"                    hot:"event" desc:"Path to a custom prompt for session-end reflection. Leave unset for the built-in default, or set to none to disable this trigger"`                                                                                                        // prompt override (nil = embedded, "none" = disabled)
	CompactionEnabled     *bool   `toml:"compaction_enabled"     default:"true" hot:"event" desc:"Run a reflection pass right before a session is compacted, so memories and skills are captured before older messages are summarized away"`                                                                                                // reflect before compaction
	CompactionPrompt      *string `toml:"compaction_prompt"                     hot:"event" desc:"Path to a custom prompt for pre-compaction reflection. Leave unset for the built-in default, or set to none to disable this trigger"`                                                                                                     // prompt override (nil = embedded, "none" = disabled)
	NotifyOnSkillCreation *bool   `toml:"notify_on_skill_creation"     default:"true" hot:"event" desc:"When a reflection pass edits a skill AND commits it within that same run, send the commit message + diff as a file attachment"`                                                                                                     // notify user on git-attributed skill creation/update during reflection (#1404)
	ForceInSession        *bool   `toml:"force_in_session"            hot:"event" desc:"Force the periodic (interval-triggered) reflection pass to run in the existing session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for interval reflection only — session-end and pre-compaction reflection are unaffected"`
}

// SchedulerConfig controls the periodic scheduler that drives all four timers
// (keepalive, background, reflection, consolidation) off a single ticker.
// tick_interval is purely the poll cadence — the real thresholds live in each
// timer's own interval — so lowering it only makes the timers respond sooner.
// All fields are pointer types for Merge-based resolution (per-agent → global).
type SchedulerConfig struct {
	TickInterval *string `toml:"tick_interval" default:"30s" hot:"event" desc:"How often the scheduler checks whether keepalive, background, reflection or consolidation are due. Only affects polling latency, not how often they fire" type:"duration"` // how often the periodic timers are checked
}

// MaintenanceConfig controls scheduled housekeeping that runs at a wall-clock
// time of day or on a fixed interval: MEMORY.md consolidation and daily session
// reset. Both consolidation_time and reset_time accept EITHER a "HH:MM" clock
// time (interpreted in the process timezone, daily) OR a Go duration like "20h"
// (fixed interval since the last run). All fields are pointer types for
// Merge-based resolution (per-agent → global).
type MaintenanceConfig struct {
	ConsolidationEnabled        *bool   `toml:"consolidation_enabled" default:"true" hot:"event" desc:"Periodically curate the recent daily memory files into the long-term MEMORY.md file"`                                                                  // curate MEMORY.md periodically
	ConsolidationTime           *string `toml:"consolidation_time"    default:"20h"  hot:"event" desc:"When to run MEMORY.md consolidation: either a daily clock time like 20:00, or a duration like 20h since the last run" type:"schedule"`                 // "HH:MM" daily or duration
	ConsolidationPrompt         *string `toml:"consolidation_prompt"                 hot:"event" desc:"Path to a custom consolidation prompt file. Leave unset for the built-in default, or set to none to disable consolidation"`                            // prompt override (nil = embedded, "none" = disabled)
	ConsolidationMaxIdle        *string `toml:"consolidation_max_idle" default:"1h" hot:"event" desc:"Skip consolidation if the user has not interacted within this window, since there is nothing new to curate" type:"duration"`                            // skip if idle longer than this
	ResetTime                   *string `toml:"reset_time"            default:""     hot:"event" desc:"When to reset the daily session: a clock time like 04:00, a duration like 24h since the last reset, or empty to never auto-reset" type:"schedule"`     // "HH:MM" daily, duration, or "" = never
	ResetIdleGuard              *string `toml:"reset_idle_guard"      default:"55m"  hot:"event" desc:"Skip a scheduled session reset if the user interacted within this window, so an active conversation is not wiped out from under them" type:"duration"` // skip reset if recently active
	ConsolidationForceInSession *bool   `toml:"consolidation_force_in_session" hot:"event" desc:"Force memory consolidation to run in the existing/independent session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for consolidation only"`
}

// BackgroundConfig controls the background work timer.
// All fields are pointer types for Merge-based resolution (per-agent → global).
type BackgroundConfig struct {
	Enabled          *bool   `toml:"enabled"                  hot:"event" desc:"Enable the background work timer, which lets the agent do unprompted work between user interactions"`                                    // enable background work timer
	Interval         *string `toml:"interval" default:"15m"   hot:"event" desc:"How long since the last user interaction before the background work timer fires" type:"duration"`                                        // time since last interaction before firing
	Prompt           *string `toml:"prompt"                   hot:"event" desc:"Path to a custom background work prompt file. Leave unset for the built-in default, or set to none to disable background work"`          // prompt file path (nil = embedded default, "none" = disabled, "default" = embedded)
	CanRunBackground *string `toml:"can_run_background"       hot:"event" desc:"Script run to gate background work, reflection and consolidation. Exit code 0 allows it, non-zero skips it. Empty means always allowed"` // path to a script/executable run before each background op; exit 0 permits the work, any non-zero exit skips it. Empty = always allowed.
	ForceInSession   *bool   `toml:"force_in_session"         hot:"event" desc:"Force background work to run in an independent session instead of a real backend fork, even on a backend that can branch. Backends that can't fork already behave this way; this opts a fork-capable backend into the same behaviour for background work only"`
}

// UsageHoldConfig is the account-wide usage hold (#2491, internal/usagehold).
// Global only: it is a top-level section with no per-agent twin, because the
// hold is per account, not per agent.
type UsageHoldConfig struct {
	Threshold *int `toml:"threshold" default:"98" hot:"event" scope:"global" desc:"Usage percentage of a Claude Code or Codex usage window at which foci pauses all work on that account except keepalives and reminders, so the rest of the allowance keeps conversations warm. A held window lifts at its reset time, or on a report more than 5 points under the threshold. Applies to the next usage report. 1 to 100"`
	// ResumeMaxIdle (#3155, Dick 2026-11-17: "Configurable time threshold,
	// hot-reloadable. Instead agent should ask what to do").
	ResumeMaxIdle *string `toml:"resume_max_idle" default:"12h" hot:"event" scope:"global" type:"duration" desc:"When a usage hold interrupts a conversation's turn, the turn resumes when the hold lifts. If the conversation has been idle longer than this by then, the agent is instead told to ask the user what to do. 0 means always resume. Applies to the next lift"`
}

// UsageResetConfig is the automatic use of banked usage resets (#3530).
// Global only, like [usage_hold]: a reset belongs to the account, not to an
// agent (Dick 2026-12-25: "this is an account-level feature, not agent-level").
type UsageResetConfig struct {
	AutoUseBefore *string `toml:"auto_use_before" default:"2h" hot:"event" scope:"global" type:"duration" desc:"How long before a banked usage reset expires foci uses it by itself, once for the whole account, so it is not lost. A usage reset is a free refill of the plan's limits that the provider keeps for you until you use it (Codex). A failed try is repeated until the reset expires. 0 never uses one by itself"`
}

// DefaultUsageResetAutoUse is the default [usage_reset] auto_use_before.
const DefaultUsageResetAutoUse = 2 * time.Hour

// DebugConfig holds developer/debugging knobs that can be configured at
// any scope level. Resolution follows the 5-level cascade via Merge.
// All fields are nillable so nil means "not set, inherit from wider scope."
type DebugConfig struct {
	LogAPIKeySuffix *bool `toml:"log_api_key_suffix"      hot:"immediate" scope:"global" desc:"Log the last 4 characters of the API key on every model provider request, useful for confirming which key was used"`                   // log last 4 chars of API keys on each provider call (default false)
	MessagesInLog   *bool `toml:"messages_in_log"         hot:"immediate" scope:"global,agent" desc:"Include the full text of user messages in the event log. Off by default to avoid writing personal conversation content to logs"` // log user message content to event log (default false for privacy)

	// EnablePprof exposes the net/http/pprof endpoints under /debug/pprof/*.
	// Off by default: they allow CPU/heap profiling and goroutine dumps, so they
	// are gated behind an explicit opt-in even though the HTTP server is
	// auth-gated. Process-global (top-level [debug] section).
	EnablePprof *bool `toml:"enable_pprof" default:"false" hot:"immediate" scope:"global" desc:"Expose Go profiling endpoints at /debug/pprof/* for CPU, memory and goroutine diagnostics. Off by default since profiling data can be sensitive"`

	// Per-package "extra" verbose logging. Each switches on investigation-grade
	// logging for one package, tagged "xtra:<package>" in the log (grep
	// "xtra:ccstream", or "xtra:" for all). Process-global (applied once at
	// startup from the top-level [debug] section); default off. See log.Extra.
	ExtraCcstreamLogging *bool `toml:"extra_ccstream_logging" default:"false" hot:"immediate" scope:"global" desc:"Log verbose details (tagged xtra:ccstream) of the Claude Code backend streaming transport, for debugging delegated Claude Code sessions"` // verbose ccstream turn/steer logging
	ExtraTelegramLogging *bool `toml:"extra_telegram_logging" default:"false" hot:"immediate" scope:"global" desc:"Log verbose details (tagged xtra:telegram) of the Telegram bot's polling and message transport, for debugging Telegram connectivity"`     // verbose telegram poll/transport logging
	ExtraInboxLogging    *bool `toml:"extra_inbox_logging"    default:"false" hot:"immediate" scope:"global" desc:"Log verbose details (tagged xtra:inbox) of how incoming messages are queued, steered or dropped, for debugging message routing"`          // verbose inbox routing/gate logging
}

// Config is the whole foci.toml. New keys and sections here follow the
// hot-reload rule at the top of this file (#2603): hot:"<when>" tag + live
// read + applier.
type Config struct {
	DataDir            string                    `toml:"data_dir" desc:"Directory for databases, sessions, and state files (default: $HOME/data)"`
	Notify             NotifyConfig              `toml:"notify"`     // global notification defaults
	Display            DisplayConfig             `toml:"display"`    // global display defaults
	Nudge              NudgeConfig               `toml:"nudge"`      // global nudge defaults
	Voice              VoiceConfig               `toml:"voice"`      // global voice defaults
	AgentLoop          AgentLoopConfig           `toml:"agent_loop"` // global agent loop defaults
	Behavior           BehaviorConfig            `toml:"behavior"`   // global behavior defaults
	System             SystemConfig              `toml:"system"`     // global system defaults
	Groups             GroupsConfig              `toml:"groups"`     // model group assignments and fallbacks
	Models             map[string]ModelConfig    `toml:"models"`     // named model definitions with per-model settings
	ModelInfo          []ModelInfoEntry          `toml:"modelinfo"`  // user-supplied model registry overrides (pricing, capabilities, context window)
	Endpoints          map[string]EndpointConfig `toml:"endpoints"`  // named API endpoints (built-in: anthropic, gemini, openai, openrouter); live via the [endpoints] mapObject applier (#2980)
	Agents             []AgentConfig             `toml:"agents"`     // multi-agent: array of agents
	Anthropic          AnthropicConfig           `toml:"anthropic"`
	Platforms          []PlatformConfig          `toml:"platforms"`
	Sessions           SessionsConfig            `toml:"sessions"`
	Memory             MemoryConfig              `toml:"memory"`
	HTTP               HTTPConfig                `toml:"http"`
	Logging            LoggingConfig             `toml:"logging"`
	TTS                []TTSConfig               `toml:"tts"`
	STT                []STTConfig               `toml:"stt"`
	Bitwarden          BitwardenConfig           `toml:"bitwarden"`
	Environment        EnvironmentConfig         `toml:"environment"`
	Skills             SkillsConfig              `toml:"skills"`
	Resources          ResourcesConfig           `toml:"resources"`
	Debug              DebugConfig               `toml:"debug"`
	UsageHold          UsageHoldConfig           `toml:"usage_hold"`  // global only: the account-wide usage hold (#2491)
	UsageReset         UsageResetConfig          `toml:"usage_reset"` // global only: the automatic use of banked usage resets (#3530)
	Tools              ToolsConfig               `toml:"tools"`
	Browser            BrowserConfig             `toml:"browser"`
	Depth              DepthConfig               `toml:"depth"`
	JITMemory          JITMemoryConfig           `toml:"jit_memory"`
	VoiceCall          VoiceCallConfig           `toml:"voice_call"`
	Keepalive          KeepaliveConfig           `toml:"keepalive"`
	Background         BackgroundConfig          `toml:"background"`
	Reflection         ReflectionConfig          `toml:"reflection"`
	Scheduler          SchedulerConfig           `toml:"scheduler"`
	Maintenance        MaintenanceConfig         `toml:"maintenance"`
	Permissions        PermissionsConfig         `toml:"permissions"`
	Sandbox            SandboxConfig             `toml:"sandbox"`          // shared filesystem sandbox grants
	CCBackend          CCBackendConfig           `toml:"cc_backend"`       // shared defaults for Claude Code delegator backends
	OpencodeBackend    OpencodeBackendConfig     `toml:"opencode_backend"` // shared defaults for opencode delegator backend
	Askgw              AskgwConfig               `toml:"askgw"`            // ask-gateway: local socket for external Apps to ask humans questions
	Tracing            TracingConfig             `toml:"tracing"`          // OpenTelemetry trace export of agent turns to an OTLP/HTTP collector (e.g. Langfuse)
	Evals              EvalsConfig               `toml:"evals"`            // rubric registry: scoring axes for traces, read from files
	Commands           []CommandConfig           `toml:"commands"`
	MessageTransforms  []MessageTransform        `toml:"message_transforms"` // regex find/replace rules applied to inbound messages
	BlockedPaths       []BlockedPath             `toml:"blocked_paths"`      // path prefixes that write/edit tools refuse (with rebuke message)
	FileMode           string                    `toml:"file_mode"            default:"0640"            desc:"Octal file permissions for workspace and content files (default 0640)"`
	WelcomeFile        string                    `toml:"welcome_file"         default:"data/WELCOME.md" desc:"Path to welcome/changelog file injected on agent startup"`
	Timezone           string                    `toml:"timezone"                                       desc:"IANA timezone for timestamps (e.g. Europe/London, UTC); empty = machine local"`
	MasterAgent        string                    `toml:"master_agent"                                   desc:"Agent that receives system injections not addressed to a specific agent (restart notices, changelogs); empty = legacy behavior"`
	DefaultPlatform    string                    `toml:"default_platform"                               desc:"Platform preferred when resolving default sessions and delivery fallbacks (e.g. telegram); empty = most-recently-active"`
	SkipSecurityChecks bool                      `toml:"skip_security_checks"                           desc:"Skip the security checks on secrets.toml and foci.toml ownership and permissions"`
	ShellEnvFile       *string                   `toml:"shell_env_file"                                 desc:"Shell rc/env file sourced at startup so tool shells inherit the operator's env; nil = auto-detect (~/.bashrc etc); empty = load nothing"`
	DefinedKeys        map[string]bool           `toml:"-"` // keys explicitly set in TOML file (populated by Load)
	SourcePath         string                    `toml:"-"` // absolute-ish path the config was loaded from (populated by Load; used by config editing)
	RootSettings       RootSettings              `toml:"-"` // settings that root holds, not this file (rootsettings.go)
	UndefinedKeys      []string                  `toml:"-"` // unrecognised TOML keys (populated by Load, logged by caller)
}

// DefaultPlatformFor resolves the preferred platform for an agent: the
// per-agent default_platform when set, else the global one. Empty means no
// preference (most-recently-active platform wins).
func (cfg *Config) DefaultPlatformFor(agentID string) string {
	for _, a := range cfg.Agents {
		if a.ID == agentID && a.DefaultPlatform != "" {
			return a.DefaultPlatform
		}
	}
	return cfg.DefaultPlatform
}
