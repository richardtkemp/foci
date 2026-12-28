package config

import (
	"strings"
	"time"

	"foci/internal/timeutil"
)

// Resolved* types are concrete (non-pointer) versions of the pointer-based
// config sub-types. Produced by Resolve() with all defaults baked in.
// Consumers read fields directly — no DerefBool/DerefStr/DerefInt needed.

type ResolvedLoop struct {
	MaxOutputTokens               int
	MaxToolLoops                  int
	DuplicateMessages             bool
	BatchPartialAssistantMessages bool
	BatchPartialJoiner            string
	Streaming                     bool
}

// DefaultMaxToolLoops is agent_loop.max_tool_loops's documented default and
// DefaultExploreMaxDepth is tools.explore_max_depth's. Resolve applies them
// itself, so the budget is right for a config built without Load too (#2977:
// an unset max_tool_loops resolved to 0, and an API one-shot spawn then ran no
// model call at all).
const (
	DefaultMaxToolLoops    = 100
	DefaultExploreMaxDepth = 100
)

// positiveOr returns *p when it is set and above zero, else def. A tool-loop
// budget of 0 or less has always meant the default in the API turn loop.
func positiveOr(p *int, def int) int {
	if p == nil || *p <= 0 {
		return def
	}
	return *p
}

func resolveLoop(m AgentLoopConfig) ResolvedLoop {
	return ResolvedLoop{
		MaxOutputTokens:               DerefInt(m.MaxOutputTokens),
		MaxToolLoops:                  positiveOr(m.MaxToolLoops, DefaultMaxToolLoops),
		DuplicateMessages:             DerefBool(m.DuplicateMessages),
		BatchPartialAssistantMessages: DerefBool(m.BatchPartialAssistantMessages),
		BatchPartialJoiner:            DerefStr(m.BatchPartialJoiner),
		Streaming:                     DerefBoolDefault(m.Streaming, true),
	}
}

type ResolvedBehavior struct {
	SteerMode             bool // default true
	GroupThrottle         string
	TurnLockWarnThreshold string
	EnableStopAliases     bool // default true
	StopAliases           []string
	// MaxConcurrentTurns is the per-agent user-turn cap ([behavior]
	// max_concurrent_turns, overridable per agent). The all-agents cap
	// (max_concurrent_turns_all_agents) is global-only and read straight from
	// [behavior] by the gateway, so it deliberately has no resolved field.
	MaxConcurrentTurns int
	// PromptSuggestionMaxUsage is the plan usage percent at or above which
	// a Claude Code backend predicts no next prompt (#2931); 0, the default, is
	// off (#2951).
	PromptSuggestionMaxUsage int
	// StayBusyWaitThreshold is behavior.stay_busy_wait_threshold (#3112), a
	// duration string: how far ahead a wake, and how old a background command
	// or async result, still counts as waiting on something other than the
	// user. Parse with StayBusyWaitThresholdDuration.
	StayBusyWaitThreshold string
}

// DefaultStayBusyWaitThreshold is behavior.stay_busy_wait_threshold's
// default, also used when the value is empty or does not parse.
const DefaultStayBusyWaitThreshold = time.Hour

// StayBusyWaitThresholdDuration parses StayBusyWaitThreshold, falling back
// to DefaultStayBusyWaitThreshold for an empty, unparseable or non-positive
// value (validation rejects a bad value at load; this guards a config built
// without it).
func (b ResolvedBehavior) StayBusyWaitThresholdDuration() time.Duration {
	if d, err := time.ParseDuration(b.StayBusyWaitThreshold); err == nil && d > 0 {
		return d
	}
	return DefaultStayBusyWaitThreshold
}

// DefaultPromptSuggestionMaxUsage is behavior.prompt_suggestion_max_usage's
// default, for a config that never had its tag defaults applied.
const DefaultPromptSuggestionMaxUsage = 0

func derefIntOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

func resolveBehavior(m BehaviorConfig) ResolvedBehavior {
	return ResolvedBehavior{
		SteerMode:             DerefBool(m.SteerMode),
		GroupThrottle:         DerefStr(m.GroupThrottle),
		TurnLockWarnThreshold: DerefStr(m.TurnLockWarnThreshold),
		EnableStopAliases:     DerefBool(m.EnableStopAliases),
		StopAliases:           m.StopAliases,
		MaxConcurrentTurns:    DerefInt(m.MaxConcurrentTurns),

		PromptSuggestionMaxUsage: derefIntOr(m.PromptSuggestionMaxUsage, DefaultPromptSuggestionMaxUsage),
		StayBusyWaitThreshold:    DerefStr(m.StayBusyWaitThreshold),
	}
}

