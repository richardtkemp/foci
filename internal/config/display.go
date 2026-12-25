package config

import (
	"bytes"
	"fmt"
	"foci/internal/display"
	"strings"

	"github.com/BurntSushi/toml"
)

// configRow is a single row in the /config table output.
type configRow struct {
	Section string
	Key     string
	Value   string
}

// FormatConfigGrouped returns per-group config tables as markdown pipe tables.
// The first table is "Global" config (all non-agent sections), followed by one
// table for the given agent. Each table is small enough to fit in a single
// Telegram message.
func FormatConfigGrouped(cfg *Config, agent AgentConfig) []string {
	globalRows := collectGlobalConfigRows(cfg)
	annotateGlobalRows(globalRows, cfg, agent)

	var tables []string
	tables = append(tables, "Global\n"+formatTableBySection(globalRows))
	tables = append(tables, "Agent: "+agent.ID+"\n"+formatTableBySection(collectAgentRows(agent)))
	return tables
}

// intOverridden reports whether an agent sets its own value for an int key and
// that value differs from the global one. An agent that leaves the key unset
// inherits the global value, so it does not override it (with a tag default
// such as max_tool_loops = 100, unset would otherwise read as 0 != 100).
func intOverridden(agent, global *int) bool {
	return agent != nil && *agent != DerefInt(global)
}

// annotateGlobalRows adds (overridden) and (default) annotations to rows.
// Only defaults/provider fields that can be overridden per-agent get the
// (overridden) tag; all fields get (default) if they weren't explicitly set.
func annotateGlobalRows(rows []configRow, cfg *Config, agent AgentConfig) {
	overrides := map[string]bool{
		"agent_loop.max_tool_loops":    intOverridden(agent.Loop.MaxToolLoops, cfg.AgentLoop.MaxToolLoops),
		"agent_loop.max_output_tokens": intOverridden(agent.Loop.MaxOutputTokens, cfg.AgentLoop.MaxOutputTokens),
	}
	for i := range rows {
		path := rows[i].Section + "." + rows[i].Key
		if overrides[path] {
			rows[i].Value += " (overridden)"
		}
		if cfg.DefinedKeys != nil && !cfg.DefinedKeys[path] {
			rows[i].Value += " (default)"
		}
	}
}

