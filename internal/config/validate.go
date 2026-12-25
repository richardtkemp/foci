package config

import (
	"fmt"
	"net/url"
	"strings"
	"time"

	"foci/internal/delegator/pretool"
	"foci/internal/delegator/stoprule"
)

// validate checks semantic validity of config values after parsing and defaults.
// Returns an error describing the first invalid value found.

// validateAgentBackends checks each agent's delegated backend name against the
// set of registered backends. Empty or "api" is the traditional agent loop (no
// delegated backend) and is always allowed; any other value must be a registered
// backend, else the agent would otherwise fail obscurely at startup
// (delegator.New returns nil) instead of here with a clear message listing the
// valid names.
//
// known is the registered-backend set. It is empty until the backend packages'
// init() functions have run (only in the assembled foci-gw binary), so an empty
// `known` means "registry not populated" → skip validation rather than reject
// every backend. Pure (takes `known` as a parameter) so it is testable without
// mutating the global delegator registry. (#947)
func validateAgentBackends(agents []AgentConfig, known []string) error {
	if len(known) == 0 {
		return nil
	}
	registered := make(map[string]bool, len(known))
	for _, n := range known {
		registered[n] = true
	}
	for _, a := range agents {
		if a.Backend == "" || a.Backend == "api" {
			continue
		}
		if !registered[a.Backend] {
			return fmt.Errorf("agent %q: backend %q is not a registered backend (valid: %s, or \"api\")",
				a.ID, a.Backend, strings.Join(known, ", "))
		}
	}
	return nil
}

// validateRange checks if value is within [min, max] inclusive.
func validateRange(value, min, max float64, fieldName string) error { //nolint:unparam
	if value < min || value > max {
		return fmt.Errorf("%s = %g: must be between %g and %g", fieldName, value, min, max)
	}
	return nil
}

// validateIntRange checks if value is within [min, max] inclusive.
func validateIntRange(value, min, max int, fieldName string) error {
	if value < min || value > max {
		return fmt.Errorf("%s = %d: must be between %d and %d", fieldName, value, min, max)
	}
	return nil
}

// validateTTSMaxChars rejects a negative [[tts]] max_chars at the door: read as
// "no limit" it would send long text to a voice the user meant to limit.
func validateTTSMaxChars(cfg *Config) error {
	for _, e := range cfg.TTS {
		if e.MaxChars < 0 {
			return fmt.Errorf("[[tts]] id %q max_chars = %d: must not be negative", e.ID, e.MaxChars)
		}
	}
	return nil
}

// ttsOrderWarnings lists the [[tts]] ordering config that does nothing, for a
// load-time warning (#2974): a `fallback` key, which priority replaced, and a
// voice.tts / voice.tts_order id that names no [[tts]] entry or the built-in
// edge-tts. A `fallback` warning names the order the voices are now tried in,
// so a config written for chains does not change order silently.
func ttsOrderWarnings(cfg *Config) []string {
	var out []string
	ids := map[string]bool{"edge-tts": true}
	builtin := true
	for _, e := range cfg.TTS {
		ids[e.ID] = true
		if e.ID == "edge-tts" {
			builtin = false
		}
	}
	for _, e := range cfg.TTS {
		if e.Fallback == nil {
			continue
		}
		order := strings.Join(TTSOrder(cfg.TTS, nil), ", ")
		if builtin {
			order += ", then the built-in edge-tts"
		}
		out = append(out, fmt.Sprintf("[[tts]] id %q fallback = %q does nothing: voices are tried by priority, highest first, and the next one is tried on any skip or failure. The order is now: %s. Set priority to change it, and remove fallback", e.ID, *e.Fallback, order))
	}
	check := func(where string, v VoiceConfig) {
		pref := v.TTSOrder
		if v.TTS != nil && *v.TTS != "" {
			pref = append([]string{*v.TTS}, pref...)
		}
		for _, id := range pref {
			if !ids[id] {
				out = append(out, fmt.Sprintf("%s: tts voice %q is not a [[tts]] id; it is ignored", where, id))
			}
		}
	}
	if len(cfg.TTS) > 0 {
		check("[voice]", cfg.Voice)
		for _, a := range cfg.Agents {
			check(fmt.Sprintf("agent %q voice", a.ID), a.Voice)
		}
	}
	return out
}

// validateTTSLocalSpeedControl rejects local_speed_control on a [[tts]] entry
// foci cannot stretch: the stretch reads PCM16 WAV from an openai-format
// response only (#2940). Silently ignored there, the voice would play at the
// wrong rate with the key apparently set.
func validateTTSLocalSpeedControl(cfg *Config) error {
	for _, e := range cfg.TTS {
		if !e.LocalSpeedControl {
			continue
		}
		if e.Format != "openai" {
			return fmt.Errorf("[[tts]] id %q local_speed_control: needs format = \"openai\", got %q", e.ID, e.Format)
		}
		if e.ResponseFormat != "" && e.ResponseFormat != "wav" {
			return fmt.Errorf("[[tts]] id %q local_speed_control: needs response_format = \"wav\", got %q", e.ID, e.ResponseFormat)
		}
	}
	return nil
}

// validateTTSGoogle rejects a google-format [[tts]] response_format that has no
// Google audioEncoding (#2921). Accepted at load, it would fail every clip.
func validateTTSGoogle(cfg *Config) error {
	for _, e := range cfg.TTS {
		if e.Format != "google" {
			continue
		}
		if _, ok := GoogleTTSEncodings[strings.ToLower(e.ResponseFormat)]; !ok {
			return fmt.Errorf("[[tts]] id %q response_format = %q: format \"google\" takes \"mp3\", \"wav\" or \"ogg\"", e.ID, e.ResponseFormat)
		}
	}
	return nil
}

// validateWebFetchMaxBytes rejects a negative tools.web_fetch_max_bytes at the
// global and each agent level (#2770). Zero is allowed and means the default.
func validateWebFetchMaxBytes(cfg *Config) error {
	if v := DerefInt64(cfg.Tools.WebFetchMaxBytes); v < 0 {
		return fmt.Errorf("[tools] web_fetch_max_bytes = %d: must not be negative", v)
	}
	for _, a := range cfg.Agents {
		if v := DerefInt64(a.Tools.WebFetchMaxBytes); v < 0 {
			return fmt.Errorf("agent %q [tools] web_fetch_max_bytes = %d: must not be negative", a.ID, v)
		}
	}
	return nil
}

// validateNonNegative checks that value is >= 0.
func validateNonNegative(value int, fieldName string) error {
	if value < 0 {
		return fmt.Errorf("%s = %d: must not be negative", fieldName, value)
	}
	return nil
}

