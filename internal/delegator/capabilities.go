package delegator

// ╔══ BACKEND CAPABILITIES: THE SINGLE SOURCE OF TRUTH (#2154) ══════════════╗
// ║ Everything a delegated backend can or cannot do is declared HERE, in the  ║
// ║ Spec it passes to Register, and asked through Spec.Supports / As. Do NOT: ║
// ║   - type-assert a Delegator for an optional interface (use As[T]);        ║
// ║   - compare a backend name string (add a Spec field or a Capability);     ║
// ║   - import a backend package outside internal/delegator (use .../all);    ║
// ║   - add an optional interface without a Capability row below.             ║
// ║ `make lint` enforces the first three outside internal/delegator           ║
// ║ (scripts/find-backend-capability-bypass; exception: a same-line           ║
// ║ `backend-cap:ignore: <reason>`).                                          ║
// ║ Adding a capability: add a const + a capabilityTable row, then declare it ║
// ║ in every backend's Spec. Adding a backend: Register(Spec{...}) declaring  ║
// ║ every capability. The delegator/all tests fail until the declarations    ║
// ║ are complete and true; at runtime an invalid Spec is logged as an error.  ║
// ║ The capability table in docs/BACKENDS.md is generated from the Specs.     ║
// ║ Config keys and StartOptions fields a backend reads are declared too      ║
// ║ (Spec.ConfigKeys / StartFields, config_schema.go, #2178).                 ║
// ╚═══════════════════════════════════════════════════════════════════════════╝

import (
	"errors"
	"fmt"
	"reflect"
	"sync"
	"testing"
	"time"
)

// Capability is one thing a delegated backend may or may not be able to do.
// Every backend declares every capability in its Spec.Caps (Yes, No or
// NotApplicable): there is no default, so "forgot to declare" can never read
// as "declared false".
type Capability int

const (
	// Behavioural: the backend honours a TurnEvents callback or a host input.
	CapPostToolNudge Capability = iota
	CapPreAnswerNudge
	CapStreaming
	CapToolIO

	// Runtime control (ControlSender) and its per-request sub-capabilities.
	CapControl
	CapControlModel
	CapControlEffort
	CapControlPermissionMode
	CapThinkingControl
	CapModelResolve
	CapVoiceMode

	// Compaction.
	CapCompactionWait
	CapCompactionStartWait
	CapCompactionSummary

	// Turn and background-work tracking.
	CapActivity
	CapAutonomousRuns
	CapTurnAdoption
	CapStopSubagents
	CapStopCommands
	CapStopTask
	CapKill
	CapQuiet
	CapEndProcesses
	CapSubagentStatus

	// Prompts the user answers.
	CapPermissionResponse
	CapPermissionRules
	CapQuestions
	CapElicitation
	CapPlanPermission
	CapQuestionPrompt

	// Input and delivery.
	CapMidTurnSteer
	CapFoldAttachments
	CapDeliveryTracking
	CapThreadNaming
	CapContextWindow
	CapContextBreakdown
	CapLiveModel
	CapConversationModel

	// Sessions.
	CapBranch
	CapEphemeralSessions
	CapScopedCleanup
	CapIsolatedBatch
	CapReadOnlyBatch

	// Host integration.
	CapHostHooks
	CapUnstartedReadinessProbe
	CapPreToolRules
	CapStopRules
	CapRelogin
	CapCommandApprovalAllowlist
	CapPlanMode
	CapUsageQuery
	CapUsageReports
	CapLimitReset
	CapLimitResetNotice
	CapUsageResets
	CapAccounts

	numCapabilities // sentinel: MUST stay last
)

// CapabilityKind says how a capability's declaration is checked.
type CapabilityKind int

const (
	// KindInterface: the capability is an optional interface. The declaration
	// must match the Spec.Prototype's method set, in both directions.
	KindInterface CapabilityKind = iota + 1
	// KindBehaviour: the backend honours something without a method of its own
	// (a TurnEvents callback, a host input). Every Yes must name a test that
	// proves it (internal/delegator/all, the proof registry).
	KindBehaviour
	// KindData: Yes exactly when the Spec carries the matching data field.
	KindData
)

