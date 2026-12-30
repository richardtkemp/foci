package config

import (
	"fmt"
	"os"
	"path/filepath"

	"regexp"
	"strings"
	"time"
	"unicode"

	"github.com/BurntSushi/toml"

	"foci/internal/fociroot"
)

// boolKeyLineRe matches a TOML key = "on"/"off"/"true"/"false" line,
// capturing the key name, the equals sign, the quoted value, and trailing comment.
var boolKeyLineRe = regexp.MustCompile(`(?m)^(\s*(\w+)\s*=\s*)"(?i)(on|off|true|false)"(\s*(?:#.*)?)$`)

// boolKeys is the set of TOML keys that are bool-typed in the config structs.
// Only these keys have their quoted string values normalized to native bools.
var boolKeys = map[string]bool{
	"duplicate_messages":              true,
	"startup_notify":                  true,
	"messages_in_log":                 true,
	"compaction_notify":               true,
	"compaction_debug":                true,
	"log_api_key_suffix":              true,
	"tmux_autopilot":                  true,
	"auto_refresh":                    true,
	"enable_stop_aliases":             true,
	"full_payload":                    true,
	"log_rotation":                    true,
	"ws_enabled":                      true,
	"enabled":                         true,
	"skip_security_checks":            true,
	"streaming":                       true,
	"interval_enabled":                true,
	"consolidation_enabled":           true,
	"session_end_enabled":             true,
	"steer_mode":                      true,
	"nudge_enable":                    true,
	"nudge_auto_extract":              true,
	"nudge_pre_answer_gate":           true,
	"nudge_default_enable":            true,
	"browser_enabled":                 true,
	"headless":                        true,
	"autocompact_before_mana_refresh": true,
}

// normalizeBoolStrings preprocesses TOML content to convert quoted bool-like
// strings ("on"/"off"/"true"/"false") to native TOML booleans for known bool
// keys. This allows users to write `enabled = "on"` as an alias for
// `enabled = true`. Only applies to keys in the boolKeys set — string fields
// like `thinking = "off"` are not affected.
func normalizeBoolStrings(data string) string {
	return boolKeyLineRe.ReplaceAllStringFunc(data, func(match string) string {
		sub := boolKeyLineRe.FindStringSubmatch(match)
		if len(sub) < 5 {
			return match
		}
		prefix := sub[1] // "  key = " including whitespace
		key := sub[2]    // the key name
		val := sub[3]    // on/off/true/false
		trail := sub[4]  // trailing comment

		if !boolKeys[key] {
			return match // not a bool key, leave as-is
		}

		switch strings.ToLower(val) {
		case "on", "true":
			return prefix + "true" + trail
		case "off", "false":
			return prefix + "false" + trail
		default:
			return match
		}
	})
}

// agentDefinedFields parses TOML metadata keys to determine which fields each
// agentDefinedFields is no longer needed — defaults resolve at use time via Merge[T].

// ensureAgentPlatform ensures an agent has a platform entry for the given ID.
// If absent, creates one with sensible defaults (bot = agent ID, received_files_dir).
func ensureAgentPlatform(agent *AgentConfig, platformID string, _ *Config) {
	p := agent.Platform(platformID)
	if p == nil {
		agent.Platforms = append(agent.Platforms, PlatformConfig{ID: platformID})
		p = &agent.Platforms[len(agent.Platforms)-1]
	}
	if p.Bot == "" {
		p.Bot = agent.ID
	}
	dir := filepath.Join(agent.Workspace, "received_files")
	if p.Display.ReceivedFilesDir == nil {
		p.Display.ReceivedFilesDir = &dir
	}
}

// PlatformDefaulter returns the default PlatformConfig for a platform ID.
// Used as a callback from main.go to avoid config importing platform.
type PlatformDefaulter func(id string) *PlatformConfig

// ApplyProviderDefaults applies provider-driven defaults to all platform configs.
// Called from main.go after both config and platform packages are initialised.
func ApplyProviderDefaults(cfg *Config, getDefaults PlatformDefaulter) {
	for i := range cfg.Platforms {
		if defaults := getDefaults(cfg.Platforms[i].ID); defaults != nil {
			cfg.Platforms[i].ApplyDefaults(*defaults)
		}
	}
	for i := range cfg.Agents {
		ApplyAgentProviderDefaults(cfg, &cfg.Agents[i], getDefaults)
	}
}