// validProviderSortBy/validProviderPartition/validProviderQuantization are the
// enum values OpenRouter documents for the corresponding provider-routing
// fields (https://openrouter.ai/docs/guides/routing/provider-selection).
var (
	validProviderSortBy     = map[string]bool{"price": true, "throughput": true, "latency": true}
	validProviderPartition  = map[string]bool{"": true, "model": true, "none": true}
	validProviderDataPolicy = map[string]bool{"": true, "allow": true, "deny": true}
	validProviderQuant      = map[string]bool{
		"int4": true, "int8": true, "fp4": true, "fp6": true,
		"fp8": true, "fp16": true, "bf16": true, "fp32": true, "unknown": true,
	}
)

// validateModelProviderRouting validates a [models.*.provider] sub-table
// against OpenRouter's documented enums for sort/data_collection/quantizations,
// and warns (does not fail) on config that's merely dead weight — an
// only/ignore overlap, or provider routing set on a model that doesn't
// resolve to the openrouter endpoint (OpenRouter itself is similarly lenient
// about the former; the latter is silently ignored by design — see
// internal/openai/translate.go buildParams — so a warning avoids user
// confusion without adding new endpoint plumbing).
func validateModelProviderRouting(name string, mc ModelConfig) error {
	pr := mc.Provider
	if pr == nil {
		return nil
	}

	if !validProviderDataPolicy[pr.DataCollection] {
		return fmt.Errorf("[models.%s.provider] data_collection = %q: must be \"allow\" or \"deny\"", name, pr.DataCollection)
	}

	if pr.Sort != nil {
		if !validProviderSortBy[pr.Sort.By] {
			return fmt.Errorf("[models.%s.provider.sort] by = %q: must be \"price\", \"throughput\", or \"latency\"", name, pr.Sort.By)
		}
		if !validProviderPartition[pr.Sort.Partition] {
			return fmt.Errorf("[models.%s.provider.sort] partition = %q: must be \"model\" or \"none\"", name, pr.Sort.Partition)
		}
	}

	for _, q := range pr.Quantizations {
		if !validProviderQuant[q] {
			return fmt.Errorf("[models.%s.provider] quantizations: unknown level %q", name, q)
		}
	}

	if pr.MaxPrice != nil {
		for fieldName, v := range map[string]float64{
			"prompt": pr.MaxPrice.Prompt, "completion": pr.MaxPrice.Completion,
			"request": pr.MaxPrice.Request, "image": pr.MaxPrice.Image,
		} {
			if v < 0 {
				return fmt.Errorf("[models.%s.provider.max_price] %s = %v: must not be negative", name, fieldName, v)
			}
		}
	}

	if len(pr.Only) > 0 && len(pr.Ignore) > 0 {
		ignoreSet := make(map[string]bool, len(pr.Ignore))
		for _, s := range pr.Ignore {
			ignoreSet[s] = true
		}
		for _, s := range pr.Only {
			if ignoreSet[s] {
				configLog.Warnf("[models.%s.provider] provider %q is in both only and ignore — ignore wins, the only entry is dead", name, s)
			}
		}
	}

	if resolved, err := ResolveModel(mc.Model, mc.Endpoint, nil); err == nil && resolved.Endpoint != "openrouter" {
		configLog.Warnf("[models.%s.provider] set but model %q resolves to endpoint %q, not openrouter — provider routing will be silently ignored", name, mc.Model, resolved.Endpoint)
	}

	return nil
}

// reservedAgentIDs are directory names in the foci home directory that must not
// be used as agent IDs, since the workspace defaults to ~/agentid/.
var reservedAgentIDs = map[string]bool{
	"bin":        true,
	"character":  true,
	"config":     true,
	"data":       true,
	"go":         true,
	"logs":       true,
	"memory":     true,
	"oldscripts": true,
	"scripts":    true,
	"shared":     true,
}

// IsDelegated reports whether this agent uses a delegated (non-API) backend
// such as claude-code. Delegated agents route ALL LLM work — turns, compaction,
// summaries, memory — through the backend itself and never touch the model
// groups, so they need no GroupResolver, no API client, and no anthropic
// credentials. The empty backend defaults to "api".
func (a AgentConfig) IsDelegated() bool {
	return a.Backend != "" && a.Backend != "api"
}

// HasAPIAgent reports whether any configured agent uses an API backend.
// API agents resolve their turns (and foci's auxiliary calls — compaction,
// summaries, memory) through the model groups; delegated backends
// (claude-code, etc.) route ALL of that through the backend itself and never
// touch the groups. A deployment with no API agent should therefore never
// resolve a model group at all — see GroupResolver's guard.
func (cfg *Config) HasAPIAgent() bool {
	for _, a := range cfg.Agents {
		if !a.IsDelegated() {
			return true
		}
	}
	return false
}