// collectGlobalConfigRows returns config rows for all non-agent sections.
func collectGlobalConfigRows(cfg *Config) []configRow {
	var rows []configRow
	add := func(section, key string, val interface{}) {
		rows = append(rows, configRow{section, key, formatValue(val)})
	}

	// groups
	for name, model := range cfg.Groups.Groups {
		add("groups", name, model)
	}

	// agent_loop
	if cfg.AgentLoop.MaxOutputTokens != nil {
		add("agent_loop", "max_output_tokens", *cfg.AgentLoop.MaxOutputTokens)
	}
	if cfg.AgentLoop.MaxToolLoops != nil {
		add("agent_loop", "max_tool_loops", *cfg.AgentLoop.MaxToolLoops)
	}
	if cfg.AgentLoop.DuplicateMessages != nil && *cfg.AgentLoop.DuplicateMessages {
		add("agent_loop", "duplicate_messages", true)
	}
	// notify
	if cfg.Notify.InjectAgentWarnings != nil && cfg.Notify.InjectAgentWarnings.Enabled() {
		add("notify", "inject_agent_warnings", string(*cfg.Notify.InjectAgentWarnings))
	}
	if cfg.Notify.InjectChatWarnings != nil && cfg.Notify.InjectChatWarnings.Enabled() {
		add("notify", "inject_chat_warnings", string(*cfg.Notify.InjectChatWarnings))
	}
	if cfg.Notify.WarningMaxPerWindow != nil {
		add("notify", "warning_max_per_window", *cfg.Notify.WarningMaxPerWindow)
	}
	if cfg.Notify.RateLimitNotifyTo != nil {
		add("notify", "rate_limit_notify_to", *cfg.Notify.RateLimitNotifyTo)
	}
	if cfg.Notify.UsageResetWarnHours != nil {
		add("notify", "usage_reset_warning_hours", *cfg.Notify.UsageResetWarnHours)
	}
	if cfg.Notify.UsageWarningLevels != nil {
		add("notify", "usage_warning_levels", *cfg.Notify.UsageWarningLevels)
	}
	if cfg.Notify.CacheBustNotify != nil {
		add("notify", "cache_bust_notify", *cfg.Notify.CacheBustNotify)
	}
	if cfg.Sessions.FacetNoCompact != nil {
		add("sessions", "facet_no_compact", *cfg.Sessions.FacetNoCompact)
	}
	// Platform display settings
	for _, p := range cfg.Platforms {
		if p.Display.ShowToolCalls != nil {
			add("platforms."+p.ID, "show_tool_calls", string(*p.Display.ShowToolCalls))
		}
		if p.Display.ShowThinking != nil {
			add("platforms."+p.ID, "show_thinking", string(*p.Display.ShowThinking))
		}
	}
	if cfg.Display.InjectedMessageHeader != nil && *cfg.Display.InjectedMessageHeader != "" {
		add("display", "injected_message_header", *cfg.Display.InjectedMessageHeader)
	}
	if cfg.Display.Statusline != nil && *cfg.Display.Statusline != "" {
		add("display", "statusline", *cfg.Display.Statusline)
	}
	if len(cfg.System.SystemFiles) > 0 {
		add("system", "system_files", cfg.System.SystemFiles)
	}

	// keepalive
	add("keepalive", "enabled", cfg.Keepalive.Enabled)
	add("keepalive", "interval", cfg.Keepalive.Interval)
	add("keepalive", "prompt", cfg.Keepalive.Prompt)
	add("keepalive", "max_user_idle", cfg.Keepalive.MaxUserIdle)
	add("keepalive", "timeout", cfg.Keepalive.Timeout)

	// background
	add("background", "enabled", cfg.Background.Enabled)
	add("background", "interval", cfg.Background.Interval)
	add("background", "prompt", cfg.Background.Prompt)

	// reflection
	add("reflection", "interval", cfg.Reflection.Interval)
	if cfg.Reflection.IntervalEnabled != nil {
		add("reflection", "interval_enabled", *cfg.Reflection.IntervalEnabled)
	}
	if cfg.Reflection.SessionEndEnabled != nil {
		add("reflection", "session_end_enabled", *cfg.Reflection.SessionEndEnabled)
	}

	// maintenance
	add("maintenance", "consolidation_time", cfg.Maintenance.ConsolidationTime)
	add("maintenance", "reset_time", cfg.Maintenance.ResetTime)
	if cfg.Maintenance.ConsolidationEnabled != nil {
		add("maintenance", "consolidation_enabled", *cfg.Maintenance.ConsolidationEnabled)
	}

	// platforms
	for _, p := range cfg.Platforms {
		sec := "platforms." + p.ID
		if len(p.Access.AllowedUsers) > 0 {
			add(sec, "allowed_users", p.Access.AllowedUsers)
		}
		addOperatorRows(func(key string, val interface{}) { add(sec, key, val) }, p.Access)
		if len(p.FacetBots) > 0 {
			add(sec, "facet_bots", p.FacetBots)
		}
		if p.Notify.StartupNotify != nil {
			add(sec, "startup_notify", *p.Notify.StartupNotify)
		}
		add(sec, "facet_session_ttl", p.FacetSessionTTL)
		if p.Display.ReceivedFilesDir != nil && *p.Display.ReceivedFilesDir != "" {
			add(sec, "received_files_dir", *p.Display.ReceivedFilesDir)
		}
		if p.Display.DisplayWidth != nil {
			add(sec, "display_width", *p.Display.DisplayWidth)
		}
		if p.Display.TableWrapLines != nil {
			add(sec, "table_wrap_lines", *p.Display.TableWrapLines)
		}
		if p.Display.TableStyle != nil {
			add(sec, "table_style", *p.Display.TableStyle)
		}
		if p.Telegram != nil {
			add(sec, "long_poll_timeout", p.Telegram.LongPollTimeout)
		}
	}
	if len(cfg.Behavior.StopAliases) > 0 {
		add("behavior", "stop_aliases", cfg.Behavior.StopAliases)
	}
	if cfg.Behavior.EnableStopAliases != nil {
		add("behavior", "enable_stop_aliases", *cfg.Behavior.EnableStopAliases)
	}

	// sessions
	add("sessions", "dir", cfg.Sessions.Dir)
	if cfg.Sessions.CompactionThreshold != nil {
		add("sessions", "compaction_threshold", *cfg.Sessions.CompactionThreshold)
	}
	add("sessions", "compaction_max_tokens", cfg.Sessions.CompactionMaxTokens)
	add("sessions", "compaction_min_messages", cfg.Sessions.CompactionMinMessages)
	if cfg.Sessions.CompactionHandoffMsg != nil {
		add("sessions", "compaction_handoff_msg", *cfg.Sessions.CompactionHandoffMsg)
	}
	if cfg.Sessions.CompactionPreserveMessages != nil {
		add("sessions", "compaction_preserve_messages", *cfg.Sessions.CompactionPreserveMessages)
	}
	add("sessions", "max_system_prompt_chars_file", cfg.Sessions.MaxSystemPromptFile)
	add("sessions", "max_system_prompt_chars_total", cfg.Sessions.MaxSystemPromptTotal)
	if cfg.Sessions.BranchOrientationFacetPrompt != nil {
		add("sessions", "branch_orientation_facet_prompt", *cfg.Sessions.BranchOrientationFacetPrompt)
	}
	if cfg.Sessions.BranchOrientationHeadlessPrompt != nil {
		add("sessions", "branch_orientation_headless_prompt", *cfg.Sessions.BranchOrientationHeadlessPrompt)
	}
	add("sessions", "max_live_sessions", cfg.Sessions.MaxLiveSessions)
	if cfg.Sessions.IdleTimeout != "" {
		add("sessions", "idle_timeout", cfg.Sessions.IdleTimeout)
	}

	// memory
	if len(cfg.Memory.Sources) > 0 {
		add("memory", "sources", fmt.Sprintf("(%d configured)", len(cfg.Memory.Sources)))
	}
	if d := DerefStr(cfg.Memory.ReindexDebounce); d != "" {
		add("memory", "reindex_debounce", d)
	}
	add("memory", "conversation_weight", DerefFloat(cfg.Memory.ConversationWeight))
	add("memory", "search_limit", DerefInt(cfg.Memory.SearchLimit))

	// logging
	add("logging", "level", cfg.Logging.Level)
	add("usage_hold", "threshold", cfg.UsageHold.Threshold)
	add("usage_hold", "resume_max_idle", cfg.UsageHold.ResumeMaxIdle)
	add("usage_reset", "auto_use_before", cfg.UsageReset.AutoUseBefore)
	add("logging", "event_file", cfg.Logging.EventFile)
	add("logging", "api_file", cfg.Logging.APIFile)
	add("logging", "api_db", cfg.Logging.APIDB)
	add("logging", "api_shadow_db", cfg.Logging.APIShadowDB)
	add("logging", "conversation_log", DerefBool(cfg.Logging.ConversationLog))
	add("logging", "full_payload", cfg.Logging.FullPayload)
	if cfg.Logging.PayloadFile != "" {
		add("logging", "payload_file", cfg.Logging.PayloadFile)
	}
	add("debug", "messages_in_log", cfg.Debug.MessagesInLog)
	add("debug", "extra_ccstream_logging", DerefBool(cfg.Debug.ExtraCcstreamLogging))
	add("debug", "extra_telegram_logging", DerefBool(cfg.Debug.ExtraTelegramLogging))
	add("debug", "extra_inbox_logging", DerefBool(cfg.Debug.ExtraInboxLogging))
	add("logging", "warning_window_duration", cfg.Logging.WarningWindowDuration)
	add("logging", "log_rotation", DerefBool(cfg.Logging.LogRotation))
	add("logging", "rotation_period", cfg.Logging.RotationPeriod)
	add("logging", "retention_period", cfg.Logging.RetentionPeriod)
	add("logging", "rotation_max_line_size", cfg.Logging.RotationMaxLineSize)
	if cfg.Logging.ArchiveDir != "" {
		add("logging", "archive_dir", cfg.Logging.ArchiveDir)
	}

	// http
	add("http", "bind", cfg.HTTP.Bind)
	add("http", "port", cfg.HTTP.Port)
	add("http", "graceful_shutdown_timeout", cfg.HTTP.GracefulShutdownTimeout)

	// tools
	add("tools", "max_result_chars", cfg.Tools.MaxResultChars)
	add("tools", "temp_dir", cfg.Tools.TempDir)
	add("tools", "tmux_cols", cfg.Tools.TmuxCols)
	add("tools", "tmux_rows", cfg.Tools.TmuxRows)
	add("tools", "exec_auto_background", cfg.Tools.ExecAutoBackground)
	add("tools", "exec_default_timeout", cfg.Tools.ExecDefaultTimeout)
	add("tools", "user_command_timeout", cfg.Tools.UserCommandTimeout)
	add("tools", "max_spawn_depth", cfg.Tools.MaxSpawnDepth)
	add("tools", "max_summary_chars", cfg.Tools.MaxSummaryChars)
	add("tools", "max_summary_input_chars", cfg.Tools.MaxSummaryInputChars)
	add("tools", "max_image_pixels", cfg.Tools.MaxImagePixels)
	add("tools", "auto_summarise", cfg.Tools.AutoSummarise)
	add("tools", "web_fetch_max_bytes", cfg.Tools.WebFetchMaxBytes)
	add("tools", "max_concurrent_spawns", cfg.Tools.MaxConcurrentSpawns)
	add("tools", "explore_max_depth", cfg.Tools.ExploreMaxDepth)
	add("tools", "explore_confine_reads", cfg.Tools.ExploreConfineReads)
	add("tools", "spawn_reserve_percent", cfg.Tools.SpawnReservePercent)
	add("tools", "tool_call_preview_chars", cfg.Tools.ToolCallPreviewChars)
	add("tools", "tmux_memory_check_interval", cfg.Tools.TmuxMemoryCheckInterval)
	add("tools", "tmux_memory_warn", cfg.Tools.TmuxMemoryWarn)
	add("tools", "tmux_memory_critical", cfg.Tools.TmuxMemoryCritical)
	add("tools", "tmux_memory_kill", cfg.Tools.TmuxMemoryKill)
	add("tools", "tmux_autopilot", cfg.Tools.TmuxAutopilot)
	add("tools", "tmux_watch_threshold", cfg.Tools.TmuxWatchThreshold)

	// environment
	add("environment", "enabled", DerefBool(cfg.Environment.Enabled))
	if docsPath := DerefStr(cfg.Environment.DocsPath); docsPath != "" {
		add("environment", "docs_path", docsPath)
	}

	// skills
	if cfg.Skills.Dir != "" {
		add("skills", "dir", cfg.Skills.Dir)
	}
	if len(cfg.Skills.ExtraDirs) > 0 {
		add("skills", "extra_dirs", cfg.Skills.ExtraDirs)
	}

	// tts
	for i, e := range cfg.TTS {
		prefix := fmt.Sprintf("tts[%d]", i)
		add(prefix, "id", e.ID)
		add(prefix, "format", e.Format)
		if e.Endpoint != "" {
			add(prefix, "endpoint", e.Endpoint)
		}
		if e.Model != "" {
			add(prefix, "model", e.Model)
		}
		if e.Voice != "" {
			add(prefix, "voice", e.Voice)
		}
		if e.Rate != 0 {
			add(prefix, "rate", e.Rate)
		}
		if e.Priority != 0 {
			add(prefix, "priority", e.Priority)
		}
		if e.Fallback != nil {
			add(prefix, "fallback", *e.Fallback)
		}
		if e.MaxChars != 0 {
			add(prefix, "max_chars", e.MaxChars)
		}
		if e.LocalSpeedControl {
			add(prefix, "local_speed_control", true)
		}
	}
	// stt
	for i, e := range cfg.STT {
		prefix := fmt.Sprintf("stt[%d]", i)
		add(prefix, "id", e.ID)
		add(prefix, "format", e.Format)
		if e.Endpoint != "" {
			add(prefix, "endpoint", e.Endpoint)
		}
		if e.Model != "" {
			add(prefix, "model", e.Model)
		}
	}

	// debug
	add("debug", "log_api_key_suffix", cfg.Debug.LogAPIKeySuffix)

	// database

	// message_transforms
	if len(cfg.MessageTransforms) > 0 {
		add("message_transforms", fmt.Sprintf("(%d rules)", len(cfg.MessageTransforms)), "")
	}

	// blocked_paths
	if len(cfg.BlockedPaths) > 0 {
		add("blocked_paths", fmt.Sprintf("(%d paths)", len(cfg.BlockedPaths)), "")
	}

	return rows
}

