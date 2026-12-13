// Package turnevent defines the event stream produced by the agent during a
// turn and the Sink interface consumers implement to receive it.
//
// The agent emits a strictly ordered sequence of events per turn:
//
//	TurnStart → (any number of content events) → TurnComplete
//
// TurnStart opens the stream; TurnComplete is terminal and always fires (the
// agent emits it via defer so it is reliable on error paths). Between them,
// the agent emits TextDelta/TextBlock, ThinkingDelta/ThinkingBlock, ToolCall/
// ToolResult, RetryNotice/RetrySuccess, BackendRetry, and Activity events as
// appropriate.
//
// Contract:
//   - Emit is sequential within a single turn (single-producer invariant);
//     sinks do not need internal locks for intra-turn state.
//   - Callers observe final sink state after the agent's HandleMessage returns
//     (happens-before via the agent's internal turn completion signal).
//   - All per-turn platform-facing state — including typing indicator lifecycle
//     — flows through the stream. There is no out-of-band wiring.
package turnevent

import (
	"context"
	"encoding/json"
	"time"

	"foci/internal/provider"
)

// Event is the sum type of all events the agent emits during a turn.
// Implementations are closed to this package; external code switches on the
// concrete type.
type Event interface {
	turnEvent()
}

// Phase distinguishes intermediate text blocks emitted mid-turn from the
// final text block that settles at turn completion.
type Phase int

const (
	// PhaseIntermediate is a text block delivered before the turn completes
	// (e.g. a tool-loop reply between tool calls, or a mid-turn CC assistant
	// message in a delegated turn).
	PhaseIntermediate Phase = iota
	// PhaseFinal is the last text block of the turn. Rarely emitted directly;
	// the final text is normally carried by TurnComplete.FinalText.
	PhaseFinal
)

// TurnStart is the first event of every turn. Sinks that manage turn-scoped
// state (typing indicators, stream writers) should initialise in response.
type TurnStart struct{}

// TextDelta carries a streaming fragment of assistant text as it arrives from
// the model. Consumers that want edit-in-place streaming UI handle this;
// consumers that only want completed text can ignore it.
type TextDelta struct {
	Delta string
}

// TextBlock carries a complete, logical chunk of assistant text. Intermediate
// blocks arrive mid-turn (e.g. replies between tool calls); final blocks are
// rare — the canonical source of final text is TurnComplete.FinalText.
type TextBlock struct {
	Text  string
	Phase Phase
}

// SubagentStart marks a subagent run beginning. GroupKey is the parent tool_use id
// shared by the run's text events (STABLE across a SendMessage reactivation — all
// runs of one subagent share it); Label is the agent's description.
//
// A subagent can run MULTIPLE times: the initial Agent spawn is RunIndex 1 (sourced
// from the PreToolUse hook); a SendMessage reactivation of the same subagent emits a
// fresh SubagentStart with RunIndex 2, 3, … (sourced from the ccstream task_id
// tracker — #1355). Prompt is the main agent's instruction to the subagent for THIS
// run (the Agent tool's prompt for run 1, the SendMessage message for reactivations),
// so a client can show what was asked at the top of the run / at run dividers.
type SubagentStart struct {
	GroupKey string
	Label    string
	RunIndex int    // 1 for the initial spawn, 2+ for SendMessage reactivations
	Prompt   string // the main agent's instruction to the subagent for this run
}

// SubagentText carries a complete text block produced by a subagent (a Task/
// Agent tool invocation). GroupKey identifies the originating subagent (its parent
// tool_use id) so platforms that support per-subagent grouping — Telegram's rolling
// "Hide this" button, the app's collapsed trace — can group its messages. Text is
// RAW; each platform applies its own presentation (tg/discord blockquote it in the
// renderer, the app shows it in an expandable trace).
type SubagentText struct {
	GroupKey string
	Text     string
	RunIndex int // which run of the subagent produced this block (#1355); 1 = initial spawn
}