// Validate checks semantic validity of the config, using knownBackends (the
// registered delegated-backend names, e.g. from delegator.RegisteredNames())
// to validate each agent's backend value — see validateAgentBackends and
// Load's doc comment.
func (cfg *Config) Validate(knownBackends []string) error {
	if err := validateWritableRoots("sandbox.writable_roots", cfg.Sandbox.WritableRoots); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateWritableRoots(fmt.Sprintf("agent %q sandbox.writable_roots", a.ID), a.Sandbox.WritableRoots); err != nil {
			return err
		}
	}
	// Validate agent IDs don't collide with reserved directory names
	for _, a := range cfg.Agents {
		if a.BackendConfig.ApprovalsReviewer != nil {
			switch *a.BackendConfig.ApprovalsReviewer {
			case "", "auto_review", "user":
			default:
				return fmt.Errorf("agent %q: backend_config.approvals_reviewer must be auto_review or user", a.ID)
			}
		}
		if a.BackendConfig.Sandbox != nil {
			switch *a.BackendConfig.Sandbox {
			case "", "read-only", "workspace-write", "danger-full-access":
			default:
				return fmt.Errorf("agent %q: backend_config.sandbox must be read-only, workspace-write, or danger-full-access", a.ID)
			}
		}
		if a.ID == "" {
			continue
		}
		if strings.HasPrefix(a.ID, ".") {
			return fmt.Errorf("agent id %q: must not start with a dot (conflicts with hidden directories)", a.ID)
		}
		if reservedAgentIDs[a.ID] {
			return fmt.Errorf("agent id %q: conflicts with reserved directory ~/%s/ — choose a different id", a.ID, a.ID)
		}
	}

	// Validate each agent's delegated backend name is real (#947).
	if err := validateAgentBackends(cfg.Agents, knownBackends); err != nil {
		return err
	}

	// Validate master_agent references a configured agent.
	if cfg.MasterAgent != "" {
		found := false
		for _, a := range cfg.Agents {
			if a.ID == cfg.MasterAgent {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("master_agent = %q: no such agent configured", cfg.MasterAgent)
		}
	}

	// Validate default_platform (global and per-agent) names a configured platform.
	if err := cfg.validateDefaultPlatforms(); err != nil {
		return err
	}

	if err := cfg.validateSlack(); err != nil {
		return err
	}

	if err := cfg.validatePerAgentSlackBlocks(); err != nil {
		return err
	}

	if err := cfg.validateAskgw(); err != nil {
		return err
	}

	if err := cfg.validateTracing(); err != nil {
		return err
	}

	if err := cfg.validateToolLists(); err != nil {
		return err
	}

	if err := cfg.validatePreToolRules(); err != nil {
		return err
	}

	if err := cfg.validateStopRules(); err != nil {
		return err
	}

	// Validate timezone if configured.
	if cfg.Timezone != "" {
		if _, err := time.LoadLocation(cfg.Timezone); err != nil {
			return fmt.Errorf("timezone = %q: %w", cfg.Timezone, err)
		}
	}

	// Validate [notify] rate_limit_notify_to (global + per-agent). An unknown
	// value would otherwise be treated as "session" by the delivery switch's
	// default arm — a typo must fail loudly at load instead (#1857).
	if err := validateRateLimitNotifyTo("[notify]", cfg.Notify.RateLimitNotifyTo); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateRateLimitNotifyTo(fmt.Sprintf("agent %q [notify]", a.ID), a.Notify.RateLimitNotifyTo); err != nil {
			return err
		}
	}
	// [notify] usage_warning_levels (#3145): a bad list fails at load.
	if err := validateUsageWarningLevels("[notify]", cfg.Notify.UsageWarningLevels); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateUsageWarningLevels(fmt.Sprintf("agent %q [notify]", a.ID), a.Notify.UsageWarningLevels); err != nil {
			return err
		}
	}

	// Validate the turn-limit keys (#2281): negative values fail at either
	// level; a non-negative agent-level max_concurrent_turns_all_agents is
	// dead config (the key is global-only) and only warns.
	if t := cfg.UsageHold.Threshold; t != nil && (*t < 1 || *t > 100) {
		return fmt.Errorf("[usage_hold] threshold = %d: must be 1 to 100 (a usage percentage)", *t)
	}
	if err := validateBehaviorTurnLimits(cfg); err != nil {
		return err
	}
	if err := validateTTSMaxChars(cfg); err != nil {
		return err
	}
	for _, w := range ttsOrderWarnings(cfg) {
		configLog.Warnf("%s", w)
	}
	if err := validateTTSLocalSpeedControl(cfg); err != nil {
		return err
	}
	if err := validateTTSGoogle(cfg); err != nil {
		return err
	}
	if err := validateWebFetchMaxBytes(cfg); err != nil {
		return err
	}

	// Live-session caps and idle timeouts (#2280).
	if err := validateLiveSessions(cfg); err != nil {
		return err
	}

	// Validate webhook entries: hook IDs carry no path separators (defense in
	// depth), and each entry is well-formed (#1134).
	if err := validateWebhooks("[system] webhooks", cfg.System.Webhooks); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateWebhooks(fmt.Sprintf("agent %q webhooks", a.ID), a.System.Webhooks); err != nil {
			return err
		}
	}

	// Validate groups.powerful. It is REQUIRED only when at least one agent uses
	// an API backend: API agents resolve their turns (and foci's auxiliary calls
	// — compaction, summaries, memory) through the model groups. Delegated
	// backends (claude-code, etc.) route ALL of that through the backend itself
	// and never touch the groups, so a pure-delegated deployment needs none.
	// (If a group IS defined we still validate it resolves, whatever the backends.)
	needsGroups := cfg.HasAPIAgent()
	powerful := cfg.Groups.Groups[GroupPowerful]
	if needsGroups && powerful == "" {
		return fmt.Errorf("[groups] powerful is required (an API-backed agent is configured) — set it in foci.toml")
	}
	if powerful != "" {
		if _, err := ResolveModel(powerful, "", cfg.Models); err != nil {
			return fmt.Errorf("[groups] powerful = %q: %w", powerful, err)
		}
	}
	if err := validateGroupModels(cfg); err != nil {
		return err
	}

	// Validate endpoint configs
	validFormats := map[string]bool{"anthropic": true, "openai": true, "gemini": true, "": true}
	for name, ep := range cfg.Endpoints {
		if !validFormats[ep.Format] {
			return fmt.Errorf("[endpoints.%s] format = %q: must be \"anthropic\", \"openai\", or \"gemini\"", name, ep.Format)
		}
		switch ep.InstructionRole {
		case "", InstructionRoleDeveloper, InstructionRoleSystem:
		default:
			return fmt.Errorf("[endpoints.%s] instruction_role = %q: must be \"developer\" or \"system\"", name, ep.InstructionRole)
		}
		if ep.MaxInFlight < 0 {
			return fmt.Errorf("[endpoints.%s] max_in_flight = %d: must be 1 or more (0 or unset = 1)", name, ep.MaxInFlight)
		}
	}

	// Sessions
	if cfg.Sessions.CompactionThreshold != nil {
		if err := validateRange(*cfg.Sessions.CompactionThreshold, 0.0, 1.0, "[sessions] compaction_threshold"); err != nil {
			return err
		}
	}
	if err := validateNonNegative(cfg.Sessions.CompactionMaxTokens, "[sessions] compaction_max_tokens"); err != nil {
		return err
	}
	if err := validateNonNegative(cfg.Sessions.CompactionMinMessages, "[sessions] compaction_min_messages"); err != nil {
		return err
	}
	if cfg.Sessions.CompactionPreserveMessages != nil {
		if err := validateNonNegative(*cfg.Sessions.CompactionPreserveMessages, "[sessions] compaction_preserve_messages"); err != nil {
			return err
		}
	}
	if cfg.Sessions.FileMode != "" {
		if _, err := ParseFileMode(cfg.Sessions.FileMode); err != nil {
			return fmt.Errorf("[sessions] file_mode = %q: %w", cfg.Sessions.FileMode, err)
		}
	}

	// Quiet-hours compaction knobs (#2218): the global value and each agent's
	// OWN value must be well-formed — an agent's nil inherits from [sessions]
	// and needs no check. A malformed window or min-idle would otherwise be
	// discovered by the scheduler at 03:00 as a WARN and a silent no-op.
	if err := validateQuietCompaction("[sessions]", cfg.Sessions.CompactionConfig); err != nil {
		return err
	}
	if err := validatePrecoldCompaction("[sessions]", cfg.Sessions.CompactionConfig); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateQuietCompaction(fmt.Sprintf("agent %q [sessions]", a.ID), a.Sessions.CompactionConfig); err != nil {
			return err
		}
		if err := validatePrecoldCompaction(fmt.Sprintf("agent %q [sessions]", a.ID), a.Sessions.CompactionConfig); err != nil {
			return err
		}
	}

	// HTTP
	if err := validateIntRange(cfg.HTTP.Port, 1, 65535, "[http] port"); err != nil {
		return err
	}

	// Logging
	validLevels := map[string]bool{"DEBUG": true, "INFO": true, "WARN": true, "ERROR": true}
	levelUpper := strings.ToUpper(strings.TrimSpace(cfg.Logging.Level))
	if !validLevels[levelUpper] {
		return fmt.Errorf("[logging] level = %q: must be one of DEBUG, INFO, WARN, ERROR", cfg.Logging.Level)
	}
	if _, err := ParseByteSize(cfg.Logging.RotationMaxLineSize); err != nil {
		return fmt.Errorf("[logging] rotation_max_line_size = %q: %w", cfg.Logging.RotationMaxLineSize, err)
	}
	if _, err := ParseFileMode(cfg.Logging.LogFileMode); err != nil {
		return fmt.Errorf("[logging] log_file_mode = %q: %w", cfg.Logging.LogFileMode, err)
	}

	// Global file mode
	if _, err := ParseFileMode(cfg.FileMode); err != nil {
		return fmt.Errorf("file_mode = %q: %w", cfg.FileMode, err)
	}

	// Model cache settings
	validStrategies := map[string]bool{"": true, "auto": true, "explicit": true}
	for name, mc := range cfg.Models {
		if !validStrategies[mc.CacheStrategy] {
			return fmt.Errorf("[models.%s] cache_strategy = %q: must be \"auto\" or \"explicit\"", name, mc.CacheStrategy)
		}
		if err := validateModelProviderRouting(name, mc); err != nil {
			return err
		}
	}
	// Two entries naming the same model (ignoring case) would make every
	// per-model lookup pick between them at random.
	if err := validateModelKeys(cfg.Models); err != nil {
		return err
	}

	// Memory sources
	for i, src := range cfg.Memory.Sources {
		if err := validateRange(src.Weight, 0.0, 1.0, fmt.Sprintf("[memory] sources[%d] (%s) weight", i, src.Name)); err != nil {
			return err
		}
		if err := validateMemorySourceKind(src.Kind, fmt.Sprintf("[memory] sources[%d] (%s) kind", i, src.Name)); err != nil {
			return err
		}
	}
	for _, a := range cfg.Agents {
		for i, src := range a.Memory.Sources {
			if err := validateMemorySourceKind(src.Kind, fmt.Sprintf("[agents.%s.memory] sources[%d] (%s) kind", a.ID, i, src.Name)); err != nil {
				return err
			}
		}
	}
	if b := DerefStr(cfg.Memory.SearchBackend); b != "fts5" && b != "bleve" {
		return fmt.Errorf("[memory] search_backend: unknown backend %q (must be \"fts5\" or \"bleve\")", b)
	}
	if err := validateRange(DerefFloat(cfg.Memory.ConversationWeight), 0.0, 1.0, "[memory] conversation_weight"); err != nil {
		return err
	}

	switch m := DerefStr(cfg.Permissions.SubstitutabilityCheck); m {
	case "", "auto", "on", "off":
	default:
		return fmt.Errorf("[permissions] substitutability_check = %q: must be one of auto, on, off", m)
	}

	if ttl := cfg.Permissions.PromptTTL; ttl != "" {
		if _, err := time.ParseDuration(ttl); err != nil {
			return fmt.Errorf("[permissions] prompt_ttl = %q: %w", ttl, err)
		}
	}

	if t := DerefStr(cfg.Voice.HTTPTimeout); t != "" {
		if _, err := time.ParseDuration(t); err != nil {
			return fmt.Errorf("[voice] http_timeout = %q: %w", t, err)
		}
	}

	// Special case: tmux_session_ttl allows "0" to disable
	if ttl := DerefStr(cfg.Tools.TmuxSessionTTL); ttl != "" && ttl != "0" {
		if _, err := time.ParseDuration(ttl); err != nil {
			return fmt.Errorf("[tools] tmux_session_ttl = %q: %w", ttl, err)
		}
	}

	// background_task_max_age is optional (empty → 2h default at use-time), so
	// validate only when set — else a typo would silently fall back to 2h.
	if v := cfg.CCBackend.BackgroundTaskMaxAge; v != "" {
		if _, err := time.ParseDuration(v); err != nil {
			return fmt.Errorf("[cc_backend] background_task_max_age = %q: %w", v, err)
		}
	}

	// Special case: tmux_memory_check_interval allows "0" to disable
	if cfg.Tools.TmuxMemoryCheckInterval != "0" {
		if _, err := time.ParseDuration(cfg.Tools.TmuxMemoryCheckInterval); err != nil {
			return fmt.Errorf("[tools] tmux_memory_check_interval = %q: %w", cfg.Tools.TmuxMemoryCheckInterval, err)
		}
	}
	for _, kv := range []struct{ k, v string }{
		{"tmux_memory_warn", cfg.Tools.TmuxMemoryWarn},
		{"tmux_memory_critical", cfg.Tools.TmuxMemoryCritical},
		{"tmux_memory_kill", cfg.Tools.TmuxMemoryKill},
	} {
		if err := ValidateMemoryThreshold(kv.v); err != nil {
			return fmt.Errorf("[tools] %s = %q: %w", kv.k, kv.v, err)
		}
	}

	// Resources
	if err := validateIntRange(DerefInt(cfg.Resources.MemoryWarnPercent), 0, 100, "[resources] memory_warn_percent"); err != nil {
		return err
	}
	if err := validateIntRange(DerefInt(cfg.Resources.MemoryKillPercent), 0, 100, "[resources] memory_kill_percent"); err != nil {
		return err
	}
	if err := validateIntRange(DerefInt(cfg.Resources.MemoryKillMinPercent), 0, 100, "[resources] memory_kill_min_percent"); err != nil {
		return err
	}
	if DerefFloat(cfg.Resources.MemoryPressureThreshold) < 0 {
		return fmt.Errorf("[resources] memory_pressure_threshold = %g: must not be negative", DerefFloat(cfg.Resources.MemoryPressureThreshold))
	}

	// Table-driven duration validation — all fields that must be valid Go durations.
	// Every OTHER `type:"duration"` field, and every `type:"schedule"` field
	// ([maintenance] consolidation_time/reset_time), is checked last by
	// validateTaggedDurations' reflection walk, so a field both check keeps
	// this table's message.
	durations := []durationEntry{
		{"logging", "warning_window_duration", cfg.Logging.WarningWindowDuration},
		{"logging", "warning_proactive_active_interval", cfg.Logging.WarningProactiveActiveInterval},
		{"logging", "warning_proactive_inactive_interval", cfg.Logging.WarningProactiveInactiveInterval},
		{"logging", "warning_proactive_activity_threshold", cfg.Logging.WarningProactiveActivityThreshold},
		{"logging", "rotation_period", cfg.Logging.RotationPeriod},
		{"logging", "retention_period", cfg.Logging.RetentionPeriod},
		{"resources", "memory_guard_interval", cfg.Resources.MemoryGuardInterval},
		{"resources", "memory_kill_after", cfg.Resources.MemoryKillAfter},
		{"http", "graceful_shutdown_timeout", cfg.HTTP.GracefulShutdownTimeout},
		{"sessions", "archive_after", cfg.Sessions.ArchiveAfter},
	}
	if cfg.Bitwarden.Enabled {
		durations = append(durations,
			durationEntry{"bitwarden", "refresh_interval", cfg.Bitwarden.RefreshInterval},
			durationEntry{"bitwarden", "secret_ttl", cfg.Bitwarden.SecretTTL},
			durationEntry{"bitwarden", "cleanup_interval", cfg.Bitwarden.CleanupInterval},
		)
	}
	for name, ep := range cfg.Endpoints {
		if ep.HTTPTimeout != "" {
			durations = append(durations, durationEntry{"endpoints." + name, "http_timeout", ep.HTTPTimeout})
		}
	}
	for _, p := range cfg.Platforms {
		if p.FacetSessionTTL != "" {
			durations = append(durations, durationEntry{"platforms." + p.ID, "facet_session_ttl", p.FacetSessionTTL})
		}
		if p.Telegram != nil && p.Telegram.LongPollTimeout != "" {
			durations = append(durations, durationEntry{"platforms." + p.ID, "long_poll_timeout", p.Telegram.LongPollTimeout})
		}
	}
	if err := validateDurations(durations); err != nil {
		return err
	}
	// A chat "!" command needs a limit (#3045): "0" parses, so reject it here.
	if v := strings.TrimSpace(cfg.Tools.UserCommandTimeout); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("[tools] user_command_timeout = %q: %w", v, err)
		}
		if d <= 0 {
			return fmt.Errorf("[tools] user_command_timeout = %q: must be positive", v)
		}
	}

	// Model fallbacks: validate keys/values resolve and chains don't exceed depth
	if err := validateFallbacks("groups.fallbacks", cfg.Groups.Fallbacks, cfg.Models); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateFallbacks(fmt.Sprintf("agent %q groups.fallbacks", a.ID), a.Groups.Fallbacks, cfg.Models); err != nil {
			return err
		}
		// Validate per-agent group models resolve
		for name, model := range a.Groups.Groups {
			if _, err := ResolveModel(model, "", cfg.Models); err != nil {
				return fmt.Errorf("agent %q [groups] %s = %q: %w", a.ID, name, model, err)
			}
		}
	}

	// Last: every `type:"duration"` and `type:"schedule"` field, wherever it
	// sits (global sections, [[agents]] blocks, [[platforms]] entries,
	// [models.*] map values), is checked by the tag-driven reflection walk —
	// the table and special cases above keep precedence for fields they
	// already check.
	if err := cfg.validateTaggedDurations(); err != nil {
		return err
	}

	return nil
}

