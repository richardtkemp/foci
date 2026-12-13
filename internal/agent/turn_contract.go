package agent

import (
	"context"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/convo"
	"foci/internal/delegator"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/session"
	"foci/internal/turnevent"
)

// TurnContract defines every concern of a turn. Both APITransport and
// DelegatedTransport implement every method. Adding a method here produces
// a compile error in both until implemented.
//
// Methods are grouped into four phases:
//
//	Phase 1  — Pre-lock gates and registration
//	Phase 2  — Turn preparation (prompt, session, model resolution)
//	Phase 3  — Core execution (API tool loop or delegated SendToPane)
//	Phase 4  — Post-turn (save, metadata, compaction, logging)
type TurnContract interface {
	// --- Phase 1: Pre-lock gates and registration ---

	// RateLimitGate checks the per-endpoint rate limit. Returns
	// *RateLimitedError if the endpoint is gated.
	// Delegated: no-op (CC has its own rate limiting).
	RateLimitGate(ts *TurnState) error

	// AcquireTurnLock serializes turns on the same session to preserve
	// prompt cache prefix ordering. Returns an unlock func.
	// Delegated: no-op (CC serializes internally).
	AcquireTurnLock(ts *TurnState) (unlock func())

	// RegisterTurn adds a TurnDetail for shutdown diagnostics. Returns an
	// unregister func. Implemented by both transports (per-session in-flight
	// tracking is handled separately by markInFlight in the orchestrator).
	RegisterTurn(ts *TurnState) (unregister func())

	// CheckStaleContext returns ctx.Err() if the context was cancelled
	// while waiting for the turn lock. Shared.
	CheckStaleContext(ts *TurnState) error

	// --- Phase 1b: Post-lock logging and tracking ---

	// LogConversationRecv logs the inbound message to the conversation log. Shared.
	LogConversationRecv(ts *TurnState)

	// TouchActivity fires OnActivity callbacks for session liveness. Shared.
	TouchActivity(ts *TurnState)

	// --- Phase 2: Turn preparation ---

	// LoadSessionMeta loads or initialises per-session metadata. Shared.
	LoadSessionMeta(ts *TurnState)

	// ComposePrompt builds the user-facing prompt content.
	// API: rich content blocks via prepareUserMessage.
	// Delegated: flat text via composeTurnText + JoinPrompt.
	ComposePrompt(ts *TurnState) error

	// LoadAndRepairSession loads session history and repairs corruption.
	// API: full load + 3 repair passes.
	// Delegated: no-op (CC owns its session file).
	LoadAndRepairSession(ts *TurnState) error

	// ResolveModelEffort resolves model, effort, thinking, speed for this turn.
	// API: full resolution with per-model defaults.
	// Delegated: reads agent-level model.
	ResolveModelEffort(ts *TurnState)

	// BuildSystemAndTools builds system prompt blocks and tool definitions.
	// API: per-turn rebuild from bootstrap.
	// Delegated: no-op (system prompt set at Start time).
	BuildSystemAndTools(ts *TurnState)

	// InjectNudges prepends behavioral nudge reminders.
	// API: content blocks in the user message.
	// Delegated: text prepended to the prompt string.
	InjectNudges(ts *TurnState)

	// --- Phase 3: Core execution ---

	// RunInference runs the core turn.
	// API: multi-iteration tool loop with streaming and fallback.
	// Delegated: SendToPane to CC; watcher closes CompletionChan on end_turn.
	RunInference(ts *TurnState) error

	// --- Phase 4: Post-turn (fires after CompletionChan is closed) ---

	// SaveSession persists new messages to the session file.
	// API: AppendAll to session store.
	// Delegated: no-op (CC owns its session file).
	SaveSession(ts *TurnState) error

	// UpdateSessionMeta updates per-session cost/token tracking.
	// API: from provider.MessageResponse usage.
	// Delegated: from JSONL watcher usage.
	UpdateSessionMeta(ts *TurnState)

	// LogUsage records API usage to the usage database.
	// NOT called by the orchestrator — each transport invokes it at the
	// appropriate time. Present on the interface for compile-time enforcement.
	// API: per-call inside RunInference (via logAPIResponse; this method is a no-op).
	// Delegated: called from OnTurnComplete callback after FinalUsage is populated.
	LogUsage(ts *TurnState)

	// RunCompaction checks if compaction is needed and runs it.
	// API: direct maybeCompact call.
	// Delegated: sends /compact command to CC.
	RunCompaction(ts *TurnState)

	// LogConversationSent logs the outbound response. Shared.
	LogConversationSent(ts *TurnState)

	// TouchActivityPost fires OnActivity after turn completion. Shared.
	TouchActivityPost(ts *TurnState)
}