type ResolvedVoice struct {
	TTS             string
	STT             string
	TTSRate         float64
	TTSOrder        []string
	TTSReplacements map[string]string
	STTReplacements map[string]string
	// Hands-free voice input stream settings (#3018). Zero = unset.
	StreamEOTThreshold   float64
	StreamEOTTimeout     string
	StreamSilenceTimeout string
}

// TTSPreference is the voices this agent tries before the [[tts]] priority
// order (#2974): voice.tts, then voice.tts_order.
func (v ResolvedVoice) TTSPreference() []string {
	if v.TTS == "" {
		return v.TTSOrder
	}
	return append([]string{v.TTS}, v.TTSOrder...)
}

func resolveVoice(m VoiceConfig) ResolvedVoice {
	return ResolvedVoice{
		TTS:             DerefStr(m.TTS),
		STT:             DerefStr(m.STT),
		TTSRate:         DerefFloat(m.TTSRate),
		TTSOrder:        m.TTSOrder,
		TTSReplacements: m.TTSReplacements,
		STTReplacements: m.STTReplacements,

		StreamEOTThreshold:   DerefFloat(m.StreamEOTThreshold),
		StreamEOTTimeout:     DerefStr(m.StreamEOTTimeout),
		StreamSilenceTimeout: DerefStr(m.StreamSilenceTimeout),
	}
}

type ResolvedNudge struct {
	NudgeEnable                     bool // default true
	NudgeAutoExtract                bool // default false
	NudgeCooldown                   int
	NudgeMaxPerBatch                int
	NudgeMaxPerTurn                 int // 0 = unlimited
	NudgeExtractionModel            string
	NudgePreAnswerGate              bool
	NudgePreAnswerMinTools          int
	NudgeDefaultEnable              bool // default true
	NudgeDefaultFrequency           int
	NudgeDefaultScratchpadFrequency int
	NudgeDefaultBraindeadThreshold  int
	NudgeDefaultBraindeadPrompt     string
}

func resolveNudge(m NudgeConfig) ResolvedNudge {
	return ResolvedNudge{
		NudgeEnable:                     DerefBool(m.NudgeEnable),
		NudgeAutoExtract:                DerefBool(m.NudgeAutoExtract),
		NudgeCooldown:                   DerefInt(m.NudgeCooldown),
		NudgeMaxPerBatch:                DerefInt(m.NudgeMaxPerBatch),
		NudgeMaxPerTurn:                 DerefInt(m.NudgeMaxPerTurn),
		NudgeExtractionModel:            DerefStr(m.NudgeExtractionModel),
		NudgePreAnswerGate:              DerefBool(m.NudgePreAnswerGate),
		NudgePreAnswerMinTools:          DerefInt(m.NudgePreAnswerMinTools),
		NudgeDefaultEnable:              DerefBool(m.NudgeDefaultEnable),
		NudgeDefaultFrequency:           DerefInt(m.NudgeDefaultFrequency),
		NudgeDefaultScratchpadFrequency: DerefInt(m.NudgeDefaultScratchpadFrequency),
		NudgeDefaultBraindeadThreshold:  DerefInt(m.NudgeDefaultBraindeadThreshold),
		NudgeDefaultBraindeadPrompt:     DerefStr(m.NudgeDefaultBraindeadPrompt),
	}
}

type ResolvedSystem struct {
	SystemFiles []string
	Webhooks    map[string]WebhookConfig
}

func resolveSystem(m SystemConfig) ResolvedSystem {
	return ResolvedSystem{
		SystemFiles: m.SystemFiles,
		Webhooks:    m.Webhooks,
	}
}

type ResolvedTool struct {
	ExecAutoBackground  int
	MaxConcurrentSpawns int
	ExploreMaxDepth     int
	ExploreConfineReads bool // #3100
	SpawnReservePercent int
	MaxUploadFileSize   int64
	MaxFileReadBytes    int64
	HTTPMaxSpillBytes   int64
	WebFetchMaxBytes    int64
	TmuxAutopilot       bool
	TmuxWatchThreshold  string
	TmuxSessionTTL      string
	SearchProvider      string
	FetchProvider       string
	TodoFormat          string
	RemindDefaultTime   timeutil.ClockTime // when a day-only reminder is due (#3469)
	AllowTools          []string           // empty = no allowlist; see ToolPermitted
	DenyTools           []string           // union of the global and agent lists
	FileAllowedPaths    []string           // union of the global and agent lists (#3076)
}