// validateBehaviorTurnLimits checks the #2281 turn-limit keys at both levels:
// the global [behavior] values and each agent's override. A negative value
// fails load naming the key; 0 (or unset) means no limit. A non-negative
// agent-level max_concurrent_turns_all_agents is dead config — the key is
// global-only (scope:"global"), read from [behavior] alone — so it warns
// rather than fails, matching the dead-weight-warn pattern.
func validateBehaviorTurnLimits(cfg *Config) error {
	if err := validateNonNegative(DerefInt(cfg.Behavior.MaxConcurrentTurns), "[behavior] max_concurrent_turns"); err != nil {
		return err
	}
	if err := validateNonNegative(DerefInt(cfg.Behavior.MaxConcurrentTurnsAllAgents), "[behavior] max_concurrent_turns_all_agents"); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		where := fmt.Sprintf("agent %q [behavior]", a.ID)
		if err := validateNonNegative(DerefInt(a.Behavior.MaxConcurrentTurns), where+" max_concurrent_turns"); err != nil {
			return err
		}
		if a.Behavior.MaxConcurrentTurnsAllAgents != nil {
			if err := validateNonNegative(*a.Behavior.MaxConcurrentTurnsAllAgents, where+" max_concurrent_turns_all_agents"); err != nil {
				return err
			}
			configLog.Warnf("%s max_concurrent_turns_all_agents is set but the key is global-only (read from [behavior]) — the per-agent value is ignored", a.ID)
		}
	}
	return nil
}