// SubagentEnd marks a subagent RUN complete (one task_notification:completed), so a
// platform can finalize that run's UI — e.g. the app flipping "started" to
// "completed". GroupKey matches the run's SubagentStart/Text events; RunIndex
// identifies WHICH run ended (a reactivated subagent ends once per run — #1355).
type SubagentEnd struct {
	GroupKey string
	RunIndex int
}

// SubagentPrompt carries a SendMessage follow-up sent to a subagent that is
// STILL RUNNING (#1419) — distinct from SubagentStart.Prompt (the instruction
// for a NEW run) because no new run begins here: CC never refires task_started
// for a message sent to an already-active subagent, so there is no start event to
// carry it. GroupKey + RunIndex identify the ALREADY-OPEN run this attaches to
// (same values as its SubagentStart/Text), so a client renders it as another
// "asked" block within that run rather than opening a new chit.
type SubagentPrompt struct {
	GroupKey string
	Prompt   string
	RunIndex int
}

// ThinkingDelta carries a streaming fragment of extended-thinking output.
type ThinkingDelta struct {
	Delta string
}

// ThinkingBlock carries a complete extended-thinking block.
type ThinkingBlock struct {
	Text string
}

// ToolCall announces that the agent is invoking a tool.
type ToolCall struct {
	Name string
	ID   string
	Args json.RawMessage
}

// ToolResult announces the outcome of a tool invocation. Name is included in
// addition to the tool-use ID so sinks can dispatch to platform observers
// without having to correlate with a prior ToolCall.
//
// OutputNotReported says the backend finished the tool but did not report its
// output (#3188): Output is then "" because nothing was passed, not because
// the tool printed nothing. Set per event, at the backend site that knows
// (SessionEvents.ToolEndNotReported); a tool whose real output was empty
// leaves it false.
type ToolResult struct {
	Name              string
	ID                string
	Output            string
	IsError           bool
	OutputNotReported bool
}

// RetryNotice fires when the agent retries an upstream API call. Endpoint is
// a human-readable label (e.g. "Anthropic API").
type RetryNotice struct {
	Attempt  int
	Endpoint string
	Err      error
}

// RetrySuccess fires when a retry succeeds, so UI can clear any retry notice.
type RetrySuccess struct{}

// BackendRetry fires when a delegated backend that owns inference (Claude
// Code) is waiting to retry a failed API call of the main thread (#2260). It
// is NOT a RetryNotice: Telegram and Discord show nothing for it, and only the
// app shows it, as an ephemeral "retrying" activity. No event marks success;
// the next content event (or the turn's end) is the sign the call went through.
// Attempt is as the backend gives it and need not only grow (Claude Code counts
// overload/rate-limit and other errors separately).
type BackendRetry struct {
	Endpoint   string        // who is retrying, e.g. "Claude Code"
	Attempt    int           // the backend's attempt number
	MaxRetries int           // the backend's cap; can be passed under CC's retry watchdog
	Delay      time.Duration // wait until the next try
	Status     int           // HTTP status; 0 = none (e.g. a dropped connection)
	Category   string        // the backend's error category, e.g. "overloaded", "rate_limit"
}

// Activity is a heartbeat emitted during long silent stretches (e.g. an
// in-flight tool execution with no intervening text) so sinks can refresh
// liveness indicators without coupling to content events.
type Activity struct{}

// ModelKnown names the model the turn runs on, as its backend reports it, while
// the turn is still running. A backend that cannot say yet sends nothing, and
// TurnComplete.Model names the model at the end. May come more than once.
type ModelKnown struct {
	Model string
}