func resolveTool(m ToolConfig) ResolvedTool {
	r := ResolvedTool{
		ExecAutoBackground:  DerefInt(m.ExecAutoBackground),
		MaxConcurrentSpawns: DerefInt(m.MaxConcurrentSpawns),
		ExploreMaxDepth:     positiveOr(m.ExploreMaxDepth, DefaultExploreMaxDepth),
		ExploreConfineReads: DerefBool(m.ExploreConfineReads),
		MaxUploadFileSize:   DerefInt64(m.MaxUploadFileSize),
		MaxFileReadBytes:    DerefInt64(m.MaxFileReadBytes),
		HTTPMaxSpillBytes:   DerefInt64(m.HTTPMaxSpillBytes),
		WebFetchMaxBytes:    DerefInt64(m.WebFetchMaxBytes),
		TmuxAutopilot:       DerefBool(m.TmuxAutopilot),
		TmuxWatchThreshold:  DerefStr(m.TmuxWatchThreshold),
		TmuxSessionTTL:      DerefStr(m.TmuxSessionTTL),
		SearchProvider:      DerefStr(m.SearchProvider),
		FetchProvider:       DerefStr(m.FetchProvider),
		TodoFormat:          DerefStr(m.TodoFormat),
	}
	// Set apart from the literal: with it inside, the literal has the same
	// shape as resolveNudge's and the dupl linter flags the pair.
	r.SpawnReservePercent = DerefInt(m.SpawnReservePercent)
	r.RemindDefaultTime = DefaultRemindTime
	if c, err := ParseClockTime(DerefStr(m.RemindDefaultTime)); err == nil {
		r.RemindDefaultTime = c // Validate has already refused a bad value
	}
	return r
}

// DefaultRemindTime is the built-in tools.remind_default_time (Dick
// 2026-12-22: "set default time to 8am when no time provided"). It covers a
// config built without Load, which has no tag defaults.
var DefaultRemindTime = timeutil.ClockTime{Hour: 8}

type ResolvedSummary struct {
	MaxResultChars       int
	MaxSummaryChars      int
	AutoSummarise        bool // default true
	SummaryContextTurns  int
	SummaryContextChars  int
	MaxSummaryInputChars int
	MaxImagePixels       int
}

func resolveSummary(m SummaryConfig) ResolvedSummary {
	return ResolvedSummary{
		MaxResultChars:       DerefInt(m.MaxResultChars),
		MaxSummaryChars:      DerefInt(m.MaxSummaryChars),
		AutoSummarise:        DerefBool(m.AutoSummarise),
		SummaryContextTurns:  DerefInt(m.SummaryContextTurns),
		SummaryContextChars:  DerefInt(m.SummaryContextChars),
		MaxSummaryInputChars: DerefInt(m.MaxSummaryInputChars),
		MaxImagePixels:       DerefInt(m.MaxImagePixels),
	}
}

type ResolvedCompaction struct {
	CompactionThreshold        float64 // flat fraction anchor (0.8 when unset)
	CompactionThresholdSet     bool    // true = user pinned a flat %; false = use the non-linear curve
	CompactionHandoffMsg       string
	CompactionPreserveMessages int
	FacetNoCompact             bool
	ReloadOnCompact            bool
	Quiet                      ResolvedQuietCompaction
	Precold                    ResolvedPrecoldCompaction
	ContextWindowTTL           time.Duration // reuse a stored backend-reported window this long; 0 = never (#3540)
	ContextWindowTimeout       time.Duration // wait for the backend's window report (#3540)
}

// ResolvedQuietCompaction is the resolved quiet-hours idle-compaction trigger
// (#2218). Window is the raw "HH:MM-HH:MM" string (parsed by the consumer via
// ParseQuietWindow); "" means the feature is off. MinIdle stays a duration
// string so the runner parses it per tick, like every other scheduler
// interval.
type ResolvedQuietCompaction struct {
	Window    string
	Threshold float64
	MinIdle   string
}

// DefaultQuietHours is the built-in compaction_quiet_hours window: quiet-hours
// compaction is ON by default (Dick 2026-10-07). An explicit "" turns it off,
// globally or per agent.
const DefaultQuietHours = "23:00-07:00"