// validateLiveSessions checks the #2280 keys: a negative max_live_sessions at
// either level ([sessions] or [[agents]].sessions) fails load naming the key
// (0 = no cap), and an idle_timeout at either level ([sessions] or
// [[agents]].backend_config) that does not parse or is not positive fails
// load naming the key and the agent.
func validateLiveSessions(cfg *Config) error {
	if err := validateNonNegative(cfg.Sessions.MaxLiveSessions, "[sessions] max_live_sessions"); err != nil {
		return err
	}
	if err := validatePositiveDuration("[sessions] idle_timeout", cfg.Sessions.IdleTimeout); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateNonNegative(DerefInt(a.Sessions.MaxLiveSessions), fmt.Sprintf("agent %q [sessions] max_live_sessions", a.ID)); err != nil {
			return err
		}
		if err := validatePositiveDuration(fmt.Sprintf("agent %q [backend_config] idle_timeout", a.ID), DerefStr(a.BackendConfig.IdleTimeout)); err != nil {
			return err
		}
	}
	return nil
}

// validatePositiveDuration fails a set value that does not parse as a Go
// duration or is not positive; empty means unset and passes.
func validatePositiveDuration(where, v string) error {
	if v == "" {
		return nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return fmt.Errorf("%s = %q: %w", where, v, err)
	}
	if d <= 0 {
		return fmt.Errorf("%s = %q: must be a positive duration", where, v)
	}
	return nil
}

