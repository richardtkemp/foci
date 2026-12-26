// Package backend defines the interface for coding agent backends
// (Claude Code, Codex, OpenCode, etc.) that handle entire agent turns
// including inference and tool execution. This is fundamentally different
// from provider.Client, which handles only the inference call while Foci
// executes tools.
package delegator

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"time"
)

// ErrTurnNotInFlight is returned by Inject(SourceSteer) when the steer arrives
// after the turn it meant to interrupt has already completed and the inject
// carries no Turn of its own to track a fresh turn. Rather than silently
// beginning an untracked turn (nil TurnEvents → no OnTurnComplete, lost
// usage/compaction), the backend declines and the caller re-routes the message
// through the normal idle path. See the Steer/idle row in Delegator.ImmediateInject.
var ErrTurnNotInFlight = errors.New("delegator: turn not in flight")

// ErrTurnInFlight is returned by Inject(SourceSystem) when a turn is already
// in flight. System-initiated input (foci send, cron, notifications, error and
// restart injections) must never fold into a running turn — only real user
// input may steer. The backend rejects atomically (the idle check and turn
// begin happen under one lock) and the caller waits for turn completion
// (WaitForTurn) before retrying. See the System row in Delegator.ImmediateInject.
var ErrTurnInFlight = errors.New("delegator: turn in flight")

// ErrBackendClosed marks an ImmediateInject failure caused by the backend's
// transport (stdin pipe / process) having been closed concurrently with the
// write — e.g. an inject racing the backend's own teardown (idle close,
// respawn) rather than a genuine send failure. DelegatedManager.Get always
// detects a dead backend and respawns it on the very next call (see
// getOrCreate), so this class of error is inherently transient and
// self-healing — callers logging it should use a lower severity than a real
// delivery failure. Backend implementations should wrap their
// transport-closed sentinel with this (%w) so callers across backend types
// can detect it via errors.Is without importing backend-specific packages.
var ErrBackendClosed = errors.New("delegator: backend closed")

// Delegator is the interface that all coding agent backends implement.
// A Backend owns the entire turn: inference, tool execution, and context
// management. Foci sends composed prompts (with metadata, nudges, reminders)
// via ImmediateInject and receives streaming events back.
//
// Optional abilities are NOT more methods here: each is a Capability declared
// in the backend's Spec (internal/delegator/capabilities.go).
type Delegator interface {
	// Start launches the coding agent subprocess.
	// Called once during agent setup. The backend should be ready to
	// accept turns after Start returns.
	Start(ctx context.Context, opts StartOptions) error

	// ImmediateInject delivers a user-role event to the backend RIGHT NOW —
	// it writes to the coding agent's input channel immediately, with no
	// serialisation against in-flight turns beyond the per-source routing
	// below. It is the low-level delivery primitive, and the counterpart of
	// the session queue, Agent.Enqueue (internal/agent/inbox.go): Enqueue
	// decides WHEN input may reach the backend (serialised with the
	// session's turns, deferred behind pending asks, held through
	// compaction); ImmediateInject is HOW it gets there once that decision
	// is made.
	//
	// Most code should enqueue, not call this. The queue is the right
	// choice for anything that can wait for the current turn — which is
	// nearly everything, and everything system-initiated. Legitimate direct
	// callers are the turn transport (RunInference: begin-turn and
	// follow-up fold), the inbox's own urgent-steer dispatch, and the
	// slash-command paths (compaction, passthrough). Calling it from
	// anywhere else bypasses the queue's guarantees and re-introduces the
	// mid-turn steering/racing bugs it exists to prevent.
	//
	// The backend dispatches based on inj.Source and the current
	// IsTurnInFlight() state:
	//
	//   Source   | Turn state | Action
	//   ---------|------------|--------------------------------------------
	//   User     | idle       | begin turn (with attachments if provided)
	//   User     | in-flight  | send follow-up; CC's mid-turn drain folds it
	//   Steer    | in-flight  | send at priority "next"; CC folds at next tool boundary
	//   Steer    | idle       | with inj.Turn: begin turn; without: ErrTurnNotInFlight (caller re-routes)
	//   System   | idle       | begin turn, atomically (idle check + begin under one lock)
	//   System   | in-flight  | ErrTurnInFlight — never folds; caller waits and retries
	//   Compact  | any        | send slash command (fire-and-forget)
	//   Pass     | any        | send slash command (fire-and-forget)
	//
	// Returns whatever error the underlying writer/protocol returns. The
	// turn result (when applicable) flows through inj.Turn.OnTurnComplete;
	// delivery (text, tool events) flows through the SessionEvents
	// previously installed via AttachSessionEvents — independent of Turn.
	ImmediateInject(ctx context.Context, inj Inject) error

	// WaitForTurn blocks until the next turn completion (stop_reason
	// "end_turn" in the session output). Returns immediately if no turn
	// is in progress. Respects context cancellation/deadline.
	WaitForTurn(ctx context.Context) error

	// IsTurnInFlight reports whether a turn callback is registered but
	// hasn't fired yet. ImmediateInject consults this to decide between begin-turn
	// and follow-up routing.
	IsTurnInFlight() bool

	// IsRunning reports whether the agent subprocess is alive.
	IsRunning() bool

	// SetPermissionPromptFunc sets the function used to send permission
	// prompts with inline keyboard choices. Optional — if not set, the
	// backend logs and drops undeliverable prompts.
	SetPermissionPromptFunc(fn PermissionPromptFunc)

	// SetOnPromptsCleared sets a callback fired when the last outstanding
	// user-input prompt (permission, AskUserQuestion sequence, or MCP
	// elicitation) is resolved or cancelled. Used by DelegatedManager to
	// unblock WaitForPermission.
	SetOnPromptsCleared(fn func())

	// RegisterPromptCancelListener appends a callback fired when the prompt
	// with requestID is cancelled by a non-user path (e.g. CC's
	// control_cancel_request after a follow-up message aborted the in-flight
	// tool). The listener does NOT fire on normal user responses — use it to
	// clean up per-prompt UI state (e.g. disable the orphaned inline keyboard
	// so the user can't click an already-resolved button). Multiple listeners
	// may be registered for the same requestID; they fire in registration
	// order. If no prompt with requestID is registered, the call is a
	// silent no-op.
	RegisterPromptCancelListener(requestID string, fn func(reason string))

	// SetOnSessionReady sets a callback fired when the backend learns its
	// session ID, and possibly again with each later report of it (ccstream:
	// at every init, also while closing). Used to persist the ID for
	// resume-after-restart.
	SetOnSessionReady(fn func(sessionID string))

	// SetTypingFunc sets a callback to control the platform's typing indicator.
	// Called with true when the backend starts working (SendToPane), and false
	// when the turn completes (end_turn). Optional — nil means no typing.
	SetTypingFunc(fn func(typing bool))

	// AttachSessionEvents installs the session-scoped delivery sink. Called
	// once when the backend is acquired for a session, before the first
	// Inject. Subsequent calls replace the previous attachment. The events
	// live until the backend is closed — text/thinking/tool events flow
	// through them regardless of whether a per-turn TurnEvents bookkeeping
	// handler is currently armed. This is what divorces delivery (session
	// lifetime) from bookkeeping (turn lifetime), eliminating the
	// "text dropped: handler nil" failure mode at backend layer.
	AttachSessionEvents(events *SessionEvents)

	// Interrupt cancels any in-progress agent turn. The mechanism is
	// backend-specific (ccstream sends an interrupt control message over
	// stdio; opencode and codex call their server's abort RPC).
	Interrupt(ctx context.Context) error

	// SessionID returns the coding agent's session identifier (e.g. CC's UUID).
	// Used to resume sessions after idle shutdown. Empty if unknown.
	SessionID() string

	// SessionFilePath returns the path to the coding agent's session JSONL file.
	// Empty if the session hasn't been discovered yet.
	SessionFilePath() string

	// WaitReady blocks until the coding agent is ready to accept prompts.
	// Implementations should detect the agent's UI/prompt indicator.
	// Respects context cancellation/deadline.
	WaitReady(ctx context.Context) error

	// CheckReady verifies the backend is functionally ready to run turns and
	// self-heals if it is not. This is distinct from WaitReady, which only
	// waits for an already-started subprocess to present its input prompt.
	// CheckReady is called once at delegated-agent startup, before any turn,
	// and must not assume a running subprocess (it may be called on a freshly
	// constructed, un-Started backend).
	//
	// For the ccstream (Claude Code) backend this means verifying the CLI is
	// authenticated (`claude auth status` → loggedIn); if it is not, CheckReady
	// triggers the interactive re-login flow (posting a login URL to the
	// agent's default chat) and reports ready=false. Backends with no
	// readiness gate return (true, nil).
	//
	// ready=false with err==nil means "not ready, recovery has been initiated"
	// (e.g. re-login is now in flight). A non-nil err means the readiness check
	// itself could not be performed (e.g. the auth-status probe failed to run);
	// callers should log it but must not treat an indeterminate probe as
	// not-authenticated (avoids spuriously launching a login flow).
	CheckReady(ctx context.Context) (ready bool, err error)

	// StatusDetail returns backend-specific status text for /status display
	// (e.g. CC's permission mode). Appended to the common backend info
	// (liveness, last-event, session) by DelegatedManager.BackendInfo.
	// Empty string means no additional detail.
	StatusDetail() string

	// Close shuts down the agent subprocess gracefully.
	Close() error
}