// resolveQuietCompaction applies the quiet-trigger defaults itself (not via
// ApplyTagDefaults) so Resolve is correct for configs built without Load,
// e.g. struct literals in tests. An unset window (nil) takes the default; an
// explicit "" is the opt-out and stays empty.
func resolveQuietCompaction(m CompactionConfig) ResolvedQuietCompaction {
	window := DefaultQuietHours
	if m.CompactionQuietHours != nil {
		window = *m.CompactionQuietHours
	}
	threshold := 0.5
	if m.CompactionQuietThreshold != nil {
		threshold = *m.CompactionQuietThreshold
	}
	minIdle := "30m"
	if m.CompactionQuietMinIdle != nil && *m.CompactionQuietMinIdle != "" {
		minIdle = *m.CompactionQuietMinIdle
	}
	return ResolvedQuietCompaction{
		Window:    window,
		Threshold: threshold,
		MinIdle:   minIdle,
	}
}

// ResolvedPrecoldCompaction is the resolved pre-cold idle-compaction trigger
// (#1066): compact an idle session just before its prompt cache expires, when
// keepalive will not warm it again. Off by default (Dick, 2026-10-10). Lead
// stays a duration string so the runner parses it per tick, like MinIdle.
type ResolvedPrecoldCompaction struct {
	Enabled   bool
	Threshold float64
	Lead      string
}

// Built-in pre-cold defaults (#1066). They are applied in
// resolvePrecoldCompaction as well as by the tag defaults, so Resolve is
// correct for configs built without Load (struct literals in tests).
const (
	DefaultPrecoldThreshold = 0.5
	DefaultPrecoldLead      = "10m"
)

func resolvePrecoldCompaction(m CompactionConfig) ResolvedPrecoldCompaction {
	threshold := DefaultPrecoldThreshold
	if m.CompactionPrecoldThreshold != nil {
		threshold = *m.CompactionPrecoldThreshold
	}
	lead := DefaultPrecoldLead
	if m.CompactionPrecoldLead != nil && *m.CompactionPrecoldLead != "" {
		lead = *m.CompactionPrecoldLead
	}
	return ResolvedPrecoldCompaction{
		Enabled:   DerefBool(m.CompactionPrecold),
		Threshold: threshold,
		Lead:      lead,
	}
}

// Built-in context-window report defaults (#3540, Dick 2026-12-25), applied
// in resolveCompaction as well as by the tag defaults.
const (
	DefaultContextWindowTTL     = 24 * time.Hour
	DefaultContextWindowTimeout = 30 * time.Second
)

// resolveContextWindowTTL parses context_window_ttl; a zero duration is kept
// (it turns the reuse off), unlike durationOr.
func resolveContextWindowTTL(s string) time.Duration {
	if d, err := time.ParseDuration(s); err == nil && d >= 0 {
		return d
	}
	return DefaultContextWindowTTL
}

func resolveCompaction(m CompactionConfig) ResolvedCompaction {
	threshold := 0.8
	if m.CompactionThreshold != nil {
		threshold = *m.CompactionThreshold
	}
	return ResolvedCompaction{
		CompactionThreshold:        threshold,
		CompactionThresholdSet:     m.CompactionThreshold != nil,
		CompactionHandoffMsg:       DerefStr(m.CompactionHandoffMsg),
		CompactionPreserveMessages: DerefInt(m.CompactionPreserveMessages),
		FacetNoCompact:             DerefBool(m.FacetNoCompact),
		ReloadOnCompact:            m.ReloadOnCompact == nil || *m.ReloadOnCompact, // default ON
		Quiet:                      resolveQuietCompaction(m),
		Precold:                    resolvePrecoldCompaction(m),
		ContextWindowTTL:           resolveContextWindowTTL(DerefStr(m.ContextWindowTTL)),
		ContextWindowTimeout:       durationOr(DerefStr(m.ContextWindowTimeout), DefaultContextWindowTimeout),
	}
}

type ResolvedDebug struct {
	LogAPIKeySuffix bool
	MessagesInLog   bool
}

func resolveDebug(m DebugConfig) ResolvedDebug {
	return ResolvedDebug{
		LogAPIKeySuffix: DerefBool(m.LogAPIKeySuffix),
		MessagesInLog:   DerefBool(m.MessagesInLog),
	}
}