// validateQuietCompaction checks one scope's compaction_quiet_* values
// (#2218): a set window must parse (ParseQuietWindow rejects malformed values
// and start == end), a set threshold must be in (0, 1], and a set min-idle
// must parse as a positive duration. It also checks context_window_timeout
// (positive) and context_window_ttl (0 or more), #3540. where names the scope
// in the error.
func validateQuietCompaction(where string, c CompactionConfig) error {
	if w := c.CompactionQuietHours; w != nil && *w != "" {
		if _, err := ParseQuietWindow(*w); err != nil {
			return fmt.Errorf("%s compaction_quiet_hours = %q: %w", where, *w, err)
		}
	}
	if t := c.CompactionQuietThreshold; t != nil && (*t <= 0 || *t > 1) {
		return fmt.Errorf("%s compaction_quiet_threshold = %g: must be greater than 0 and at most 1", where, *t)
	}
	if d := c.CompactionQuietMinIdle; d != nil && *d != "" {
		v, err := time.ParseDuration(*d)
		if err != nil {
			return fmt.Errorf("%s compaction_quiet_min_idle = %q: %w", where, *d, err)
		}
		if v <= 0 {
			return fmt.Errorf("%s compaction_quiet_min_idle = %q: must be a positive duration", where, *d)
		}
	}
	if err := validatePositiveDuration(where+" context_window_timeout", DerefStr(c.ContextWindowTimeout)); err != nil {
		return err
	}
	if v := DerefStr(c.ContextWindowTTL); v != "" {
		if d, err := time.ParseDuration(v); err != nil || d < 0 {
			return fmt.Errorf("%s context_window_ttl = %q: must be a duration of 0 or more", where, v)
		}
	}
	return nil
}

// validatePrecoldCompaction checks one scope's compaction_precold_* values
// (#1066): a set threshold must be in (0, 1] and a set lead must parse as a
// positive duration. where names the scope in the error.
func validatePrecoldCompaction(where string, c CompactionConfig) error {
	if t := c.CompactionPrecoldThreshold; t != nil && (*t <= 0 || *t > 1) {
		return fmt.Errorf("%s compaction_precold_threshold = %g: must be greater than 0 and at most 1", where, *t)
	}
	if d := c.CompactionPrecoldLead; d != nil && *d != "" {
		v, err := time.ParseDuration(*d)
		if err != nil {
			return fmt.Errorf("%s compaction_precold_lead = %q: %w", where, *d, err)
		}
		if v <= 0 {
			return fmt.Errorf("%s compaction_precold_lead = %q: must be a positive duration", where, *d)
		}
	}
	return nil
}

// validateModelKeys rejects two [models.*] entries whose model strings fold
// to the same ModelKey: the per-model lookups range over a map, so which
// entry's settings win would be random. An entry with no model at all is
// reported as the missing required value it is, not as two empty strings
// colliding.
func validateModelKeys(models map[string]ModelConfig) error {
	type seenEntry struct {
		name  string
		model string
	}
	seen := make(map[string]seenEntry, len(models))
	for _, name := range sortedKeys(models) {
		model := models[name].Model
		if model == "" {
			return fmt.Errorf("[models.%s] model is required", name)
		}
		key := ModelKey(model)
		if first, ok := seen[key]; ok {
			return fmt.Errorf("[models.%s] model %q and [models.%s] model %q are the same model (model matching ignores case)",
				first.name, first.model, name, model)
		}
		seen[key] = seenEntry{name: name, model: model}
	}
	return nil
}

// validateGroupModels checks that every model group, global or per-agent,
// names a model that resolves (a [models.*] entry or a developer/model_id),
// and that every groups.calls entry names a group that exists (#3439). A
// group or call that does not resolve is otherwise accepted, and the call
// sites that use it fail at runtime; with the groups applying live, config
// set refuses the change instead.
func validateGroupModels(cfg *Config) error {
	for _, name := range sortedKeys(cfg.Groups.Groups) {
		model := cfg.Groups.Groups[name]
		if name == GroupPowerful || model == "" {
			continue // powerful is checked by the caller; "" is an unset group
		}
		if _, err := ResolveModel(model, "", cfg.Models); err != nil {
			return fmt.Errorf("[groups] %s = %q: %w", name, model, err)
		}
	}
	if err := validateCallGroups("groups.calls", cfg.Groups.Calls, cfg.Groups.Groups, nil); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := validateCallGroups(fmt.Sprintf("agent %q groups.calls", a.ID), a.Groups.Calls, cfg.Groups.Groups, a.Groups.Groups); err != nil {
			return err
		}
	}
	return nil
}

// validateCallGroups checks that each call site override in calls names a
// group defined in global or perAgent.
func validateCallGroups(section string, calls, global, perAgent map[string]string) error {
	for _, site := range sortedKeys(calls) {
		group := calls[site]
		if _, ok := perAgent[group]; ok {
			continue
		}
		if _, ok := global[group]; ok {
			continue
		}
		return fmt.Errorf("[%s] %s = %q: no such model group (define it in [groups])", section, site, group)
	}
	return nil
}

// validateFallbacks checks that all keys and values in a fallback map resolve
// to valid models, that no two keys in one table fold to the same match key
// (the resolver would have to pick between their values at random), and that
// no chain exceeds MaxFallbackDepth. Chain keys are matched case-insensitively
// (ModelKey), exactly like the resolver, so the two can never disagree about
// whether a collision, cycle or over-deep chain exists. Error messages quote
// the key spellings the operator wrote, never the folded match keys.
func validateFallbacks(section string, fallbacks map[string]string, models map[string]ModelConfig) error {
	if len(fallbacks) == 0 {
		return nil
	}
	// Validate each entry resolves. Keys are folded match keys (matching
	// ignores case); values keep their config spelling so the error
	// messages quote what the operator wrote. written maps each folded key
	// back to the key as written, for the depth/cycle messages below.
	canonical := make(map[string]string, len(fallbacks))
	written := make(map[string]string, len(fallbacks))
	for _, k := range sortedKeys(fallbacks) {
		v := fallbacks[k]
		rk, err := ResolveModel(k, "", models)
		if err != nil {
			return fmt.Errorf("[%s] key %q: %w", section, k, err)
		}
		rv, err := ResolveModel(v, "", models)
		if err != nil {
			return fmt.Errorf("[%s] value %q (for key %q): %w", section, v, k, err)
		}
		ck := ModelKey(rk.Developer + "/" + rk.ModelID)
		cv := rv.Developer + "/" + rv.ModelID
		if first, dup := written[ck]; dup {
			return fmt.Errorf("[%s] key %q and key %q are the same model (model matching ignores case)", section, first, k)
		}
		canonical[ck] = cv
		written[ck] = k
	}
	// Check chain depth. Walk starts in sorted order so the reported anchor
	// (and, with several disjoint cycles, which one is reported first) is
	// stable across runs.
	for _, start := range sortedKeys(canonical) {
		depth := 0
		visited := map[string]bool{start: true}
		cur := start
		for {
			next, ok := canonical[cur]
			if !ok {
				break
			}
			depth++
			if depth > MaxFallbackDepth {
				return fmt.Errorf("[%s] chain starting at %q exceeds max depth %d", section, written[start], MaxFallbackDepth)
			}
			folded := ModelKey(next)
			if visited[folded] {
				return fmt.Errorf("[%s] cycle detected: %q → %q", section, written[cur], next)
			}
			visited[folded] = true
			cur = folded
		}
	}
	return nil
}