// TurnState holds all per-turn data flowing through the TurnContract pipeline.
// Created at the start of each turn, populated progressively by each phase,
// consumed by post-turn methods.
type TurnState struct {
	// --- Inputs (set by caller) ---

	Ctx         context.Context
	SessionKey  string
	Texts       []string              // user message text(s); texts[0] is primary
	Attachments []platform.Attachment // optional file attachments

	// --- Derived from context (set by orchestrator) ---

	Meta    *TurnMetadata // user/chat metadata from context
	Trigger string        // trigger source ("telegram", "keepalive", etc.)
	// Purpose is set only on a batch turn (DelegatedManager.RunBatch): what
	// the batch is for, recorded on its api.db rows and trace (#1962). A
	// non-empty Purpose also makes ComposePrompt send the prompt verbatim.
	Purpose string

	// --- Phase 2 outputs ---

	SessionMeta *sessionMeta // per-session metadata (costs, timestamps, overrides)

	Messages    []provider.Message // loaded + repaired session history (API only)
	NewMessages []provider.Message // messages appended this turn (API only)
	UserMsg     provider.Message   // composed user message (API only)
	Prompt      string             // composed flat prompt (delegated only)

	// delegatedAttachments are the binary attachments (images, PDFs) that
	// ComposePrompt prepared from Attachments for the delegated backend;
	// convertible documents were folded into Prompt as text instead (#2095).
	delegatedAttachments []delegator.Attachment

	TurnModel    string          // resolved model for this turn
	TurnClient   provider.Client // resolved client for this turn
	TurnEndpoint string          // resolved endpoint for this turn — which rate-limit gate the turn's request pairs with, snapshotted before the request (see ResolveModelEffort)
	TurnFormat   string          // resolved wire format for this turn — the provider the request is booked under, snapshotted before the request (see ResolveModelEffort)
	TurnEffort   string          // resolved effort level
	TurnThinking string          // resolved thinking mode
	TurnSpeed    string          // resolved speed setting

	EffectiveDuplicate bool  // whether duplicate messages are active (API only)
	ConvChatID         int64 // chat ID for conversation logging

	System   []provider.SystemBlock // system prompt blocks (API only)
	ToolDefs []provider.ToolDef     // tool definitions (API only)

	// TurnDetail tracks the in-flight turn for shutdown diagnostics.
	TurnDetail *TurnDetail
	TurnID     uint64

	// StartedAt is when the turn began. Set once by the orchestrator.
	// Also the basis of RowID() — see there before changing when it is set.
	// Used as the lastMessageTime fallback for system turns (no ReceivedAt).
	StartedAt time.Time

	// ReceivedAt is when the user message that triggered this turn was first
	// received at the platform boundary. Used for the meta header timestamp
	// and gap calculation so that queued/steered messages show the user's
	// original send time instead of the delayed injection time. Zero for
	// system-initiated turns (cron, keepalive, tmux watch), in which case
	// callers should fall back to StartedAt / time.Now().
	ReceivedAt time.Time

	// --- Phase 3 outputs ---

	FinalText string // response text from the completed turn
	// FinalNotice is the end of FinalText that is a notice (foci's own, #3005,
	// or one the backend synthesised, #3352), not the agent's reply; "" when
	// there is none. Carried to TurnComplete.Notice.
	FinalNotice string
	// FinalUsage is the turn's usage as the backend reports it: input/cache
	// are the final cycle's context fill (what compaction sizes from),
	// output and Turn are summed across every cycle — including a pre-answer
	// re-dispatch, which folds into the turn like a steer (#1856).
	FinalUsage *provider.Usage
	FinalCost  float64 // calculated cost (turn-total)
	FinalModel string  // model used (delegated: from JSONL; API: the ledger turn row's, = the model that served the last response); may be SyntheticModel

	// LastServedModel is the model that served the turn's most recent API
	// response (ServedTuple(primary, resp).Model — a fallback hop's model
	// when a hop served), set after every successful response and never
	// reset, so at turn end it names the LAST response's model. "" until
	// the first response; the ledger turn row's FinalModel falls back to
	// TurnModel then. API path only — the delegated path reads its model
	// from JSONL into FinalModel.
	LastServedModel string

	// modelGenAtLoad is sessionMeta.modelGen when this turn loaded the meta.
	// If it has moved by the turn's end, the session's model was set during the
	// turn, so FinalModel is older than that choice and is not recorded (#2914).
	modelGenAtLoad uint64

	// --- Async coordination ---

	// CompletionChan is closed when the turn actually completes.
	// API: closed before RunInference returns (synchronous).
	// Delegated: closed by the watcher's OnTurnComplete callback (async).
	CompletionChan chan struct{}

	// completeOnce guards turn completion. In the delegated path two
	// independent code paths (the normal result and the process-exit finalize)
	// can fire OnTurnComplete for the same turn; this makes the completion —
	// including close(CompletionChan) — run exactly once, so the second caller
	// is a no-op instead of a panic that would crash the gateway (P1-8).
	completeOnce sync.Once

	// sawModelUsage is set when the backend reported a model call's usage
	// mid-turn (TurnEvents.OnModelUsage), which already stamped cache warmth;
	// OnTurnComplete then does not stamp again from the final usage (#2509).
	sawModelUsage atomic.Bool

	// interrupted holds the backend's TurnResult.Interrupted: the backend
	// ended mid-turn, so the turn returns that error instead of reading as a
	// success (#3070). Set inside completeOnce, before CompletionChan closes.
	interrupted atomic.Pointer[error]

	// --- Delegated-specific ---

	Backend delegator.Delegator // backend instance for this session (nil for API)
	// foldedFollowUp is set when RunInference folded this turn's prompt into
	// a turn that was already in flight (a SourceUser follow-up inject): the
	// in-flight turn owns the run — and the session router's registration —
	// so this turn has no delivery of its own to register and no sink to
	// release (#2233: an ask answer folding into an adopted autonomous run
	// must not clobber the run's registration the way a typed message's
	// RunTurn fold branch already avoids). A typed answer to a pending backend
	// prompt sets it too: it resumes the running turn the same way.
	//
	// It also keeps this turn's own (empty) TurnComplete off the session
	// router, where it would finalize the in-flight turn's sink mid-run and
	// deliver the reply twice (#2366, HandleMessage).
	foldedFollowUp bool
	// inputDelivered is set by RunInference once this turn's input reached the
	// backend: a begin the backend accepted, a fold into the in-flight run, or
	// a typed answer to a pending backend prompt. Only then has the turn RAN,
	// so only then are the "turn ran" writes made — last_cache_touch and the
	// warmth push, lastMessageTime (recordTurnRan), and the turn-end lifecycle
	// hooks (HandleMessage). Delegated only; the API transport always runs a
	// turn that gets that far (#2446).
	inputDelivered  bool
	sessionFilePath string // cached before SendToPane to avoid deadlock in OnTurnComplete
	// beganSink holds the release of the non-delivered turn's sink when the
	// backend registered it as it claimed the turn (TurnEvents.OnBegin,
	// #3067). Empty when the backend did not call OnBegin or the turn needs
	// no registration; the orchestrator then registers after RunInference.
	beganSink beganSinkReg
	// cutTurnBegan is set by trackCutTurn on a turn that holds a cut_turn
	// record; the delegated transport calls it from TurnEvents.OnBegin, when
	// the backend claims the turn and before it writes the input, so output
	// that beats primary-written still counts as this turn's (#3148). Nil on
	// other turns.
	cutTurnBegan func()
}