type ResolvedEnvironment struct {
	Enabled  bool
	DocsPath string
}

func resolveEnvironment(m EnvironmentConfig) ResolvedEnvironment {
	return ResolvedEnvironment{
		Enabled:  DerefBool(m.Enabled),
		DocsPath: DerefStr(m.DocsPath),
	}
}

type ResolvedKeepalive struct {
	Enabled          bool
	Interval         string
	Prompt           string
	WarmOpenAppChats bool
	MaxUserIdle      string
	Timeout          string // keepalive turn timeout (#2489); "" = default 2m
	ForceInSession   bool   // force in-session (no backend fork) even on a fork-capable backend
}

// ResolveKeepaliveFor is the agent's effective keepalive config: the agent's
// [keepalive] overlaid on the global one. The ONE merge of the two — the
// runtime (Resolve) and /prompts both read it, so /prompts cannot show a
// different keepalive prompt from the one that runs (#1351 F1).
func ResolveKeepaliveFor(cfg *Config, acfg AgentConfig) ResolvedKeepalive {
	return resolveKeepalive(Merge(acfg.Keepalive, cfg.Keepalive))
}

func resolveKeepalive(m KeepaliveConfig) ResolvedKeepalive {
	return ResolvedKeepalive{
		Enabled:          DerefBool(m.Enabled),
		Interval:         DerefStr(m.Interval),
		Prompt:           DerefStr(m.Prompt),
		WarmOpenAppChats: DerefBool(m.WarmOpenAppChats),
		MaxUserIdle:      DerefStr(m.MaxUserIdle),
		Timeout:          DerefStr(m.Timeout),
		ForceInSession:   DerefBool(m.ForceInSession),
	}
}

type ResolvedScheduler struct {
	TickInterval string // default "30s"
}

func resolveScheduler(m SchedulerConfig) ResolvedScheduler {
	return ResolvedScheduler{
		TickInterval: DerefStr(m.TickInterval),
	}
}

type ResolvedBackground struct {
	Enabled          bool
	Interval         string
	Prompt           string
	CanRunBackground string
	ForceInSession   bool // force in-session (no backend fork) even on a fork-capable backend
}

func resolveBackground(m BackgroundConfig) ResolvedBackground {
	return ResolvedBackground{
		Enabled:          DerefBool(m.Enabled),
		Interval:         DerefStr(m.Interval),
		Prompt:           DerefStr(m.Prompt),
		CanRunBackground: DerefStr(m.CanRunBackground),
		ForceInSession:   DerefBool(m.ForceInSession),
	}
}

type ResolvedReflection struct {
	IntervalEnabled       bool // default true
	Interval              string
	IntervalPrompt        string
	SessionEndEnabled     bool // default true
	SessionEndPrompt      string
	CompactionEnabled     bool // default true
	CompactionPrompt      string
	NotifyOnSkillCreation bool // default true
	ForceInSession        bool // force interval reflection in-session (no backend fork) even on a fork-capable backend
}

func resolveReflection(m ReflectionConfig) ResolvedReflection {
	return ResolvedReflection{
		IntervalEnabled:       DerefBool(m.IntervalEnabled),
		Interval:              DerefStr(m.Interval),
		IntervalPrompt:        DerefStr(m.IntervalPrompt),
		SessionEndEnabled:     DerefBool(m.SessionEndEnabled),
		SessionEndPrompt:      DerefStr(m.SessionEndPrompt),
		CompactionEnabled:     DerefBool(m.CompactionEnabled),
		CompactionPrompt:      DerefStr(m.CompactionPrompt),
		NotifyOnSkillCreation: DerefBool(m.NotifyOnSkillCreation),
		ForceInSession:        DerefBool(m.ForceInSession),
	}
}

type ResolvedMaintenance struct {
	ConsolidationEnabled        bool // default true
	ConsolidationTime           string
	ConsolidationPrompt         string
	ConsolidationMaxIdle        string // default "1h"; skip consolidation if idle longer
	ResetTime                   string // "" = disabled
	ResetIdleGuard              string // default "55m"
	ConsolidationForceInSession bool   // force consolidation in-session/independent (no backend fork) even on a fork-capable backend
}