// ApplyAgentProviderDefaults merges one agent's platform configs: agent
// platform < cfg's global platform < provider defaults. It writes only a; cfg
// is read. ApplyProviderDefaults runs it for every agent at boot; an agent
// hot-added by /agents new (#963) runs it against the running (already
// defaulted) startup config, which stays untouched.
func ApplyAgentProviderDefaults(cfg *Config, a *AgentConfig, getDefaults PlatformDefaulter) {
	for j := range a.Platforms {
		agentPlat := &a.Platforms[j]
		// Merge: agent platform < global platform
		if globalPlat := cfg.Platform(agentPlat.ID); globalPlat != nil {
			agentPlat.ApplyDefaults(*globalPlat)
		}
		// Then apply provider defaults for anything still unset
		if defaults := getDefaults(agentPlat.ID); defaults != nil {
			agentPlat.ApplyDefaults(*defaults)
		}
	}
}

// Load reads config from the given TOML file path.
//
// knownBackends is the set of registered delegated-backend names (e.g.
// "claude-code", "codex"), used to validate each agent's backend value.
// Callers pass delegator.RegisteredNames(); config itself does not import
// internal/delegator so the base config package stays free of the backend
// layer. An empty/nil knownBackends means "registry not populated" (e.g. a
// config-only test binary that never imported the backend packages) and
// skips backend-name validation rather than rejecting every backend — see
// validateAgentBackends.
//
// Load has no process-global side effects (#2356): it reads the file and
// returns the parsed config (decodeConfig, the full parse + defaults +
// Validate pipeline). Applying config to process state is the caller's job
// (foci-gw main sets log.DebugLogKeySuffix and calls ApplyModelInfo), so
// config can be loaded from parallel tests and from reload paths without
// changing what the running process does.
func Load(path string, knownBackends []string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config %s: %w", path, err)
	}
	return decodeConfig(data, path, knownBackends)
}

// LoadContent is Load on candidate file CONTENT: the same decode and
// Validate pipeline. It writes no file and no process-global state, and reads
// none but the root-owned settings of a Mac (rootsettings.go). path is
// used only for relative-path resolution and error text.
func LoadContent(data []byte, path string, knownBackends []string) (*Config, error) {
	return decodeConfig(data, path, knownBackends)
}

// CheckFileContent runs the exact decode + Validate pipeline Load runs (via
// decodeConfig) on candidate file CONTENT, reporting whether the next restart
// would accept it. It is the config editor's whole-file check: an edit is
// refused when its result fails here. Unknown keys do NOT fail (UndefinedKeys
// is a field on the decoded config, reported by callers, never an error) and,
// like Load, it touches no process-global state. path is used only for
// relative-path resolution and error text.
func CheckFileContent(content, path string, knownBackends []string) error {
	_, err := decodeConfig([]byte(content), path, knownBackends)
	return err
}