// addOperatorRows adds the operator-gate display rows for one access block,
// next to allowed_users (#2279): operator_users when set, and
// non_operator_commands whenever configured (an explicitly empty list is shown —
// it means non-operators may run no command — while an unset one shows
// nothing and falls back to the default list).
func addOperatorRows(add func(key string, val interface{}), access AccessConfig) {
	if len(access.OperatorUsers) > 0 {
		add("operator_users", access.OperatorUsers)
	}
	if access.NonOperatorCommands != nil {
		add("non_operator_commands", access.NonOperatorCommands)
	}
}

// collectAgentRows returns the standard set of agent config display rows.
func collectAgentRows(agent AgentConfig) []configRow {
	var rows []configRow
	add := func(key string, val interface{}) {
		rows = append(rows, configRow{"agent", key, formatValue(val)})
	}
	add("id", agent.ID)
	add("workspace", agent.Workspace)

	if len(agent.System.SystemFiles) > 0 {
		add("system_files", agent.System.SystemFiles)
	}
	if len(agent.Skills.ExtraDirs) > 0 {
		add("skills.extra_dirs", agent.Skills.ExtraDirs)
	}
	add("duplicate_messages", agent.Loop.DuplicateMessages)
	if agent.Sessions.BranchOrientationFacetPrompt != nil {
		add("branch_orientation_facet_prompt", *agent.Sessions.BranchOrientationFacetPrompt)
	}
	if agent.Sessions.BranchOrientationHeadlessPrompt != nil {
		add("branch_orientation_headless_prompt", *agent.Sessions.BranchOrientationHeadlessPrompt)
	}
	for _, p := range agent.Platforms {
		sec := "platforms." + p.ID
		if p.Bot != "" {
			add(sec+".bot", p.Bot)
		}
		if len(p.FacetBots) > 0 {
			add(sec+".facet_bots", p.FacetBots)
		}
		if len(p.Access.AllowedUsers) > 0 {
			add(sec+".allowed_users", p.Access.AllowedUsers)
		}
		addOperatorRows(func(key string, val interface{}) { add(sec+"."+key, val) }, p.Access)
	}
	tg := agent.Platform("telegram")
	if agent.Loop.MaxToolLoops != nil {
		add("max_tool_loops", *agent.Loop.MaxToolLoops)
	}
	if agent.Loop.MaxOutputTokens != nil {
		add("max_output_tokens", *agent.Loop.MaxOutputTokens)
	}
	if agent.Voice.TTS != nil {
		add("tts", *agent.Voice.TTS)
	}
	if agent.Voice.TTSOrder != nil {
		add("tts_order", strings.Join(agent.Voice.TTSOrder, ", "))
	}
	if agent.Voice.STT != nil {
		add("stt", *agent.Voice.STT)
	}
	if agent.Voice.TTSRate != nil {
		add("tts_rate", *agent.Voice.TTSRate)
	}
	if agent.Notify.InjectAgentWarnings != nil {
		add("inject_agent_warnings", string(*agent.Notify.InjectAgentWarnings))
	}
	if agent.Notify.InjectChatWarnings != nil {
		add("inject_chat_warnings", string(*agent.Notify.InjectChatWarnings))
	}
	if agent.Notify.RateLimitNotifyTo != nil {
		add("rate_limit_notify_to", *agent.Notify.RateLimitNotifyTo)
	}
	if agent.Notify.UsageResetWarnHours != nil {
		add("usage_reset_warning_hours", *agent.Notify.UsageResetWarnHours)
	}
	if agent.Notify.UsageWarningLevels != nil {
		add("usage_warning_levels", *agent.Notify.UsageWarningLevels)
	}
	if agent.Notify.CacheBustNotify != nil {
		add("cache_bust_notify", *agent.Notify.CacheBustNotify)
	}
	if agent.Notify.StartupNotify != nil {
		add("startup_notify", *agent.Notify.StartupNotify)
	}
	if agent.Notify.CompactionNotify != nil {
		add("compaction_notify", *agent.Notify.CompactionNotify)
	}
	if agent.Notify.TaskListNotify != nil {
		add("task_list_notify", *agent.Notify.TaskListNotify)
	}
	if agent.Notify.CompactionDebug != nil {
		add("compaction_debug", *agent.Notify.CompactionDebug)
	}
	if agent.Notify.WarningMaxPerWindow != nil {
		add("warning_max_per_window", *agent.Notify.WarningMaxPerWindow)
	}
	if agent.Behavior.SteerMode != nil {
		add("steer_mode", *agent.Behavior.SteerMode)
	}
	if agent.Behavior.MaxConcurrentTurns != nil {
		add("max_concurrent_turns", *agent.Behavior.MaxConcurrentTurns)
	}
	if agent.Sessions.FacetNoCompact != nil {
		add("facet_no_compact", *agent.Sessions.FacetNoCompact)
	}
	if agent.Sessions.MaxLiveSessions != nil {
		add("max_live_sessions", *agent.Sessions.MaxLiveSessions)
	}
	if agent.Display.ShowToolCalls != nil {
		add("show_tool_calls", string(*agent.Display.ShowToolCalls))
	}
	if agent.Display.ShowThinking != nil {
		add("show_thinking", string(*agent.Display.ShowThinking))
	}
	if tg != nil && tg.Display.DisplayWidth != nil {
		add("platforms.telegram.display_width", *tg.Display.DisplayWidth)
	}
	if tg != nil && tg.Display.TableWrapLines != nil {
		add("platforms.telegram.table_wrap_lines", *tg.Display.TableWrapLines)
	}
	if tg != nil && tg.Display.TableStyle != nil {
		add("platforms.telegram.table_style", *tg.Display.TableStyle)
	}
	if agent.Debug.MessagesInLog != nil {
		add("messages_in_log", *agent.Debug.MessagesInLog)
	}
	if agent.Environment.Enabled != nil {
		add("environment.enabled", *agent.Environment.Enabled)
	}
	if agent.Environment.DocsPath != nil {
		add("environment.docs_path", *agent.Environment.DocsPath)
	}
	if tg != nil && tg.Display.ReceivedFilesDir != nil && *tg.Display.ReceivedFilesDir != "" {
		add("platforms.telegram.received_files_dir", *tg.Display.ReceivedFilesDir)
	}
	if agent.Display.InjectedMessageHeader != nil && *agent.Display.InjectedMessageHeader != "" {
		add("injected_message_header", *agent.Display.InjectedMessageHeader)
	}
	if agent.Display.Statusline != nil && *agent.Display.Statusline != "" {
		add("statusline", *agent.Display.Statusline)
	}
	if agent.Sessions.CompactionPreserveMessages != nil {
		add("compaction_preserve_messages", *agent.Sessions.CompactionPreserveMessages)
	}
	for name, model := range agent.Groups.Groups {
		add("groups."+name, model)
	}
	if agent.Keepalive.Enabled != nil {
		add("keepalive.enabled", *agent.Keepalive.Enabled)
	}
	if agent.Keepalive.Interval != nil {
		add("keepalive.interval", *agent.Keepalive.Interval)
	}
	if agent.Keepalive.Prompt != nil {
		add("keepalive.prompt", *agent.Keepalive.Prompt)
	}
	if agent.Keepalive.MaxUserIdle != nil {
		add("keepalive.max_user_idle", *agent.Keepalive.MaxUserIdle)
	}
	if agent.Keepalive.Timeout != nil {
		add("keepalive.timeout", *agent.Keepalive.Timeout)
	}
	if agent.Background.Enabled != nil {
		add("background.enabled", *agent.Background.Enabled)
	}
	if agent.Background.Interval != nil {
		add("background.interval", *agent.Background.Interval)
	}
	if agent.Background.Prompt != nil {
		add("background.prompt", *agent.Background.Prompt)
	}
	if agent.Reflection.Interval != nil {
		add("reflection.interval", *agent.Reflection.Interval)
	}
	if agent.Reflection.IntervalEnabled != nil {
		add("reflection.interval_enabled", *agent.Reflection.IntervalEnabled)
	}
	if agent.Reflection.IntervalPrompt != nil {
		add("reflection.interval_prompt", *agent.Reflection.IntervalPrompt)
	}
	if agent.Maintenance.ConsolidationTime != nil {
		add("maintenance.consolidation_time", *agent.Maintenance.ConsolidationTime)
	}
	if agent.Maintenance.ConsolidationEnabled != nil {
		add("maintenance.consolidation_enabled", *agent.Maintenance.ConsolidationEnabled)
	}
	if agent.Maintenance.ConsolidationPrompt != nil {
		add("maintenance.consolidation_prompt", *agent.Maintenance.ConsolidationPrompt)
	}
	if agent.Maintenance.ResetTime != nil {
		add("maintenance.reset_time", *agent.Maintenance.ResetTime)
	}
	if agent.Maintenance.ResetIdleGuard != nil {
		add("maintenance.reset_idle_guard", *agent.Maintenance.ResetIdleGuard)
	}
	if agent.Reflection.SessionEndEnabled != nil {
		add("reflection.session_end_enabled", *agent.Reflection.SessionEndEnabled)
	}
	if agent.Reflection.SessionEndPrompt != nil {
		add("reflection.session_end_prompt", *agent.Reflection.SessionEndPrompt)
	}
	if len(agent.BlockedPaths) > 0 {
		add("blocked_paths", fmt.Sprintf("(%d paths)", len(agent.BlockedPaths)))
	}
	return rows
}