// Attachment is a file attachment to include as a structured content block.
// Mirrors platform.Attachment but lives in the delegator package to avoid
// a dependency on platform from backends.
type Attachment struct {
	MimeType string // "image/jpeg", "image/png", "application/pdf", etc.
	Data     []byte // raw binary data (will be base64-encoded for the wire)
}

// ControlSender is optionally implemented by backends that support
// runtime control requests (model switch, effort change, etc.).
// The Agent layer constructs backend-agnostic ControlRequest values;
// the backend translates them to its own wire format.
type ControlSender interface {
	SendControl(ctx context.Context, req ControlRequest) error
}

// VoiceModer is optionally implemented by backends that provide a distinct
// low-effort "voice mode" for voice-originated turns (trigger == "voice" —
// any envelope in the batch was produced by transcribing a spoken message,
// #1436). EnterVoiceMode is called once, synchronously, before such a turn is
// dispatched to the backend; ExitVoiceMode once after that same turn's
// OnTurnComplete fires, undoing whatever EnterVoiceMode did. Implementations
// own the save/restore themselves — effort is a request-side parameter, not
// something the backend echoes back on its wire (verified 2026-07-21: CC's
// stream carries model + fast_mode_state but never the effort level), so the
// Agent layer has no way to read "the effort CC is currently running at" and
// can't do the save/restore generically. Backends without an analogous knob
// (opencode has no effort concept at all) simply don't implement this
// interface — #1445.
type VoiceModer interface {
	// EnterVoiceMode switches the backend to its low-effort mode. Called
	// before the voice-originated turn's prompt reaches the backend.
	EnterVoiceMode(ctx context.Context) error

	// ExitVoiceMode restores the effort level that was in effect before the
	// matching EnterVoiceMode call. Called once the voice-originated turn
	// has fully completed (OnTurnComplete), not merely once it was
	// dispatched — the delegated backends are async, so "dispatched" and
	// "complete" are different instants.
	ExitVoiceMode(ctx context.Context) error
}

// ErrCompactionNoBoundary is returned by WaitForCompaction when the /compact
// run completed (session went idle) without emitting a compact_boundary — i.e.
// the backend refused to compact (e.g. "Not enough messages to compact" on a
// short session). It is a benign no-op, NOT a failure: callers should stop
// waiting immediately (rather than blocking out the timeout) and skip the
// "compacted" notification. See ccstream idle handling + #1267.
var ErrCompactionNoBoundary = errors.New("delegator: compaction produced no boundary (backend declined to compact)")

// ErrCompactionStopped is returned by WaitForCompaction (and by the agent's
// compaction primitive) when the compaction was stopped before it finished:
// the backend reports its compaction turn interrupted, or the user's /stop
// ended foci's wait (#3172). It is not a failure and not a timeout; callers
// release held input at once and say "stopped", never "did not finish".
var ErrCompactionStopped = errors.New("delegator: compaction stopped before it finished")

// CompactionFailedError is returned by WaitForCompaction when the backend
// tried to compact and reported that the attempt failed (e.g. an expired
// login or a dead network), as opposed to declining because there was too
// little to compact (ErrCompactionNoBoundary). Reason is the backend's own
// explanation, without a generic "Error during compaction:" prefix; empty
// when the backend gave none (#3281).
type CompactionFailedError struct {
	Reason string
}

func (e *CompactionFailedError) Error() string {
	if e.Reason == "" {
		return "delegator: backend compaction failed (no reason given)"
	}
	return "delegator: backend compaction failed: " + e.Reason
}

// CompactionWaiter is optionally implemented by backends that can signal
// when CC-initiated compaction has completed. ArmCompactionWait must be
// called before the /compact command is sent so that the compact_boundary
// stream event is never missed. WaitForCompaction then blocks until that
// event arrives, the run goes idle without a boundary (returns
// ErrCompactionNoBoundary), or ctx expires.
type CompactionWaiter interface {
	ArmCompactionWait()
	WaitForCompaction(ctx context.Context) error
}

// CompactionSummarizer is optionally implemented by backends that can recover
// the summary text their own compaction produced, so the "compacted" notice
// can carry it as a tappable detail (#1390). Called after WaitForCompaction
// returned success; returns "" (with or without an error) when no summary is
// recoverable, which callers treat as "no detail", never as a failed
// compaction. Codex does not implement it: its compaction output is
// server-side encrypted, with no plaintext summary to show.
type CompactionSummarizer interface {
	CompactionSummary(ctx context.Context) (string, error)
}

// CompactionStartWaiter is optionally implemented by backends that can
// signal when CC has confirmed compaction is underway (status="compacting").
// Used to defer the ⏳ notification until compaction actually starts,
// avoiding a race where the notification overtakes buffered content.
type CompactionStartWaiter interface {
	ArmCompactionStartWait()
	WaitForCompactionStart(ctx context.Context) error
}

// ActivityChecker is optionally implemented by backends that track stream
// activity. Used by the orchestrator to replace fixed timeouts with
// activity-based detection: alive (events arriving) vs dead (stream silent).
type ActivityChecker interface {
	// LastActivity returns the time of the most recent stream event from
	// the backend. Zero time means no events have been received.
	LastActivity() time.Time
}

// AutonomousRunAwaiter is optionally implemented by backends that track
// background work (Agent-tool subagents, run_in_background Bash) and autonomous
// runs. The inbox consults it to hold system injects across the whole
// background-work lifetime — from the spawn until the resulting autonomous run
// completes — not just while a run is visibly active (spec §4). Backends that
// don't track this (opencode, codex) don't implement it and are treated as
// never awaiting.
type AutonomousRunAwaiter interface {
	// AwaitingAutonomousRun reports whether a delivering autonomous run is
	// active, pending (a spawned background task not yet completed), or
	// imminently expected (within the post-run chain grace).
	AwaitingAutonomousRun() bool
}

// TurnAdopter is optionally implemented by backends that start runs on their
// own (Claude Code after a background task finishes) and let foci adopt them.
type TurnAdopter interface {
	// AdoptRunningTurn binds a fresh turn's TurnEvents to a run already in
	// flight (an autonomous run the agent layer finds running when it
	// dispatches). Reports whether it adopted one.
	AdoptRunningTurn(turn *TurnEvents) bool
	// SetOnAutonomousOpen installs the callback the backend fires at the
	// running edge of a run it started itself, so foci can adopt it.
	SetOnAutonomousOpen(fn func(triggers []string))
}

// SubagentStopper is optionally implemented by backends that can stop their
// running subagents. Returns how many it stopped.
type SubagentStopper interface {
	StopSubagents(ctx context.Context) (int, error)
}

// Killer is optionally implemented by backends that can end their process at
// once, for a stopped spawn (#3303). Unlike Close it gives the process no
// grace to finish: Claude Code, closed gracefully, first runs the input it
// already queued (a message steered in before the stop), tool calls included.
// The input the process never consumed is dropped, not handed back for
// redelivery. The conversation stays resumable.
type Killer interface {
	Kill() error
}