// decodeConfig is Load's whole pipeline minus the file read: parse (with
// quoted-bool normalization), group extraction, unknown-key collection, tag
// and convention defaults, endpoint defaults, path resolution, load warnings,
// and Validate. Nothing it touches
// writes a package global — ApplyTagDefaults, ResolveAllPaths and
// ensureAgentPlatform mutate only the Config under construction — so it is
// safe to run on candidate content (CheckFileContent).
func decodeConfig(data []byte, path string, knownBackends []string) (*Config, error) {
	// A file that breaks the TOML spec is refused even where the decoder
	// would take it (#3363): StrictTOMLError says why, with the line.
	if err := StrictTOMLError(data); err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}
	var cfg Config
	md, err := toml.Decode(normalizeBoolStrings(string(data)), &cfg)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: %w", path, err)
	}

	// Extract group names from [groups] section. String-valued keys in [groups]
	// are group definitions (e.g. powerful = "haiku"); sub-tables (calls, fallbacks)
	// are decoded normally by TOML. We extract groups from undecoded keys since
	// the Groups map uses toml:"-" (mixed string keys + sub-tables).
	cfg.Groups.Groups, err = extractGroupNames(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: [groups]: %w", path, err)
	}

	// Same extraction, per [[agents]].groups (documented in docs/CONFIG.md as
	// a per-agent override of [groups], but silently did nothing before this
	// fix — AgentConfig.Groups.Groups also uses toml:"-", and nothing was
	// ever populating it). No fast/cheap-defaults-to-powerful here (unlike
	// the global extraction): an agent overriding only "powerful" should
	// inherit the GLOBAL fast/cheap via resolved.go's MergeMaps, not have
	// its own fast/cheap silently defaulted from its own powerful override.
	agentGroupNames, err := extractAgentGroupNames(data)
	if err != nil {
		return nil, fmt.Errorf("parse config %s: [[agents]].groups: %w", path, err)
	}
	for i, agentGroups := range agentGroupNames {
		if i < len(cfg.Agents) {
			cfg.Agents[i].Groups.Groups = agentGroups
		}
	}

	// Collect unknown config keys for the caller to log after logging is
	// fully initialised (the early log init gets rotated away on startup).
	cfg.UndefinedKeys = UnknownKeys(md, cfg.Groups.Groups, agentGroupNames)
	// [usage_hold] (#2491, Dick 2026-11-02) and [usage_reset] (#3530) are
	// global only: the hold and the resets are per account, not per agent, so
	// a per-agent copy is refused rather than ignored.
	for _, k := range cfg.UndefinedKeys {
		for _, section := range []string{"usage_hold", "usage_reset"} {
			if k == "agents."+section || strings.HasPrefix(k, "agents."+section+".") {
				return nil, fmt.Errorf("%s: [%s] is global only; set it at the top level, not under [[agents]]", k, section)
			}
		}
	}

	// Record where the config came from (config editing writes back to it).
	cfg.SourcePath = path

	// Record which keys were explicitly set in the TOML file.
	cfg.DefinedKeys = make(map[string]bool)
	for _, key := range md.Keys() {
		cfg.DefinedKeys[strings.Join(key, ".")] = true
	}

	// Defaults are now resolved at use time via Merge[T] — no load-time copying needed.
	// Resolve agent path fields.
	for i := range cfg.Agents {
		ResolvePathPtr(cfg.Agents[i].Sessions.BranchOrientationFacetPrompt)
		ResolvePathPtr(cfg.Agents[i].Sessions.BranchOrientationDepthPrompt)
		ResolvePathPtr(cfg.Agents[i].Sessions.BranchOrientationHeadlessPrompt)
	}

	// Endpoint defaults — only create built-in defaults for endpoints that
	// model groups resolve to. This avoids spurious "missing secret" warnings
	// for endpoints the user doesn't use (e.g. openai.api_key when no group
	// references OpenAI).
	usedEndpoints := make(map[string]bool)
	for _, groupModel := range cfg.Groups.Groups {
		if groupModel == "" {
			continue
		}
		resolved, err := ResolveModel(groupModel, "", cfg.Models)
		if err == nil {
			usedEndpoints[resolved.Endpoint] = true
		}
	}
	if cfg.Endpoints == nil {
		cfg.Endpoints = make(map[string]EndpointConfig)
	}
	type epDefault struct {
		name string
		cfg  EndpointConfig
	}
	for _, d := range []epDefault{
		{"anthropic", EndpointConfig{Format: "anthropic", APIKey: "anthropic.api_key", HTTPTimeout: "600s"}},
		{"gemini", EndpointConfig{Format: "gemini", APIKey: "gemini.api_key", HTTPTimeout: "120s"}},
		{"openai", EndpointConfig{Format: "openai", APIKey: "openai.api_key", HTTPTimeout: "120s"}},
		{"openrouter", EndpointConfig{
			AnthropicURL: "https://openrouter.ai/api/v1",
			OpenAIURL:    "https://openrouter.ai/api/v1",
			APIKey:       "openrouter.api_key",
			HTTPTimeout:  "120s",
		}},
	} {
		if usedEndpoints[d.name] {
			if _, ok := cfg.Endpoints[d.name]; !ok {
				cfg.Endpoints[d.name] = d.cfg
			}
		}
	}

	// Apply struct tag defaults to all global config sections.
	// Recursion handles nested structs; slices (Agents, Platforms) and
	// maps (Models, Endpoints) are skipped — per-agent pointer fields
	// stay nil for Merge to work correctly.
	ApplyTagDefaults(&cfg)

	// Dynamic defaults that can't be expressed as struct tags.
	if cfg.DataDir == "" {
		home, _ := fociroot.Dir()
		cfg.DataDir = filepath.Join(home, "data")
	}
	// GoroutineMonitorThreshold: 0 means auto (30 + 25×agents + 5×telegram_bots), computed at startup.
	if len(cfg.Behavior.StopAliases) == 0 {
		cfg.Behavior.StopAliases = []string{"stop", "wait"}
	}
	// CC backend default allowed tools. Applied only when the user has not
	// defined the key in TOML; an explicit empty list disables the feature.
	if !cfg.DefinedKeys["cc_backend.default_allowed_tools"] && cfg.CCBackend.DefaultAllowedTools == nil {
		cfg.CCBackend.DefaultAllowedTools = append([]string(nil), DefaultCCAllowedTools...)
	}
	// [cc_backend] batch_model has no load default (#3440): absent, foci's
	// background jobs go to the fast model (ResolveBatchModel), and haiku
	// is only the fallback when no fast model can be called.

	// Apply convention-based defaults before path resolution.
	for i := range cfg.Agents {
		// Workspace default: <install root>/$id
		if cfg.Agents[i].Workspace == "" {
			home, _ := fociroot.Dir()
			cfg.Agents[i].Workspace = filepath.Join(home, cfg.Agents[i].ID)
		}
		// Platform defaults: ensure each agent has platform entries for
		// configured platforms. Bot name defaults to agent ID, received_files_dir
		// defaults to $workspace/received_files.
		ensureAgentPlatform(&cfg.Agents[i], "telegram", &cfg)
		// Discord: only auto-create if discord is configured globally.
		if p := cfg.Platform("discord"); p != nil && len(p.Access.AllowedUsers) > 0 {
			ensureAgentPlatform(&cfg.Agents[i], "discord", &cfg)
		}

		// Name default: capitalised ID (e.g. "clutch" → "Clutch")
		if cfg.Agents[i].Name == "" && cfg.Agents[i].ID != "" {
			r := []rune(cfg.Agents[i].ID)
			r[0] = unicode.ToUpper(r[0])
			cfg.Agents[i].Name = string(r)
		}
		// Avatar: a configured path (absolute, or relative to foci home) is used
		// as-is; otherwise auto-detect from the workspace. Resolved to "" or an
		// absolute path to an existing file.
		if cfg.Agents[i].Avatar != "" {
			cfg.Agents[i].Avatar = ResolvePath(cfg.Agents[i].Avatar)
		} else {
			cfg.Agents[i].Avatar = detectAvatar(cfg.Agents[i].Workspace)
		}
		// Memory sources: prepend global sources, then agent-specific (or default).
		// Per docstring, agent sources are "combined with global [memory] sources."
		// A wiki source is additive (#3335): only a non-wiki source replaces
		// the default one.
		agentSources := cfg.Agents[i].Memory.Sources
		if !ReplacesDefaultMemorySource(agentSources) {
			agentSources = append([]MemorySource{{
				Name:   cfg.Agents[i].ID,
				Dir:    filepath.Join(cfg.Agents[i].Workspace, "memory"),
				Weight: 1.0,
			}}, agentSources...)
		}
		if len(cfg.Memory.Sources) > 0 {
			combined := make([]MemorySource, 0, len(cfg.Memory.Sources)+len(agentSources))
			combined = append(combined, cfg.Memory.Sources...)
			combined = append(combined, agentSources...)
			cfg.Agents[i].Memory.Sources = combined
		} else {
			cfg.Agents[i].Memory.Sources = agentSources
		}
	}

	applyRootSettings(&cfg)
	cfg.ResolveAllPaths()

	// Keepalive/background validation warnings
	if DerefBool(cfg.Background.Enabled) && DerefBool(cfg.Keepalive.Enabled) {
		bgInt, _ := time.ParseDuration(DerefStr(cfg.Background.Interval))
		kaInt, _ := time.ParseDuration(DerefStr(cfg.Keepalive.Interval))
		if bgInt > 0 && kaInt > 0 && bgInt > kaInt {
			configLog.Warnf("[background] interval %s > [keepalive] interval %s — keepalive resets cache timer, background work may never trigger", DerefStr(cfg.Background.Interval), DerefStr(cfg.Keepalive.Interval))
		}
	}
	if DerefBool(cfg.Keepalive.Enabled) {
		kaInt, _ := time.ParseDuration(DerefStr(cfg.Keepalive.Interval))
		if kaInt > time.Hour {
			configLog.Warnf("[keepalive] interval %s > 1h — Anthropic cache TTL is 1 hour, cache may expire between keepalives", DerefStr(cfg.Keepalive.Interval))
		}
	}

	// NOTE: auto_approve entries naming an executable the foci process can
	// replace are dropped by DropSubstitutableAutoApproveRules, which is
	// deliberately NOT called here. That check resolves command names against
	// the process PATH, and shellenv.Apply() rewrites the PATH from the
	// operator's dotfiles after Load returns — Load cannot run earlier, because
	// it is what supplies shell_env_file. Judging binaries against a PATH that
	// is about to be replaced is what #1900 was. cmd/foci-gw/main.go calls it
	// immediately after shellenv.Apply() instead.

	if err := cfg.Validate(knownBackends); err != nil {
		return nil, fmt.Errorf("invalid config: %w", err)
	}

	// backend_config.accounts is the only way to name a Claude Code account;
	// each problem is one warning (#3186).
	for _, w := range NormalizeAccounts(&cfg) {
		configLog.Warnf("%s", w)
	}

	// A relative backend_config.add_dirs entry is ignored, with one warning (#3123).
	for _, w := range DropRelativeAddDirs(&cfg) {
		configLog.Warnf("%s", w)
	}

	// Pre-cold compaction (#1066) enabled where it can never fire.
	for _, w := range PrecoldNeverFiresWarnings(&cfg) {
		configLog.Warnf("%s", w)
	}

	return &cfg, nil
}