// CapabilityInfo describes one capability: its stable name (docs, logs), a
// one-line doc rendered into docs/BACKENDS.md, how its declaration is checked,
// and, for KindInterface, the interface.
type CapabilityInfo struct {
	Name  string
	Doc   string
	Kind  CapabilityKind
	Iface reflect.Type
	// Requires lists capabilities that a Yes for this one implies.
	Requires []Capability
	// AllowsPartial: a backend may declare it Partial(reason) as well as Yes,
	// No or NotApplicable. Only a KindBehaviour capability can.
	AllowsPartial bool
}

func ifaceOf[T any]() reflect.Type { return reflect.TypeFor[T]() }

// capabilityTable is sized by the sentinel, so a new constant without a row
// is a zero CapabilityInfo, which Validate reports for every backend.
var capabilityTable = [numCapabilities]CapabilityInfo{
	CapPostToolNudge:  {Name: "post_tool_nudge", Kind: KindBehaviour, Doc: "calls TurnEvents.PostToolNudgeFunc after each tool and injects what it returns (every_n_tools, after_error, tool_pattern nudges)"},
	CapPreAnswerNudge: {Name: "pre_answer_nudge", Kind: KindBehaviour, Doc: "calls TurnEvents.PreAnswerNudgeFunc at the final answer and re-dispatches the turn with what it returns (pre_answer nudges)"},
	CapStreaming:      {Name: "streaming", Kind: KindBehaviour, Doc: "emits SessionEvents.OnTextDelta/OnThinkingDelta during a turn (live stream_output)"},
	CapToolIO:         {Name: "tool_io", Kind: KindBehaviour, AllowsPartial: true, Doc: "reports every tool's full input (SessionEvents.OnToolStart; OnSubagentTool for a subagent's tools) and full output (OnToolEnd), for its own and its subagents' tools; the own-material index of the memory search reads them (#3185, #3187). Partial: some of it is missing (the reason says what)"},

	CapControl:               {Name: "control", Kind: KindInterface, Iface: ifaceOf[ControlSender](), Doc: "accepts runtime control requests (ControlSender)"},
	CapControlModel:          {Name: "control_model", Kind: KindBehaviour, Requires: []Capability{CapControl}, Doc: "applies a SetModelRequest mid-session"},
	CapControlEffort:         {Name: "control_effort", Kind: KindBehaviour, Requires: []Capability{CapControl}, Doc: "applies an effort change (ApplyFlagSettingsRequest effortLevel)"},
	CapControlPermissionMode: {Name: "control_permission_mode", Kind: KindBehaviour, Requires: []Capability{CapControl}, Doc: "applies a SetPermissionModeRequest mid-session"},
	CapThinkingControl:       {Name: "thinking_control", Kind: KindBehaviour, Doc: "honours the session thinking setting (/thinking)"},
	CapModelResolve:          {Name: "model_resolve", Kind: KindInterface, Iface: ifaceOf[ModelResolver](), Doc: "resolves model aliases against its own catalogue (ModelResolver)"},
	CapVoiceMode:             {Name: "voice_mode", Kind: KindInterface, Iface: ifaceOf[VoiceModer](), Doc: "runs voice-originated turns at low effort (VoiceModer)"},

	CapCompactionWait:      {Name: "compaction_wait", Kind: KindInterface, Iface: ifaceOf[CompactionWaiter](), Doc: "signals when a requested compaction finished (CompactionWaiter)"},
	CapCompactionStartWait: {Name: "compaction_start_wait", Kind: KindInterface, Iface: ifaceOf[CompactionStartWaiter](), Doc: "signals when a requested compaction started (CompactionStartWaiter)"},
	CapCompactionSummary:   {Name: "compaction_summary", Kind: KindInterface, Iface: ifaceOf[CompactionSummarizer](), Doc: "recovers its compaction summary text (CompactionSummarizer)"},

	CapActivity:       {Name: "activity", Kind: KindInterface, Iface: ifaceOf[ActivityChecker](), Doc: "reports its last stream activity, for activity-based timeouts (ActivityChecker)"},
	CapAutonomousRuns: {Name: "autonomous_runs", Kind: KindInterface, Iface: ifaceOf[AutonomousRunAwaiter](), Doc: "tracks background work and autonomous runs (AutonomousRunAwaiter)"},
	CapTurnAdoption:   {Name: "turn_adoption", Kind: KindInterface, Iface: ifaceOf[TurnAdopter](), Doc: "starts runs on its own and lets foci adopt them (TurnAdopter)"},
	CapStopSubagents:  {Name: "stop_subagents", Kind: KindInterface, Iface: ifaceOf[SubagentStopper](), Doc: "stops its running subagents (SubagentStopper)"},
	CapStopCommands:   {Name: "stop_commands", Kind: KindInterface, Iface: ifaceOf[CommandStopper](), Doc: "stops its background shell commands (CommandStopper)"},
	CapStopTask:       {Name: "stop_task", Kind: KindInterface, Iface: ifaceOf[TaskStopper](), Doc: "stops one running subagent or command, or only the foreground commands (TaskStopper)"},
	CapKill:           {Name: "kill", Kind: KindInterface, Iface: ifaceOf[Killer](), Doc: "ends its process at once, dropping the input it had not consumed, for spawn_kill (Killer, #3303, #3372); without it spawn_kill closes it gracefully"},
	CapQuiet:          {Name: "quiet", Kind: KindInterface, Iface: ifaceOf[Quieter](), Doc: "interrupts its turn and every turn it starts after it until idle, keeping its process, for a spawn's gentle stop (Quieter, #3372); without it a gentle stop interrupts once"},
	CapEndProcesses:   {Name: "end_processes", Kind: KindInterface, Iface: ifaceOf[ProcessEnder](), Doc: "ends a stopped spawn with every process its own process started, descendants included, and names them (ProcessEnder, #3401); without it a stopped spawn's backend is closed and its processes are left to it"},
	CapSubagentStatus: {Name: "subagent_status", Kind: KindInterface, Iface: ifaceOf[SubagentReporter](), Doc: "reports subagent status and the running background work (SubagentReporter)"},

	CapPermissionResponse: {Name: "permission_response", Kind: KindInterface, Iface: ifaceOf[PermissionResponder](), Doc: "delivers the user's answer to a permission prompt (PermissionResponder)"},
	CapPermissionRules:    {Name: "permission_rules", Kind: KindBehaviour, Requires: []Capability{CapPermissionResponse}, Doc: "turns PermissionDecision.RulePrefix into a persistent \"allow always\" rule"},
	CapQuestions:          {Name: "questions", Kind: KindInterface, Iface: ifaceOf[QuestionResponder](), Doc: "routes answers to the agent's own questions (QuestionResponder)"},
	CapElicitation:        {Name: "elicitation", Kind: KindInterface, Iface: ifaceOf[ElicitationResponder](), Doc: "answers MCP elicitation requests (ElicitationResponder)"},
	CapPlanPermission:     {Name: "plan_permission", Kind: KindInterface, Iface: ifaceOf[PlanResponder](), Doc: "turns a typed reply into plan-revision feedback (PlanResponder)"},
	CapQuestionPrompt:     {Name: "question_prompt", Kind: KindInterface, Iface: ifaceOf[QuestionPromptSetter](), Doc: "presents its own questions (AskUserQuestion, elicitation, the question tool) through a separate question prompt function (QuestionPromptSetter)"},

	CapMidTurnSteer:      {Name: "mid_turn_steer", Kind: KindBehaviour, Doc: "folds a message into the running turn natively (ImmediateInject SourceSteer), without aborting the turn; without it, a mid-turn message waits for the turn to end"},
	CapFoldAttachments:   {Name: "fold_attachments", Kind: KindInterface, Requires: []Capability{CapMidTurnSteer}, Iface: ifaceOf[FoldAttachmentCarrier](), Doc: "delivers attachments folded into a running turn (FoldAttachmentCarrier)"},
	CapDeliveryTracking:  {Name: "delivery_tracking", Kind: KindInterface, Iface: ifaceOf[DeliveryTracker](), Doc: "proves each input reached the model and hands back the rest (DeliveryTracker + Spec.TranscriptChecker)"},
	CapThreadNaming:      {Name: "thread_naming", Kind: KindInterface, Iface: ifaceOf[ThreadNameConsumer](), Doc: "names its own sessions (ThreadNameConsumer)"},
	CapContextWindow:     {Name: "context_window", Kind: KindInterface, Iface: ifaceOf[ContextWindowQuerier](), Doc: "reports the model's context window and usage (ContextWindowQuerier)"},
	CapContextBreakdown:  {Name: "context_breakdown", Kind: KindInterface, Iface: ifaceOf[ContextBreakdownQuerier](), Doc: "reports what fills the context window, by category, for /context (ContextBreakdownQuerier)"},
	CapLiveModel:         {Name: "live_model", Kind: KindInterface, Iface: ifaceOf[LiveModelReporter](), Doc: "reports the model its live process last named, without a turn result (LiveModelReporter)"},
	CapConversationModel: {Name: "conversation_model", Kind: KindInterface, Iface: ifaceOf[ConversationModeler](), Requires: []Capability{CapLiveModel, CapControlModel}, Doc: "keeps a conversation on the exact model it last ran on across a restart, and moves it to what its model name means now at its next compaction (ConversationModeler, #3508); without it a restart launches on the configured name"},

	CapEphemeralSessions: {Name: "ephemeral_sessions", Kind: KindBehaviour, Doc: "supports non-resumable in-memory threads and live fork adoption"},
	CapBranch:            {Name: "branch", Kind: KindInterface, Iface: ifaceOf[BackendBrancher](), Doc: "forks and deletes its own sessions (BackendBrancher)"},
	CapScopedCleanup:     {Name: "scoped_cleanup", Kind: KindInterface, Iface: ifaceOf[RunningBackendCleaner](), Requires: []Capability{CapBranch}, Doc: "needs a live server to delete sessions and opens it once per sweep (RunningBackendCleaner)"},
	CapIsolatedBatch:     {Name: "isolated_batch", Kind: KindBehaviour, Doc: "runs a batch session with BatchAccessIsolated: file tools confined to its working directory, no command execution, no MCP, no exec-bridge tools (spawn raw mode)"},
	CapReadOnlyBatch:     {Name: "read_only_batch", Kind: KindBehaviour, Doc: "runs a batch session with BatchAccessReadOnly: no file writes and no mutating commands (spawn explore mode)"},

	CapHostHooks:                {Name: "host_hooks", Kind: KindInterface, Iface: ifaceOf[HostHooksAcceptor](), Doc: "takes the gateway's HostHooks: auth-failure and rate-limit reports, pretool and stop rules (HostHooksAcceptor)"},
	CapUnstartedReadinessProbe:  {Name: "unstarted_readiness_probe", Kind: KindBehaviour, Doc: "CheckReady works on a constructed but unstarted backend (the startup probe)"},
	CapPreToolRules:             {Name: "pretool_rules", Kind: KindBehaviour, Requires: []Capability{CapHostHooks}, Doc: "enforces PreToolUse deny rules (pretool_rules)"},
	CapStopRules:                {Name: "stop_rules", Kind: KindBehaviour, Requires: []Capability{CapHostHooks}, Doc: "enforces Stop-hook rules (stop_rules)"},
	CapRelogin:                  {Name: "relogin", Kind: KindBehaviour, Requires: []Capability{CapHostHooks}, Doc: "reports auth failures that foci's Claude Code re-login driver can fix (/login)"},
	CapCommandApprovalAllowlist: {Name: "command_approval_allowlist", Kind: KindBehaviour, Doc: "auto-approves prompts matching foci's [permissions] allowlist (StartOptions.AutoApproveRules)"},
	CapPlanMode:                 {Name: "plan_mode", Kind: KindData, Doc: "has a /plan delivery (Spec.PlanDelivery)"},
	CapUsageQuery:               {Name: "usage_query", Kind: KindData, Requires: []Capability{CapUsageReports}, Doc: "reports plan usage for /mana (Spec.UsageQuery)"},
	CapUsageReports:             {Name: "usage_reports", Kind: KindInterface, Iface: ifaceOf[UsageReporter](), Doc: "hands every usage figure it receives to the host's usage store (UsageReporter, #3103); usage_query requires it"},
	CapLimitReset:               {Name: "limit_reset", Kind: KindBehaviour, Requires: []Capability{CapUsageQuery}, Doc: "/limit_reset force-lifts the rate-limit gate and usage hold, and a /usage read that finds usage available lifts them (its UsageQuery reports availability: UsageInfo.Available)"},
	CapLimitResetNotice:         {Name: "limit_reset_notice", Kind: KindInterface, Iface: ifaceOf[LimitResetAcceptor](), Requires: []Capability{CapLimitReset}, Doc: "is told when the host force-lifts the limit gate (LimitResetAcceptor, #3379), to forget its own record of the gate it closed; without it the host's lift is all there is"},
	CapUsageResets:              {Name: "usage_resets", Kind: KindData, Requires: []Capability{CapUsageQuery}, Doc: "reports the account's banked usage resets (UsageInfo.Resets) and uses one on request (Spec.RedeemReset, /usage_reset, #3519)"},
	CapAccounts:                 {Name: "accounts", Kind: KindInterface, Iface: ifaceOf[AccountAcceptor](), Doc: "an instance runs on one of several logins, each with its own folder (AccountAcceptor, Spec.Account, backend_config.accounts, #3186); without it every agent of the backend shares one login"},
}