// ProcessEnder is optionally implemented by backends whose own process runs
// the session's tools, so the processes it started are the session's alone
// (#3401). A stopped spawn ends with every process it started, descendants
// included (Dick, 2026-12-16): a background shell, the loop it runs, and that
// loop's children. A backend whose process serves several sessions (a codex
// app-server, an opencode server) must not implement it.
type ProcessEnder interface {
	// Processes names the processes the backend's process started that run
	// now ("pid 123: bash ./night.sh"), descendants included.
	Processes() []string
	// EndAll closes the backend as Close does, then ends every process its
	// process had started, and names those it ended. Kill ends them too.
	EndAll() []string
	// Ended names the processes the backend's EndAll or Kill ended.
	Ended() []string
}

// Quieter is optionally implemented by backends that can end their activity
// without ending their process, for a spawn's gentle stop (#3372): Quiet
// interrupts the turn in flight and every turn the backend starts after it
// (Claude Code runs a message it had already queued as a new one), until the
// backend is idle or ctx ends. Background shells and subagents keep running.
// Without it a gentle stop interrupts once.
type Quieter interface {
	Quiet(ctx context.Context) error
}

// CommandStopper is optionally implemented by backends that can stop their
// background shell commands. Returns how many it stopped.
type CommandStopper interface {
	StopCommands(ctx context.Context) (int, error)
}

// TaskStopper is optionally implemented by backends that can stop a single
// running task rather than a whole kind (#2901).
type TaskStopper interface {
	// StopTask stops the running subagent or command with this id (an id from
	// RunningSubagents). It reports false when no stop could be sent: the
	// task has ended, or the backend has not registered it yet.
	StopTask(ctx context.Context, id string) (bool, error)
	// StopForegroundCommands stops the agent's own foreground shell commands
	// and leaves its background commands, subagents and turn. Returns how
	// many it stopped.
	StopForegroundCommands(ctx context.Context) (int, error)
}

// SubagentReporter is optionally implemented by backends that report their
// subagents' status line and the set currently running.
type SubagentReporter interface {
	SetOnSubagentStatus(fn func(detail string))
	SetOnSubagentRunning(fn func([]RunningSubagent))
	// RunningSubagents returns the background work running now (Agent-tool
	// subagents, background shell commands; #2127).
	RunningSubagents() []RunningSubagent
}

// PermissionDecision is the user's answer to a permission prompt, in one
// shape for every backend (#2154 Phase 3). A backend uses the fields it can
// express on its wire and ignores the rest.
type PermissionDecision struct {
	Allow bool
	// Remember asks the backend to keep the decision for later requests
	// ("always"): opencode's remember flag; on Claude Code it takes effect
	// only through RulePrefix.
	Remember bool
	// Message is the deny reason shown to the model (Claude Code; codex's
	// wire has no field for it).
	Message string
	// RulePrefix, with Allow, asks for a persistent "allow always" rule for
	// this command prefix. Honoured only by a backend declaring
	// CapPermissionRules; others treat it as a plain allow.
	RulePrefix string
}

// PermissionResponder is implemented by backends that raise permission
// prompts: it delivers the user's decision for the prompt requestID.
type PermissionResponder interface {
	RespondToPermission(requestID string, d PermissionDecision) error
}

// PromptChoice represents a choice in a permission prompt.
type PromptChoice struct {
	Label string // button text (e.g. "Yes", "No")
	Data  string // value to send to the pane (e.g. "1", "2")

	// Toggle, when non-nil, makes this a NON-TERMINAL button: pressing it
	// toggles ExtraBody in/out of the message (e.g. show/hide a proposed
	// diff) and re-renders the prompt in place instead of resolving it. The
	// Allow/Deny buttons stay live. Platforms that can't re-render in place
	// (currently the native app) omit toggle buttons entirely. See
	// platform.ButtonToggle and platform.HandleInteractiveCallback.
	Toggle *PromptToggle
}

// PromptToggle carries the collapsible content and the two labels for a
// non-terminal toggle button (see PromptChoice.Toggle).
type PromptToggle struct {
	ExtraBody string // appended to the prompt body when shown
	ShowLabel string // button label while hidden (e.g. "Show diff")
	HideLabel string // button label while shown (e.g. "Hide diff")
}

// PermissionPromptFunc sends an interactive prompt to the user with keyboard
// choices. It carries APPROVAL prompts (tool permissions, including
// ExitPlanMode): requests the agent must be allowed to make, which on a
// multi-user transport are shown in the owner's default chat. The agent asking
// its OWN user something (AskUserQuestion, MCP elicitation, the question tool)
// goes through the separate question function when the backend has one
// (QuestionPromptSetter) — same signature, routed to the asking session's chat.
// requestID is the backend's protocol request ID.
// summary is a short description for post-action display (e.g.
// "Edit memory/2026-03-27.md"). If nil, the backend falls back to plain text.
// attachmentPath, when non-empty, is a file the platform layer should send as
// a document before drawing the keyboard (e.g. the full plan markdown for an
// ExitPlanMode prompt — see ccstream handleToolRequest). Empty for the common
// case; the platform layer ignores it then.
type PermissionPromptFunc func(requestID, text, summary, attachmentPath string, choices []PromptChoice)

// QuestionPromptSetter is optionally implemented by backends that can tell
// their own questions apart from approval prompts: AskUserQuestion, MCP
// elicitation, the question tool. The gateway installs a second function of
// the same PermissionPromptFunc shape for those, so it can route a question to
// the asking session's chat while approval prompts keep going to the owner's
// default chat (#2275). When no question function is set, the backend presents
// its questions through the permission function exactly as before — so a
// caller that never calls the setter keeps its existing behaviour and every
// existing test fake stays valid. Declared as CapQuestionPrompt
// (KindInterface) in capabilities.go.
type QuestionPromptSetter interface {
	SetQuestionPromptFunc(fn PermissionPromptFunc)
}

// QuestionResponder is optionally implemented by backends that support
// the AskUserQuestion tool. It allows the agent layer to route user
// answers (button clicks or typed text) back to the backend.
type QuestionResponder interface {
	// RespondToQuestion handles a user's answer. choice is either
	// "qa:<index>" (button click), or raw text (custom typed answer).
	RespondToQuestion(requestID, choice string) error

	// CancelQuestion cancels a pending question (sends PermissionDeny).
	CancelQuestion(requestID string) error

	// HasPendingQuestion returns the request ID of a pending
	// AskUserQuestion, or empty string if none.
	HasPendingQuestion() string
}

// ElicitationResponder is optionally implemented by backends that support
// MCP elicitation control requests — requests from MCP servers for
// structured user input via form fields or a URL visit. ccstream implements
// this; other backends don't.
type ElicitationResponder interface {
	// RespondToElicitation handles one user action on a pending
	// elicitation. For form-mode flows, the backend advances through schema
	// fields on each call; the control_response is sent only when all
	// fields have been answered (or when the user declines/cancels).
	//
	// choice is one of:
	//   - "elic:accept"          URL-mode Done button
	//   - "elic:decline"         user declines
	//   - "elic:cancel"          user cancels
	//   - "elic:enum:<i>"        enum button click for current form field
	//   - "elic:bool:true|false" boolean button for current form field
	//   - any other string       free-text answer for current form field
	RespondToElicitation(requestID, choice string) error

	// HasPendingElicitation returns the request ID of a pending elicitation
	// currently awaiting a free-text field answer, or "" if none. Used by
	// the agent layer to intercept typed user messages as form input.
	HasPendingElicitation() string
}

// PlanResponder is optionally implemented by backends that support cancelling a
// pending ExitPlanMode (plan-approval) permission in favour of typed revision
// feedback. Unlike a normal tool permission — which a follow-up message queues
// behind — a plan request is cancelled by the message: the text is delivered to
// the model as rejection feedback so it revises the plan and re-presents it.
// ccstream implements this; other backends don't.
type PlanResponder interface {
	// HasPendingPlanPermission returns the request ID of a pending ExitPlanMode
	// permission, or "" if none.
	HasPendingPlanPermission() string

	// CancelPlanWithFeedback denies the plan permission, passing feedback to the
	// backend as the rejection message and editing the prompt's buttons away.
	CancelPlanWithFeedback(requestID, feedback string) error
}