// beganSinkReg is the registration a turn made from TurnEvents.OnBegin. The
// backend fires OnBegin under its own locks, possibly off the turn goroutine,
// so the release is guarded.
type beganSinkReg struct {
	mu      sync.Mutex
	release func()
}

// set records the release of the registration OnBegin made.
func (r *beganSinkReg) set(release func()) {
	r.mu.Lock()
	r.release = release
	r.mu.Unlock()
}

// registered reports whether OnBegin made a registration.
func (r *beganSinkReg) registered() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.release != nil
}

// releaseNow releases the registration, if any. Idempotent.
func (r *beganSinkReg) releaseNow() {
	r.mu.Lock()
	release := r.release
	r.mu.Unlock()
	if release != nil {
		release()
	}
}

// NewTurnState creates a TurnState with a properly initialised CompletionChan.
// Always use this instead of constructing TurnState directly — a nil
// CompletionChan panics on close.
func NewTurnState(ctx context.Context, sessionKey string, texts []string, attachments []platform.Attachment) *TurnState {
	return &TurnState{
		Ctx:            ctx,
		SessionKey:     sessionKey,
		Texts:          texts,
		Attachments:    attachments,
		CompletionChan: make(chan struct{}),
	}
}

// UserMessageTime returns the time the user message was received at the
// platform boundary, falling back to StartedAt when ReceivedAt is unset
// (system-initiated turns, or tests that build TurnState directly and skip
// the orchestrator's context lookup).
func (ts *TurnState) UserMessageTime() time.Time {
	if !ts.ReceivedAt.IsZero() {
		return ts.ReceivedAt
	}
	return ts.StartedAt
}