// AllCapabilities returns every capability in declaration order.
func AllCapabilities() []Capability {
	caps := make([]Capability, numCapabilities)
	for i := range caps {
		caps[i] = Capability(i)
	}
	return caps
}

// Info returns the capability's table row.
func (c Capability) Info() CapabilityInfo {
	if c < 0 || c >= numCapabilities {
		return CapabilityInfo{}
	}
	return capabilityTable[c]
}

// String returns the capability's stable name.
func (c Capability) String() string {
	if n := c.Info().Name; n != "" {
		return n
	}
	return fmt.Sprintf("capability(%d)", int(c))
}

// SupportState is a declaration's verdict.
type SupportState int

const (
	Undeclared SupportState = iota
	Supported
	Unsupported
	NotApplicableState
	// PartialState: supported in part; Reason says what is missing. Only a
	// capability whose row AllowsPartial can be declared so.
	PartialState
)

// Support is one capability declaration. Build it with Yes, No or
// NotApplicable; the zero value is "undeclared", which Validate rejects.
type Support struct {
	state SupportState
	// Reason says why a No, NotApplicable or Partial holds. Required for
	// all three: it is rendered into docs/BACKENDS.md.
	Reason string
}

// Yes declares the capability supported.
func Yes() Support { return Support{state: Supported} }