func resolveMaintenance(m MaintenanceConfig) ResolvedMaintenance {
	return ResolvedMaintenance{
		ConsolidationEnabled:        DerefBool(m.ConsolidationEnabled),
		ConsolidationTime:           DerefStr(m.ConsolidationTime),
		ConsolidationPrompt:         DerefStr(m.ConsolidationPrompt),
		ConsolidationMaxIdle:        DerefStr(m.ConsolidationMaxIdle),
		ResetTime:                   DerefStr(m.ResetTime),
		ResetIdleGuard:              DerefStr(m.ResetIdleGuard),
		ConsolidationForceInSession: DerefBool(m.ConsolidationForceInSession),
	}
}

type ResolvedMemorySearch struct {
	SearchBackend      string
	ReindexDebounce    string
	ConversationWeight float64
	SearchLimit        int
	SweepInterval      string
	TemporalDecay      bool
	DecayHalfLife      float64
	DecayBoost         float64
	EvergreenPatterns  []string
	DailyDigest        bool
}

func resolveMemorySearch(m MemoryConfig) ResolvedMemorySearch {
	return ResolvedMemorySearch{
		SearchBackend:      DerefStr(m.SearchBackend),
		ReindexDebounce:    DerefStr(m.ReindexDebounce),
		ConversationWeight: DerefFloat(m.ConversationWeight),
		SearchLimit:        DerefInt(m.SearchLimit),
		SweepInterval:      DerefStr(m.SweepInterval),
		TemporalDecay:      DerefBool(m.TemporalDecay),
		DecayHalfLife:      DerefFloat(m.DecayHalfLife),
		DecayBoost:         DerefFloat(m.DecayBoost),
		EvergreenPatterns:  m.EvergreenPatterns,
		DailyDigest:        DerefBool(m.DailyDigest),
	}
}

// ResolvedDepth is the resolved [depth] section (#2588).
type ResolvedDepth struct {
	Enabled bool
}

func resolveDepth(m DepthConfig) ResolvedDepth {
	return ResolvedDepth{Enabled: DerefBool(m.Enabled)}
}

// ResolvedJITMemory is the resolved [jit_memory] section (#3175). Wait is
// the parsed duration (3s when unset or unparsable); RunTimeout likewise
// (60s when unset, unparsable or not positive).
type ResolvedJITMemory struct {
	Enabled           bool
	SkipChars         int
	ContextChars      int
	ContextMessages   int
	TopN              int
	Wait              time.Duration
	RunTimeout        time.Duration // bounds one whole run (#3348)
	DedupeCompactions int
	InjectMaxChars    int
	SectionMaxChars   int
	QueryStrategy     string
	QueryModel        string
	JudgeModel        string
	// The judge call's settings (#3304). JudgeReasoningEffort "" and
	// JudgeProvider "" = the call's defaults (see JITMemoryConfig).
	JudgeReasoningEffort string
	JudgeMaxTokens       int
	JudgeProvider        string
	JudgeAllowFallbacks  bool
	// RecentDatedDays: with a wiki source, the days of dated files JIT
	// searches (#3335).
	RecentDatedDays int
	// The fork judge (#3402). JudgeMode "" = by the backend (fork where the
	// session can be forked with its tools blocked, else external);
	// CheapJudgeFirst is "true", "false" or "auto"; ForkScope "all" or
	// "new_turn".
	JudgeMode       string
	CheapJudgeFirst string
	ForkScope       string
}

// JIT judge modes, cheap-first settings and fork scopes (#3402).
const (
	JITJudgeFork     = "fork"
	JITJudgeExternal = "external"

	JITCheapFirstTrue  = "true"
	JITCheapFirstFalse = "false"
	JITCheapFirstAuto  = "auto"

	JITForkScopeAll     = "all"
	JITForkScopeNewTurn = "new_turn"
)

// DefaultJITRecentDatedDays is [jit_memory] recent_dated_days' default:
// today and yesterday (Dick 2026-12-02 Q20, "Wiki + recent dated").
const DefaultJITRecentDatedDays = 2

// DefaultJITJudgeMaxTokens is [jit_memory] judge_max_tokens' default: the
// answer cap the judge call had before the key existed.
const DefaultJITJudgeMaxTokens = 40

// DefaultJITMemoryWait is [jit_memory] wait's default.
const DefaultJITMemoryWait = 3 * time.Second

// DefaultJITRunTimeout is [jit_memory] run_timeout's default: the whole-run
// limit that was hardcoded before the key existed (#3348).
const DefaultJITRunTimeout = 60 * time.Second