// BotTokenConflict describes multiple agents sharing a single bot token.
type BotTokenConflict struct {
	Platform string   // "telegram" or "discord"
	BotName  string   // the bot name from the first (surviving) agent's config
	AgentIDs []string // all agents using this token; first = survivor
}

// DetectBotTokenConflicts finds agents that share the same resolved bot token.
// Agents are grouped by actual token value (not bot name), so two different
// bot names pointing to the same secret are detected.  The returned slice
// contains only tokens used by more than one agent, with AgentIDs in config
// order (first = survivor).
func DetectBotTokenConflicts(agents []AgentConfig, secrets SecretGetter) []BotTokenConflict {
	type tokenInfo struct {
		botName  string
		agentIDs []string
	}

	tgTokens := make(map[string]*tokenInfo) // resolved token → info
	dcTokens := make(map[string]*tokenInfo)

	for _, a := range agents {
		if tg := a.Platform("telegram"); tg != nil && tg.Bot != "" {
			token := ResolveBotToken(tg.Bot, tg.BotSecret, secrets)
			if token == "" {
				continue
			}
			if ti, ok := tgTokens[token]; ok {
				ti.agentIDs = append(ti.agentIDs, a.ID)
			} else {
				tgTokens[token] = &tokenInfo{botName: tg.Bot, agentIDs: []string{a.ID}}
			}
		}
		if dc := a.Platform("discord"); dc != nil && dc.Bot != "" {
			token := ResolveDiscordToken(dc.Bot, dc.BotSecret, secrets)
			if token == "" {
				continue
			}
			if ti, ok := dcTokens[token]; ok {
				ti.agentIDs = append(ti.agentIDs, a.ID)
			} else {
				dcTokens[token] = &tokenInfo{botName: dc.Bot, agentIDs: []string{a.ID}}
			}
		}
	}

	var conflicts []BotTokenConflict
	for _, ti := range tgTokens {
		if len(ti.agentIDs) > 1 {
			conflicts = append(conflicts, BotTokenConflict{
				Platform: "telegram",
				BotName:  ti.botName,
				AgentIDs: ti.agentIDs,
			})
		}
	}
	for _, ti := range dcTokens {
		if len(ti.agentIDs) > 1 {
			conflicts = append(conflicts, BotTokenConflict{
				Platform: "discord",
				BotName:  ti.botName,
				AgentIDs: ti.agentIDs,
			})
		}
	}
	return conflicts
}

// validateDefaultPlatforms checks that every default_platform value (global
// and per-agent) names a configured [[platforms]] entry — and never "slack":
// a Slack conversation can never become an agent's default chat (#2459), so
// preferring it for default-session delivery is a config error.
func (cfg *Config) validateDefaultPlatforms() error {
	known := make(map[string]bool, len(cfg.Platforms))
	for _, p := range cfg.Platforms {
		known[p.ID] = true
	}
	check := func(scope, v string) error {
		if v == "slack" {
			return fmt.Errorf("%s default_platform = \"slack\": Slack conversations are never default chats (they never receive agent-wide traffic); pick another platform", scope)
		}
		if v == "" || known[v] {
			return nil
		}
		return fmt.Errorf("%s default_platform = %q: no such [[platforms]] entry configured", scope, v)
	}
	if err := check("global", cfg.DefaultPlatform); err != nil {
		return err
	}
	for _, a := range cfg.Agents {
		if err := check(fmt.Sprintf("agent %q", a.ID), a.DefaultPlatform); err != nil {
			return err
		}
	}
	return nil
}

func (cfg *Config) validateAskgw() error {
	a := cfg.Askgw
	if !a.Enabled {
		return nil
	}
	if len(a.AllowedUIDs) == 0 {
		return fmt.Errorf("[askgw] enabled = true but allowed_uids is empty — at least one peer uid is required")
	}
	if a.DefaultAgent != "" {
		found := false
		for _, ag := range cfg.Agents {
			if ag.ID == a.DefaultAgent {
				found = true
				break
			}
		}
		if !found {
			return fmt.Errorf("[askgw] default_agent = %q: no such agent configured", a.DefaultAgent)
		}
	}
	return nil
}

// validateTracing checks [tracing] when enabled: endpoint must be a non-empty
// absolute http(s) URL, flush_timeout (if set) must parse as a Go duration,
// and max_field_bytes must be positive. Disabled tracing is never validated —
// an unused endpoint/timeout typo shouldn't block startup.
func (cfg *Config) validateTracing() error {
	t := cfg.Tracing
	if !t.Enabled {
		return nil
	}
	if t.Endpoint == "" {
		return fmt.Errorf("[tracing] enabled = true but endpoint is empty")
	}
	u, err := url.Parse(t.Endpoint)
	if err != nil {
		return fmt.Errorf("[tracing] endpoint = %q: %w", t.Endpoint, err)
	}
	if !u.IsAbs() || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("[tracing] endpoint = %q: must be an absolute http or https URL", t.Endpoint)
	}
	if t.FlushTimeout != "" {
		if _, err := time.ParseDuration(t.FlushTimeout); err != nil {
			return fmt.Errorf("[tracing] flush_timeout = %q: %w", t.FlushTimeout, err)
		}
	}
	if t.MaxFieldBytes <= 0 {
		return fmt.Errorf("[tracing] max_field_bytes = %d: must be > 0", t.MaxFieldBytes)
	}
	return nil
}

// validateUsageWarningLevels checks a [notify] usage_warning_levels value
// (#3145). nil or empty inherits and is valid.
func validateUsageWarningLevels(where string, v *string) error {
	if v == nil || strings.TrimSpace(*v) == "" {
		return nil
	}
	if _, err := ParseUsageWarningLevels(*v); err != nil {
		return fmt.Errorf("%s usage_warning_levels = %q: %v", where, *v, err)
	}
	return nil
}

// validateRateLimitNotifyTo checks a [notify] rate_limit_notify_to value against
// the accepted delivery targets. nil (unset) inherits from the wider scope and
// is always valid (#1857).
func validateRateLimitNotifyTo(where string, v *string) error {
	if v == nil || *v == "" {
		return nil
	}
	for _, ok := range ValidRateLimitNotifyTargets {
		if *v == ok {
			return nil
		}
	}
	return fmt.Errorf("%s rate_limit_notify_to = %q: must be one of %s", where, *v, strings.Join(ValidRateLimitNotifyTargets, ", "))
}