// sharedTurnOps holds shared method implementations inherited by both
// APITransport and DelegatedTransport via embedding.
type sharedTurnOps struct {
	agent *Agent
}

// APITransport implements TurnContract for the traditional API code path
// (direct provider calls with client-side tool execution loop).
type APITransport struct {
	sharedTurnOps
}

// DelegatedTransport implements TurnContract for the delegated transport path
// (Claude Code, etc. — the backend owns inference and tool execution).
type DelegatedTransport struct {
	sharedTurnOps
}

// Compile-time interface checks.
var _ TurnContract = (*APITransport)(nil)
var _ TurnContract = (*DelegatedTransport)(nil)

// ---------------------------------------------------------------------------
// Shared implementations on sharedTurnOps — inherited by both transports.
// Stage 2 will replace panic stubs with real logic extracted from
// HandleMessageWithAttachments / the delegated transport.
// ---------------------------------------------------------------------------

// CheckStaleContext returns the context error if the context was cancelled
// (e.g. while waiting for the turn lock). Extracted from agent.go:330-332.
func (s *sharedTurnOps) CheckStaleContext(ts *TurnState) error {
	return ts.Ctx.Err()
}

// LogConversationRecv logs the inbound user message. Extracted from
// agent.go:335-350 and turn_delegated.go:25-32.
func (s *sharedTurnOps) LogConversationRecv(ts *TurnState) {
	chatID := ts.Meta.ChatID
	if chatID == 0 {
		chatID = session.ChatIDFromKey(ts.SessionKey)
	}
	ts.ConvChatID = chatID
	// A redelivery (#2050) re-sends an input the backend never consumed. Its
	// text is that input as it was first composed — [meta] header, nudges and
	// all — not something the user typed, and a message that started or
	// folded into a turn was recorded when it first arrived. Recording it
	// again duplicated the message (and recorded a redelivered nudge as if the
	// user had sent it). Its reply is still recorded like any delivered turn's.
	if redeliveryFromContext(ts.Ctx) != nil {
		return
	}
	// A usage hold's resume line (#2491) is input from foci, not the user.
	texts := ts.Texts
	if n := hiddenLeadingTexts(ts.Ctx); n > 0 {
		if n >= len(texts) {
			return
		}
		texts = texts[n:]
	}
	recordTurnEntry(ts.Trigger, convo.Entry{
		Direction: "recv",
		UserID:    ts.Meta.UserID,
		Username:  ts.Meta.Username,
		ChatID:    chatID,
		Text:      strings.Join(texts, "\n"),
		Session:   ts.SessionKey,
	})
}