// extractGroupNames extracts string-valued keys from the [groups] TOML section.
// These are group definitions (e.g. powerful = "haiku") that can't be decoded
// directly because GroupsConfig uses toml:"-" for the Groups map (the section
// mixes string keys with sub-table keys like [groups.calls]).
//
// A decode error is returned, not dropped (#3363): a silent failure here
// left the config loaded with every group missing.
func extractGroupNames(rawData []byte) (map[string]string, error) {
	// Decode [groups] as a raw map to get all string-valued keys.
	var raw struct {
		Groups map[string]interface{} `toml:"groups"`
	}
	if _, err := toml.Decode(string(rawData), &raw); err != nil {
		return nil, err
	}

	groups := make(map[string]string)
	for k, v := range raw.Groups {
		if s, ok := v.(string); ok {
			groups[k] = s
		}
	}

	// Default fast/cheap to powerful when absent.
	if _, ok := groups[GroupPowerful]; ok {
		if _, ok := groups[GroupFast]; !ok {
			groups[GroupFast] = groups[GroupPowerful]
		}
		if _, ok := groups[GroupCheap]; !ok {
			groups[GroupCheap] = groups[GroupPowerful]
		}
	}

	return groups, nil
}

// extractAgentGroupNames is extractGroupNames' per-agent counterpart:
// string-valued keys in each [[agents]].groups block, keyed by agent index
// (matching cfg.Agents' order — array-of-tables decode in declaration
// order, same as toml.Decode itself uses for cfg.Agents). A decode error is
// returned, not dropped (#3363).
func extractAgentGroupNames(rawData []byte) (map[int]map[string]string, error) {
	var raw struct {
		Agents []struct {
			Groups map[string]interface{} `toml:"groups"`
		} `toml:"agents"`
	}
	if _, err := toml.Decode(string(rawData), &raw); err != nil {
		return nil, err
	}

	result := make(map[int]map[string]string)
	for i, a := range raw.Agents {
		groups := make(map[string]string)
		for k, v := range a.Groups {
			if s, ok := v.(string); ok {
				groups[k] = s
			}
		}
		if len(groups) > 0 {
			result[i] = groups
		}
	}
	return result, nil
}
