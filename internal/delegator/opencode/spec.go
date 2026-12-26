package opencode

import (
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
)

// backendName is the [agents].backend value this package registers.
const backendName = "opencode"

// spec declares the OpenCode backend: what it can do and its static data
// (#2154, internal/delegator/capabilities.go).
var spec = delegator.Spec{
	Name:        backendName,
	DisplayName: "OpenCode",
	New:         newFromConfig,
	Prototype:   (*Backend)(nil),
	PermissionModes: []delegator.PermissionMode{
		{Name: "normal", Value: "default", Description: "ask for tool permissions"},
		{Name: "accept", Value: "acceptEdits", Description: "allow edits; ask for commands", Aliases: []string{"edits"}},
		{Name: "plan", Value: "plan", Description: "deny edits; allow reads"},
		{Name: "allow", Value: "bypassPermissions", Description: "allow all tools without review"},
	},
	Wizard: true,

	Caps: map[delegator.Capability]delegator.Support{
		delegator.CapPostToolNudge:  delegator.No("opencode exposes no per-tool point to inject a nudge at"),
		delegator.CapPreAnswerNudge: delegator.Yes(),
		delegator.CapStreaming:      delegator.Yes(),
		delegator.CapToolIO:         delegator.Partial("a subagent's (task tool's) tools are not reported: a child session's events give only its text"),

		delegator.CapControl:               delegator.Yes(),
		delegator.CapControlModel:          delegator.Yes(),
		delegator.CapControlEffort:         delegator.No("opencode has no effort setting; SendControl accepts and ignores the request"),
		delegator.CapControlPermissionMode: delegator.Yes(),
		delegator.CapThinkingControl:       delegator.No("the session thinking setting is read only by the API transport"),
		delegator.CapModelResolve:          delegator.No("model names pass through to opencode unresolved"),
		delegator.CapVoiceMode:             delegator.No("opencode has no effort setting to lower"),

		delegator.CapCompactionWait:      delegator.Yes(),
		delegator.CapCompactionStartWait: delegator.Yes(),
		delegator.CapCompactionSummary:   delegator.Yes(),

		delegator.CapActivity:       delegator.Yes(),
		delegator.CapAutonomousRuns: delegator.No("does not track background work"),
		delegator.CapTurnAdoption:   delegator.NotApplicable("no autonomous runs to adopt"),
		delegator.CapStopSubagents:  delegator.No("no API to stop a running subagent"),
		delegator.CapStopCommands:   delegator.No("no API to stop a background command"),
		delegator.CapStopTask:       delegator.No("no API to stop one running task"),
		delegator.CapKill:           delegator.No("spawn_kill closes its server session gracefully (#3303 covers Claude Code)"),
		delegator.CapQuiet:          delegator.No("a gentle stop interrupts its turn once (#3372 covers Claude Code; #3374 probes opencode)"),
		delegator.CapEndProcesses:   delegator.No("its server serves every session of the agent, so the processes it started are not one session's (#3401 covers Claude Code)"),
		delegator.CapSubagentStatus: delegator.Yes(),

		delegator.CapPermissionResponse: delegator.Yes(),
		delegator.CapPermissionRules:    delegator.No("\"always\" is sent as opencode's own remember flag, not a foci rule"),
		delegator.CapQuestions:          delegator.Yes(),
		delegator.CapElicitation:        delegator.No("opencode does not surface MCP elicitation requests"),
		delegator.CapPlanPermission:     delegator.No("plan approval is not a permission request on opencode"),
		delegator.CapQuestionPrompt:     delegator.Yes(),

		delegator.CapMidTurnSteer:      delegator.No("no native mid-turn steer: a message waits for the turn to end"),
		delegator.CapFoldAttachments:   delegator.No("no mid-turn steer to carry attachments"),
		delegator.CapDeliveryTracking:  delegator.No("inputs are fire-and-forget: no proof of consumption"),
		delegator.CapThreadNaming:      delegator.No("foci does not take opencode's session titles"),
		delegator.CapContextWindow:     delegator.Yes(),
		delegator.CapContextBreakdown:  delegator.No("reports the model's window size only, no categories"),
		delegator.CapLiveModel:         delegator.No("its model is reported only at session idle"),
		delegator.CapConversationModel: delegator.No("after a restart a chat launches on its /model id, else on the configured one, else on opencode.json's (#3508 covers Claude Code)"),

		delegator.CapEphemeralSessions: delegator.No("backend keeps its own transcripts"),
		delegator.CapBranch:            delegator.Yes(),
		delegator.CapScopedCleanup:     delegator.Yes(),
		delegator.CapIsolatedBatch:     delegator.No("one opencode server per agent runs in the agent workspace: a session cannot be confined to another directory"),
		delegator.CapReadOnlyBatch:     delegator.Yes(),

		delegator.CapHostHooks:                delegator.Yes(),
		delegator.CapUnstartedReadinessProbe:  delegator.No("CheckReady needs the server that only Start creates"),
		delegator.CapPreToolRules:             delegator.No("opencode has no PreToolUse hook"),
		delegator.CapStopRules:                delegator.No("opencode has no Stop hook"),
		delegator.CapRelogin:                  delegator.No("the re-login driver logs Claude Code in"),
		delegator.CapCommandApprovalAllowlist: delegator.Yes(),
		delegator.CapPlanMode:                 delegator.Yes(),
		delegator.CapUsageQuery:               delegator.No("no plan usage to report"),
		delegator.CapUsageReports:             delegator.No("no usage figures to report"),
		delegator.CapLimitReset:               delegator.No("no usage hold or plan usage to reset"),
		delegator.CapLimitResetNotice:         delegator.No("no limit reset"),
		delegator.CapUsageResets:              delegator.No("no plan usage to reset"),
		delegator.CapAccounts:                 delegator.No("one login for all the backend's agents"),
	},

	// DefaultModel is empty: opencode takes its model from opencode.json
	// (TODO #1163).
	ModelcapsKey: backendName,
	LedgerKey:    accounting.BackendOpencode,
	ConfigFamily: delegator.ConfigFamilyOpencode,
	ConfigKeys:   []string{"binary", "hostname", "server_auth", "log_level", "port", "default_permission", "skip_permissions"},
	StartFields: []string{
		"WorkDir", "SystemPrompt", "Model", "AgentID", "ResumeSessionID", "SessionKey",
		"SkipPermissions", "BatchAccess", "DepthLeaf", "Env", "AutoApproveRules", "CompactionPromptFunc",
	},

	PlanDelivery: planDelivery,

	OnGatewayStart:    func() { ReapOrphanedServers() },
	OnGatewayShutdown: CloseAllServers,
}

func init() { delegator.Register(spec) }