// validatePreToolRules checks each [cc_backend] / per-agent backend_config
// pretool_rules layer on its own (#2028). Cross-layer completeness (a rule
// ending up with no tool or reason after merging) is only knowable at
// resolution and is logged there instead.
//
// A rule key the decoder doesn't know is an error, not the usual unknown-key
// warning (#2047): dropping it leaves the rule with fewer constraints than
// written, and a rule whose only constraint is a typo denies every call of
// its tool. The allowed keys are whatever pretool.Rule decodes, read from the TOML
// metadata's undecoded keys, so there is no second list to keep in step.
//
// A rule's test examples (#2039) are validated per layer (tool-independent
// checks only when the layer doesn't name the tool) and again on every
// agent's RESOLVED set, where the tool is always known — an override that
// misshapes only after the merge is caught there. This is deliberately not
// part of pretool.ValidateLayer: Resolve would skip the merged rule instead
// of failing the load.
func (cfg *Config) validatePreToolRules() error {
	if unknown := cfg.undefinedKeysUnder("cc_backend.pretool_rules.", "agents.backend_config.pretool_rules."); len(unknown) > 0 {
		// The examples' {cmd, cwd} tables are consumed by Examples' own
		// unmarshaler, but their inner keys still surface as undefined
		// here — and this generic error cannot name the rule. Skip the
		// example subtrees; ValidateRuleExamples knows the two valid
		// keys and rejects any other one naming its rule (#2039).
		var kept []string
		for _, k := range unknown {
			if strings.Contains(k, ".deny_examples.") || strings.Contains(k, ".allow_examples.") {
				continue
			}
			kept = append(kept, k)
		}
		if len(kept) > 0 {
			return fmt.Errorf("pretool_rules: unknown key(s) %s (a rule ignoring a key it was meant to have can deny every call of its tool)", strings.Join(kept, ", "))
		}
	}
	if err := pretool.ValidateLayer(cfg.CCBackend.PreToolRules); err != nil {
		return fmt.Errorf("[cc_backend] %w", err)
	}
	for _, r := range cfg.CCBackend.PreToolRules {
		if err := pretool.ValidateRuleExamples(r.Tool, r.Name, r.DenyExamples, r.AllowExamples); err != nil {
			return fmt.Errorf("[cc_backend] %w", err)
		}
	}
	for _, a := range cfg.Agents {
		if err := pretool.ValidateLayer(a.BackendConfig.PreToolRules); err != nil {
			return fmt.Errorf("agent %q backend_config.%w", a.ID, err)
		}
		for _, r := range a.BackendConfig.PreToolRules {
			if err := pretool.ValidateRuleExamples(r.Tool, r.Name, r.DenyExamples, r.AllowExamples); err != nil {
				return fmt.Errorf("agent %q backend_config.%w", a.ID, err)
			}
		}
	}
	for _, a := range cfg.Agents {
		rules, _ := pretool.Resolve(pretool.Defaults, cfg.CCBackend.PreToolRules, a.BackendConfig.PreToolRules)
		if err := pretool.ValidateExamples(rules); err != nil {
			return fmt.Errorf("agent %q backend_config.%w", a.ID, err)
		}
	}
	return nil
}

// undefinedKeysUnder returns the undecoded config keys under any of prefixes.
func (cfg *Config) undefinedKeysUnder(prefixes ...string) []string {
	var out []string
	for _, k := range cfg.UndefinedKeys {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				out = append(out, k)
				break
			}
		}
	}
	return out
}

// validateStopRules checks the [cc_backend] and per-agent backend_config
// stop_rules layers (#2089, #3124) with the same unknown-key rule as
// pretool_rules: a misspelt key is an error, never a warning. Each layer is
// validated on its own (an override may leave text out), then every agent's
// merged set: a rule that ends up with no text is a load error, so a rule
// written without text fails loudly instead of silently never firing.
func (cfg *Config) validateStopRules() error {
	if unknown := cfg.undefinedKeysUnder("cc_backend.stop_rules.", "agents.backend_config.stop_rules."); len(unknown) > 0 {
		return fmt.Errorf("stop_rules: unknown key(s) %s", strings.Join(unknown, ", "))
	}
	if err := stoprule.ValidateLayer(cfg.CCBackend.StopRules); err != nil {
		return fmt.Errorf("[cc_backend] %w", err)
	}
	for _, a := range cfg.Agents {
		if err := stoprule.ValidateLayer(a.BackendConfig.StopRules); err != nil {
			return fmt.Errorf("agent %q backend_config.%w", a.ID, err)
		}
	}
	for _, a := range cfg.Agents {
		if _, skipped := stoprule.Resolve(cfg.CCBackend.StopRules, a.BackendConfig.StopRules); len(skipped) > 0 {
			return fmt.Errorf("agent %q: %s", a.ID, strings.Join(skipped, "; "))
		}
	}
	return nil
}

// StopRules resolves the stop rules an agent's CC sessions enforce (#2089):
// [cc_backend] stop_rules, then the agent's backend_config, merged by name
// (#3124). There are no preinstalled rules. skipped lists rules the merge
// left unusable. ok is false when no agent has that id.
func (cfg *Config) StopRules(agentID string) (rules []stoprule.Rule, skipped []string, ok bool) {
	for _, a := range cfg.Agents {
		if a.ID == agentID {
			rules, skipped = stoprule.Resolve(cfg.CCBackend.StopRules, a.BackendConfig.StopRules)
			return rules, skipped, true
		}
	}
	return nil, nil, false
}

// PreToolRules resolves the pretool rules an agent's CC sessions enforce
// (#2028): the preinstalled defaults, then [cc_backend], then the agent's
// backend_config, merged by name. skipped lists rules the merge left unusable.
// ok is false when no agent has that id.
func (cfg *Config) PreToolRules(agentID string) (rules []pretool.Rule, skipped []string, ok bool) {
	for _, a := range cfg.Agents {
		if a.ID == agentID {
			rules, skipped = pretool.Resolve(pretool.Defaults, cfg.CCBackend.PreToolRules, a.BackendConfig.PreToolRules)
			return rules, skipped, true
		}
	}
	return nil, nil, false
}

// ClaudeAISkills reports whether an agent's Claude Code sessions list the
// claude.ai account's synced skills (backend_config.claude_ai_skills, #2953;
// unset = false). ok is false when no agent has that id.
func (cfg *Config) ClaudeAISkills(agentID string) (on, ok bool) {
	for _, a := range cfg.Agents {
		if a.ID == agentID {
			return DerefBool(a.BackendConfig.ClaudeAISkills), true
		}
	}
	return false, false
}

// validateMemorySourceKind checks a memory source's kind (#3335): "" or
// "wiki".
func validateMemorySourceKind(kind, label string) error {
	switch kind {
	case "", MemorySourceKindWiki:
		return nil
	}
	return fmt.Errorf("%s = %q: must be empty or %q", label, kind, MemorySourceKindWiki)
}