// FoldAttachmentCarrier is optionally implemented by backends whose in-flight
// Inject (SourceSteer / SourceUser folded into a running turn) delivers
// Inject.Attachments to the model. The inbox steers a mid-turn message that
// carries attachments only when every binary one passes FoldsAttachment;
// otherwise it queues the message as a fresh turn, where attachments always
// arrive (#2099). ccstream implements this; other backends don't.
type FoldAttachmentCarrier interface {
	// FoldsAttachment reports whether an attachment of mimeType reaches the
	// model when folded into a running turn.
	FoldsAttachment(mimeType string) bool
}

// ContextWindow holds the model's context window size. Returned by backends
// that can look up the real limit (e.g. opencode's /config/providers, CC's
// get_context_usage control request).
//
// The HEADER token total shown by /context comes from api.db (QuerySessionStats),
// which is durable and survives a restart — NOT from TotalTokens here, which is
// in-memory backend state cleared at turn boundaries, or an estimate. The
// per-section breakdown is ContextBreakdownQuerier's.
//
// Reduced marks a MaxTokens that is not the model's own window: the backend
// lowered it for its own auto-compaction (Claude Code's /autocompact window,
// set by a settings file, an environment override foci did not set, or a
// rollout default; #3350). foci never takes a reduced window as the
// session's window: it would cut its own threshold from an already-cut
// number.
type ContextWindow struct {
	MaxTokens   int    // context window size for the current model (see Reduced)
	Reduced     bool   // MaxTokens is the backend's own lowered window, not the model's (#3350)
	Model       string // model id, spelled exactly as the backend's TurnResult.Model (e.g. "claude/claude-sonnet-4-6"): both overwrite the session's model field (#1645)
	TotalTokens int    // backend's in-memory used-token count (0 after restart) or its estimate
}

// ContextCategory is a single row in a backend's context-usage breakdown, e.g.
// "System prompt" / "Messages" / "Free space" with its token count.
type ContextCategory struct {
	Name   string
	Tokens int
}

// ContextWindowQuerier is optionally implemented by backends that can look up
// the current model's real context window size. Cheap and fast — no API call.
type ContextWindowQuerier interface {
	GetContextWindow(ctx context.Context) (*ContextWindow, error)
}

// ContextBreakdownQuerier is optionally implemented by backends that can say
// what fills the context window, by category. It drives /context's breakdown
// block; without it /context shows "data unavailable". Unlike
// ContextWindowQuerier it may make API calls and take many seconds, so only a
// user's request should ask it (#3546).
type ContextBreakdownQuerier interface {
	GetContextBreakdown(ctx context.Context) ([]ContextCategory, error)
}

// LiveModelReporter is optionally implemented by backends that can name the
// model their live process is running without waiting for a turn result —
// the same value that backend's TurnResult.Model will carry, available from
// the moment the process reports it (e.g. CC's system/init).
type LiveModelReporter interface {
	// LiveModel returns the model the backend last learned from its own
	// process, spelled exactly as that backend's TurnResult.Model.
	// It does no I/O, sends nothing to the backend process and never blocks
	// on a turn. It returns "" when the backend does not know a model yet,
	// and never returns the synthetic sentinel.
	LiveModel() string
}

// ConversationModeler is optionally implemented by a backend whose model names
// move: "opus" is whatever model the installed release says it is. foci then
// keeps each conversation on the exact model it runs on across restarts, and
// moves it to what its name means now at its next compaction (#3508), because
// the prompt cache is per model. All model ids it returns are spelled as
// LiveModel spells them.
type ConversationModeler interface {
	// OwnModel returns the model foci put the live process on (the launch
	// model, or the last confirmed SetModelRequest) as the process resolved
	// it, "" while unknown. LiveModel differs from it only when the backend
	// moved the session to another model by itself (Claude Code's refusal
	// fallback). No I/O, never blocks on a turn.
	OwnModel() string

	// ModelNameCovers reports whether name, a configured or user-given model
	// name, can stand for the exact model: "opus" covers claude-opus-5-5, not
	// claude-fable-5-1. False for a name that is a mode rather than a model
	// (opusplan), whose conversations are never held to one model.
	ModelNameCovers(name, model string) bool

	// ResolveModelName returns the exact model a process launched now on name
	// would run. It works on an unstarted instance, makes no model call and
	// touches no running session.
	ResolveModelName(ctx context.Context, name string) (string, error)
}

// HumanReadableBackendName returns the display name for a delegated backend
// type (the config `[agents].backend` value), e.g. "claude-code" ->
// "Claude Code", from its Spec.DisplayName. Used anywhere a command's help
// text or user-facing message needs to name the backend without hardcoding a
// specific one. Unregistered backend types fall back to the raw string so
// they still render something sensible; an empty backendType (API-mode agents
// have no delegated backend) falls back to a generic label.
func HumanReadableBackendName(backendType string) string {
	if backendType == "" {
		return "the delegated backend"
	}
	if s, ok := SpecFor(backendType); ok {
		return s.DisplayName
	}
	return backendType
}

// BackendBrancher is optionally implemented by backends that can fork their
// underlying conversation session into a new, independent backend session —
// i.e. the backend "can branch". A foci branch key backed by such a fork
// starts its first delegated turn with the PARENT's full backend context,
// instead of an empty session (RunIndependent) or a shared in-place turn.
//
// Backends that don't implement this interface are treated as unable to
// branch; the branch machinery falls back to the existing behaviour. The
// method forks stored history unless Spec.ForkNeedsRunning declares that it
// needs a live backend connection. Ephemeral forks remain live and are adopted
// by a child facade rather than cold-resumed from storage.
type BackendBrancher interface {
	ForkSession(ctx context.Context, req ForkRequest) (ForkResult, error)
	// CleanupSession deletes the backend session identified by req.SessionID
	// (typically a fork produced by ForkSession), reclaiming ephemeral clones
	// so their transcripts don't accumulate. Deleting an already-absent
	// session is NOT an error. For most backends this is a pure filesystem
	// delete needing no started backend; backends that instead service it as
	// an RPC to a live server advertise RunningBackendCleaner so callers can
	// hold that server open across a sweep.
	CleanupSession(ctx context.Context, req CleanupRequest) error
}

// RunningBackendCleaner is the CleanupSession analogue of
// Spec.ForkNeedsRunning: an optional capability for backends whose cleanup is
// an RPC to a live server rather than a local file delete (opencode: DELETE
// /session/{id} on the agent's pooled server). Such a backend cannot delete
// anything while that server is down — which is precisely the state of an
// agent that has been idle long enough for its sessions to expire.
//
// Where fork answers this with a bool (the manager then starts the ONE parent
// session it is about to fork), cleanup is a sweep over many sessions, so the
// capability hands back a scope instead: callers acquire once, delete N
// sessions, release once. A per-session acquire would spawn and tear down a
// server for every expired session in the pass.
type RunningBackendCleaner interface {
	// OpenCleanupScope acquires whatever CleanupSession needs (for opencode, a
	// pooled server for req.AgentID, spawning one if none is running) and
	// returns the release. req.SessionID is ignored — the scope covers every
	// session belonging to req.AgentID.
	//
	// The returned release is non-nil whenever err is nil and MUST be called
	// exactly once, or the resource is held forever. On error the caller may
	// still proceed: CleanupSession then fails per session exactly as it does
	// without a scope.
	OpenCleanupScope(ctx context.Context, req CleanupRequest) (release func(), err error)
}

// CleanupRequest identifies a backend session to delete.
type CleanupRequest struct {
	// SessionID is the backend session id to delete (for CC, its UUID).
	SessionID string
	// WorkDir is the agent workspace (cwd); needed to locate the session for
	// backends that key storage by cwd (CC's ~/.claude/projects/<slug>/).
	WorkDir string
	// AgentID identifies the agent; backends that route through a shared
	// per-agent server (opencode) need it to find that server. Ignored by
	// backends keyed only by path (CC).
	AgentID string
}