// No declares the capability unsupported, with the reason.
func No(reason string) Support { return Support{state: Unsupported, Reason: reason} }

// NotApplicable declares the capability meaningless for this backend, with
// the reason. Supports reports false, as for No.
func NotApplicable(reason string) Support { return Support{state: NotApplicableState, Reason: reason} }

// Partial declares the capability supported in part, with what is missing.
// Supports reports false, as for No; valid only for a capability whose row
// AllowsPartial.
func Partial(reason string) Support { return Support{state: PartialState, Reason: reason} }

// State returns the declaration's verdict.
func (s Support) State() SupportState { return s.state }

// Spec is everything foci knows about one delegated backend: its identity, its
// constructor, a declaration for every Capability, and the static data that
// used to sit behind getter interfaces and backend-name switches. A backend
// exists only through Register(Spec).
type Spec struct {
	Name        string // the [agents].backend config value
	DisplayName string // user-facing name, e.g. "Claude Code"
	New         Constructor
	// Prototype is a typed nil of the backend's concrete type, e.g.
	// (*Backend)(nil). It is never called: Validate reads its method set to
	// check each KindInterface declaration.
	Prototype Delegator
	// Wizard offers the backend in the setup wizard and /agents new.
	Wizard bool

	// Caps MUST declare every Capability.
	Caps map[Capability]Support

	DefaultModel string // launch model when neither the session nor config picks one
	// FallbackBatchModel is the model foci's own small background jobs
	// (foci_summary, the /prompts diff summary) run on as a batch when no
	// batch_model is set and no fast model can be called (#3440); "" = the
	// agent's own model. Unset batch_model otherwise goes to the fast model.
	FallbackBatchModel string
	ModelcapsKey       string        // modelcaps record key ("family") for this backend
	LedgerKey          string        // cost-ledger backend its turns book under (required)
	ClosesTurnActivity bool          // closes each turn's ledger activity itself (CC: background subagents outlive the turn)
	CacheTTL           time.Duration // prompt-cache TTL; 0 = unknown, config fallback
	ForkNeedsRunning   bool          // fork is an RPC to a live server: start the parent first
	// PostCompactNeedsToolCall: the first reply after a compaction must carry a
	// tool call. With a text-only reply there, later requests cannot read the
	// cache entry written after the compaction (CC, #3086). The post-compaction
	// resume nudge then asks for one trivial tool call (#3093).
	PostCompactNeedsToolCall bool
	// ThinksAfterToolResult: between a tool result and the model's next
	// output the model is reasoning, but the backend streams none of it
	// (codex: its reasoning items arrive with an empty summary). The app's
	// activity line then reads "thinking…" rather than "warming up…" (#3118,
	// Dick's ruling Q47: codex only).
	ThinksAfterToolResult bool
	// ConfigFamily names the global config section folded into the agent's
	// backend_config: ConfigFamilyClaudeCode, ConfigFamilyOpencode or ""
	// (none).
	ConfigFamily string
	// ConfigKeys are the backend_config map keys the backend package reads
	// (config_schema.go). Keys the gateway reads for it (model, idle_timeout,
	// ...) are not listed here. `make lint` checks the list against the source.
	ConfigKeys []string
	// PermissionModes declares /mode choices; required iff runtime mode control is supported.
	PermissionModes []PermissionMode
	// StartFields are the StartOptions fields the backend package reads
	// (config_schema.go). `make lint` checks the list against the source.
	StartFields []string

	// SpawnSteerNotice is a paragraph for a background spawn's first message:
	// how this backend shows a spawn_send that arrives mid-turn. "" means no
	// notice, the model gets such a message as ordinary user input (#2833).
	SpawnSteerNotice string

	TranscriptChecker TranscriptChecker // required iff CapDeliveryTracking
	// ResumeRetention is the backend's own transcript retention for a session
	// whose launch env is launchEnv (the agent's backend_config.env and its
	// account's part, #3186: the account can name its own config folder);
	// nil = unknown.
	ResumeRetention func(launchEnv map[string]string) time.Duration
	PlanDelivery    PlanDelivery // required iff CapPlanMode
	UsageQuery      UsageQuery   // required iff CapUsageQuery
	// RedeemReset uses one of the account's banked usage resets; required iff
	// CapUsageResets (#3519).
	RedeemReset ResetRedeemer
	// UsageManageURL is the provider's page where the user sees and manages
	// the plan's usage, resets included; "" = none. The app's usage dialog
	// links to it (#3519).
	UsageManageURL string
	// Account describes the login whose folder is folder (one
	// backend_config.accounts entry; "" = the host's login), #3186. Sessions
	// on equal accounts (AccountSpec.Key) share everything a login owns: one
	// interactive login, one usage hold (usagehold, keyed and stored under
	// the key), one /limit_reset, one usage history and one cached UsageQuery
	// read on one schedule (the spawn reserve check, #2662). Sessions on
	// different accounts never share any of it.
	//
	// nil: the backend has one login for all its agents (codex, opencode),
	// named after the backend (AccountOf).
	Account func(folder string) (AccountSpec, error)
	// UsageReadNotices returns the chat notices one successful UsageQuery
	// read of agentID's account accountKey (AccountSpec.Key) raises (#3144:
	// Claude Code warns at each of levels, the live [notify]
	// usage_warning_levels (#3145), sharing the throttle of the stream
	// warnings of the agent's sessions on that account, #3242). The gateway
	// delivers them like HostHooks.OnRateLimitNotice. nil: reads raise no
	// notice (codex warns from its own pushed updates).
	UsageReadNotices func(agentID, accountKey string, info *UsageInfo, levels []int, now time.Time) []string

	// Process-global lifecycle hooks the gateway runs once for every backend.
	OnGatewayStart    func()
	OnGatewayShutdown func() int
}