// TouchActivity fires OnActivity callbacks so session liveness is tracked.
// Extracted from agent.go:353-355 and turn_delegated.go:17-19.
func (s *sharedTurnOps) TouchActivity(ts *TurnState) {
	// Memory-formation and keepalive turns must not advance last_activity_at —
	// see countsAsActivity. The OnActivity callbacks are the session-index bump
	// plus two sync.Once initialisers (nudge-init, first-run); the latter have
	// already fired on a real turn long before any of those passes runs, so
	// skipping them here is a no-op in practice. OnActivity records that input
	// arrived, so it runs at entry even for a turn that never reaches the
	// backend (#2446).
	if !countsAsActivity(ts.Trigger) {
		return
	}
	for _, fn := range s.agent.OnActivity {
		fn(ts.SessionKey)
	}
}

// LoadSessionMeta loads or initialises per-session metadata.
// Extracted from agent.go:440 and turn_delegated.go:36.
func (s *sharedTurnOps) LoadSessionMeta(ts *TurnState) {
	ts.SessionMeta = s.agent.getSessionMeta(ts.SessionKey)
	s.agent.metaMu.Lock()
	ts.modelGenAtLoad = ts.SessionMeta.modelGen
	s.agent.metaMu.Unlock()
}

// LogConversationSent logs the outbound response text. Extracted from
// agent.go:825-838. Skips empty text (no-response turns); recordTurnEntry
// applies the which-turns-are-recorded rule.
func (s *sharedTurnOps) LogConversationSent(ts *TurnState) {
	if ts.FinalText == "" {
		return
	}
	recordTurnEntry(ts.Trigger, convo.Entry{
		Direction: "sent",
		UserID:    ts.Meta.UserID,
		Username:  ts.Meta.Username,
		ChatID:    ts.ConvChatID,
		Text:      ts.FinalText,
		Session:   ts.SessionKey,
	})
	// The API transport's final reply (#3175); the delegated transport's
	// text reaches jitOnAgentMessage through the logging sink.
	s.agent.jitOnAgentMessage(ts.SessionKey, ts.FinalText, turnevent.SinkFromContext(ts.Ctx).DeliversToPlatform(), ts.Trigger)
}

// TouchActivityPost fires OnActivity callbacks after the turn completes.
// Same as TouchActivity — separate method for contract clarity and because
// post-turn may run asynchronously (delegated path).
func (s *sharedTurnOps) TouchActivityPost(ts *TurnState) {
	// See TouchActivity: memory-formation and keepalive turns are excluded
	// from activity bumps.
	if !countsAsActivity(ts.Trigger) {
		return
	}
	for _, fn := range s.agent.OnActivity {
		fn(ts.SessionKey)
	}
}

// APITransport method implementations live in turn_api.go (Stage 3).

// DelegatedTransport method implementations live in turn_delegated.go (Stage 4).

// RowID is the durable turn identity persisted as api_calls.turn_id.
//
// It exists because TurnState.TurnID is an in-process counter
// (atomic.AddUint64 on the Agent), so it restarts at 1 on every foci restart
// and is not unique across agents — fine for the in-flight turn registry it
// was built for, useless as a key in a database that outlives the process.
//
// Session key plus StartedAt in nanoseconds is unique because turns are
// serialised per session: two turns of one session cannot share a start
// instant. It sorts chronologically within a session and names its own
// session, so a row is self-describing without a join.
//
// Empty when there is no turn to name; the column is NULL there rather than
// "", so un-attributed rows are one population (see nullIfEmpty).
func (ts *TurnState) RowID() string {
	if ts == nil || ts.SessionKey == "" || ts.StartedAt.IsZero() {
		return ""
	}
	return ts.SessionKey + "@" + strconv.FormatInt(ts.StartedAt.UnixNano(), 10)
}

// interruptedErr is the error the backend reported the turn ended by
// (TurnResult.Interrupted), or nil for a turn that finished (#3070).
func (ts *TurnState) interruptedErr() error {
	if p := ts.interrupted.Load(); p != nil {
		return *p
	}
	return nil
}