// ForkRequest identifies the backend conversation to fork.
type ForkRequest struct {
	// Ephemeral keeps a disposable fork live without saving backend history.
	Ephemeral bool
	// ParentSessionID is the backend session id to fork (for CC, its UUID).
	ParentSessionID string
	// FociSessionKey identifies the owning foci session for explicit thread
	// resolution on multiplexed backends.
	FociSessionKey string
	// WorkDir is the agent workspace (cwd); backends that key session storage
	// by cwd (CC's ~/.claude/projects/<slug>/) need it to locate the session.
	WorkDir string
	// AgentID identifies the agent; backends that route through a shared
	// per-agent server (opencode) need it to find that server. Ignored by
	// backends keyed only by path (CC).
	AgentID string
	// TruncateAfter, when >0, forks only the first N messages of the parent
	// conversation (a mid-conversation branch). 0 forks the whole
	// conversation. v1 CC support treats any >0 value as unsupported —
	// reserved; see the backend-branch plan's "Deferred" section.
	TruncateAfter int
	// Opening, when set, is what the fork must end on (#2617): the parent's
	// in-flight call that made the fork answered with Opening.ToolResult,
	// then Opening.AgentText as the agent's own message, so the fork's next
	// input is the user's reply to it. A backend that cannot write it leaves
	// ForkResult.OpeningWritten false and the caller carries the text another
	// way.
	Opening *ForkOpening
}

// ForkOpening is the end a fork is given before its first resume (#2617): a
// depth leaf's fork ends on the parent's fan-out call, a synthetic result for
// it, and the leaf's question to the user as agent text.
type ForkOpening struct {
	// CallMarker picks the parent's in-flight tool call to answer: a call
	// whose tool name or input contains it (e.g. "depth_fanout" matches the
	// MCP tool and the foci_depth_fanout shell function).
	CallMarker string
	// ToolResult is that call's result in the fork.
	ToolResult string
	// AgentText is the agent's message after the result.
	AgentText string
}

// ForkResult carries the new backend session id, ready for resume or live adoption.
type ForkResult struct {
	// SessionID is the new backend session id (for CC, a fresh UUID whose
	// on-disk session is a copy of the parent's, ready for --resume).
	SessionID string
	// OpeningWritten reports that ForkRequest.Opening is in the fork: the
	// marked call was found in flight and answered, and the agent text
	// follows it. False when there was no Opening, the backend cannot write
	// one (opencode), or no in-flight call matched.
	OpeningWritten bool
}

// BatchRequest describes a batch run: a one-shot, non-interactive prompt
// whose answer goes back to an in-process caller (memory consolidation, nudge
// extraction, the delegated foci_summary tool and /prompts diff summary, and
// the spawn tool's raw/character/explore modes) and never to a chat.
//
// There is no per-backend batch mechanism (#1962). DelegatedManager.RunBatch
// runs the request as an ordinary delegated turn on a fresh, ephemeral child
// session — the same backend Start and turn path a branch uses — so the
// api.db row and the trace come from the turn code every other turn goes
// through. The fields below are the only ways a batch differs from a branch.
type BatchRequest struct {
	// Prompt is the user-turn text, sent verbatim (no [meta] header, nudges,
	// onboarding or orientation — a batch prompt is self-contained).
	Prompt string
	// SystemPrompt REPLACES the agent's composed session prompt for the batch
	// session (via the backend's normal Start system-prompt handling). Empty
	// means the backend CLI's own default prompt, not the agent's — unless
	// AgentPrompt is set.
	SystemPrompt string
	// AgentPrompt launches the batch with the agent's own composed system
	// prompt (character files and all), exactly as its sessions get it.
	// SystemPrompt must then be empty.
	AgentPrompt bool
	// Model names the model, passed verbatim to the backend, which resolves it
	// as it resolves any model name. Empty = the agent's own model. foci never
	// picks a model for a batch: a caller that wants a cheaper one passes it
	// (the agent's backend_config batch_model, for foci's own background work).
	Model string
	// Effort is the effort level the batch session launches at
	// (StartOptions.Effort), passed to the backend as written. Empty = the
	// model's default. A spawn's caller sets it (#3317); the caller checks
	// the level, so nothing here does.
	Effort string
	// Access narrows what the batch session may do. The zero value is foci's
	// own background batch. Every batch is unattended
	// (StartOptions.SkipPermissions) except a spawn's whose asks go up to its
	// spawner (#2684, agent.DelegatedManager.askSpawner).
	Access BatchAccess
	// WorkDir is the working directory for the run. Empty = the agent
	// workspace.
	WorkDir string
	// AgentID identifies the agent. Empty = the manager's own agent.
	AgentID string
	// OwnerSessionKey is the foci session the batch runs on behalf of. The
	// batch session is minted as its child (<root>/b<ts>), so the run is
	// attributed to that conversation's family. Empty = a synthetic
	// <agent>/ibatch root.
	OwnerSessionKey string
	// Purpose labels what the batch is for (BatchPurpose* below). Recorded on
	// the api.db row and the trace, and used as the turn's trigger.
	Purpose string
	// OnSession, when set, is called with the batch's session key once it is
	// minted and before its turn starts. A cross-agent spawn (#2662) maps the
	// session to its caller with it, so its send_to_chat reaches the caller.
	OnSession func(sessionKey string)
}

// BatchAccess is what a batch session may do. A batch is unattended
// (StartOptions.SkipPermissions): an ask that reaches foci is decided by the
// agent's auto-approve rules, else denied, never prompted (unattended.go) —
// except a spawn's session, whose asks go up to its spawner (#2684). BatchAccess
// adds the launch the backend gives the session; a backend applies it from
// the access alone, whether or not the session is unattended.
type BatchAccess int

const (
	// BatchAccessDefault is foci's own background batch (consolidation,
	// nudge extraction, summaries): the agent's tools, launched for unattended
	// running (Claude Code: auto mode).
	BatchAccessDefault BatchAccess = iota
	// BatchAccessParent is the agent's own tools, permission mode and
	// pre-approval rules, exactly as its sessions launch (no auto mode): what
	// the agent would have to ask about goes up to the spawner, or is denied
	// when the session is unattended (spawn character).
	BatchAccessParent
	// BatchAccessIsolated confines the file tools to the session's working
	// directory and allows no command execution, no MCP servers and none of
	// foci's exec-bridge tools. Needs CapIsolatedBatch (spawn raw).
	BatchAccessIsolated
	// BatchAccessReadOnly allows nothing that writes a file or executes a
	// mutating command; reads anywhere the agent can read. Needs
	// CapReadOnlyBatch (spawn explore).
	BatchAccessReadOnly
)

// String names the access for logs.
func (a BatchAccess) String() string {
	switch a {
	case BatchAccessDefault:
		return "default"
	case BatchAccessParent:
		return "parent"
	case BatchAccessIsolated:
		return "isolated"
	case BatchAccessReadOnly:
		return "read-only"
	}
	return fmt.Sprintf("batch-access(%d)", int(a))
}

// Batch purposes — the api_calls.purpose label for each RunBatch caller.
const (
	BatchPurposeConsolidation   = "consolidation"
	BatchPurposeNudgeExtraction = "nudge_extraction"
	BatchPurposeSummary         = "summary"
	BatchPurposePromptDiff      = "prompt_diff"
	BatchPurposeSpawnRaw        = "spawn_raw"
	BatchPurposeSpawnCharacter  = "spawn_character"
	BatchPurposeSpawnExplore    = "spawn_explore"
	// BatchPurposeJITJudge labels a JIT memory judge fork's turn (#3402). It
	// is not a RunBatch purpose: the turn runs on a fork of the chat session
	// (Agent.runJITJudgeFork), sent verbatim like a batch's.
	BatchPurposeJITJudge = "jit_judge"
)

// SkipPermissions reports whether the backend config disables the permission
// prompt flow entirely (CC's --dangerously-skip-permissions). A batch session
// also skips prompts via StartOptions.SkipPermissions (CC: auto mode), but that is per-session
// and never reaches the agent's environment block. The single config
// accessor for every reader — the ccstream launch args and the
// environment block's Command Approval gate — so the system prompt can never
// describe an approval regime the backend isn't actually enforcing.
func SkipPermissions(cfg map[string]any) bool {
	v, ok := cfg["skip_permissions"].(bool)
	return ok && v
}