// Config families (Spec.ConfigFamily): the global config section the gateway
// folds into an agent's backend_config.
const (
	ConfigFamilyClaudeCode = "claude-code" // [cc_backend]
	ConfigFamilyOpencode   = "opencode"    // [opencode_backend]
)

// Support returns the declaration for c (undeclared if missing).
func (s Spec) Support(c Capability) Support { return s.Caps[c] }

// Supports reports whether the backend declares c Yes.
func (s Spec) Supports(c Capability) bool { return s.Caps[c].state == Supported }

// Validate reports every way the Spec is incomplete or contradicts itself or
// its Prototype. The delegator/all tests fail on any error; Register logs them.
func (s Spec) Validate() error {
	var errs []error
	bad := func(format string, a ...any) {
		errs = append(errs, fmt.Errorf("backend %q: "+format+" (see internal/delegator/capabilities.go)", append([]any{s.Name}, a...)...))
	}
	if s.Name == "" {
		bad("empty Name")
	}
	if s.DisplayName == "" {
		bad("empty DisplayName")
	}
	if s.New == nil {
		bad("nil New")
	}
	if s.Prototype == nil {
		bad("nil Prototype: set it to a typed nil, e.g. (*Backend)(nil)")
	}
	if s.LedgerKey == "" {
		bad("empty LedgerKey: every delegated backend books its calls")
	}
	if s.ModelcapsKey == "" {
		bad("empty ModelcapsKey")
	}
	for c := range s.Caps {
		if c < 0 || c >= numCapabilities {
			bad("declares unknown capability %d", int(c))
		}
	}
	if s.Supports(CapControlPermissionMode) != (len(s.PermissionModes) > 0) {
		bad("control_permission_mode and PermissionModes must be declared together")
	}
	seenModes := map[string]bool{}
	for _, mode := range s.PermissionModes {
		if mode.Name == "" || mode.Value == "" || mode.Description == "" {
			bad("PermissionModes requires name, value and description")
		}
		if seenModes[mode.Value] {
			bad("duplicate permission mode value %q", mode.Value)
		}
		seenModes[mode.Value] = true
	}
	var proto reflect.Type
	if s.Prototype != nil {
		proto = reflect.TypeOf(s.Prototype)
	}
	for _, c := range AllCapabilities() {
		info := c.Info()
		if info.Name == "" || info.Kind == 0 {
			bad("capability %d has no capabilityTable row", int(c))
			continue
		}
		sup := s.Caps[c]
		switch sup.state {
		case Undeclared:
			if info.AllowsPartial {
				bad("does not declare capability %s: add Yes(), Partial(reason), No(reason) or NotApplicable(reason) to its Spec.Caps", c)
			} else {
				bad("does not declare capability %s: add Yes(), No(reason) or NotApplicable(reason) to its Spec.Caps", c)
			}
			continue
		case Unsupported, NotApplicableState:
			if sup.Reason == "" {
				bad("declares %s unsupported without a reason", c)
			}
		case PartialState:
			if !info.AllowsPartial {
				bad("declares %s partial, which only a capability whose row AllowsPartial can be", c)
			}
			if sup.Reason == "" {
				bad("declares %s partial without saying what is missing", c)
			}
		}
		yes := sup.state == Supported
		if info.Kind == KindInterface && proto != nil {
			impl := proto.Implements(info.Iface)
			switch {
			case yes && !impl:
				bad("declares %s but %s does not implement %s", c, proto, info.Iface)
			case !yes && impl:
				bad("%s implements %s but does not declare %s: declare it, or delete the dead methods", proto, info.Iface, c)
			}
		}
		if yes {
			for _, r := range info.Requires {
				if !s.Supports(r) {
					bad("declares %s, which requires %s", c, r)
				}
			}
		}
	}
	coupled := func(c Capability, has bool, field string) {
		if s.Supports(c) != has {
			bad("%s must be declared Yes exactly when %s is set", c, field)
		}
	}
	coupled(CapDeliveryTracking, s.TranscriptChecker != nil, "TranscriptChecker")
	coupled(CapPlanMode, s.PlanDelivery != nil, "PlanDelivery")
	coupled(CapUsageQuery, s.UsageQuery != nil, "UsageQuery")
	coupled(CapUsageResets, s.RedeemReset != nil, "RedeemReset")
	coupled(CapAccounts, s.Account != nil, "Account")
	if s.ForkNeedsRunning && !s.Supports(CapBranch) {
		bad("ForkNeedsRunning without %s", CapBranch)
	}
	s.validateSchema(bad)
	return errors.Join(errs...)
}

var (
	ifaceIndexOnce sync.Once
	ifaceIndex     map[reflect.Type]Capability
	unregisteredAs sync.Map // reflect.Type → struct{}: logged once each
)

// As is the sanctioned way to reach a capability's methods on a live backend:
// a type assertion that also insists T is the interface of a registered
// Capability. An unregistered T is an optional interface that bypasses the
// declarations; it panics under test and is logged once in production.
func As[T any](be Delegator) (T, bool) {
	t := reflect.TypeFor[T]()
	ifaceIndexOnce.Do(func() {
		ifaceIndex = make(map[reflect.Type]Capability)
		for _, c := range AllCapabilities() {
			if it := c.Info().Iface; it != nil {
				ifaceIndex[it] = c
			}
		}
	})
	if _, ok := ifaceIndex[t]; !ok {
		msg := fmt.Sprintf("delegator.As[%s]: not the interface of any Capability — add a row to internal/delegator/capabilities.go", t)
		if testing.Testing() {
			panic(msg)
		}
		if _, seen := unregisteredAs.LoadOrStore(t, struct{}{}); !seen {
			delegatedLog.Errorf("%s", msg)
		}
	}
	v, ok := be.(T)
	return v, ok
}