func resolveJITMemory(m JITMemoryConfig) ResolvedJITMemory {
	wait := DefaultJITMemoryWait
	if d, err := time.ParseDuration(DerefStr(m.Wait)); err == nil && d >= 0 {
		wait = d
	}
	runTimeout := DefaultJITRunTimeout
	if d, err := time.ParseDuration(DerefStr(m.RunTimeout)); err == nil && d > 0 {
		runTimeout = d
	}
	return ResolvedJITMemory{
		Enabled:           DerefBool(m.Enabled),
		SkipChars:         intOr(m.SkipChars, 10),
		ContextChars:      intOr(m.ContextChars, 80),
		ContextMessages:   intOr(m.ContextMessages, 4),
		TopN:              positiveOr(m.TopN, 5),
		Wait:              wait,
		RunTimeout:        runTimeout,
		DedupeCompactions: intOr(m.DedupeCompactions, 3),
		InjectMaxChars:    positiveOr(m.InjectMaxChars, 3000),
		SectionMaxChars:   positiveOr(m.SectionMaxChars, 1200),
		QueryStrategy:     jitQueryStrategy(DerefStr(m.QueryStrategy)),
		QueryModel:        DerefStr(m.QueryModel),
		JudgeModel:        DerefStr(m.JudgeModel),

		JudgeReasoningEffort: strings.ToLower(strings.TrimSpace(DerefStr(m.JudgeReasoningEffort))),
		JudgeMaxTokens:       positiveOr(m.JudgeMaxTokens, DefaultJITJudgeMaxTokens),
		JudgeProvider:        strings.TrimSpace(DerefStr(m.JudgeProvider)),
		JudgeAllowFallbacks:  m.JudgeAllowFallbacks == nil || *m.JudgeAllowFallbacks,
		RecentDatedDays:      positiveOr(m.RecentDatedDays, DefaultJITRecentDatedDays),
		JudgeMode:            jitChoice(DerefStr(m.JudgeMode), "", JITJudgeFork, JITJudgeExternal),
		CheapJudgeFirst:      jitChoice(DerefStr(m.CheapJudgeFirst), JITCheapFirstAuto, JITCheapFirstTrue, JITCheapFirstFalse, JITCheapFirstAuto),
		ForkScope:            jitChoice(DerefStr(m.ForkScope), JITForkScopeAll, JITForkScopeAll, JITForkScopeNewTurn),
	}
}

// jitChoice normalises a [jit_memory] choice key: one of choices (case and
// surrounding space ignored), else def.
func jitChoice(s, def string, choices ...string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	for _, c := range choices {
		if s == c {
			return c
		}
	}
	return def
}

type ResolvedBrowser struct {
	Enabled              bool
	Headless             bool
	TimeoutSec           int
	UserDataDir          string
	ExecutablePath       string
	DOMStableSec         float64 // default 1.0
	DOMStableDiff        float64 // default 0.2
	Logins               bool
	LoginApprovalTimeout time.Duration
}

func resolveBrowser(m BrowserConfig) ResolvedBrowser {
	return ResolvedBrowser{
		Enabled:              DerefBool(m.Enabled),
		Headless:             DerefBool(m.Headless),
		TimeoutSec:           DerefInt(m.TimeoutSec),
		UserDataDir:          DerefStr(m.UserDataDir),
		ExecutablePath:       DerefStr(m.ExecutablePath),
		DOMStableSec:         DerefFloat(m.DOMStableSec),
		DOMStableDiff:        DerefFloat(m.DOMStableDiff),
		Logins:               DerefBool(m.Logins),
		LoginApprovalTimeout: loginApprovalTimeout(m.LoginApprovalTimeout),
	}
}

// loginApprovalTimeout falls back to the default for a value that would leave
// no time to answer.
func loginApprovalTimeout(s *string) time.Duration {
	if d, err := time.ParseDuration(DerefStr(s)); err == nil && d > 0 {
		return d
	}
	return 30 * time.Minute
}

type ResolvedDisplay struct {
	ShowToolCalls         string // ToolCallDisplay as string; "" = not configured
	ShowThinking          string // ShowThinking as string; "" = not configured
	StreamOutput          bool
	StreamInterval        string
	DisplayWidth          int
	TableWrapLines        int
	TableStyle            string
	ReceivedFilesDir      string
	InjectedMessageHeader string
	Statusline            string
}