// StartOptions configures the backend at launch time. Not every backend reads
// every field: each backend declares the ones it reads in Spec.StartFields
// (`make lint` checks the declaration against its source), and the
// ManagerStartFields are resolved by the DelegatedManager and read by no
// backend (#2178). A new field is ignored by every backend until one declares
// it, and docs/BACKENDS.md shows which do.
type StartOptions struct {
	// Ephemeral disables backend transcript persistence. A fork ID is adopted live, never cold-resumed.
	Ephemeral       bool
	WorkDir         string // agent workspace directory (becomes cwd)
	SystemPrompt    string // concatenated character/system files (static fallback; see SystemPromptFunc)
	Model           string // initial model (e.g. "opus", "sonnet")
	AgentID         string // foci agent ID
	Label           string // unique label for this instance (log/debug naming); falls back to AgentID
	ResumeSessionID string // resume a previous CC session (e.g. --resume <uuid>); empty = new session
	SessionKey      string // foci session key — used by exec bridge tools for routing (e.g. send_to_chat)
	// BatchOnly starts the app-server without a durable initial thread.
	BatchOnly bool
	// SkipPermissions runs this session with no permission prompts at all,
	// whatever the agent's backend config says. Set for batch sessions, which
	// run unattended and must never put a prompt in front of a user — but not
	// for a spawn's session whose asks go up to its spawner (#2684).
	SkipPermissions bool
	// BatchAccess is a batch session's access (BatchRequest.Access); the zero
	// value for every other session. A backend applies it whether or not
	// SkipPermissions is set: an attended spawn is still restricted (#2684).
	BatchAccess BatchAccess
	// DepthLeaf marks a session that is a leaf of a depth tree (#2625), open
	// or reported. A backend refuses every way to start subagent or
	// background work in it except foci_spawn (DepthLeafRefusal). Resolved
	// by the DelegatedManager at each Start; false for every other session.
	DepthLeaf bool
	// NoTools marks a session that must run no tool at all (#3402: a JIT
	// memory judge fork). The backend keeps the tool list it would launch
	// with (the tool definitions head the prompt-cache prefix, so a fork
	// with a changed list misses its parent's cache) and refuses every call
	// before it runs. Resolved by the DelegatedManager at each Start; false
	// for every other session. A backend lists "NoTools" in its
	// Spec.StartFields only when it enforces it.
	NoTools bool
	// PromptSuggestions asks the backend to predict the user's next prompt
	// after each turn and report it through SessionEvents.OnPromptSuggestion
	// (#2916). Each prediction costs a model call, so the manager sets this
	// only for a session a person reads: a root chat, never a batch or a branch.
	// It makes prediction possible; Inject.PromptSuggestion decides each turn.
	PromptSuggestions bool
	ExecRegistry      any               // *tools.Registry — if set, used by DelegatedManager to create exec bridges
	Env               map[string]string // extra environment variables to inject (e.g. BASH_ENV, FOCI_SOCK from exec bridge)
	AutoApproveRules  []string          // foci-level auto-approve patterns (e.g. "Bash:git *", "Read")
	SubagentMaxAge    time.Duration     // prune threshold for tracked background tasks (0 = tracker default 2h); from [cc_backend].background_task_max_age

	// SystemPromptFunc, when non-nil, is the single per-session prompt
	// generator: called at each session Start with the session key to produce
	// a fresh system prompt from disk (character/skill edits) AND resolve the
	// session's platform block. The manager resolves it once into SystemPrompt
	// before Start, so every backend consumes SystemPrompt identically — none
	// re-resolves. Its result (when non-empty) takes precedence over the static
	// SystemPrompt. See #828 / #706.
	SystemPromptFunc func(sessionKey string) string

	// Effort is the effort level to apply at launch (e.g. "high", "max").
	// Backends that support it (ccstream → `claude --effort <level>`) inject
	// it so the level survives a session bounce — apply_flag_settings is
	// runtime-only and resets to the model default on relaunch. Empty or
	// "off" means inject nothing (CC uses the model default). (#840)
	Effort string

	// EffortFunc, when non-nil, is called at each session Start with the
	// session key to resolve the launch effort fresh — mirroring
	// SystemPromptFunc but parameterized by session. Reading it per-start
	// (rather than freezing Effort at setup) keeps a post-/effort bounce on
	// the latest level and lets each session carry its own. Its result
	// populates Effort for that Start. (#840)
	EffortFunc func(sessionKey string) string

	// ModelFunc, when non-nil, resolves the launch model fresh per session at
	// each Start (mirroring EffortFunc). Without it every launch/resume/branch
	// uses the static agent-default Model, which forces a session that switched
	// models — or a branch inheriting its root's model — back onto the default
	// and misses the per-model prompt cache. Non-empty result populates Model.
	// For a backend with CapConversationModel it is the model NAME (the /model
	// override, else the configured one): the manager then replaces it by the
	// exact model the conversation runs on, if one is recorded (#3508).
	ModelFunc func(sessionKey string) string

	// FallbackModel is the model name Model was remembered for, set by the
	// manager only when Model is the exact model a conversation last ran on
	// (#3508). A backend that finds Model gone (retired) moves the session to
	// it and goes on with the turn. "" = Model is what was asked for.
	FallbackModel string

	// CompactionPromptFunc, when non-nil, is called at each session Start to
	// resolve the compaction summary prompt fresh from disk (mirroring
	// SystemPromptFunc). Backends that drive their OWN compaction (opencode's
	// internal /summarize) use it to make that summary follow foci's
	// compaction-summary.md instead of the backend's built-in template — via
	// the blank-system plugin's session.compacting hook. Empty result / nil =
	// leave the backend's default compaction prompt untouched.
	CompactionPromptFunc func(sessionKey string) string
}

// SessionEvents are the session-scoped, always-callable delivery callbacks.
// Set once on a Backend via AttachSessionEvents and live for the session's
// lifetime. Never nil after attachment; the backend's text/tool emission
// path always reads through them, so per-turn handler nilling never causes
// a drop.
//
// Tool events carry the tool_use ID (from the JSONL/stream source) so
// consumers can correlate OnToolEnd with the originating OnToolStart
// without having to match by name or rely on ordering.
type SessionEvents struct {
	OnText           func(text string)                                  // complete text block from the agent
	OnSubagentStart  func(groupKey, label, prompt string, runIndex int) // a subagent RUN began; runIndex 1 = initial Agent spawn, 2+ = SendMessage reactivation; prompt = the main agent's instruction for this run (#1355)
	OnSubagentText   func(groupKey, text string, runIndex int)          // raw text block from a subagent (Task tool); groupKey = parent tool_use id (STABLE across reactivations); runIndex = which run it belongs to (#1355)
	OnSubagentEnd    func(groupKey string, runIndex int)                // a subagent RUN (groupKey, runIndex) completed (one task_notification:completed)
	OnSubagentPrompt func(groupKey, prompt string, runIndex int)        // a SendMessage follow-up sent to an ALREADY-RUNNING subagent (#1419); no new run/chit — attaches to the CURRENT run
	// OnSubagentTool reports one tool call a subagent made (groupKey as for
	// OnSubagentText; input is the call's raw JSON input). Activity only, for
	// the app's Stop-view summaries (#2960): never delivered as a message.
	// Optional; a backend that cannot see a subagent's tool calls never calls it.
	OnSubagentTool  func(groupKey, name, input string)
	OnTextDelta     func(delta string)                          // streaming text delta (content_block_delta)
	OnThinkingDelta func(delta string)                          // streaming thinking delta (content_block_delta)
	OnToolStart     func(id, name, input string)                // tool execution began
	OnToolEnd       func(id, name, output string, isError bool) // tool execution finished
	OnAPIRetry      func(r APIRetry)                            // the backend is waiting to retry a failed API call of the main thread (#2260); optional

	// OnToolEndNotReported is OnToolEnd for a tool whose output the backend
	// did not report (#3188): the app card and the Langfuse span say "not
	// reported" instead of showing an empty result. Backends call it through
	// ToolEndNotReported, never directly. Optional: unset, the end goes to
	// OnToolEnd with output "".
	OnToolEndNotReported func(id, name string, isError bool)

	// OnPromptSuggestion carries the backend's prediction of what the user
	// will type next (#2916). It arrives between turns, never during one.
	// Optional; a backend with no such feature never calls it.
	OnPromptSuggestion func(text string)
}