// formatTableBySection groups rows by Section and emits a separate table for
// each group, headed by [section]. Each table has only KEY/VALUE columns.
// Section order is preserved from insertion.
func formatTableBySection(rows []configRow) string {
	// Collect sections in insertion order.
	var sections []string
	seen := map[string]bool{}
	grouped := map[string][]configRow{}
	for _, r := range rows {
		if !seen[r.Section] {
			seen[r.Section] = true
			sections = append(sections, r.Section)
		}
		grouped[r.Section] = append(grouped[r.Section], r)
	}

	cols := []display.Column{
		{Header: "KEY"},
		{Header: "VALUE"},
	}

	var parts []string
	for _, sec := range sections {
		sRows := grouped[sec]
		tableRows := make([][]string, len(sRows))
		for i, r := range sRows {
			tableRows[i] = []string{r.Key, r.Value}
		}
		parts = append(parts, "["+sec+"]\n"+display.MarkdownTable(cols, tableRows))
	}
	return strings.Join(parts, "\n\n")
}

// formatValue converts a config value to its display string.
func formatValue(val interface{}) string {
	if s, ok := val.(string); ok {
		return s
	}
	return fmt.Sprintf("%v", val)
}

// displayConfig is a struct used for TOML marshaling that includes
// only the relevant sections for a given agent.
type displayConfig struct {
	Agent       AgentConfig       `toml:"agent"`
	Platforms   []PlatformConfig  `toml:"platforms"`
	Sessions    SessionsConfig    `toml:"sessions"`
	Memory      MemoryConfig      `toml:"memory"`
	HTTP        HTTPConfig        `toml:"http"`
	Logging     LoggingConfig     `toml:"logging"`
	Tools       ToolsConfig       `toml:"tools"`
	Environment EnvironmentConfig `toml:"environment"`
	Skills      SkillsConfig      `toml:"skills"`
	TTS         []TTSConfig       `toml:"tts"`
	STT         []STTConfig       `toml:"stt"`
	Debug       DebugConfig       `toml:"debug"`
}

// FormatConfigTOML returns a TOML-marshalable representation of the running
// config for the given agent. Secrets are redacted.
func FormatConfigTOML(cfg *Config, agent AgentConfig) string {
	dc := displayConfig{
		Agent:       agent,
		Platforms:   cfg.Platforms,
		Sessions:    cfg.Sessions,
		Memory:      cfg.Memory,
		HTTP:        cfg.HTTP,
		Logging:     cfg.Logging,
		Tools:       cfg.Tools,
		Environment: cfg.Environment,
		Skills:      cfg.Skills,
		TTS:         cfg.TTS,
		STT:         cfg.STT,
		Debug:       cfg.Debug,
	}

	var buf bytes.Buffer
	enc := toml.NewEncoder(&buf)
	if err := enc.Encode(dc); err != nil {
		return fmt.Sprintf("# error marshaling config: %v", err)
	}
	return strings.TrimRight(buf.String(), "\n")
}
