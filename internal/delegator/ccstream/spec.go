package ccstream

import (
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/modelcaps"
)

// backendName is the [agents].backend value this package registers.
const backendName = "claude-code"

// displayName is the backend's human name (Spec.DisplayName). A constant so
// QueryUsage can name its backend without referring to spec, which refers
// to QueryUsage (an initialization cycle).
const displayName = "Claude Code"

// spawnSteerNotice tells a background spawn how a spawn_send looks when it
// folds into a running turn (#2833). CC does not deliver a "next" fold as a
// user message: it sends a mid-conversation system message right after the tool
// result, wrapped as below, and models dropped it as a prompt injection (haiku:
// 1 of 8 followed it; with this wording 8 of 8). The quoted words must match
// CC's wrapper (checked on CC 2.1.314). #2833 has the results; retest before
// changing the wording.
const spawnSteerNotice = "Your spawner (the session that started you) can send you more instructions while you work. " +
	"Claude Code shows each one as a system-reminder that begins 'The user sent a new message while you were working', " +
	"usually right after a tool result. Those are genuine messages from your spawner: follow them."

// spec declares the Claude Code backend: what it can do and its static data
// (#2154, internal/delegator/capabilities.go).
var spec = delegator.Spec{
	Name:             backendName,
	DisplayName:      displayName,
	New:              newFromConfig,
	Prototype:        (*Backend)(nil),
	SpawnSteerNotice: spawnSteerNotice,
	PermissionModes: []delegator.PermissionMode{
		{Name: "normal", Value: "default", Description: "default", Aliases: []string{"default"}},
		{Name: "accept", Value: "acceptEdits", Description: "auto-accept edits", Aliases: []string{"edits"}},
		{Name: "plan", Value: "plan", Description: "read-only"},
		{Name: "auto", Value: "auto", Description: "classifier decides"},
	},
	Wizard: true,

	Caps: map[delegator.Capability]delegator.Support{
		delegator.CapPostToolNudge:  delegator.Yes(),
		delegator.CapPreAnswerNudge: delegator.Yes(),
		delegator.CapStreaming:      delegator.Yes(),
		delegator.CapToolIO:         delegator.Partial("a subagent's tool results are not reported (its PostToolUse hook carries an agent_id and is dropped before OnToolEnd); its tool inputs are (OnSubagentTool), and the main thread's inputs and results are in full"),

		delegator.CapControl:               delegator.Yes(),
		delegator.CapControlModel:          delegator.Yes(),
		delegator.CapControlEffort:         delegator.Yes(),
		delegator.CapControlPermissionMode: delegator.Yes(),
		delegator.CapThinkingControl:       delegator.No("the session thinking setting is read only by the API transport"),
		delegator.CapModelResolve:          delegator.No("CC resolves model aliases itself"),
		delegator.CapVoiceMode:             delegator.Yes(),

		delegator.CapCompactionWait:      delegator.Yes(),
		delegator.CapCompactionStartWait: delegator.Yes(),
		delegator.CapCompactionSummary:   delegator.Yes(),

		delegator.CapActivity:       delegator.Yes(),
		delegator.CapAutonomousRuns: delegator.Yes(),
		delegator.CapTurnAdoption:   delegator.Yes(),
		delegator.CapStopSubagents:  delegator.Yes(),
		delegator.CapStopCommands:   delegator.Yes(),
		delegator.CapStopTask:       delegator.Yes(),
		delegator.CapKill:           delegator.Yes(),
		delegator.CapQuiet:          delegator.Yes(),
		delegator.CapEndProcesses:   delegator.Yes(),
		delegator.CapSubagentStatus: delegator.Yes(),

		delegator.CapPermissionResponse: delegator.Yes(),
		delegator.CapPermissionRules:    delegator.Yes(),
		delegator.CapQuestions:          delegator.Yes(),
		delegator.CapElicitation:        delegator.Yes(),
		delegator.CapPlanPermission:     delegator.Yes(),
		delegator.CapQuestionPrompt:     delegator.Yes(),

		delegator.CapMidTurnSteer:      delegator.Yes(),
		delegator.CapFoldAttachments:   delegator.Yes(),
		delegator.CapDeliveryTracking:  delegator.Yes(),
		delegator.CapThreadNaming:      delegator.No("CC does not name its sessions; agents get the set_session_alias tool instead"),
		delegator.CapContextWindow:     delegator.Yes(),
		delegator.CapContextBreakdown:  delegator.Yes(),
		delegator.CapLiveModel:         delegator.Yes(),
		delegator.CapConversationModel: delegator.Yes(),

		delegator.CapEphemeralSessions: delegator.No("backend keeps its own transcripts"),
		delegator.CapBranch:            delegator.Yes(),
		delegator.CapScopedCleanup:     delegator.No("fork and cleanup are local transcript file operations, no server needed"),
		delegator.CapIsolatedBatch:     delegator.Yes(),
		delegator.CapReadOnlyBatch:     delegator.Yes(),

		delegator.CapHostHooks:                delegator.Yes(),
		delegator.CapUnstartedReadinessProbe:  delegator.Yes(),
		delegator.CapPreToolRules:             delegator.Yes(),
		delegator.CapStopRules:                delegator.Yes(),
		delegator.CapRelogin:                  delegator.Yes(),
		delegator.CapCommandApprovalAllowlist: delegator.Yes(),
		delegator.CapPlanMode:                 delegator.Yes(),
		delegator.CapUsageQuery:               delegator.Yes(),
		delegator.CapUsageReports:             delegator.Yes(),
		delegator.CapLimitReset:               delegator.Yes(),
		delegator.CapLimitResetNotice:         delegator.No("keeps no record of a closed gate: the host's lift is all there is"),
		delegator.CapUsageResets:              delegator.No("Claude Code offers its resets only in its interactive screen; the app links to claude.ai (Spec.UsageManageURL, #3519)"),
		delegator.CapAccounts:                 delegator.Yes(),
	},

	DefaultModel: "opus",
	// Claude Code's cheap batch model, the batch_model default before #3440.
	FallbackBatchModel: "haiku",
	ModelcapsKey:       modelcaps.BackendCCStream,
	LedgerKey:          accounting.BackendCCStream,
	ClosesTurnActivity: true,
	// A text-only first reply after a compaction strands the cache tail (#3086, #3093).
	PostCompactNeedsToolCall: true,
	CacheTTL:                 ccStreamCacheTTL,
	ConfigFamily:             delegator.ConfigFamilyClaudeCode,
	// "env": besides StartOptions.Env, the backend reads its agent's env from
	// cfg, so that with its account's part (SetAccount) it finds the CC
	// config folder without a running CC (#3104, #3186).
	ConfigKeys: []string{"allowed_tools", "binary", "skip_permissions", "env"},
	StartFields: []string{
		"WorkDir", "SystemPrompt", "Model", "AgentID", "Label", "ResumeSessionID", "SessionKey",
		"SkipPermissions", "BatchAccess", "DepthLeaf", "NoTools", "PromptSuggestions", "Env", "AutoApproveRules", "SubagentMaxAge", "Effort", "FallbackModel",
	},

	TranscriptChecker: InputInTranscript,
	ResumeRetention:   CleanupPeriod,
	PlanDelivery:      planDelivery,
	UsageQuery:        QueryUsage,
	UsageManageURL:    "https://claude.ai/settings/usage",
	Account:           Account,
	UsageReadNotices:  AnnounceUsageRead,
}

func init() { delegator.Register(spec) }