// ToolEndNotReported ends tool call id at a site where the backend knows it
// did not report the tool's output (#3188). It is the call's only end, in
// place of OnToolEnd: the event carries OutputNotReported, so a consumer can
// tell it from a tool that printed nothing. Safe on a nil receiver.
func (se *SessionEvents) ToolEndNotReported(id, name string, isError bool) {
	switch {
	case se == nil:
	case se.OnToolEndNotReported != nil:
		se.OnToolEndNotReported(id, name, isError)
	case se.OnToolEnd != nil:
		se.OnToolEnd(id, name, "", isError)
	}
}

// APIRetry is one retry of a failed API call by a backend that owns inference
// (Claude Code's api_retry event, #2260), in backend-neutral terms.
type APIRetry struct {
	Endpoint   string        // who is retrying, e.g. "Claude Code"
	Attempt    int           // as the backend gives it; need not only grow
	MaxRetries int           // the backend's cap; can be passed under CC's retry watchdog
	Delay      time.Duration // wait until the next try
	Status     int           // HTTP status; 0 = none (e.g. a dropped connection)
	Category   string        // e.g. "overloaded", "rate_limit", "server_error", "unknown"
}

// LogFields renders r for a log line in the words of ccstream's api_retry
// INFO line: "attempt=3 max_retries=15 status=none error=unknown". Status 0
// is "none" (no HTTP response: a dropped connection) (#3353).
func (r APIRetry) LogFields() string {
	status := "none"
	if r.Status != 0 {
		status = strconv.Itoa(r.Status)
	}
	category := r.Category
	if category == "" {
		category = "unknown"
	}
	return fmt.Sprintf("attempt=%d max_retries=%d status=%s error=%s", r.Attempt, r.MaxRetries, status, category)
}

// CompactionToolName is the tool name a backend gives its own context
// compaction when it shows it through OnToolStart/OnToolEnd (codex does, so
// the activity indicator covers the wait). It is bookkeeping, not a call the
// model made, so the agent layer's per-turn tool count skips it.
const CompactionToolName = "compact"

// TurnEvents are the per-turn bookkeeping callbacks. Set when a turn begins
// via ImmediateInject, cleared on OnResult. May be nil between turns; backend must
// tolerate that. These are bookkeeping only — delivery (text, tool events)
// flows through SessionEvents regardless.
type TurnEvents struct {
	// TurnID is the agent layer's durable identity for this turn — the same
	// string that becomes api_calls.turn_id (agent.TurnState.RowID()). The
	// backend needs it because it is the only layer that knows WHICH turn
	// spawned a given subagent, and a subagent's spend has to book to that turn
	// however long afterwards it arrives (#1880 phase C).
	//
	// Empty from a caller that has no turn identity; the row then falls back to
	// the turn that wrote it, which is the pre-#1880 behaviour.
	TurnID string

	// Trigger names what started this turn — the TurnState.Trigger the agent
	// layer dispatched it under ("telegram", "keepalive", "reflection", ...).
	// Backends use it to label unattended answers in their logs; empty when
	// the caller has none.
	Trigger string

	// Unattended marks a turn nobody is there to answer — one of the agent
	// layer's unattended triggers (keepalive, reflection, memory passes,
	// webhook, ...). Every backend answers a permission ask raised during
	// it from foci's auto-approve rules instead of prompting: allow when a
	// rule permits it, deny otherwise, decline questions (see Unattended in
	// unattended.go). Turn-scoped: cleared with the rest of TurnEvents at
	// turn end, so later turns on the same session prompt as usual.
	Unattended bool

	// OnTurnComplete fires once when the turn finishes. The backend
	// captures-then-nils TurnEvents under turnMu in OnResult so this
	// invariant holds by construction (no counters needed).
	OnTurnComplete func(result *TurnResult)

	// OnBegin fires once, when the backend claims the turn this TurnEvents was
	// passed with: after its exclusive begin accepted the turn and before the
	// turn's input is written, so before the turn can emit anything. It does
	// not fire for a refused begin. The agent layer registers a non-delivered
	// turn's sink here, so the turn's first text cannot reach the session's
	// delivering fallback (#3067). Called with backend locks held: it must
	// not block or call back into the backend. Use Began, which is nil-safe.
	OnBegin func()

	// OnModelUsage fires for each top-level model response of the turn that
	// reports usage, as it arrives (mid-turn), with that one call's counts.
	// It is the agent layer's evidence that a model call reached the API and
	// read or wrote the session's prompt cache (#2509): last_cache_touch is
	// stamped from it, never from the turn starting. A backend that cannot
	// report per call may leave it unfired; the agent then falls back to the
	// turn's final usage at OnTurnComplete. Called outside backend locks;
	// must not block. Use ReportModelUsage, which is nil-safe.
	OnModelUsage func(u TurnUsage)

	// PostToolNudgeFunc is called after each tool's completion signal
	// (PostToolUse hook dispatch). The caller returns any nudge reminders
	// that should be injected mid-turn as default-priority user messages,
	// matching the API transport's CheckAfterTools path. Non-blocking.
	// Used by the delegated transport to fire every_n_tools, after_error,
	// and tool_pattern nudge rules during long CC turns.
	//
	// toolInput is the raw tool_input JSON forwarded by the CC hook helper
	// (truncated at 64KB). Empty when the hook envelope omits it. Tool-
	// pattern rules use this to match on specific Bash commands, file
	// paths, etc. — see internal/nudge/scheduler.go.
	PostToolNudgeFunc func(toolName, toolInput string, isError bool) []string

	// PreAnswerNudgeFunc is called when CC signals end_turn on a result
	// message. The caller returns a follow-up prompt (or "" to let the
	// turn finalise as-is). When non-empty, the backend sends the
	// returned text as a new user message and treats its result as the
	// authoritative one. The TurnEvents stays bound across both rounds;
	// only the round-2 OnResult clears it.
	PreAnswerNudgeFunc func(result *TurnResult) string
}

// Began fires OnBegin. Safe on a nil TurnEvents or a nil callback. Every
// backend calls it where it claims a turn begun with this TurnEvents.
func (t *TurnEvents) Began() {
	if t == nil || t.OnBegin == nil {
		return
	}
	t.OnBegin()
}

// ReportModelUsage fires OnModelUsage with u. Safe on a nil TurnEvents or a
// nil callback, so a backend can call it on whatever turn it captured.
func (t *TurnEvents) ReportModelUsage(u TurnUsage) {
	if t == nil || t.OnModelUsage == nil {
		return
	}
	t.OnModelUsage(u)
}

// TurnResult is the outcome of a completed turn.
//
// It carries no tool count: the agent layer counts a turn's tool calls itself,
// once, from the OnToolStart/OnToolEnd SessionEvents every backend already
// emits per call (#2193).
type TurnResult struct {
	Text string // final response text
	// Notice is the end of Text that the backend produced itself, not the
	// agent (#3352): Claude Code's "<synthetic>" messages, e.g. "API Error:
	// Can't reach the API server ..." after its retries. Text ends with it;
	// it is all of Text when the agent wrote nothing. "" for an ordinary
	// turn. The agent carries it to TurnComplete.Notice.
	Notice     string
	Usage      *TurnUsage // token usage (nil if unavailable)
	Model      string     // model used (e.g. "claude-opus-4-6")
	ThreadName string     // backend-generated session title (Codex auto-names threads)

	// Interrupted is non-nil when the turn did not finish: the backend's
	// process or connection ended under it (a crash, an EOF, a Close while
	// the turn ran). Text then holds what the turn produced before that, or
	// a notice, never a complete answer. errors.Is(Interrupted,
	// ErrTurnInterrupted) holds. The agent turn returns it as the turn's
	// error, so no consumer takes the cut turn for a success: a background
	// spawn cut this way during foci shutdown is kept for resume (#3070).
	Interrupted error

	// APIUnavailable is set when the turn produced nothing because its model
	// call failed on an outage (no connection, a timeout, a 5xx or overload,
	// after the backend's own retries) and no model call of the turn
	// succeeded. The turn did not run its input: a consumer that must not lose
	// that input (a scheduled wake, #3355) runs it again later.
	APIUnavailable bool
}

// ErrTurnInterrupted marks a turn its backend ended mid-turn
// (TurnResult.Interrupted). Match it with errors.Is.
var ErrTurnInterrupted = errors.New("delegator: turn interrupted by the backend's end")