func resolveDisplay(m DisplayConfig) ResolvedDisplay {
	var stc string
	if m.ShowToolCalls != nil {
		stc = string(*m.ShowToolCalls)
	}
	var st string
	if m.ShowThinking != nil {
		st = string(*m.ShowThinking)
	}
	return ResolvedDisplay{
		ShowToolCalls:         stc,
		ShowThinking:          st,
		StreamOutput:          DerefBool(m.StreamOutput),
		StreamInterval:        DerefStr(m.StreamInterval),
		DisplayWidth:          DerefInt(m.DisplayWidth),
		TableWrapLines:        DerefInt(m.TableWrapLines),
		TableStyle:            DerefStr(m.TableStyle),
		ReceivedFilesDir:      DerefStr(m.ReceivedFilesDir),
		InjectedMessageHeader: DerefStr(m.InjectedMessageHeader),
		Statusline:            DerefStr(m.Statusline),
	}
}

type ResolvedNotify struct {
	InjectAgentWarnings InjectionLevel // default InjectionOff
	InjectChatWarnings  InjectionLevel // default InjectionOff
	StartupNotify       bool           // default true
	CompactionNotify    bool           // default true
	TaskListNotify      bool           // default true
	CompactionDebug     bool           // default false
	WarningMaxPerWindow int            // default 3
	RateLimitNotifyTo   string         // default "all" (#3137; #1857)
	CacheBustNotify     bool           // default true (#2933)
	UsageWarningLevels  []int          // sorted; default 50..90,95..99 (#3145)
	UsageResetWarn      time.Duration  // before a banked reset expires; default 48h, 0 = never (#3519)
}

func resolveNotify(m NotifyConfig) ResolvedNotify {
	return ResolvedNotify{
		InjectAgentWarnings: m.InjectAgentWarningsLevel(),
		InjectChatWarnings:  m.InjectChatWarningsLevel(),
		StartupNotify:       m.StartupNotifyEnabled(),
		CompactionNotify:    m.CompactionNotifyEnabled(),
		TaskListNotify:      m.TaskListNotifyEnabled(),
		CompactionDebug:     m.CompactionDebugEnabled(),
		WarningMaxPerWindow: DerefInt(m.WarningMaxPerWindow),
		RateLimitNotifyTo:   m.RateLimitNotifyTarget(),
		CacheBustNotify:     m.CacheBustNotifyEnabled(),
		UsageWarningLevels:  m.UsageWarningLevelList(),
		UsageResetWarn:      m.UsageResetWarnBefore(),
	}
}

type ResolvedPermissions struct {
	AutoApproveRules           []string // union of global + per-agent patterns
	AutoApproveCommonReadonly  bool     // enable built-in read-only allowlist (default true)
	AutoApproveCommonSafeWrite bool     // enable built-in safe-write allowlist (default false)
}

func resolvePermissions(agent, global PermissionsConfig) ResolvedPermissions {
	// Union: both global and agent rules apply (not first-non-nil).
	seen := make(map[string]bool, len(agent.AutoApprove)+len(global.AutoApprove))
	var rules []string
	for _, r := range agent.AutoApprove {
		if !seen[r] {
			rules = append(rules, r)
			seen[r] = true
		}
	}
	for _, r := range global.AutoApprove {
		if !seen[r] {
			rules = append(rules, r)
			seen[r] = true
		}
	}

	// Bool: standard cascade (agent → global → default true).
	commonReadonly := true
	if p := First(agent.AutoApproveCommonReadonly, global.AutoApproveCommonReadonly); p != nil {
		commonReadonly = *p
	}

	// Bool: standard cascade (agent → global → default false). Safe-write is
	// opt-in because the rules aren't path-scoped — enabling it trusts the
	// agent not to target paths outside its workspace.
	commonSafeWrite := false
	if p := First(agent.AutoApproveCommonSafeWrite, global.AutoApproveCommonSafeWrite); p != nil {
		commonSafeWrite = *p
	}

	return ResolvedPermissions{
		AutoApproveRules:           rules,
		AutoApproveCommonReadonly:  commonReadonly,
		AutoApproveCommonSafeWrite: commonSafeWrite,
	}
}

// intOr is *p, or def when p is nil.
func intOr(p *int, def int) int {
	if p == nil {
		return def
	}
	return *p
}

// jitQueryStrategy normalises [jit_memory] query_strategy: raw, model or
// both; anything else (unset included) is both.
func jitQueryStrategy(s string) string {
	switch s {
	case "raw", "model":
		return s
	}
	return "both"
}