// TurnComplete is the terminal event of every turn. It carries the final
// accumulated text and usage. The agent emits it via defer so it always
// fires, including on error paths (Err will be non-nil in that case).
type TurnComplete struct {
	FinalText string
	// Notice is the end of FinalText that is a notice ending the turn, not
	// the agent's reply: foci's own ("Max tool call depth reached.", #3005)
	// or one the backend synthesised (Claude Code's "API Error: ..." after
	// its retries, #3352). FinalText ends with it, and equals it when the
	// agent wrote nothing. A sink that can tell the two apart (the app)
	// shows the reply as the agent's and the notice as a system message; a
	// buffering caller (spawn, sync HTTP) still reads the whole FinalText.
	Notice string
	Usage  *provider.Usage
	Cost   float64
	Model  string
	Err    error

	// The turn's identity, for a sink that records which turn produced what
	// it delivered (#2992, the app's "Message info"). All "" when the emitter
	// has no agent turn (a spawn's one-shot).
	//
	// TurnID is the cost ledger's id for the turn (api_calls.turn_id,
	// agent.TurnState.RowID). Trigger is what started it (agent trigger:
	// "user", "voice", "cron", "autonomous", ...), Via the [meta] via the
	// model saw for it, Effort the resolved effort level ("" = none).
	TurnID  string
	Trigger string
	Via     string
	Effort  string
	// DispatchedAt is when the turn's input went to the model: after the
	// session turn lock (API), or when it was written to the backend
	// (delegated). Zero when the emitter does not know it (an adopted
	// autonomous run, a spawn's one-shot). Time before it is waiting, not
	// generation (#2992).
	DispatchedAt time.Time
}

func (TurnStart) turnEvent()      {}
func (TextDelta) turnEvent()      {}
func (TextBlock) turnEvent()      {}
func (SubagentStart) turnEvent()  {}
func (SubagentText) turnEvent()   {}
func (SubagentEnd) turnEvent()    {}
func (SubagentPrompt) turnEvent() {}
func (ThinkingDelta) turnEvent()  {}
func (ThinkingBlock) turnEvent()  {}
func (ToolCall) turnEvent()       {}
func (ToolResult) turnEvent()     {}
func (RetryNotice) turnEvent()    {}
func (RetrySuccess) turnEvent()   {}
func (BackendRetry) turnEvent()   {}
func (Activity) turnEvent()       {}
func (ModelKnown) turnEvent()     {}
func (TurnComplete) turnEvent()   {}

// Sink receives events during a turn. One sink per turn; sinks are constructed
// fresh in each caller and attached to the turn context via WithSink.
//
// DeliversToPlatform reports whether this sink ultimately routes output to a
// platform.Connection where a user can see it (Telegram, Discord, etc.).
// Returns false for sinks that discard everything (NopSink), buffer for an
// in-process caller (BufferSink), or otherwise lack a user-facing destination.
// Delegating sinks (router, logging, late-delivery wrappers) forward the
// answer from their inner sink.
//
// The inbox's session worker consults this — via a separate Agent-level query
// keyed on session base — to decide whether a freshly arrived Telegram message
// can fold into the currently in-flight turn or must wait for a fresh turn
// with its own delivering sink (see TODO #767 / inbox.go sessionWorker).
type Sink interface {
	Emit(ctx context.Context, ev Event)
	DeliversToPlatform() bool
}

// Unwrapper is implemented by decorating sinks (tracing, conversation
// logging) that forward every event to an inner sink. Routing code that
// compares sink identities — "is this ctx sink the session router?" — must
// look through decorations, or it will register a wrapper of the router INTO
// the router and every Emit ping-pongs until the stack is gone (#1944).
type Unwrapper interface {
	Unwrap() Sink
}

// Unwrap peels every decorating layer off s and returns the innermost sink.
// Non-decorating sinks are returned as-is. Depth is capped so a malformed
// cycle degrades to "not the same sink" rather than spinning.
func Unwrap(s Sink) Sink {
	for i := 0; i < 32; i++ {
		u, ok := s.(Unwrapper)
		if !ok {
			return s
		}
		inner := u.Unwrap()
		if inner == nil {
			return s
		}
		s = inner
	}
	return s
}