// TurnInterrupted is the TurnResult.Interrupted error for a turn whose
// backend ended mid-turn. Its message is msg alone (the chat shows it as
// "Error: <msg>"); errors.Is(err, ErrTurnInterrupted) holds.
func TurnInterrupted(msg string) error { return &turnInterruptedError{msg: msg} }

type turnInterruptedError struct{ msg string }

func (e *turnInterruptedError) Error() string        { return e.msg }
func (e *turnInterruptedError) Is(target error) bool { return target == ErrTurnInterrupted }

// ErrPromptReaped marks a turn foci ended by closing its backend because it
// waited on a prompt (permission or question) that nobody answered and that
// was about to expire (#3149): the idle reaper just before the expiry, or the
// expiry itself. Match it with errors.Is. Dick 2026-11-17: "reap in such a
// way that does not trigger a turn", then "kill the process just before the
// ask expires": a consumer that would report the
// end of such a turn to another session (a spawn's [SPAWN RESULT], a
// send_to_session caller notice) stays silent instead.
var ErrPromptReaped = errors.New("delegator: turn ended by the idle reaper while it waited on an unanswered prompt")

// PromptReaped wraps cause, the TurnResult.Interrupted of a turn foci ended
// while it waited on an expiring prompt, so errors.Is(err,
// ErrPromptReaped) holds as well as everything cause matches
// (ErrTurnInterrupted).
func PromptReaped(cause error, waited time.Duration) error {
	return &promptReapedError{cause: cause, waited: waited}
}

type promptReapedError struct {
	cause  error
	waited time.Duration
}

func (e *promptReapedError) Error() string {
	return fmt.Sprintf("%v (its prompt went unanswered for %s)", e.cause, e.waited.Round(time.Minute))
}
func (e *promptReapedError) Is(target error) bool { return target == ErrPromptReaped }
func (e *promptReapedError) Unwrap() error        { return e.cause }

// ThreadNameConsumer is an optional capability for backends whose
// TurnResult.ThreadName is a one-time auto-generated title (Codex's
// thread/name/updated fires once early in a thread's life) rather than a
// per-turn value — nothing else clears the cached name, so it resurfaces in
// every subsequent TurnResult until consumed. Without this, the caller
// re-runs its whole read-then-write alias path (chat metadata reads plus a
// SetChatAliasUnique/SetChatMetadata write) every single turn for the rest
// of the session. ConsumeThreadName tells the backend the name has been
// durably applied (e.g. set as a chat alias) so it stops resurfacing it.
type ThreadNameConsumer interface {
	ConsumeThreadName()
}

// InjectSource identifies the semantic origin of an injected user-role
// event. The backend's Inject method routes based on Source + the
// current IsTurnInFlight() state — see Delegator.ImmediateInject for the
// full routing matrix.
type InjectSource int

const (
	// SourceUser is user-originated text. Begins a new turn at idle, or
	// queues as a follow-up at default priority "next" behind the in-flight
	// turn. CC's mid-turn drain at the next tool boundary folds the
	// message as an attachment to the current ask() — the response
	// reaches the original handler in the same turn.
	SourceUser InjectSource = iota

	// SourceSteer is an urgent platform-side dispatch (Telegram/Discord
	// message arriving during an in-flight CC turn). Inject queues the
	// text at queue priority "next" — CC's mid-turn drain folds it into
	// the current ask at the next tool boundary; the running tool
	// finishes and the model responds in the same turn. Steer does not
	// interrupt: priority "now" (which aborts the in-flight ask) is
	// reserved for a future per-message steer tag or aggressive-steer
	// config mode (both NYI); "stop right now" semantics live in /reset
	// hard. At idle, degrades to SourceUser-idle (begin turn).
	SourceSteer

	// SourceCompact is a /compact slash command sent to CC. Fire-and-forget:
	// CC processes the compaction internally. Caller is responsible for
	// arming compaction-completion waiters (CompactionWaiter) before
	// Inject if it wants to block on completion. ccstream waits for an
	// in-flight turn to end before sending (#2147).
	SourceCompact

	// SourcePass is a passthrough slash command (/context, /model, etc.).
	// Fire-and-forget: response (if any) flows through the agent's normal
	// stream events.
	SourcePass

	// SourceSystem is text that must never fold into an in-flight turn:
	// system-initiated input (foci send / HTTP /send, cron keepalives,
	// webhooks, inter-session notifies, error and restart notifications) and
	// user messages the sender explicitly marked "queue" (platform.SteerNever).
	// At idle it begins a new turn exactly like SourceUser (the idle check
	// and turn begin are atomic, so two racing injects cannot clobber each
	// other's turn bookkeeping); in flight it returns ErrTurnInFlight and
	// the caller waits gracefully for turn completion before retrying.
	SourceSystem
)

// String returns a stable lower-case label for logging.
func (s InjectSource) String() string {
	switch s {
	case SourceUser:
		return "user"
	case SourceSteer:
		return "steer"
	case SourceCompact:
		return "compact"
	case SourcePass:
		return "pass"
	case SourceSystem:
		return "system"
	default:
		return "unknown"
	}
}

// Inject describes a user-role event delivered to the backend via
// Delegator.ImmediateInject. See InjectSource for source-specific routing.
type Inject struct {
	// Source identifies the semantic origin of the event. Drives routing
	// and rearm policy.
	Source InjectSource

	// Text is the message body sent to CC. For SourceCompact / SourcePass
	// this is the slash command including its leading "/" (e.g.
	// "/compact summarise...").
	Text string

	// Attachments are optional structured content blocks (images, PDFs).
	// Honored when the inject begins a new turn, and on an in-flight fold by
	// a FoldAttachmentCarrier (only the types its FoldsAttachment accepts
	// reach the model). Backends that don't support attachments silently
	// drop them.
	Attachments []Attachment

	// Turn is the per-turn TurnEvents installed for the turn this inject
	// begins. Required for SourceUser / SourceSteer / SourceSystem at idle
	// when the caller needs OnTurnComplete fired; ignored for in-flight
	// injections (the existing TurnEvents persists) and for slash commands.
	//
	// Delivery (text, tool events) does NOT route through Turn — it
	// routes through the SessionEvents installed on the backend via
	// AttachSessionEvents, which lives for the session's lifetime. Turn
	// is strictly bookkeeping: turn completion, post-tool nudges,
	// pre-answer gate.
	Turn *TurnEvents

	// ID is the delivery id of this write, for backends that track delivery
	// (DeliveryTracker). Empty means "mint a fresh one"; a redelivery passes
	// the original input's id so the message keeps one identity (#2050).
	ID string

	// Refs names the platform message(s) this write carries, reported back
	// through DeliveryHooks.OnConsumed. Nil for system input.
	Refs []InputRef

	// Redeliveries is how many times this input has already been re-sent
	// (PendingInput.Redeliveries); zero for a first write.
	Redeliveries int

	// PromptSuggestion says this input may be followed by a predicted next
	// prompt: it is the user's own, on a surface that can show one (#2922). An
	// inject that begins a turn sets the backend's switch to this value, so a
	// turn nobody asked to predict pays nothing. A fold into a running turn can
	// only raise it. Ignored by a backend launched without
	// StartOptions.PromptSuggestions.
	PromptSuggestion bool

	// PromptSuggestionMaxUsage is the plan usage percent at or above which no
	// prediction runs (behavior.prompt_suggestion_max_usage, #2931), read when
	// PromptSuggestion is set. Zero or less means the default. A config of 0
	// never reaches here: the agent sends PromptSuggestion false instead.
	PromptSuggestionMaxUsage int

	// PendingWorkExempt lets a SourceSystem inject begin while the backend
	// still tracks pending background work (a keepalive, whose whole purpose
	// is keeping the prompt cache warm — holding it for the background-work
	// window would defeat it, #2233). Backends that track pending work honour
	// it by skipping only that refusal; an active-turn refusal and any
	// post-run grace still apply. Ignored for every other source and by
	// backends that track no pending work.
	PendingWorkExempt bool
}

// TurnUsage holds token counts from a completed backend turn: the FINAL
// call's context fill (what compaction sizes from) and the turn's output.
// They are display and sizing figures only. A turn's cost is the cost
// ledger's: every backend books its own calls there (Spec.LedgerKey).
type TurnUsage struct {
	InputTokens              int
	OutputTokens             int
	CacheCreationInputTokens int
	CacheReadInputTokens     int
}
