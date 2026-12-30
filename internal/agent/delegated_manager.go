package agent

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/account"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/log"
	"foci/internal/session"
	"foci/internal/telemetry"
	"foci/internal/tools"

	"golang.org/x/sync/singleflight"
)

// DefaultIdleTimeout is the default duration after which idle delegated backends are closed.
const DefaultIdleTimeout = 3 * time.Hour

// defaultBackendReadyTimeout is the wall-clock budget WaitReady gets to see
// the coding-agent backend complete its init handshake before foci moves on.
// 60s is comfortable for cold starts on busy hosts; tests that want to
// observe the timeout path explicitly can shrink it via the
// FOCI_BACKEND_READY_TIMEOUT env var.
const defaultBackendReadyTimeout = 60 * time.Second

// backendReadyTimeout returns the duration WaitReady should wait. The
// FOCI_BACKEND_READY_TIMEOUT env var (parsed via time.ParseDuration) lets
// integration tests dial this down to a few seconds so the
// init-timeout-then-recovery scenario completes in reasonable wall-clock.
// Invalid or empty values fall back to defaultBackendReadyTimeout.
func backendReadyTimeout() time.Duration {
	raw := os.Getenv("FOCI_BACKEND_READY_TIMEOUT")
	if raw == "" {
		return defaultBackendReadyTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		delegatedLog.Warnf("ignoring invalid FOCI_BACKEND_READY_TIMEOUT=%q (using %s)", raw, defaultBackendReadyTimeout)
		return defaultBackendReadyTimeout
	}
	return d
}

// typingFuncTimeout bounds how long the SetTypingFunc shim will wait for the
// downstream call (resolving the session's connection, then that connection's
// SetTyping) before giving up.
// Typing indicator is fire-and-forget by design — no caller cares about
// completion. See TODO #749.
const typingFuncTimeout = 2 * time.Second

// typingExpiry returns the channel that ends one typing call's wait: the
// typingTimer test seam when set, else time.After(typingFuncTimeout).
func (m *DelegatedManager) typingExpiry() <-chan time.Time {
	if m.typingTimer != nil {
		return m.typingTimer()
	}
	return time.After(typingFuncTimeout)
}

// DelegatedManager creates and manages per-session Backend instances lazily
// for the delegated transport path. Each session key gets its own Backend
// (own CC session). Idle backends are closed after IdleTimeout and resumed
// on next message.
//
// Every live backend holds a place in the live-session caps (#2280,
// LiveSessionLimiter): this agent's MaxLiveSessions and the gateway's
// [sessions] max_live_sessions. A creation that finds a cap full evicts the
// least-recently-used idle backend under it (resume ID kept, so the next
// message resumes it); with nothing idle, the creation for a user turn
// (GetForUserTurn) waits with a queued notice, and any other creation goes
// over the cap.
type DelegatedManager struct {
	mu       sync.Mutex
	backends map[string]*managedBackend // sessionKey → managed backend

	// quieting counts, per session, the gentle stops in progress
	// (QuietSession, #3372): such a backend is not closed as idle meanwhile.
	quietMu  sync.Mutex
	quieting map[string]int

	// NewBackend creates a fresh Backend instance (does not start it), on no
	// account yet. Everything but OpenBackendCleanupScope takes its instances
	// through NewBackendFor, which puts each on an account.
	NewBackend func() (delegator.Delegator, error)

	// Accounts is the agent's pool of accounts, and which session is on
	// which (#3186). Nil = the agent's sessions have no account.
	Accounts *account.Pool

	// BindAccount wires a new instance to the account it runs on: the
	// gateway's hooks that belong to a login (auth failure, sign-in expiry
	// and email, usage windows, hard limits) and the account's usage
	// history. Nil = no wiring.
	BindAccount func(be delegator.Delegator, acct *account.Account)

	// Spec is the backend's declaration (delegator.SpecFor of the agent's
	// [agents].backend): what it can do and its static data. Ask Supports
	// rather than probing an instance (#2154). The zero Spec supports nothing.
	Spec delegator.Spec

	// BatchModel is a fixed batch_model for foci's own small background
	// jobs, used only when BatchModelFn is nil (tests): non-empty counts as
	// set. RunBatch never applies it by itself; RunBackgroundJob does.
	BatchModel string
	// BatchModelFn returns the agent's live batch_model resolution
	// (config.ResolveBatchModel off the resolved snapshot, #3440), so a
	// config edit reaches the next job. nil = BatchModel.
	BatchModelFn func() config.ResolvedBatchModel
	// FastCall answers a background job with foci's fast model when no
	// batch_model is set (#3440). nil = no fast model: the job runs as a
	// batch on the fallback model.
	FastCall delegator.FastCaller

	// AttachDelivery binds session-scoped delivery (SessionEvents) to a backend
	// at creation/respawn (setBackendCallbacks), so it is attached ONCE per
	// backend rather than rebuilt per turn (#1068 Phase 1). Nil in tests that
	// don't exercise delivery.
	AttachDelivery func(be delegator.Delegator, sessionKey string)

	// DepthLeaf reports whether a session is a depth-tree leaf (#2625). Read
	// at each backend Start into StartOptions.DepthLeaf, so a leaf's backend
	// refuses every subagent path but foci_spawn. Nil: no session is a leaf.
	DepthLeaf func(sessionKey string) bool

	// StartOpts returns the StartOptions for a new Backend.
	// Label and ResumeSessionID are set by the manager.
	StartOpts delegator.StartOptions

	// BackendType is the registered delegator name ("claude-code", "opencode",
	// "codex", …) — recorded on every trace so a turn says which transport
	// ran it. Empty in tests that build the manager by hand.
	BackendType string

	// PermissionPromptFunc sends a permission prompt (an APPROVAL prompt) with
	// keyboard choices. requestID is the CC protocol request ID. The platform
	// layer should register a per-prompt cancel listener via
	// RegisterPromptCancelListener at the same time it sends the interactive
	// UI, so the UI is cleaned up if CC cancels the prompt before the user
	// responds (e.g. follow-up message aborted the in-flight tool).
	PermissionPromptFunc func(sessionKey, requestID, text, summary, attachmentPath string, choices []delegator.PromptChoice)

	// QuestionPromptFunc presents a question the agent asks its OWN user
	// (AskUserQuestion, MCP elicitation, the question tool) with keyboard
	// choices — same signature and contract as PermissionPromptFunc, but the
	// gateway routes it to the asking session's chat instead of the default
	// chat (#2275). Only wired to backends implementing
	// delegator.QuestionPromptSetter; on the others the backend presents its
	// questions through the permission function and this field is unused.
	QuestionPromptFunc func(sessionKey, requestID, text, summary, attachmentPath string, choices []delegator.PromptChoice)

	// TypingFunc controls the platform typing indicator for a session.
	// Called with true when CC starts working, false on turn complete. It
	// records each step it enters on stage (TypingStage.Set), so a call that
	// overruns typingFuncTimeout is logged with the step that stalled rather
	// than a guess. Not called while the session's current turn is one no
	// human started (SetTypingAllowed, #2320).
	TypingFunc func(sessionKey string, typing bool, stage *TypingStage)

	// typingTimer is a test seam: when set, it supplies the channel that ends
	// a typing call's wait in place of time.After(typingFuncTimeout), so a
	// test fires the bound when it chooses instead of waiting 2s (#2537).
	typingTimer func() <-chan time.Time

	// SubagentStatusFunc reports the running-subagent (CC Agent-tool spawn)
	// status for a session: detail is the comma-joined running descriptions, or
	// "" when none are running. The app maps this onto the conversation's
	// unified Activity indicator (subagents kind). Nil = subagent status is not
	// surfaced (e.g. non-app platforms, tests).
	SubagentStatusFunc func(sessionKey, detail string)

	// SubagentRunningFunc reports the structured running-subagent list for a
	// session (id, kind, model, start time) on every change, just before
	// SubagentStatusFunc (#2138). Nil = not surfaced.
	SubagentRunningFunc func(sessionKey string, running []delegator.RunningSubagent)

	// SystemNoticeFunc sends an out-of-band system notice directly to a
	// session's platform chat (NOT through an agent turn), with the system
	// role (#3005). Used to tell the user when a requested session could not
	// be resumed and a fresh one was started in its place, and that a message
	// is queued behind a busy session. Nil = notices are silently dropped
	// (e.g. tests).
	SystemNoticeFunc func(sessionKey, text string)

	// LastUseFunc reports when the session last ran a turn before the current
	// one (Agent.PrevRequestTime). Read only to word the resume-missed notice:
	// idle longer than Spec.ResumeRetention means the backend's own retention
	// may have deleted the transcript. nil = unknown.
	LastUseFunc func(sessionKey string) (time.Time, bool)

	// OpenAutonomousTurn is called when a backend detects CC has begun a run foci
	// did not open (a background-agent completion, task-notification, or
	// continuation). Wired by the Agent to openAutonomousTurn, which adopts the
	// run as a first-class foci turn — streaming sink, in-flight tracking,
	// accounting, meta (#1261). Nil = adoption disabled (tests, non-CC backends).
	OpenAutonomousTurn func(sessionKey string, be delegator.Delegator, triggers []string)

	// RunBatchTurn runs ONE ordinary turn on sessionKey with prompt, marked as
	// a batch for purpose, and returns its final text without delivering it
	// anywhere. Wired to Agent.RunBatchTurn; RunBatch is the only caller.
	RunBatchTurn func(ctx context.Context, sessionKey, prompt, purpose string) (string, error)

	// batchSpecs holds the launch overrides of live batch sessions, keyed by
	// session key (see RunBatch). Guarded by mu.
	batchSpecs map[string]batchSpec

	ephemeralMu  sync.Mutex
	ephemeralIDs map[string]string

	// judgeForks are the live JIT judge forks (#3402): each launches with
	// StartOptions.NoTools, and only by resuming its copied conversation
	// (#3499). Guarded by mu.
	judgeForks map[string]bool

	// SpawnerPermissionMode returns the permission mode a session was
	// switched to (Agent.SessionPermissionMode; "" = the agent's default), so
	// a spawn starts in its spawner's mode (inheritSpawnerMode, #2684). Nil =
	// spawns start in the agent's default mode.
	SpawnerPermissionMode func(sessionKey string) string

	// shownPrompts holds, per session, the cancel listeners of the prompts
	// shown for it that nobody has answered yet (RegisterPromptCancelListener),
	// so a backend that closes, or a spawn whose run ends, takes them down
	// (ClearSessionPrompts, #2684). Guarded by promptsMu.
	promptsMu    sync.Mutex
	shownPrompts map[string]map[string]func(reason string)

	// forkPrompts holds, per branch session key, the system prompt a backend
	// fork must launch with: its parent process's launch prompt. Set by
	// InheritParentPrompt, consumed once by getOrCreate. Guarded by mu.
	forkPrompts map[string]string

	// convModels caches the conversation models this process read or wrote
	// (conversation_model.go, #3508); nil = known to have none. Guarded by
	// convModelMu, which is taken inside m.mu, never around it.
	convModelMu sync.Mutex
	convModels  map[string]*conversationModel
	// modeler answers questions about model names (modelNameCovers): a
	// backend instance that is never started.
	modelerOnce sync.Once
	modeler     delegator.ConversationModeler

	// Redeliver re-sends, as a fresh turn on sessionKey, an input a backend
	// never consumed (#2050). The gateway wires it to its deliver-to-chat path
	// with WithRedelivery on the context. Nil = inputs stay persisted and are
	// retried by the next RestoreUndelivered.
	Redeliver func(sessionKey string, r Redelivery)

	// InputConsumed reports that a backend consumed an input carrying refs
	// (delegator.DeliveryTracker) — the app turns it into ✓✓ on the user's
	// bubble. Nil = not reported.
	InputConsumed func(sessionKey string, refs []delegator.InputRef)

	// deliveryMu serialises read-modify-write of the persisted undelivered
	// sets (delivery_store.go).
	deliveryMu sync.Mutex

	// BgKilledNotify starts a system turn on sessionKey with text: the notice
	// naming the background commands a restart killed there (#3347,
	// bg_commands_store.go). The gateway wires it to its deliver-to-chat
	// path. Nil = the records are kept for the next start.
	BgKilledNotify func(sessionKey, text string)

	// bgMu serialises read-modify-write of the persisted background-command
	// records; bgFrozen stops their mirroring once a shutdown closes the
	// backends (bg_commands_store.go).
	bgMu     sync.Mutex
	bgFrozen atomic.Bool

	// IdleTimeout is how long a backend can be idle before being closed.
	// Zero uses DefaultIdleTimeout.
	IdleTimeout time.Duration

	// PromptTTL is how long an unanswered prompt lives before the gateway's
	// hourly sweep expires it (cmd/foci-gw effectivePromptTTL: min([permissions]
	// prompt_ttl, the global idle timeout)). A spawn's backend whose turn waits
	// on a prompt (and runs no background work: quietPromptClose) is closed
	// quietly just before that (promptReapAfter), so the expiry never denies
	// the prompt and resumes the turn (#3149, Dick
	// 2026-11-17: "kill the process just before the ask expires"). Zero uses
	// DefaultIdleTimeout, the TTL with no config.
	PromptTTL time.Duration

	// promptReaped holds, per backend (delegator.Delegator) the idle reaper
	// closed under a turn that waited on an unanswered prompt, how long that
	// prompt had waited. The turn's OnTurnComplete takes it
	// (takePromptReaped) and ends the turn with delegator.PromptReaped, so no
	// consumer reports it as a turn elsewhere (#3149). Its own lock (a
	// sync.Map), never m.mu: OnTurnComplete runs inside the backend's close.
	promptReaped sync.Map

	// LiveSessions is the gateway's shared live-session limiter (#2280),
	// holding the gateway cap ([sessions] max_live_sessions). Nil = a private
	// limiter with no gateway cap (limiter()).
	LiveSessions *LiveSessionLimiter
	limiterOnce  sync.Once

	// MaxLiveSessions is this agent's live-backend cap
	// ([[agents]].sessions.max_live_sessions); 0 = no agent cap.
	MaxLiveSessions int

	// SessionBusy reports agent-level work on a session that makes its backend
	// not evictable (#2280): a turn in flight (Agent.IsTurnInFlight) or a
	// compaction (Agent.IsCompacting). Nil = none known.
	SessionBusy func(sessionKey string) bool

	// DeferredBouncePoll is how often a deferred post-compaction reload bounce
	// re-checks whether the session's background work has finished (#1539).
	// Zero uses defaultDeferredBouncePoll.
	DeferredBouncePoll time.Duration

	// SessionIndex persists CC session UUIDs for resume-after-restart.
	// Nil disables persistence (resume IDs lost on restart).
	SessionIndex *session.SessionIndex

	// AgentID is used as the key prefix for state.db persistence.
	AgentID string

	// reaperStop cancels the idle reaper goroutine.
	reaperStop context.CancelFunc

	// noNewBackends refuses every backend creation and respawn once the agent
	// is draining for shutdown (#2059): a backend spawned then is killed
	// moments later. Set ONLY by refuseNewBackends (Agent.BeginShutdown), never
	// by Close: Close is also "the gateway closed its backends", after which
	// the next message must respawn one (L2 BackendKilledMidTurnByGateway).
	// Shutdown calls BeginShutdown before Close, so the latch is already set
	// there. Guarded by mu.
	noNewBackends bool

	// shuttingDown mirrors noNewBackends for the live-session wait, which
	// must not take m.mu (#2280: no lock order with the limiter).
	shuttingDown atomic.Bool

	// createGroup serializes backend creation per session key so concurrent
	// Get callers for the same key spawn exactly one CC instead of racing to
	// create (and orphan) duplicates. (P2-3.)
	createGroup singleflight.Group
}

// logger returns a component logger scoped to this manager's agent, producing
// a component of the form "delegated:<agentID>" (e.g. "delegated:clutch") so
// every delegated log line names the agent it belongs to.
func (m *DelegatedManager) logger() *log.ComponentLogger {
	return log.NewComponentLogger("delegated:" + m.AgentID)
}

// managedBackend wraps a Backend with idle tracking and resume state.
type managedBackend struct {
	be         delegator.Delegator
	bridge     *tools.ExecBridge // exec bridge for shell functions; nil if not configured
	lastActive time.Time
	sessionKey string // full session key from last message (for reply routing)

	// systemPromptHash fingerprints the system prompt this CC session was
	// launched with (SystemHash of the effective StartOptions.SystemPrompt).
	// Set once at creation; immutable for the backend's lifetime. Lets a later
	// compaction skip the reload-bounce when the on-disk prompt is unchanged.
	systemPromptHash string

	// systemPrompt is the launch prompt itself, kept so a backend fork of this
	// session can launch with the exact same prompt (InheritParentPrompt).
	systemPrompt string

	// modelName is the model name the process was last put on: its launch
	// name, or a later /model. Guarded by the manager's mu.
	modelName string

	// leaveModel is set when a compaction could not move the process to the
	// model its name means now (#3508): it restarts for that as soon as it is
	// idle, and what it runs on until then is not recorded.
	leaveModel atomic.Bool

	// droppedBy is the backend instance a reset closed: the session ID it
	// still reports while it closes is not saved (#3513), or the next launch
	// would resume the dropped conversation. An instance, not a flag, because
	// a launch that is retried puts a new one in the same managedBackend.
	// Guarded by the manager's mu.
	droppedBy delegator.Delegator

	// Permission prompt gating. When a permission prompt is outstanding,
	// incoming messages and injections must wait — the backend cannot
	// process new input until the prompt is resolved.
	// See WaitForPermission / SetPermissionPending.
	permMu      sync.Mutex
	permPending bool
	permSince   time.Time  // when permPending last went true (#3149); zero when clear
	permCond    *sync.Cond // lazy-init on first WaitForPermission

	// dropUndelivered is set by ResetSession before it closes the backend:
	// the inputs the process never consumed are dropped, not redelivered
	// (#2050 — "/reset" means stop).
	dropUndelivered atomic.Bool

	// bounceDeferred is set once a post-compaction reload bounce has been
	// deferred behind background work, so a second compaction meanwhile does
	// not start a second waiter (#1539).
	bounceDeferred atomic.Bool

	// typingSuppressed drops the backend's typing calls (true and false)
	// while the session's current turn is one no human started: keepalive,
	// reflection, wake, cron, foci send (#2320). Set by the agent before it
	// dispatches each turn (SetTypingAllowed); the zero value keeps typing on.
	typingSuppressed atomic.Bool

	// place is the backend's place in the live-session caps (#2280), taken
	// when its creation starts and released exactly once when it leaves the
	// map. creating is true until getOrCreate returns: a backend mid-creation
	// is never evicted.
	place    *livePlace
	creating atomic.Bool

	// protectedTurn is true while the session's current turn is a protected
	// system turn: one no human started (the #2320 definition,
	// typingAllowedFor false) that is not a work turn (#3120, isWorkTurn:
	// a spawn result, inter-session reply, remind wake or compaction wake).
	// Keepalive, reflection, cron, webhooks and notifications are protected.
	// Set by the agent just before it begins each turn and cleared when a
	// protected turn completes (SetProtectedTurn). User input never folds
	// into such a turn (#2591).
	protectedTurn atomic.Bool
}

// getManaged looks up the managed backend for a session key under the lock.
func (m *DelegatedManager) getManaged(sessionKey string) (*managedBackend, bool) {
	m.mu.Lock()
	mb, ok := m.backends[sessionKey]
	m.mu.Unlock()
	return mb, ok
}

// BackendSupports reports whether the agent's delegated backend declares
// capability c. Always false for an API agent, which has no backend Spec:
// callers decide what the API loop supports themselves.
func (a *Agent) BackendSupports(c delegator.Capability) bool {
	return a.delegatedSpec().Supports(c)
}

// BackendPermissionModes returns only the choices this backend explicitly
// declares. An API agent or backend without mode control has no /mode command.
func (a *Agent) BackendPermissionModes() []delegator.PermissionMode {
	if !a.BackendSupports(delegator.CapControlPermissionMode) {
		return nil
	}
	return a.delegatedSpec().PermissionModes
}

// IsDelegated reports whether the agent runs on a delegated backend.
func (a *Agent) IsDelegated() bool { return a.DelegatedManager != nil }

// ThinksAfterToolResult reports whether the agent's backend reasons, unseen,
// between a tool result and its next output (Spec.ThinksAfterToolResult,
// #3118). False for an API agent.
func (a *Agent) ThinksAfterToolResult() bool {
	return a.delegatedSpec().ThinksAfterToolResult
}

// delegatedSpec is the agent's backend Spec; the zero Spec (supports nothing)
// for an API agent.
func (a *Agent) delegatedSpec() delegator.Spec {
	if a.DelegatedManager == nil {
		return delegator.Spec{}
	}
	return a.DelegatedManager.Spec
}

// resumeRetention is how long the backend keeps an idle transcript before
// deleting it itself (Spec.ResumeRetention). Zero = unknown, and the
// resume-missed notice never guesses at retention.
func (m *DelegatedManager) resumeRetention(sessionKey string) time.Duration {
	if m.Spec.ResumeRetention == nil {
		return 0
	}
	env, err := m.LaunchEnv(sessionKey)
	if err != nil {
		return 0
	}
	return m.Spec.ResumeRetention(env)
}

// LaunchEnv is the launch env of sessionKey's backend before the per-launch
// additions (the session key, the exec bridge): the agent's
// backend_config.env with the part of the session's account on top. The
// Spec's functions that read a session's files without a backend instance
// (ResumeRetention, TranscriptChecker) and a usage read (UsageTarget) take it.
// An error is a session whose account cannot be read (account.Pool.Resolve):
// its files are in a folder foci cannot name now.
func (m *DelegatedManager) LaunchEnv(sessionKey string) (map[string]string, error) {
	acct, err := m.Accounts.Resolve(sessionKey)
	if err != nil {
		return nil, fmt.Errorf("account of session %s: %w", sessionKey, err)
	}
	return acct.LaunchEnv(m.StartOpts.Env), nil
}

// NewBackendFor creates a fresh Backend instance on acct (does not start
// it): the instance reads acct's files and its process runs on acct's login
// (delegator.AccountAcceptor), and what it reports about its login reaches
// acct (BindAccount).
func (m *DelegatedManager) NewBackendFor(acct *account.Account) (delegator.Delegator, error) {
	be, err := m.NewBackend()
	if err != nil {
		return nil, err
	}
	if aa, ok := delegator.As[delegator.AccountAcceptor](be); ok {
		aa.SetAccount(acct.Spec())
	}
	if m.BindAccount != nil {
		m.BindAccount(be, acct)
	}
	return be, nil
}

// newSessionBackend is NewBackendFor the account sessionKey is on. It fails
// when that account cannot be read: an instance on a guessed account would
// look for the session's files in another account's folder.
func (m *DelegatedManager) newSessionBackend(sessionKey string) (delegator.Delegator, error) {
	acct, err := m.Accounts.Resolve(sessionKey)
	if err != nil {
		return nil, fmt.Errorf("account of session %s: %w", sessionKey, err)
	}
	return m.NewBackendFor(acct)
}

// AccountLeft is account.Pool.OnLeft: sessionKey was stored on account was,
// which the agent no longer lists, and is now on now. Its backend session is
// in was's folder, out of reach, so the session starts fresh on now (its
// resume id is dropped before the launch reads it), and a top-level session's
// chat is told once (#3186). A child's chat is its root's.
func (m *DelegatedManager) AccountLeft(sessionKey, was string, now *account.Account) {
	m.clearResumeID(sessionKey)
	if sk, err := session.ParseSessionKey(sessionKey); err == nil && !sk.IsRoot() {
		return
	}
	if m.SystemNoticeFunc != nil {
		m.SystemNoticeFunc(sessionKey, AccountLeftNotice(was, now))
	}
}

// AccountLeftNotice is the chat notice of AccountLeft.
func AccountLeftNotice(was string, now *account.Account) string {
	text := "⚠️ This chat was on the account " + was + ", which this agent no longer has, so its earlier context is out of reach. It starts fresh"
	if name := now.Name(); name != "" {
		return text + " on the account " + name + "."
	}
	return text + "."
}

// Supports reports whether the agent's backend declares capability c.
func (m *DelegatedManager) Supports(c delegator.Capability) bool {
	return m.Spec.Supports(c)
}

// CacheTTL returns the backend's prompt-cache TTL (Spec.CacheTTL) while the
// session has a running backend, else 0. Non-creating.
func (m *DelegatedManager) CacheTTL(sessionKey string) time.Duration {
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		return 0
	}
	return m.Spec.CacheTTL
}

// StaticCacheTTL returns the backend type's prompt-cache TTL (Spec.CacheTTL)
// without needing a running session; 0 if the backend doesn't know its TTL.
// Used at startup (before any session is live) to validate the keepalive
// interval.
func (m *DelegatedManager) StaticCacheTTL() time.Duration {
	return m.Spec.CacheTTL
}

// BackendAwaitingAutonomousRun reports whether the (already-running) backend for
// sessionKey is holding across background work — a pending subagent/Bash, a live
// autonomous run, or the post-run grace (spec §4). Non-creating: an idle session
// with no live backend, or a backend that doesn't implement AutonomousRunAwaiter
// (opencode, codex), reports false. The inbox uses it to gate system injects.
func (m *DelegatedManager) BackendAwaitingAutonomousRun(sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		return false
	}
	aw, ok := delegator.As[delegator.AutonomousRunAwaiter](mb.be)
	return ok && aw.AwaitingAutonomousRun()
}

// BackendTurnInFlight reports whether the (already-running) backend for
// sessionKey has a turn in flight — including an adopted autonomous run, which
// sets the backend's turnActive but NOT the inbox's own turnActive (that flag is
// private to the worker's dispatch loop). Non-creating: an idle session with no
// live backend reports false. The inbox uses it so a follow-up arriving during
// an autonomous run is recognised as mid-turn and steers rather than being
// dispatched as a fresh, router-clobbering turn (#1274).
func (m *DelegatedManager) BackendTurnInFlight(sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		return false
	}
	return mb.be.IsTurnInFlight()
}

// BackendLiveModel returns the model the session's ALREADY-RUNNING backend
// last learned from its own process (delegator.LiveModelReporter) — the
// resolved, provider-qualified id, available before the first turn completes.
// Non-creating: "" when there is no managed backend for the key, it is not
// running, or it lacks the interface. Never starts, creates or resumes a
// backend (whoami calls this; a read must not spawn a process).
func (m *DelegatedManager) BackendLiveModel(sessionKey string) string {
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.be.IsRunning() {
		return ""
	}
	lr, ok := delegator.As[delegator.LiveModelReporter](mb.be)
	if !ok {
		return ""
	}
	return lr.LiveModel()
}

// IsLiveBackend reports whether be is still sessionKey's mapped, running
// backend. Non-creating. False once the backend has been reset or closed
// (ResetSession unmaps it before the slow Close), or replaced by another
// instance: post-turn work that belongs to the turn's own backend checks this
// so it never acts on (or relaunches) a session that is gone (#2705).
func (m *DelegatedManager) IsLiveBackend(sessionKey string, be delegator.Delegator) bool {
	if be == nil {
		return false
	}
	mb, ok := m.getManaged(sessionKey)
	return ok && mb.be == be && mb.be.IsRunning()
}

// RunningSubagents returns what the session's live backend has running in the
// background: Agent-tool subagents and background shell commands (#2127).
// Non-creating; nil when there is no backend or it does not track them.
func (m *DelegatedManager) RunningSubagents(sessionKey string) []delegator.RunningSubagent {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return nil
	}
	r, ok := delegator.As[delegator.SubagentReporter](mb.be)
	if !ok {
		return nil
	}
	return r.RunningSubagents()
}

// clearPermission unblocks any WaitForPermission waiters on this backend.
func (mb *managedBackend) clearPermission() {
	mb.permMu.Lock()
	mb.permPending = false
	mb.permSince = time.Time{}
	if mb.permCond != nil {
		mb.permCond.Broadcast()
	}
	mb.permMu.Unlock()
}

// Get returns the Backend for the given session key, creating and starting
// one if it doesn't exist yet. Each session key gets its own backend. A
// creation through Get is a system creation (#2280): with a live-session cap
// full and nothing idle to evict, it goes ahead over the cap.
func (m *DelegatedManager) Get(ctx context.Context, sessionKey string) (delegator.Delegator, error) {
	return m.get(ctx, sessionKey, false)
}

// GetForUserTurn is Get for the backend a user turn needs
// (DelegatedTransport.RunInference, interactive triggers only). With a
// live-session cap full and nothing idle to evict, its creation waits for a
// place, sending the session one queued notice (#2280).
func (m *DelegatedManager) GetForUserTurn(ctx context.Context, sessionKey string) (delegator.Delegator, error) {
	return m.get(ctx, sessionKey, true)
}

func (m *DelegatedManager) get(ctx context.Context, sessionKey string, user bool) (delegator.Delegator, error) {
	// Fast path: an existing, running backend needs no creation, so don't
	// serialize it through the singleflight group.
	m.mu.Lock()
	if mb, ok := m.backends[sessionKey]; ok && mb.be.IsRunning() {
		mb.lastActive = time.Now()
		mb.sessionKey = sessionKey
		m.mu.Unlock()
		return mb.be, nil
	}
	m.mu.Unlock()

	// Slow path: create (or replace a dead) backend. singleflight ensures that
	// concurrent callers for the same key run getOrCreate once and share the
	// result, so exactly one CC is spawned. (P2-3.)
	v, err, _ := m.createGroup.Do(sessionKey, func() (interface{}, error) {
		return m.getOrCreate(ctx, sessionKey, user)
	})
	if err != nil {
		return nil, err
	}
	return v.(delegator.Delegator), nil
}

// getOrCreate looks up or creates the backend for sessionKey. It is always
// invoked through createGroup.Do, so per-key creation is serialized. user
// marks the creation a user turn needs (GetForUserTurn).
func (m *DelegatedManager) getOrCreate(ctx context.Context, sessionKey string, user bool) (_ delegator.Delegator, retErr error) {
	// The session's account is fixed before its resume id is read: a session
	// stored on an account the agent no longer has drops its resume id here
	// (AccountLeft), and every instance below runs on this account.
	acct, err := m.Accounts.Resolve(sessionKey)
	if err != nil {
		return nil, fmt.Errorf("create delegated backend for %s: account: %w", sessionKey, err)
	}
	m.mu.Lock()
	// dead is the corpse to clean up after the lock is released. Holding
	// m.mu across be.Close() risks deadlocking the entire agent if the
	// subprocess can't shut down promptly (observed 2026-05-06: a /reset
	// caught CC mid-rearm, CC died with exit 1, the waiter goroutine
	// stalled, Close blocked forever, m.mu was held forever, and every
	// subsequent inbound message silently stalled). Both the resume-ID
	// save and the map delete happen under the lock so a concurrent caller
	// observes a consistent state — only the slow IO is moved out.
	var dead *managedBackend
	if mb, ok := m.backends[sessionKey]; ok {
		if mb.be.IsRunning() {
			mb.lastActive = time.Now()
			mb.sessionKey = sessionKey
			m.mu.Unlock()
			return mb.be, nil
		}
		// Backend subprocess is dead — clean up and fall through to respawn.
		// Save the resume ID so the new subprocess can resume the CC session.
		m.logger().Warnf("backend for %s is dead, respawning", sessionKey)
		m.saveResumeID(sessionKey, mb.be.SessionID())
		delete(m.backends, sessionKey)
		dead = mb
	}
	refuse := m.noNewBackends

	// Check for a saved session UUID to resume.
	resumeID := m.loadResumeID(sessionKey)
	m.mu.Unlock()

	// Close the dead backend AFTER releasing m.mu — Close has bounded
	// timeouts but can still take ~10s in the pathological case.
	if dead != nil {
		_ = dead.be.Close()
		if dead.bridge != nil {
			dead.bridge.Close()
		}
		// The dead backend's place is freed now; its respawn takes a new one.
		dead.place.release()
	}

	if refuse {
		m.logger().Infof("not creating backend for %s: shutting down", sessionKey)
		return nil, fmt.Errorf("create delegated backend for %s: %w", sessionKey, ErrShuttingDown)
	}

	// Take a place in the live-session caps before anything is started
	// (#2280): it counts from here until the backend leaves the map, and a
	// creation that fails gives it back.
	place, err := m.limiter().acquire(ctx, m, sessionKey, user)
	if err != nil {
		return nil, err
	}
	var mb *managedBackend
	defer func() {
		if retErr != nil {
			place.release()
		}
		if mb != nil {
			mb.creating.Store(false)
		}
	}()

	// Create and start a new Backend for this session, on its account.
	be, err := m.NewBackendFor(acct)
	if err != nil {
		return nil, fmt.Errorf("create delegated backend for %s: %w", sessionKey, err)
	}

	opts := m.StartOpts
	opts.Label = strings.ReplaceAll(sessionKey, "/", "-")
	opts.ResumeSessionID = resumeID
	opts.SessionKey = sessionKey
	opts.Ephemeral = m.isEphemeralSession(sessionKey)
	if opts.Ephemeral && !m.hasEphemeralSession(sessionKey) {
		return nil, fmt.Errorf("%w: %s", ErrEphemeralSessionLost, sessionKey)
	}
	opts.DepthLeaf = m.DepthLeaf != nil && m.DepthLeaf(sessionKey)
	judgeFork := m.isJudgeFork(sessionKey)
	if judgeFork && resumeID == "" {
		return nil, fmt.Errorf("%w: %s has no conversation to resume", errJudgeForkNotResumed, sessionKey)
	}
	opts.NoTools = judgeFork
	_, isBatch := m.batchSpecFor(sessionKey)
	// A depth leaf's composer has no suggestion chip, so it would pay for nothing.
	opts.PromptSuggestions = !opts.DepthLeaf && wantsPromptSuggestions(sessionKey, isBatch)

	// A batch session (RunBatch) launches with the caller's system prompt
	// (or the agent's own, for AgentPrompt), model, effort (a spawn's, #3317;
	// else the model's default) and workdir, with the batch's access; unattended (SkipPermissions)
	// unless it is a spawn whose asks go up to its spawner (#2684,
	// askSpawner). The per-session resolvers the
	// batch overrides are cleared so no backend re-resolves the agent's own
	// values over these (opencode's Start calls SystemPromptFunc itself). A
	// batch that names no model runs on the agent's own: foci never picks one.
	ownModelName := false // the model name was given for this very session
	if spec, ok := m.batchSpecFor(sessionKey); ok {
		if !spec.agentPrompt {
			opts.SystemPrompt = spec.systemPrompt
			opts.SystemPromptFunc = nil
		}
		if spec.model != "" {
			opts.Model = spec.model
			opts.ModelFunc = nil
			ownModelName = true
		}
		opts.Effort = spec.effort
		opts.EffortFunc = nil
		opts.SkipPermissions = !m.askSpawner(sessionKey, spec)
		if spec.spawn && opts.SkipPermissions {
			m.logger().Infof("spawn session %s runs unattended: %s", sessionKey, unattendedSpawnReason(sessionKey))
		}
		opts.BatchAccess = spec.access
		if spec.access == delegator.BatchAccessReadOnly {
			// A read-only batch (spawn explore, #2702) is decided by foci's
			// read-only set alone: no rule of the agent's own applies, and an
			// ask those rules do not settle is denied at once, never sent up
			// to the spawner (Dick 2026-11-01).
			reg, _ := opts.ExecRegistry.(*tools.Registry)
			opts.AutoApproveRules = tools.ReadOnlyBatchRules(reg)
			opts.SkipPermissions = true
		}
		if spec.workDir != "" {
			opts.WorkDir = spec.workDir
		}
	}

	// Rebuild the system prompt from disk at every session-start, so a fresh
	// session (reset, idle-respawn, emulated compaction) picks up character-
	// file edits instead of the prompt frozen at agent setup. Non-empty result
	// wins over the static SystemPrompt. See #828 / #706.
	//
	// A backend fork is the exception: it launches with its parent process's
	// launch prompt, byte for byte. The prompt cache is prefix-matched and the
	// whole copied history sits after the system prompt, so a fork given a
	// prompt rebuilt from disk shares no cache with its parent whenever any
	// prompt input changed since the parent launched — and a keepalive fork
	// then rewrites the whole conversation every hour instead of refreshing
	// the parent's entry (#2051).
	inherited, hasInherited := m.takeForkPrompt(sessionKey)
	if opts.SystemPromptFunc != nil {
		if hasInherited {
			opts.SystemPrompt = inherited
			opts.SystemPromptFunc = nil // no backend may re-resolve over it (opencode's Start would)
		} else if p := opts.SystemPromptFunc(sessionKey); p != "" {
			opts.SystemPrompt = p
		}
	}
	// Fingerprint the effective prompt this session launches with, so a later
	// compaction can skip the reload-bounce when nothing on disk changed.
	promptHash := log.SystemHash([]string{opts.SystemPrompt})
	// The cache watch names a dropped read after a prompt change as one (#2930).
	accounting.NoteCachePrompt(sessionKey, promptHash)
	// The prompt the backend actually launches with is the one worth tracing;
	// the next turn on this session records its hash (and the text, once).
	telemetry.RegisterSystemPrompt(sessionKey, opts.SystemPrompt, "launch")

	// Resolve the launch effort fresh for this session so a post-/effort
	// bounce relaunches at the latest level (apply_flag_settings is runtime-
	// only and resets on relaunch). Per-session, mirroring SystemPromptFunc. (#840)
	if opts.EffortFunc != nil {
		opts.Effort = opts.EffortFunc(sessionKey)
	}
	if opts.ModelFunc != nil {
		if m := opts.ModelFunc(sessionKey); m != "" {
			opts.Model = m
		}
	}
	// A conversation launches on the exact model it last ran on, not on what
	// its model name means today: the prompt cache is per model (#3508).
	modelName := opts.Model
	if exact := m.launchModel(sessionKey, modelName, resumeID != "", ownModelName); exact != "" {
		m.logger().Infof("session %s launches on %s, the model its conversation runs on (model name %q)", sessionKey, exact, modelName)
		opts.Model, opts.FallbackModel = exact, modelName
	}

	// Expose the session key to the backend's shell environment as
	// FOCI_SESSION_KEY, unconditionally (independent of exec-bridge success
	// below) — agents and approval paths like aisudo need it for
	// session-scoped correlation even if the bridge fails to start. Set here
	// (rather than only inside the bridge success branch) so it survives the
	// "no exec bridge" and "bridge creation failed" cases too.
	if sessionKey != "" {
		envCopy := make(map[string]string, len(opts.Env)+1)
		for k, v := range opts.Env {
			envCopy[k] = v
		}
		envCopy["FOCI_SESSION_KEY"] = sessionKey
		opts.Env = envCopy
	}

	// Create the exec bridge so shell functions (foci_todo, foci_send_to_chat, etc.)
	// are available in the backend's shell environment. The bridge is created here
	// (not in individual backends) so all backend types get it automatically. A
	// batch's bridge carries only the tools its BatchAccess allows
	// (tools.RegistryForAccess); an isolated batch gets no bridge at all. A
	// session that may not start a spawn under the spawn depth limit gets no
	// spawn tools (#3061): its depth is known by now, since the spawn that
	// runs on it registers before its first launch.
	var bridge *tools.ExecBridge
	agentReg, _ := opts.ExecRegistry.(*tools.Registry)
	if reg := tools.RegistryForAccess(agentReg, opts.BatchAccess, tools.SessionMaySpawn(sessionKey)); reg != nil {
		bridgeCtx := context.Background()
		if sessionKey != "" {
			bridgeCtx = tools.WithSessionKey(bridgeCtx, sessionKey)
		}
		var bridgeErr error
		if sessionKey != "" {
			bridge, bridgeErr = tools.NewSessionExecBridge(reg, bridgeCtx, sessionKey)
		} else {
			bridge, bridgeErr = tools.NewExecBridge(reg, bridgeCtx)
		}
		if bridgeErr != nil {
			m.logger().Warnf("exec bridge creation failed for %s (continuing without): %v", sessionKey, bridgeErr)
		} else {
			// Merge BASH_ENV/FOCI_SOCK into a copy of StartOpts.Env. The
			// pre-existing map carries any per-agent backend_config.env
			// entries (e.g. CCSTUB_* vars set by integration tests); a
			// plain assignment here used to clobber them. Copy first so
			// concurrent sessions don't end up mutating a shared map ref.
			merged := make(map[string]string, len(opts.Env)+2)
			for k, v := range opts.Env {
				merged[k] = v
			}
			merged["BASH_ENV"] = bridge.FuncsPath()
			merged["FOCI_SOCK"] = bridge.SockPath()
			opts.Env = merged
			m.logger().Infof("exec bridge started for %s: sock=%s funcs=%s", sessionKey, bridge.SockPath(), bridge.FuncsPath())
		}
	}

	// Create the managedBackend early so callbacks can reference it.
	mb = &managedBackend{
		be:               be,
		bridge:           bridge,
		lastActive:       time.Now(),
		sessionKey:       sessionKey,
		systemPromptHash: promptHash,
		systemPrompt:     opts.SystemPrompt,
		modelName:        modelName,
		place:            place,
	}
	mb.creating.Store(true)
	m.setBackendCallbacks(mb)

	// A launch that fails is tried again with less: first without the
	// remembered model (it may be retired; the history is kept), then without
	// the resume (a stale UUID; never for a judge fork, which is worth nothing
	// without its conversation, #3499). relaunch reports whether there was less
	// to try, and starts a new instance if so. staleResume: the process took the
	// resume id and died of it, so the id is forgotten with the resume.
	resumeFellBack := false // a requested resume ended up as a fresh session
	relaunch := func(why string, staleResume bool) (bool, error) {
		switch {
		case opts.FallbackModel != "":
			m.logger().Warnf("%s for %s on its remembered model %s — retrying on %q", why, sessionKey, opts.Model, opts.FallbackModel)
			opts.Model, opts.FallbackModel = opts.FallbackModel, ""
		case opts.ResumeSessionID != "" && !opts.Ephemeral && !judgeFork:
			m.logger().Warnf("%s for %s with --resume %s — retrying without resume", why, sessionKey, resumeID)
			opts.ResumeSessionID = ""
			resumeFellBack = true
			if staleResume {
				m.clearResumeID(sessionKey)
			}
		default:
			return false, nil
		}
		_ = mb.be.Close()
		newBe, err := m.NewBackendFor(acct)
		if err != nil {
			return true, fmt.Errorf("create delegated backend for %s (retry): %w", sessionKey, err)
		}
		mb.be = newBe
		m.setBackendCallbacks(mb)
		return true, newBe.Start(ctx, opts)
	}
	giveUp := func(err error) error {
		if bridge != nil {
			bridge.Close()
		}
		return err
	}

	for err := be.Start(ctx, opts); err != nil; {
		retried, rerr := relaunch(fmt.Sprintf("start failed (%v)", err), false)
		if !retried {
			if judgeFork {
				err = fmt.Errorf("%w (--resume %s): %w", errJudgeForkNotResumed, resumeID, err)
			}
			return nil, giveUp(fmt.Errorf("start delegated backend for %s: %w", sessionKey, err))
		}
		err = rerr
	}
	if resumeFellBack {
		// Fresh session started in place of the missing one — tell the user.
		m.notifyResumeMissed(sessionKey, resumeID)
	}

	m.mu.Lock()
	if m.noNewBackends {
		// Shutdown began while this one was starting: the shutdown Close
		// cannot see a backend that is not in the map yet, so it would
		// outlive the manager. Tear it down here instead.
		m.mu.Unlock()
		_ = mb.be.Close()
		if bridge != nil {
			bridge.Close()
		}
		return nil, fmt.Errorf("create delegated backend for %s: %w", sessionKey, ErrShuttingDown)
	}
	if m.backends == nil {
		m.backends = make(map[string]*managedBackend)
	}
	m.backends[sessionKey] = mb

	// Start the idle reaper on first delegated backend creation.
	if m.reaperStop == nil {
		ctx, cancel := context.WithCancel(context.Background())
		m.reaperStop = cancel
		go m.idleReaper(ctx)
	}
	m.mu.Unlock()

	// Wait for the coding agent to be ready to accept prompts.
	// Without this, early SendToPane hits a CC that's still loading.
	for {
		readyCtx, readyCancel := context.WithTimeout(ctx, backendReadyTimeout())
		err := mb.be.WaitReady(readyCtx)
		readyCancel()
		if err == nil {
			break
		}
		m.logger().Warnf("WaitReady for %s: %v", sessionKey, err)
		// If the process is already dead, the remembered model or a stale
		// --resume UUID may have made it exit silently: retry with less.
		if mb.be.IsRunning() {
			break
		}
		fellBackBefore := resumeFellBack
		retried, rerr := relaunch("backend died during init", true)
		if !retried {
			if judgeFork {
				m.mu.Lock()
				if m.backends[sessionKey] == mb {
					delete(m.backends, sessionKey)
				}
				m.mu.Unlock()
				_ = mb.be.Close()
				return nil, giveUp(fmt.Errorf("start delegated backend for %s: %w (--resume %s): backend died during init", sessionKey, errJudgeForkNotResumed, resumeID))
			}
			break
		}
		if rerr != nil {
			return nil, giveUp(fmt.Errorf("start delegated backend for %s (retry after init death): %w", sessionKey, rerr))
		}
		if resumeFellBack && !fellBackBefore {
			// Fresh session started in place of the missing one — tell the user.
			m.notifyResumeMissed(sessionKey, resumeID)
		}
		m.mu.Lock()
		m.backends[sessionKey] = mb
		m.mu.Unlock()
	}

	// Log a genuine resume only once we know neither retry path fell back.
	if resumeID != "" && !resumeFellBack {
		m.logger().Infof("resumed session %s for %s", resumeID, sessionKey)
	}
	m.inheritSpawnerMode(ctx, sessionKey, mb.be)

	return mb.be, nil
}

// notifyResumeMissed alerts the user, out of band via their platform chat, that
// a requested session could not be resumed and a fresh session was started in
// its place. The delegated backends converge here: opencode fails Start on a
// 404, ccstream exits non-zero on a stale --resume — both routed
// through the retry-without-resume path above. Safe with a nil SystemNoticeFunc.
func (m *DelegatedManager) notifyResumeMissed(sessionKey, resumeID string) {
	if m.SystemNoticeFunc == nil {
		return
	}
	var lastUse time.Time
	known := false
	if m.LastUseFunc != nil {
		lastUse, known = m.LastUseFunc(sessionKey)
	}
	m.SystemNoticeFunc(sessionKey, resumeMissedNotice(resumeID, lastUse, known, m.resumeRetention(sessionKey), time.Now()))
}

// resumeMissedNotice words the fallback: "maybe retention" only when the
// session's last use is known AND older than the backend's retention period
// (a dormant chat session crossing CC's 30-day cleanup is the common case,
// fabulo 2026-09-09); otherwise a plain not-found, since a transcript can go
// missing for other reasons and the notice must not invent one.
func resumeMissedNotice(resumeID string, lastUse time.Time, known bool, retention time.Duration, now time.Time) string {
	const tail = " Starting fresh; earlier context won't carry over."
	if known && retention > 0 && now.Sub(lastUse) > retention {
		days := int(retention.Hours() / 24)
		return fmt.Sprintf("⚠️ Transcript for your previous session (`%s`) not found — last used %s, "+
			"more than %d days ago, so it may have been deleted by the backend's retention.%s",
			resumeID, lastUse.Format("2006-01-02"), days, tail)
	}
	return "⚠️ Transcript for your previous session (`" + resumeID + "`) not found." + tail
}

// StopSession interrupts the current agent turn. The mechanism is
// backend-specific (tmux: Escape×2 + Ctrl-C; stream: interrupt message).
// Returns an error if no backend exists for the session.
func (m *DelegatedManager) StopSession(ctx context.Context, sessionKey string) error {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	return mb.be.Interrupt(ctx)
}

// ErrStopSubagentsUnsupported is returned by StopSubagents when the session's
// backend cannot stop a subagent on its own.
var ErrStopSubagentsUnsupported = errors.New("this backend cannot stop subagents on their own")

// ErrStopCommandsUnsupported is returned by StopCommands when the session's
// backend cannot stop a shell command on its own.
var ErrStopCommandsUnsupported = errors.New("this backend cannot stop shell commands on their own")

// StopSubagents stops every running Agent-tool subagent of the session without
// touching the agent's own turn or its shell commands (#2138, #2140),
// returning how many stop requests were sent. Backends without the capability
// return ErrStopSubagentsUnsupported.
func (m *DelegatedManager) StopSubagents(ctx context.Context, sessionKey string) (int, error) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return 0, fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	stopper, ok := delegator.As[delegator.SubagentStopper](mb.be)
	if !ok {
		return 0, ErrStopSubagentsUnsupported
	}
	return stopper.StopSubagents(ctx)
}

// StopCommands stops the agent's own running shell commands, foreground and
// background, without ending its turn or touching its subagents (#2140),
// returning how many stop requests were sent. Backends without the capability
// return ErrStopCommandsUnsupported.
func (m *DelegatedManager) StopCommands(ctx context.Context, sessionKey string) (int, error) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return 0, fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	stopper, ok := delegator.As[delegator.CommandStopper](mb.be)
	if !ok {
		return 0, ErrStopCommandsUnsupported
	}
	return stopper.StopCommands(ctx)
}

// ErrStopTaskUnsupported is returned by StopTask and StopForegroundCommands
// when the session's backend cannot stop a single task on its own.
var ErrStopTaskUnsupported = errors.New("this backend cannot stop a single task on its own")

// StopTask stops one running subagent or command of the session by its
// running-list id (#2901). It reports false when no stop could be sent.
func (m *DelegatedManager) StopTask(ctx context.Context, sessionKey, id string) (bool, error) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return false, fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	stopper, ok := delegator.As[delegator.TaskStopper](mb.be)
	if !ok {
		return false, ErrStopTaskUnsupported
	}
	return stopper.StopTask(ctx, id)
}

// StopForegroundCommands stops the agent's own foreground shell commands only
// (#2901), returning how many stop requests were sent.
func (m *DelegatedManager) StopForegroundCommands(ctx context.Context, sessionKey string) (int, error) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return 0, fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	stopper, ok := delegator.As[delegator.TaskStopper](mb.be)
	if !ok {
		return 0, ErrStopTaskUnsupported
	}
	return stopper.StopForegroundCommands(ctx)
}

// RegisterPromptCancelListener appends a listener fired when the prompt with
// requestID is cancelled by a non-user path (e.g. CC's control_cancel_request
// after a follow-up message aborted the in-flight tool). The listener does
// NOT fire on normal user responses. Used by the platform layer to clean up
// per-prompt UI (e.g. disable the inline keyboard) so the user can't click
// an already-resolved button. No-op if no managed backend exists for
// sessionKey, or if the backend doesn't track outstanding prompts.
//
// The listener is also kept until the prompt is answered (ForgetPrompt) or
// cancelled, so ClearSessionPrompts can fire it when the session's backend
// closes or its spawn ends (#2684).
func (m *DelegatedManager) RegisterPromptCancelListener(sessionKey, requestID string, fn func(reason string)) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return
	}
	m.promptsMu.Lock()
	if m.shownPrompts == nil {
		m.shownPrompts = make(map[string]map[string]func(string))
	}
	if m.shownPrompts[sessionKey] == nil {
		m.shownPrompts[sessionKey] = make(map[string]func(string))
	}
	m.shownPrompts[sessionKey][requestID] = fn
	m.promptsMu.Unlock()
	mb.be.RegisterPromptCancelListener(requestID, func(reason string) {
		m.ForgetPrompt(sessionKey, requestID)
		fn(reason)
	})
}

// PromptEndedReason is the reason ClearSessionPrompts fires a prompt's cancel
// listener with: the session that asked has ended (its backend closed, or its
// spawn's run ended), so nothing can answer the prompt any more.
const PromptEndedReason = "the session that asked has ended"

// ForgetPrompt drops a prompt from the ones ClearSessionPrompts would take
// down: it was answered.
func (m *DelegatedManager) ForgetPrompt(sessionKey, requestID string) {
	m.promptsMu.Lock()
	defer m.promptsMu.Unlock()
	if ps := m.shownPrompts[sessionKey]; ps != nil {
		delete(ps, requestID)
		if len(ps) == 0 {
			delete(m.shownPrompts, sessionKey)
		}
	}
}

// ClearSessionPrompts takes down every prompt still shown for sessionKey that
// nobody answered, by firing its cancel listener with PromptEndedReason
// (#2684: a spawn that ends while its request waits clears it from the
// spawner's chat). It returns how many it took down.
func (m *DelegatedManager) ClearSessionPrompts(sessionKey string) int {
	if m == nil {
		return 0
	}
	m.promptsMu.Lock()
	ps := m.shownPrompts[sessionKey]
	delete(m.shownPrompts, sessionKey)
	m.promptsMu.Unlock()
	for reqID, fn := range ps {
		m.logger().Infof("prompt %s of session %s taken down: %s", reqID, sessionKey, PromptEndedReason)
		fn(PromptEndedReason)
	}
	return len(ps)
}

// SetTypingAllowed records whether the session's current turn may drive the
// typing indicator (#2320). The agent calls it before every dispatch to the
// backend: false for a turn no human started, true for user input, including
// input folded into a running turn (never a system turn, #2591). Until the next call, every typing
// call the backend makes for this session follows it, so the background tail
// of a suppressed turn stays silent too. Returns the previous setting, so a
// caller whose dispatch is refused can restore it. No-op (returning true) for
// an unknown session or a nil manager.
func (m *DelegatedManager) SetTypingAllowed(sessionKey string, allowed bool) (prev bool) {
	if m == nil {
		return true
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return true
	}
	prev = !mb.typingSuppressed.Swap(!allowed)
	if prev != allowed {
		m.logger().Debugf("typing allowed=%v for %s", allowed, sessionKey)
	}
	return prev
}

// SetProtectedTurn records whether the session's current turn is a protected
// system turn (#2591, #3120): one no human started that is not a work turn
// (isWorkTurn). The agent calls it just before every begin and clears it when
// a protected turn completes. Returns the previous setting, so a
// caller whose begin is refused can restore it. No-op (returning false) for an
// unknown session or a nil manager.
func (m *DelegatedManager) SetProtectedTurn(sessionKey string, system bool) (prev bool) {
	if m == nil {
		return false
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return false
	}
	return mb.protectedTurn.Swap(system)
}

// ProtectedTurnInFlight reports whether the session's already-running backend
// has a protected system turn in flight (#2591): keepalive, reflection, cron
// and the other system turns that are not work turns. Dick's ruling
// (2026-10-31): user input that arrives then must not fold into that turn; it
// waits for the turn to end and runs as its own turn. A running user turn, a
// work turn (#3120, Dick 2026-11-14 Q57: a spawn result, inter-session reply,
// remind wake or compaction wake), or a backend run foci did not begin (an
// adopted autonomous run) reports false, so input still folds into it.
// Non-creating, like BackendTurnInFlight.
func (m *DelegatedManager) ProtectedTurnInFlight(sessionKey string) bool {
	if m == nil {
		return false
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok || !mb.protectedTurn.Load() || !mb.be.IsRunning() {
		return false
	}
	return mb.be.IsTurnInFlight()
}

// TypingStage records which step of a TypingFunc call is running, so the
// bounded wrapper in setBackendCallbacks can name the step that stalled.
// Safe for concurrent use; a nil *TypingStage ignores Set.
type TypingStage struct {
	p atomic.Pointer[string]
}

// Set records that the call has entered stage.
func (s *TypingStage) Set(stage string) {
	if s != nil {
		s.p.Store(&stage)
	}
}

// String returns the last stage set, or "" if none.
func (s *TypingStage) String() string {
	if s == nil {
		return ""
	}
	if p := s.p.Load(); p != nil {
		return *p
	}
	return ""
}

// SetPermissionPending marks a session as having an outstanding permission
// prompt (pending=true) or clears it (pending=false). When pending, all
// calls to WaitForPermission block until cleared.
func (m *DelegatedManager) SetPermissionPending(sessionKey string, pending bool) {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return
	}
	if pending {
		mb.permMu.Lock()
		if !mb.permPending {
			mb.permSince = time.Now()
		}
		mb.permPending = true
		mb.permMu.Unlock()
		m.logger().Debugf("permission pending for %s", sessionKey)
	} else {
		mb.clearPermission()
		m.logger().Debugf("permission cleared for %s", sessionKey)
	}
}

// WaitForPermission blocks until no permission prompt is outstanding for
// the session. Returns immediately if no prompt is pending. Returns
// ctx.Err() if the context is cancelled (e.g. /stop).
func (m *DelegatedManager) WaitForPermission(ctx context.Context, sessionKey string) error {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return nil
	}

	mb.permMu.Lock()
	if !mb.permPending {
		mb.permMu.Unlock()
		return nil
	}

	// Lazy-init the condition variable.
	if mb.permCond == nil {
		mb.permCond = sync.NewCond(&mb.permMu)
	}

	m.logger().Infof("waiting for permission to clear on %s", sessionKey)

	// Wait with context cancellation support. sync.Cond doesn't natively
	// support context, so we use a goroutine to broadcast on cancel.
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			// Hold permMu around the broadcast: otherwise it can land between
			// the waiter's predicate check and its Wait() call, and the wakeup
			// is lost — the waiter then blocks until the next clearPermission
			// broadcast, which on a cancelled turn may never come.
			mb.permMu.Lock()
			mb.permCond.Broadcast() // wake up the waiter
			mb.permMu.Unlock()
		case <-done:
		}
	}()

	for mb.permPending {
		if ctx.Err() != nil {
			mb.permMu.Unlock()
			close(done)
			return ctx.Err()
		}
		mb.permCond.Wait()
	}
	mb.permMu.Unlock()
	close(done)

	// Closing a backend clears its prompt too (Close, the idle reaper,
	// closeRemoved), and that is not an answer: the backend the waiter would
	// write to is gone (#3231). Every closer takes the backend out of the map
	// before the waiter can see the cleared prompt, so the map tells them
	// apart.
	if cur, live := m.getManaged(sessionKey); !live || cur != mb {
		m.logger().Infof("permission wait on %s ended: its backend was closed", sessionKey)
		return fmt.Errorf("permission wait on %s: %w", sessionKey, delegator.ErrBackendClosed)
	}
	m.logger().Infof("permission cleared on %s, proceeding", sessionKey)
	return nil
}

// IsPermissionPending returns whether a permission prompt is outstanding.
func (m *DelegatedManager) IsPermissionPending(sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return false
	}
	mb.permMu.Lock()
	defer mb.permMu.Unlock()
	return mb.permPending
}

// SessionFilePath returns the coding agent's session JSONL path for the
// given session key. Empty if the backend hasn't discovered its session yet.
func (m *DelegatedManager) SessionFilePath(sessionKey string) string {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return ""
	}
	return mb.be.SessionFilePath()
}

// WaitForTurn blocks until the delegated backend for the given session key
// reports turn completion. Returns an error if no backend exists.
// Respects context cancellation/deadline.
func (m *DelegatedManager) WaitForTurn(ctx context.Context, sessionKey string) error {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return fmt.Errorf("no delegated backend for session %s", sessionKey)
	}
	return mb.be.WaitForTurn(ctx)
}

// ResetSession closes the delegated backend for a specific session key WITHOUT saving
// the resume ID, so the next Get() creates a completely fresh CC session.
//
// The map mutation is performed under m.mu, but the (potentially slow)
// be.Close() runs after the lock is released. Holding m.mu across Close
// risked freezing every other agent operation if the backend was unable
// to shut down promptly — a single stuck CC subprocess could deadlock
// inbound message handling for the entire agent (observed 2026-05-06).
// Close itself has bounded timeouts (see ccstream Close), so even in the
// pathological case this method returns within ~10s.
func (m *DelegatedManager) ResetSession(sessionKey string) {
	// A worker may still be a live fork with no child facade yet.
	if _, managed := m.getManaged(sessionKey); !managed {
		if id, ok := m.ephemeralID(sessionKey); ok {
			if id != "" {
				_ = m.CleanupBackendSession(context.Background(), sessionKey, id)
			}
			m.clearResumeID(sessionKey)
		}
	}
	if mb, ok := m.getManaged(sessionKey); ok {
		mb.dropUndelivered.Store(true)
	}
	if m.closeManaged(sessionKey, true) {
		m.logger().Infof("reset session %s (closed, resume ID cleared)", sessionKey)
	}
	// Inputs the old session never consumed die with it — including ones
	// already handed back and queued for redelivery, which check the
	// persisted set before writing (#2050).
	m.clearUndelivered(sessionKey)
}

// BounceSession closes the backend for sessionKey but KEEPS its saved resume
// ID, so the next message respawns CC with --resume <same session> — picking up
// the same (now compacted) conversation while rebuilding the system prompt from
// disk via StartOptions.SystemPromptFunc. Used after a delegated compaction so
// character/skill file edits reload without losing context (#828 Part B). The
// real-CC behaviour this relies on — --resume honours a freshly-sent initialize
// systemPrompt — is verified (clutch docs/resume_prompt_probe.py).
func (m *DelegatedManager) BounceSession(sessionKey string) {
	if m.isEphemeralSession(sessionKey) {
		return
	} // a live-only thread cannot be reloaded
	if m.closeManaged(sessionKey, false) {
		m.logger().Infof("bounced session %s (closed, resume ID kept — prompt reloads on respawn)", sessionKey)
	}
}

// BounceSessionIfPromptChanged bounces the session only when the system prompt
// rebuilt from disk now differs from the one the running CC session launched
// with, or the process must leave its model (reloadDue). Returns true if it
// bounced. This is the optimisation over the
// unconditional #828 post-compaction bounce: when character files are unchanged
// and no skill has been added or removed, the running session's prompt is
// already current, so the restart — and the flow interruption it causes — is
// pure cost.
//
// The fingerprint is the same string getOrCreate launches with: the full
// effective prompt from SystemPromptFunc — environment block (## Platform
// section, shell-tool list, permission allowlist) + character files + skill
// blocks. It therefore captures character-file edits, skill add/remove (the
// skill list lives in the prompt), and env-visible changes (permission
// allowlist edits, shell-tool set, the session's platform claim) — but NOT
// skill body-content edits (skill bodies are read on demand and never appear
// in the prompt). The env block resolves the platform from the durable chat
// claim rather than connection liveness (see SessionIndex.PlatformForSession),
// so the fingerprint is stable across startup transients and a bounce here
// always reflects a real change. Falls back to an unconditional bounce when no
// SystemPromptFunc is configured (the prompt can't be fingerprinted).
func (m *DelegatedManager) BounceSessionIfPromptChanged(sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		m.logger().Debugf("compaction reload gate: session=%s restart=no reason=no-live-backend", sessionKey)
		return false // no live backend → nothing to reload
	}
	if !m.reloadDue(sessionKey, mb) {
		return false
	}
	m.BounceSession(sessionKey)
	return true
}

// promptChanged reports whether the session's on-disk system prompt differs
// from the one mb launched with (true when it cannot be fingerprinted). Every
// call emits one "compaction reload gate:" DEBUG line with an explicit
// restart=yes/no token, so a single grep over the log confirms both outcomes
// (restart and no-restart) actually occur in practice.
func (m *DelegatedManager) promptChanged(sessionKey string, mb *managedBackend) bool {
	if m.StartOpts.SystemPromptFunc == nil {
		m.logger().Debugf("compaction reload gate: session=%s restart=yes reason=no-prompt-fingerprint (no SystemPromptFunc)", sessionKey)
		return true
	}
	p := m.StartOpts.SystemPromptFunc(sessionKey)
	if p == "" {
		p = m.StartOpts.SystemPrompt
	}
	live := log.SystemHash([]string{p})
	if live == mb.systemPromptHash {
		m.logger().Debugf("compaction reload gate: session=%s restart=no reason=prompt-unchanged hash=%s", sessionKey, live)
		return false
	}
	m.logger().Debugf("compaction reload gate: session=%s restart=yes reason=prompt-changed hash=%s->%s", sessionKey, mb.systemPromptHash, live)
	return true
}

// reloadDue reports whether a compacted session's backend must restart: its
// system prompt changed on disk, or it could not be moved off a model it must
// leave (moveToNamedModel, #3508).
func (m *DelegatedManager) reloadDue(sessionKey string, mb *managedBackend) bool {
	if mb.leaveModel.Load() {
		m.logger().Debugf("compaction reload gate: session=%s restart=yes reason=model-must-change", sessionKey)
		return true
	}
	return m.promptChanged(sessionKey, mb)
}

// PromptChangedSinceLaunch reports whether the session's live backend would
// be restarted by the post-compaction reload gate: its on-disk system prompt
// differs from the one it launched with (true when it cannot be fingerprinted).
// False when there is no live backend (nothing to restart).
func (m *DelegatedManager) PromptChangedSinceLaunch(sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return false
	}
	return m.promptChanged(sessionKey, mb)
}

// defaultDeferredBouncePoll is how often a deferred post-compaction bounce
// re-checks for background work. Background-work transitions (a subagent or
// Bash finishing, the autonomous-run grace ending) have no channel, so the
// wait polls, like the inbox inject gate (injectGatePollInterval).
const defaultDeferredBouncePoll = 2 * time.Second

// BackgroundWorkInFlight reports whether the session's live backend has work
// running in the background that a CC restart would kill: Agent-tool
// subagents or background shell commands (RunningSubagents, #2127), or the
// pending/live autonomous run their completion triggers
// (BackendAwaitingAutonomousRun, spec §4). Non-creating.
func (m *DelegatedManager) BackgroundWorkInFlight(sessionKey string) bool {
	return len(m.RunningSubagents(sessionKey)) > 0 || m.BackendAwaitingAutonomousRun(sessionKey)
}

// BounceAfterCompaction is the post-compaction reload bounce (#828 Part B).
// The bounce SIGTERMs the CC process, and background subagents run inside it,
// so while background work is in flight the bounce is deferred (#1539): a
// goroutine waits until the work and any turn have finished, then bounces if
// the prompt changed. Returns true only for an immediate bounce. force (from
// "/compact force") skips the deferral and restarts at once, killing any
// running subagents — the user asked for exactly that.
func (m *DelegatedManager) BounceAfterCompaction(sessionKey string, force bool) bool {
	if force || !m.BackgroundWorkInFlight(sessionKey) {
		return m.BounceSessionIfPromptChanged(sessionKey)
	}
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return false
	}
	if !mb.bounceDeferred.CompareAndSwap(false, true) {
		m.logger().Debugf("compaction reload gate: session=%s restart=deferred (already waiting)", sessionKey)
		return false
	}
	m.logger().Infof("compaction reload gate: session=%s restart=deferred reason=background-work-running (%d subagents/commands) — restarts once it finishes", sessionKey, len(m.RunningSubagents(sessionKey)))
	go m.bounceWhenIdle(sessionKey, mb)
	return false
}

// bounceWhenIdle waits until mb has no background work and no turn in flight,
// then bounces it if that is still due (reloadDue). It gives up when mb is no
// longer the session's backend (closed, reset, reaped or bounced: the next respawn
// rebuilds the prompt anyway). No resume nudge follows: the session is idle,
// so the restart interrupts nothing (the #845 nudge exists for a restart that
// cuts a flow short).
func (m *DelegatedManager) bounceWhenIdle(sessionKey string, mb *managedBackend) {
	poll := m.DeferredBouncePoll
	if poll <= 0 {
		poll = defaultDeferredBouncePoll
	}
	// Re-arm on every exit: a wait that ends without closing mb (prompt
	// unchanged) must not leave later compactions skipped as "already waiting".
	defer mb.bounceDeferred.Store(false)
	t := time.NewTicker(poll)
	defer t.Stop()
	busy := func() bool { return m.BackgroundWorkInFlight(sessionKey) || mb.be.IsTurnInFlight() }
	for range t.C {
		if cur, ok := m.getManaged(sessionKey); !ok || cur != mb || !mb.be.IsRunning() {
			m.logger().Debugf("compaction reload gate: session=%s deferred restart dropped: backend already closed or replaced", sessionKey)
			return
		}
		if busy() {
			continue
		}
		if !m.reloadDue(sessionKey, mb) {
			return
		}
		// reloadDue reads files; re-check right before closing so a turn
		// that began meanwhile is not cut short.
		if busy() {
			continue
		}
		if m.closeManagedExact(sessionKey, mb, false) {
			m.logger().Infof("bounced session %s after background work finished (deferred compaction reload, resume ID kept)", sessionKey)
		}
		return
	}
}

// closeManaged closes and unmaps the backend for sessionKey, returning whether
// one was present. When clearResume is true the saved CC resume ID is dropped
// (next session starts fresh); when false it is kept (next session resumes the
// same CC conversation). The unmap and optional resume-ID clear happen under
// m.mu so a concurrent Get() observes consistent state; the slow Close() calls
// run after unlock.
func (m *DelegatedManager) closeManaged(sessionKey string, clearResume bool) bool {
	return m.closeManagedExact(sessionKey, nil, clearResume)
}

// closeManagedExact is closeManaged restricted to one backend instance: when
// want is non-nil it closes only if want is still the mapped backend, so a
// caller that waited (the deferred post-compaction bounce, #1539) never closes
// a backend that replaced the one it was waiting on. nil means any.
func (m *DelegatedManager) closeManagedExact(sessionKey string, want *managedBackend, clearResume bool) bool {
	m.mu.Lock()
	mb, ok := m.backends[sessionKey]
	if !ok || (want != nil && mb != want) {
		m.mu.Unlock()
		return false
	}
	delete(m.backends, sessionKey)
	if clearResume {
		mb.droppedBy = mb.be
		m.clearResumeID(sessionKey)
	}
	m.mu.Unlock()

	m.closeRemoved(sessionKey, mb)
	return true
}

// Close shuts down all managed delegated backends and the idle reaper.
//
// Map mutation happens under m.mu; the (potentially slow) be.Close() calls
// run after the lock is released. This mirrors the pattern in Get and
// ResetSession (see 08bef249) — and is critical because the bounded
// typingFunc wrapper in setBackendCallbacks acquires m.mu via sk() on the
// waiter goroutine. Holding m.mu across be.Close would deadlock the
// waiter against this caller, the 2s typingFunc timer would never arm
// (sk() is synchronous, before the timer), and Close would only return
// via the ccstream bounded-shutdown fallback. See TODO #749.
func (m *DelegatedManager) Close() {
	m.mu.Lock()
	if m.reaperStop != nil {
		m.reaperStop()
		m.reaperStop = nil
	}
	pendingEphemeral := map[string]string{} // session key → backend session id
	m.ephemeralMu.Lock()
	for key, id := range m.ephemeralIDs {
		if _, live := m.backends[key]; !live && id != "" {
			pendingEphemeral[key] = id
		}
	}
	m.ephemeralMu.Unlock()
	dead := make([]*managedBackend, 0, len(m.backends))
	deadKeys := make([]string, 0, len(m.backends))
	for key, mb := range m.backends {
		mb.clearPermission()
		m.saveResumeID(key, mb.be.SessionID())
		dead = append(dead, mb)
		deadKeys = append(deadKeys, key)
	}
	for _, key := range deadKeys {
		delete(m.backends, key)
	}
	m.mu.Unlock()

	if len(dead) > 0 {
		m.logger().Infof("closing %d delegated backend(s): %v", len(dead), deadKeys)
	}
	for _, mb := range dead {
		_ = mb.be.Close()
		if mb.bridge != nil {
			mb.bridge.Close()
		}
		mb.place.release()
	}
	for key, id := range pendingEphemeral {
		_ = m.CleanupBackendSession(context.Background(), key, id)
	}
}

// refuseNewBackends makes every later Get that would create or respawn a
// backend fail with ErrShuttingDown. Running backends are still returned, so
// turns already in flight finish on them. Called by Agent.BeginShutdown.
func (m *DelegatedManager) refuseNewBackends() {
	m.mu.Lock()
	m.noNewBackends = true
	m.mu.Unlock()
	// End every live-session wait of this agent with ErrShuttingDown.
	m.shuttingDown.Store(true)
	m.limiter().broadcast()
}

// Count returns the number of active delegated backends.
func (m *DelegatedManager) Count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.backends)
}

// setBackendCallbacks wires up reply, permission, typing, and session-ready
// callbacks on a managed backend. Callbacks read mb.sessionKey dynamically
// so they always use the backend's current key.
func (m *DelegatedManager) setBackendCallbacks(mb *managedBackend) {
	sk := func() string {
		m.mu.Lock()
		defer m.mu.Unlock()
		return mb.sessionKey
	}
	if m.PermissionPromptFunc != nil {
		mb.be.SetPermissionPromptFunc(func(requestID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
			key := sk()
			m.SetPermissionPending(key, true)
			m.PermissionPromptFunc(key, requestID, text, summary, attachmentPath, choices)
		})
	}
	// Questions the agent asks its own user get their own function on backends
	// that can tell them apart (delegator.QuestionPromptSetter); the wrapper
	// does the same pending-prompt bookkeeping as the permission one, so a
	// blocking question still gates WaitForPermission exactly as before (#2275).
	if m.QuestionPromptFunc != nil {
		if qs, ok := delegator.As[delegator.QuestionPromptSetter](mb.be); ok {
			qs.SetQuestionPromptFunc(func(requestID, text, summary, attachmentPath string, choices []delegator.PromptChoice) {
				key := sk()
				m.SetPermissionPending(key, true)
				m.QuestionPromptFunc(key, requestID, text, summary, attachmentPath, choices)
			})
		}
	}
	mb.be.SetOnPromptsCleared(func() {
		m.SetPermissionPending(sk(), false)
	})
	// A batch session's activity belongs to no chat: no typing indicator,
	// subagent status or autonomous-run adoption (whose streaming sink would
	// deliver to the owner's chat). Batch sessions launch with SkipPermissions,
	// but CC can still ask (from 2.1.281, rm -rf "$(pwd)"); ccstream denies
	// those itself and never reaches the prompt func above (#2096).
	// A background character spawn's branch launches like a batch but is a
	// spawn branch in every other respect, as a clone's is (#2643).
	// A cross-agent spawn's branch (#2662) keeps only a batch's callbacks: it
	// belongs to no chat of this agent, so nothing of it may be shown or
	// delivered in one.
	spec, isBatch := m.batchSpecFor(mb.sessionKey)
	isBatch = isBatch && (!spec.spawnBranch || session.IsCrossAgentSpawnKey(mb.sessionKey))
	if m.TypingFunc != nil && !isBatch {
		mb.be.SetTypingFunc(func(typing bool) {
			// A turn no human started (keepalive, reflection, cron, ...) shows
			// no typing indicator, and its typing(false) has nothing to clear
			// (#2320). Checked before the goroutine: a suppressed call costs
			// one atomic load and never reaches the connection lookup.
			if mb.typingSuppressed.Load() {
				return
			}
			// Typing indicator is fire-and-forget — no return value, no error.
			// Run with a bounded timeout so a hung downstream call (the
			// session's connection lookup, or a connection's SetTyping waiting
			// on a server response that won't come) cannot wedge the caller.
			//
			// sk() MUST be called from inside the inner goroutine. It acquires
			// m.mu, and this wrapper runs synchronously on the ccstream waiter
			// goroutine during finalizeExit. If sk() ran outside the goroutine,
			// and any caller of be.Close() held m.mu (the historical bug behind
			// TODO #749 root-cause), the wrapper would block before its timer
			// armed — defeating the 2s bound entirely. Inside the goroutine,
			// the outer select fires its 2s timer regardless of what the inner
			// goroutine is blocked on, so the wrapper always returns within
			// typingFuncTimeout.
			done := make(chan struct{})
			var keyHolder atomic.Pointer[string]
			stage := &TypingStage{}
			stage.Set("session key lookup (manager lock)")
			expired := m.typingExpiry()
			go func() {
				defer close(done)
				key := sk()
				keyHolder.Store(&key)
				stage.Set("TypingFunc")
				m.TypingFunc(key, typing, stage)
			}()
			select {
			case <-done:
			case <-expired:
				keyStr := "<unknown>"
				if kp := keyHolder.Load(); kp != nil {
					keyStr = *kp
				}
				m.logger().Warnf("typingFunc(typing=%v) for %s did not return within %s — abandoning; stalled in: %s", typing, keyStr, typingFuncTimeout, stage)
			}
		})
	}
	// Wire the subagent (Agent-tool) status tracker → SubagentStatusFunc and
	// SubagentRunningFunc, on a backend declaring subagent_status
	// (delegator.SubagentReporter); others are left untouched. sk() resolves
	// the current session key dynamically, mirroring the typing/session-ready
	// wiring above.
	if rep, ok := delegator.As[delegator.SubagentReporter](mb.be); ok && !isBatch {
		if m.SubagentStatusFunc != nil {
			rep.SetOnSubagentStatus(func(detail string) {
				m.SubagentStatusFunc(sk(), detail)
			})
		}
		// The running list is also mirrored into the session's record of
		// background commands, so a restart can tell the session which
		// ones it killed (#3347, bg_commands_store.go).
		rep.SetOnSubagentRunning(func(running []delegator.RunningSubagent) {
			key := sk()
			m.noteRunning(key, running)
			if m.SubagentRunningFunc != nil {
				m.SubagentRunningFunc(key, running)
			}
		})
	}

	// Fired at every init, not only the first: Claude Code sends one per run
	// and per folded message, also while it closes. The key and the save are
	// one step under m.mu, so neither a reset nor a remap can come between.
	be := mb.be
	be.SetOnSessionReady(func(sessionID string) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if mb.droppedBy == be {
			m.logger().Debugf("not saving session ID %s of %s: a reset dropped that conversation", sessionID, mb.sessionKey)
			return
		}
		m.saveResumeID(mb.sessionKey, sessionID)
	})

	// Delivery tracking (#2050): persist unconsumed inputs, report consumed
	// ones, redeliver what a dead process never read. A batch session's input
	// is its own one-shot prompt with no chat to redeliver into.
	if !isBatch {
		m.installDeliveryHooks(mb, sk)
	}

	// Bind session-scoped delivery once, here at acquisition — the SessionEvents
	// live for the backend's lifetime and are never rebuilt per turn (#1068).
	if m.AttachDelivery != nil {
		m.AttachDelivery(mb.be, sk())
	}

	// Adopt backend-initiated runs as first-class foci turns (#1261), on a
	// backend declaring turn_adoption (delegator.TurnAdopter). The backend
	// fires onAutonomousOpen at the running edge; openAutonomousTurn adopts the
	// run (streaming sink + TurnEvents + AdoptRunningTurn) and owns its
	// completion.
	if m.OpenAutonomousTurn != nil && !isBatch {
		if setter, ok := delegator.As[delegator.TurnAdopter](mb.be); ok {
			setter.SetOnAutonomousOpen(func(triggers []string) {
				m.OpenAutonomousTurn(sk(), be, triggers)
			})
		}
	}
}

// wantsPromptSuggestions says whether a session's backend may ever predict the
// user's next prompt (#2916): a root chat session that is not a batch. A branch,
// a batch or an independent session has no chat to show the prediction in, and
// each prediction is a model call. An unparseable key gets none. Whichever chat
// it is, Agent.wantsPromptSuggestion decides each turn (#2922).
func wantsPromptSuggestions(sessionKey string, isBatch bool) bool {
	if isBatch {
		return false
	}
	k, err := session.ParseSessionKey(sessionKey)
	return err == nil && k.IsRoot() && k.Type == 'c'
}

// saveResumeID persists the backend session ID to state.db and appends it to
// the backend_resume_history provenance timeline, so "which backend session
// was live for this key at time T" stays answerable after resets and respawns.
// Every delegated backend goes through here, not just claude-code. The key is
// session.MetaKeyCCResumeID in the session package's registry.
func (m *DelegatedManager) saveResumeID(sessionKey, sessionID string) {
	if m.saveEphemeralID(sessionKey, sessionID) {
		return
	}
	if sessionID == "" || m.SessionIndex == nil {
		return
	}
	if err := m.SessionIndex.SetSessionMetadata(sessionKey, session.MetaKeyCCResumeID, sessionID); err != nil {
		m.logger().Warnf("save resume ID for %s: %v", sessionKey, err)
	}
	m.SessionIndex.RecordBackendResume(sessionKey, sessionID)
}

// clearResumeID removes a saved CC session UUID from state.db.
func (m *DelegatedManager) clearResumeID(sessionKey string) {
	m.ephemeralMu.Lock()
	delete(m.ephemeralIDs, sessionKey)
	m.ephemeralMu.Unlock()
	m.forgetConversationModel(sessionKey)
	if m.SessionIndex == nil {
		return
	}
	if err := m.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyCCResumeID); err != nil {
		m.logger().Warnf("clear resume ID for %s: %v", sessionKey, err)
	}
}

// RemapSession moves the live backend (if any) and the saved CC resume ID
// from oldKey to newKey. Used when a reflection branch adopts an expiring
// session's backend: the branch drives the existing CC session — which holds
// the conversation context in-process (or on disk via the resume ID) — while
// the old key is left clean for a fresh backend on next contact.
func (m *DelegatedManager) RemapSession(oldKey, newKey string) bool {
	if oldKey == newKey || newKey == "" {
		return true
	}
	if m.isEphemeralSession(oldKey) {
		id, _ := m.ephemeralID(oldKey)
		if err := m.markEphemeralSession(newKey, id); err != nil {
			m.logger().Errorf("cannot remap ephemeral session %s: %v", oldKey, err)
			return false
		}
	}
	m.mu.Lock()
	var remapped *managedBackend
	if mb, ok := m.backends[oldKey]; ok {
		delete(m.backends, oldKey)
		mb.sessionKey = newKey
		m.backends[newKey] = mb
		remapped = mb
		m.logger().Infof("backend remapped %s → %s", oldKey, newKey)
	}
	m.mu.Unlock()

	// Re-point the process's foci tools at newKey. The process keeps its exec
	// bridge (FOCI_SOCK is baked into its environment), and the bridge was
	// created with oldKey as the caller identity. Without this, a reflection
	// branch's foci_* calls run as the live chat it left: they send, ask and
	// spawn as that chat and slip past the reflection send bar (#3067).
	if remapped != nil && remapped.bridge != nil {
		remapped.bridge.Rebind(newKey)
	}

	// Re-point session-scoped delivery from oldKey's router to newKey's.
	// SessionEvents are bound to a router ONCE, at acquisition (AttachDelivery
	// in setBackendCallbacks — never per turn, #1068), captured around the key's
	// string at that moment. RemapSession alone leaves the backend emitting into
	// oldKey's router, but the branch turn that now drives this backend registers
	// its sink on newKey's router (a.sessionRouter(ts.SessionKey), turn_orchestrator).
	// For a session-end/reflection turn that sink is a NopSink — meant to suppress
	// the reflection text. Without this re-attach the two routers diverge: the
	// NopSink lands on newKey's router while the backend's output falls through
	// oldKey's late-delivery fallback and leaks the reflection/memory text to the
	// app. Re-attaching binds the backend to newKey's router so the NopSink
	// actually suppresses it. Safe re: #1068 — this is a one-time lifecycle
	// re-attach (like acquisition), not a per-turn ctx-sink rebind.
	if remapped != nil && m.AttachDelivery != nil {
		m.AttachDelivery(remapped.be, newKey)
	}

	m.moveConversationModel(oldKey, newKey)
	if id := m.loadResumeID(oldKey); id != "" {
		m.saveResumeID(newKey, id)
		m.clearResumeID(oldKey)
	}
	m.moveUndelivered(oldKey, newKey)
	m.moveBgCommands(oldKey, newKey)
	m.Accounts.Moved(oldKey, newKey)
	return true
}

// BackendCanBranch reports whether this agent's backend can fork its
// conversation: its Spec declares delegator.CapBranch. Used by
// BranchStrategyFor to choose BranchForkBackend.
func (m *DelegatedManager) BackendCanBranch() bool {
	return m.Supports(delegator.CapBranch)
}

// OpenBackendCleanupScope acquires whatever the backend needs to service a run
// of CleanupBackendSession calls, returning a release that MUST be called once.
// Backends that delete straight from disk (ccstream, codex) need nothing, so
// the release is a no-op; opencode uses it to hold one pooled server across the
// whole sweep instead of acquiring per session.
//
// The release is always non-nil, including on error, so callers can
// unconditionally `defer release()`. An error means the resource is
// unavailable — the caller may still proceed and let each CleanupBackendSession
// fail individually, which is the pre-scope behaviour.
func (m *DelegatedManager) OpenBackendCleanupScope(ctx context.Context) (func(), error) {
	noop := func() {}
	if m.NewBackend == nil {
		return noop, nil
	}
	// The scope belongs to no session, so its instance is on no account: a
	// backend whose instances differ by login (Claude Code) deletes straight
	// from disk and has no scope to open.
	be, err := m.NewBackend()
	if err != nil {
		return noop, err
	}
	sc, ok := delegator.As[delegator.RunningBackendCleaner](be)
	if !ok {
		return noop, nil
	}
	release, err := sc.OpenCleanupScope(ctx, delegator.CleanupRequest{
		WorkDir: m.StartOpts.WorkDir,
		AgentID: m.StartOpts.AgentID,
	})
	if err != nil {
		return noop, err
	}
	if release == nil {
		return noop, nil
	}
	return release, nil
}

// CleanupBackendSession deletes the backend session sessionID of sessionKey
// (via BackendBrancher.CleanupSession), in the files of sessionKey's account. No-op if the backend can't branch or
// sessionID is empty. Usually a pure filesystem delete; for backends
// implementing delegator.RunningBackendCleaner it is an RPC to a live server,
// so a caller deleting several sessions should bracket them with
// OpenBackendCleanupScope.
func (m *DelegatedManager) CleanupBackendSession(ctx context.Context, sessionKey, sessionID string) error {
	if sessionID == "" {
		return nil
	}
	be, err := m.newSessionBackend(sessionKey)
	if err != nil {
		return err
	}
	br, ok := delegator.As[delegator.BackendBrancher](be)
	if !ok {
		return nil
	}
	return br.CleanupSession(ctx, delegator.CleanupRequest{SessionID: sessionID, WorkDir: m.StartOpts.WorkDir, AgentID: m.StartOpts.AgentID})
}

// forkParentSession clones the parent's backend conversation with the requested
// lifetime and optional opening. It returns no ID when no parent exists, and
// an error when an existing parent cannot be forked. Running-server requirements
// are declared by the backend Spec; the caller creates the Foci branch key only
// after this succeeds.
func (m *DelegatedManager) forkParentSession(ctx context.Context, parentKey string, opening *delegator.ForkOpening, ephemeral bool) (id string, openingWritten bool, err error) {
	parentID := m.parentSessionID(parentKey)
	if parentID == "" {
		return "", false, nil // no known backend session to fork
	}
	// The fork is a child of parentKey, so it is made on the parent's account.
	be, err := m.newSessionBackend(parentKey)
	if err != nil {
		return "", false, fmt.Errorf("fork parent: new backend: %w", err)
	}
	br, ok := delegator.As[delegator.BackendBrancher](be)
	if !ok {
		return "", false, nil // backend can't branch
	}
	if m.Spec.ForkNeedsRunning {
		// Some backends (Codex) implement fork as an app-server RPC. Resolve the
		// parent through the normal manager path so it is started/resumed with
		// all configured callbacks and environment, and remains managed after
		// the fork completes.
		be, err = m.Get(ctx, parentKey)
		if err != nil {
			return "", false, fmt.Errorf("fork parent %s (%s): start backend: %w", parentKey, parentID, err)
		}
		br, ok = delegator.As[delegator.BackendBrancher](be)
		if !ok {
			return "", false, fmt.Errorf("fork parent %s (%s): started backend cannot fork", parentKey, parentID)
		}
	}
	res, err := br.ForkSession(ctx, delegator.ForkRequest{
		Ephemeral:       ephemeral,
		ParentSessionID: parentID,
		FociSessionKey:  parentKey,
		WorkDir:         m.StartOpts.WorkDir,
		AgentID:         m.StartOpts.AgentID,
		Opening:         opening,
	})
	if err != nil {
		return "", false, fmt.Errorf("fork parent %s (%s): %w", parentKey, parentID, err)
	}
	if res.SessionID == "" {
		return "", false, fmt.Errorf("fork parent %s (%s): empty forked session id", parentKey, parentID)
	}
	return res.SessionID, res.OpeningWritten, nil
}

// parentSessionID returns the authoritative backend session id for a key: the
// live backend's current SessionID() if one is running (it may hold a UUID not
// yet persisted), otherwise the saved cc_resume_id.
func (m *DelegatedManager) parentSessionID(sessionKey string) string {
	m.mu.Lock()
	if mb, ok := m.backends[sessionKey]; ok && mb.be.IsRunning() {
		if id := mb.be.SessionID(); id != "" {
			m.mu.Unlock()
			return id
		}
	}
	m.mu.Unlock()
	return m.loadResumeID(sessionKey)
}

// loadResumeID reads a saved CC session UUID from state.db.
func (m *DelegatedManager) loadResumeID(sessionKey string) string {
	if id, ok := m.ephemeralID(sessionKey); ok {
		return id
	}
	if m.isEphemeralSession(sessionKey) {
		return ""
	}
	if m.SessionIndex == nil {
		return ""
	}
	id, err := m.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyCCResumeID)
	if err != nil {
		return ""
	}
	return id
}

// maxIdleReapPeriod is the longest gap between idle-reaper checks.
const maxIdleReapPeriod = 10 * time.Minute

// idleReapPeriod is how often the idle reaper checks: half the timeout, at
// most maxIdleReapPeriod. A backend therefore closes at most half its timeout
// (and never more than 10 minutes) after it went idle (#2280): a 10m timeout
// closes within 15m, the 3h default keeps today's 10-minute check.
func idleReapPeriod(timeout time.Duration) time.Duration {
	if p := timeout / 2; p > 0 && p < maxIdleReapPeriod {
		return p
	}
	return maxIdleReapPeriod
}

// idleReaper periodically checks for idle delegated backends and closes them.
func (m *DelegatedManager) idleReaper(ctx context.Context) {
	timeout := m.IdleTimeout
	if timeout == 0 {
		timeout = DefaultIdleTimeout
	}
	ticker := time.NewTicker(idleReapPeriod(timeout))
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.closeIdle(timeout)
		}
	}
}

// RunBatch runs a batch — a one-shot prompt whose answer goes back to the
// caller, never to a chat (memory consolidation, nudge extraction, the
// delegated foci_summary tool) — and returns the turn's final text.
//
// It is NOT a separate execution path (#1962). The batch is a fresh,
// ephemeral child session of the owner's root chat (<root>/b<ns>, indexed as
// background-task), started through the same getOrCreate → backend Start that
// every session uses and driven by an ordinary delegated turn (RunBatchTurn →
// Agent.HandleMessage). So the api.db row, the Langfuse trace and the
// cost accounting come from the turn code, exactly as for a branch. What
// makes it a batch is only what getOrCreate applies from the registered
// batchSpec (the caller's system prompt instead of the agent's, the model
// override or the backend's batch default, no launch effort, no permission
// prompts), the verbatim prompt (ComposePrompt), and the teardown here: the
// backend is closed the moment the turn ends. Its transcript is left for the
// daily ephemeral-session GC like any branch's.
//
// Historically RunBatch shelled `claude --print` (and codex/opencode
// equivalents) outside the turn path, so batch spend was invisible to api.db,
// to the daily cost briefing, and to the evals machinery.
func (m *DelegatedManager) RunBatch(ctx context.Context, req delegator.BatchRequest) (string, error) {
	if m.RunBatchTurn == nil {
		return "", fmt.Errorf("RunBatch: no turn runner wired")
	}
	if req.Purpose == "" {
		return "", fmt.Errorf("RunBatch: purpose is required (it labels the api.db row)")
	}
	if req.AgentPrompt && req.SystemPrompt != "" {
		return "", fmt.Errorf("RunBatch: %s batch sets both AgentPrompt and SystemPrompt", req.Purpose)
	}
	if err := m.supportsAccess(req.Access); err != nil {
		return "", fmt.Errorf("RunBatch: %s batch: %w", req.Purpose, err)
	}
	agentID := req.AgentID
	if agentID == "" {
		agentID = m.StartOpts.AgentID
	}
	if agentID == "" {
		agentID = m.AgentID
	}

	ownerKey := req.OwnerSessionKey
	if ownerKey == "" {
		ownerKey = tools.SessionKeyFromContext(ctx)
	}
	// A well-formed <agent>/<c|i><id>/b<ts>, so it is a non-root (ephemeral,
	// GC-eligible) session even with no parseable owner (NewBatchKey).
	batchKey, parent := session.NewBatchKey(ownerKey, agentID)
	if req.OnSession != nil {
		req.OnSession(batchKey)
	}

	if !isSpawnPurpose(req.Purpose) {
		if err := m.markEphemeralSession(batchKey, ""); err != nil {
			return "", err
		}
	}
	m.setBatchSpec(batchKey, batchSpec{systemPrompt: req.SystemPrompt, agentPrompt: req.AgentPrompt, model: req.Model, effort: req.Effort, access: req.Access, workDir: req.WorkDir,
		spawn: isSpawnPurpose(req.Purpose)})
	defer func() {
		m.ResetSession(batchKey)
		m.clearBatchSpec(batchKey)
	}()

	// Index it as a background-task child up front: RecordTurnReceipt's upsert
	// preserves session_type and parent, so the turn's own index write keeps
	// this classification rather than "unknown".
	if m.SessionIndex != nil {
		m.SessionIndex.Upsert(session.SessionIndexEntry{
			SessionKey: batchKey, ParentSessionKey: parent,
			CreatedAt: time.Now(), SessionType: session.SessionTypeBackgroundTask,
			Status: session.SessionStatusActive,
		})
	}

	// A turn waits for its backend to report completion, not for ctx. So a
	// caller that gives up (a foci_summary deadline, shutdown) would otherwise
	// sit out the whole turn: close the batch's backend instead, which ends
	// the turn through the backend's process-exit path.
	finished := make(chan struct{})
	defer close(finished)
	go func() {
		select {
		case <-ctx.Done():
			m.logger().Warnf("RunBatch: %s batch on %s abandoned (%v) — closing its backend", req.Purpose, batchKey, ctx.Err())
			m.ResetSession(batchKey)
		case <-finished:
		}
	}()

	m.logger().Infof("RunBatch: %s batch on %s (owner=%s, model=%q, system_prompt=%d bytes)",
		req.Purpose, batchKey, ownerKey, req.Model, len(req.SystemPrompt))
	text, err := m.RunBatchTurn(ctx, batchKey, req.Prompt, req.Purpose)
	if err != nil {
		return "", fmt.Errorf("%s batch: %w", req.Purpose, err)
	}
	if ctx.Err() != nil {
		return "", fmt.Errorf("%s batch: %w", req.Purpose, ctx.Err())
	}
	text = strings.TrimSpace(text)
	m.logger().Infof("RunBatch: complete (%d bytes, session=%s)", len(text), batchKey)
	return text, nil
}

// batchSpec is what makes a batch session's backend launch differ from any
// other session's. Registered by RunBatch for the life of the batch and read
// by getOrCreate / setBackendCallbacks.
type batchSpec struct {
	systemPrompt string                // replaces the agent's composed prompt ("" = backend default)
	agentPrompt  bool                  // keep the agent's own composed prompt instead
	model        string                // passed verbatim to the backend; "" = the agent's
	effort       string                // launch effort, passed verbatim; "" = the model's default (#3317)
	access       delegator.BatchAccess // what the batch session may do beyond unattended
	workDir      string                // "" = the agent workspace
	// spawnBranch marks a background character spawn's branch (#2643): it
	// launches as a batch does, but keeps a branch's callbacks (typing,
	// subagent status, delivery tracking, autonomous-run adoption), as a
	// clone's branch does, and lives as long as the spawn.
	spawnBranch bool
	// spawn marks a spawn's session: a direct spawn's batch (purpose
	// spawn_*) or a background character spawn's branch. Its asks go up to
	// its spawner instead of being decided unattended (askSpawner, #2684).
	spawn bool
}

// SetCharacterSpawnBranch makes branchKey's backend launch as a character
// spawn's (#2643): the agent's own composed prompt, its own tools and
// permission rules (BatchAccessParent), its asks going up to its spawner
// (#2684; unattended when the spawner was), on model ("" = the
// agent's own, passed to the backend as written) at effort ("" = the
// model's default, #3317). It holds until the
// process ends; a restart that resumes the spawn sets it again.
func (m *DelegatedManager) SetCharacterSpawnBranch(branchKey, model, effort string) {
	m.setBatchSpec(branchKey, batchSpec{agentPrompt: true, model: model, effort: effort, access: delegator.BatchAccessParent, spawnBranch: true, spawn: true})
}

// isUnattendedSession reports whether sessionKey launches as a batch
// (RunBatch, or a background character spawn's branch) that nobody attends:
// foci's own batches, and a spawn whose asks cannot go up to its spawner
// (askSpawner). Nil-safe for API agents.
func (m *DelegatedManager) isUnattendedSession(sessionKey string) bool {
	if m == nil {
		return false
	}
	spec, ok := m.batchSpecFor(sessionKey)
	return ok && !m.askSpawner(sessionKey, spec)
}

// IsSpawnSession reports whether sessionKey is a spawn's session: a direct
// spawn's batch (purpose spawn_*) or a background character spawn's branch,
// while it runs. Its environment block then says its reply goes to its
// spawner (#2986). Nil-safe.
func (m *DelegatedManager) IsSpawnSession(sessionKey string) bool {
	if m == nil {
		return false
	}
	spec, ok := m.batchSpecFor(sessionKey)
	return ok && spec.spawn
}

// BatchAccessFor is the batch access sessionKey launches with: its batch's
// (RunBatch, a background character spawn's branch), else BatchAccessDefault
// (every non-batch session). It and tools.SessionMaySpawn decide the tools
// the session's exec bridge defines (tools.RegistryForAccess), which the
// environment block lists (#3490). Nil-safe for API agents.
func (m *DelegatedManager) BatchAccessFor(sessionKey string) delegator.BatchAccess {
	if m == nil {
		return delegator.BatchAccessDefault
	}
	if spec, ok := m.batchSpecFor(sessionKey); ok {
		return spec.access
	}
	return delegator.BatchAccessDefault
}

// isSpawnPurpose reports whether a batch purpose is a spawn's.
func isSpawnPurpose(purpose string) bool {
	switch purpose {
	case delegator.BatchPurposeSpawnRaw, delegator.BatchPurposeSpawnCharacter, delegator.BatchPurposeSpawnExplore:
		return true
	}
	return false
}

// askSpawner reports whether a batch session's asks go up to its spawner
// (#2684, Dick 2026-10-30: "Spawns (as they are always from interactive
// sessions) should not skip permissions, they should report their permission
// requests up to the spawner"), rather than being decided unattended (rules,
// else deny). True for a spawn's session (spec.spawn) that is a tracked spawn
// (tools.SpawnOfSession) started by an attended turn. Unattended as before:
//   - foci's own batches (consolidation, summaries, ...);
//   - a spawn whose spawner's turn was unattended (keepalive, reflection, a
//     webhook: RunningSpawn.SpawnerUnattended);
//   - a spawn session the tracker does not know (no session started it), so
//     there is no spawner to ask.
//
// A cross-agent spawn (#2662) asks its spawner too (#2730, Dick 2026-11-01:
// "for a spawn as another agent - I want their permission requests to be
// routed to parent too!"): its session belongs to no chat of the agent it
// runs as, so the gateway shows the request in the CALLER's chat
// (tools.SpawnBranchOwner resolves the caller's session), after this agent's
// own rules declined it.
func (m *DelegatedManager) askSpawner(sessionKey string, spec batchSpec) bool {
	if !spec.spawn {
		return false
	}
	sp, ok := tools.SpawnOfSession(sessionKey)
	return ok && !sp.SpawnerUnattended
}

// unattendedSpawnReason says why a spawn's session runs unattended
// (askSpawner false), for its launch log line.
func unattendedSpawnReason(sessionKey string) string {
	sp, ok := tools.SpawnOfSession(sessionKey)
	if !ok {
		return "no tracked spawn runs on it, so it has no spawner to ask; its asks are decided by the rules, else denied"
	}
	if sp.SpawnerUnattended {
		return fmt.Sprintf("its spawner's turn on %s was unattended, so its asks are decided by the rules, else denied", sp.Parent)
	}
	return "its asks are decided by the rules, else denied"
}

// inheritSpawnerMode gives a spawn's freshly started backend its spawner's
// permission mode (#2684, Dick's #2523 ruling: in auto mode nobody is asked,
// the classifier decides). A spawn launches as the agent's sessions do, so it
// already starts in the agent's default mode; only a mode the spawner switched
// to (/mode, SpawnerPermissionMode) has to be sent. A restricted spawn (raw,
// explore) keeps its own launch mode, and a spawn that runs unattended has
// nobody to ask anyway. A cross-agent spawn (#2730) keeps this agent's own
// mode: it runs with this agent's permissions (#2662), and its spawner is a
// session of another agent, whose mode this agent does not hold.
func (m *DelegatedManager) inheritSpawnerMode(ctx context.Context, sessionKey string, be delegator.Delegator) {
	if m.SpawnerPermissionMode == nil || session.IsCrossAgentSpawnKey(sessionKey) {
		return
	}
	sp, ok := tools.SpawnOfSession(sessionKey)
	if !ok || sp.SpawnerUnattended {
		return
	}
	if spec, isBatch := m.batchSpecFor(sessionKey); isBatch {
		if !m.askSpawner(sessionKey, spec) || spec.access != delegator.BatchAccessParent {
			return
		}
	}
	mode := m.SpawnerPermissionMode(sp.Parent)
	if mode == "" {
		return
	}
	cs, ok := delegator.As[delegator.ControlSender](be)
	if !ok {
		return
	}
	if err := cs.SendControl(ctx, &delegator.SetPermissionModeRequest{Mode: mode}); err != nil {
		m.logger().Warnf("spawn session %s: could not set its spawner's permission mode %q: %v", sessionKey, mode, err)
		return
	}
	m.logger().Infof("spawn session %s: permission mode %q, its spawner's (%s)", sessionKey, mode, sp.Parent)
}

// supportsAccess reports an error when the agent's backend cannot run a
// batch with this access: a restricted access the backend does not declare
// (CapIsolatedBatch, CapReadOnlyBatch) would otherwise launch unrestricted.
func (m *DelegatedManager) supportsAccess(access delegator.BatchAccess) error {
	var need delegator.Capability
	switch access {
	case delegator.BatchAccessIsolated:
		need = delegator.CapIsolatedBatch
	case delegator.BatchAccessReadOnly:
		need = delegator.CapReadOnlyBatch
	default:
		return nil
	}
	if !m.Spec.Supports(need) {
		return fmt.Errorf("%s cannot run a %s session: %s", m.Spec.DisplayName, access, m.Spec.Support(need).Reason)
	}
	return nil
}

func (m *DelegatedManager) setBatchSpec(sessionKey string, spec batchSpec) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.batchSpecs == nil {
		m.batchSpecs = make(map[string]batchSpec)
	}
	m.batchSpecs[sessionKey] = spec
}

func (m *DelegatedManager) clearBatchSpec(sessionKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.batchSpecs, sessionKey)
}

// InheritParentPrompt makes branchKey's next backend launch use the launch
// prompt of parentKey's live backend process. With no live parent process
// there is nothing to inherit: the parent's own next turn will rebuild its
// prompt from disk, which is exactly what the fork does by default.
func (m *DelegatedManager) InheritParentPrompt(parentKey, branchKey string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	mb, ok := m.backends[parentKey]
	if !ok || mb.systemPrompt == "" {
		return
	}
	if m.forkPrompts == nil {
		m.forkPrompts = make(map[string]string)
	}
	m.forkPrompts[branchKey] = mb.systemPrompt
}

// takeForkPrompt returns and forgets the inherited prompt for sessionKey.
func (m *DelegatedManager) takeForkPrompt(sessionKey string) (string, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	p, ok := m.forkPrompts[sessionKey]
	if ok {
		delete(m.forkPrompts, sessionKey)
	}
	return p, ok
}

// batchSpecFor reports the batch spec for sessionKey, if it is a live batch.
func (m *DelegatedManager) batchSpecFor(sessionKey string) (batchSpec, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	spec, ok := m.batchSpecs[sessionKey]
	return spec, ok
}

// BackendInfo returns a human-readable status line for the backend serving
// the given session key. Returns "" if no backend exists. compacting is the
// agent-level compaction-in-flight state (see Agent.IsCompacting) — passed in
// because compaction is a fire-and-forget slash command that never sets the
// backend's turn-in-flight flag (#725).
func (m *DelegatedManager) BackendInfo(sessionKey string, compacting bool) string {
	mb, ok := m.getManaged(sessionKey)
	if !ok {
		return ""
	}

	running := mb.be.IsRunning()
	inFlight := mb.be.IsTurnInFlight()

	status := "idle"
	if !running {
		status = "dead"
	} else if inFlight {
		status = "processing"
	} else if compacting {
		// Compaction is a fire-and-forget slash command: it never sets the
		// in-flight flag, so without this the backend reads "idle" mid-compact (#725).
		status = "compacting"
	}

	info := status
	if ac, ok := delegator.As[delegator.ActivityChecker](mb.be); ok {
		if t := ac.LastActivity(); !t.IsZero() {
			info += fmt.Sprintf(" | last event: %s ago", time.Since(t).Round(time.Second))
		}
	}

	if sid := mb.be.SessionID(); sid != "" {
		info += fmt.Sprintf(" | session: %s", sid)
	}

	if detail := mb.be.StatusDetail(); detail != "" {
		info += " | " + detail
	}

	return info
}

// promptReapAfter is how long a pending prompt keeps its backend from the
// idle reaper (#3149): PromptTTL less one reaper period and a minute, so a
// reaper tick (every idleReapPeriod(timeout)) falls between it and the TTL,
// before the hourly sweep can expire the prompt (it expires only prompts
// older than the TTL). Never below half the TTL.
func (m *DelegatedManager) promptReapAfter(timeout time.Duration) time.Duration {
	ttl := m.PromptTTL
	if ttl <= 0 {
		ttl = DefaultIdleTimeout
	}
	after := ttl - idleReapPeriod(timeout) - time.Minute
	if after < ttl/2 {
		after = ttl / 2
	}
	return after
}

// ClosePromptExpired is the expiry path of a backend prompt (#3149): when
// sessionKey's backend still waits on a prompt and quietPromptClose allows
// it (a spawn with no background work), it closes the backend quietly instead of letting the expiry deny the prompt, because a denial
// resumes the turn (and a spawn's end then starts a turn in its owner's
// chat). The resume ID is kept. It reports whether it closed one; false
// means no live backend waits, or it is not one to close quietly, and the
// caller denies as before.
// The idle reaper normally gets there first (promptReapAfter); this covers
// a backend it does not reap (an ephemeral session) or a missed tick.
func (m *DelegatedManager) ClosePromptExpired(sessionKey string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	mb, ok := m.backends[sessionKey]
	if !ok || mb.creating.Load() {
		m.mu.Unlock()
		return false
	}
	spec := m.batchSpecs[sessionKey]
	seenAt := mb.lastActive
	m.mu.Unlock()

	// Backend state is read without m.mu, as evictable does.
	mb.permMu.Lock()
	pending, since := mb.permPending, mb.permSince
	mb.permMu.Unlock()
	if !pending || !quietPromptClose(spec, mb.be) {
		return false
	}
	waited := time.Since(since)
	turn := mb.be.IsTurnInFlight()

	m.mu.Lock()
	if cur, ok := m.backends[sessionKey]; !ok || cur != mb || !mb.lastActive.Equal(seenAt) {
		// Replaced or used since: the caller denies as before.
		m.mu.Unlock()
		return false
	}
	if turn {
		m.promptReaped.Store(mb.be, waited)
	}
	delete(m.backends, sessionKey)
	m.saveResumeID(sessionKey, mb.be.SessionID())
	m.mu.Unlock()

	m.logger().Infof("closing session %s: its prompt expired unanswered after %s; its turn ends without a report (session %s)",
		sessionKey, waited.Round(time.Minute), mb.be.SessionID())
	m.closeRemoved(sessionKey, mb)
	return true
}

// quietPromptClose reports whether a backend whose turn waits on a prompt
// is closed quietly just before the prompt expires (#3149), rather than kept
// to today's rules (the idle timeout; the expiry denies the prompt and the
// agent carries on). Only a spawn's session (batchSpec.spawn: a direct
// spawn's batch or a background character spawn's branch) qualifies (Dick
// 2026-11-17, Q95: "Spawns only"), and not while its backend has background
// work: Agent-tool subagents, background shells or an autonomous run they
// trigger (Q96: "Skip if work running"). It reads the backend directly, so
// call it without m.mu (as evictable).
func quietPromptClose(spec batchSpec, be delegator.Delegator) bool {
	if !spec.spawn {
		return false
	}
	if r, ok := delegator.As[delegator.SubagentReporter](be); ok && len(r.RunningSubagents()) > 0 {
		return false
	}
	if aw, ok := delegator.As[delegator.AutonomousRunAwaiter](be); ok && aw.AwaitingAutonomousRun() {
		return false
	}
	return true
}

// takePromptReaped reports whether the idle reaper closed be under a turn
// that waited on an unanswered prompt, and for how long it had waited; the
// mark is consumed (#3149).
func (m *DelegatedManager) takePromptReaped(be delegator.Delegator) (time.Duration, bool) {
	if m == nil || be == nil {
		return 0, false
	}
	v, ok := m.promptReaped.LoadAndDelete(be)
	if !ok {
		return 0, false
	}
	return v.(time.Duration), true
}

// closeIdle closes delegated backends that have been idle longer than timeout.
// A spawn's backend whose turn waits on an unanswered prompt, with no
// background work (quietPromptClose), is judged by the prompt
// instead: it is closed quietly (promptReaped) once the prompt has waited
// promptReapAfter, just before the prompt would expire, and not before
// (#3149).
//
// Map mutation happens under m.mu; the (potentially slow) be.Close() calls
// run after the lock is released. Holding m.mu across be.Close would
// deadlock the waiter goroutine — it calls finalizeExit → typingFunc on
// its way to waitCh, and the bounded typingFunc wrapper takes m.mu via
// sk(). The 2s timer is set up *after* sk() returns, so the timer never
// arms and Close blocks the full bounded-shutdown timeout. See TODO #749.
func (m *DelegatedManager) closeIdle(timeout time.Duration) {
	// Snapshot under m.mu, judge each backend without it (its prompt, turn
	// and background-work state take the backend's own locks, as in
	// evictable), then remove under m.mu only a backend that is still the
	// one judged and unused since (closeIdleExact's rule).
	type cand struct {
		key    string
		mb     *managedBackend
		seenAt time.Time
		spec   batchSpec
	}
	m.mu.Lock()
	var cands []cand
	for key, mb := range m.backends {
		if m.isEphemeralSession(key) {
			continue
		} // live-only contexts cannot be idle-resumed
		cands = append(cands, cand{key: key, mb: mb, seenAt: mb.lastActive, spec: m.batchSpecs[key]})
	}
	m.mu.Unlock()

	now := time.Now()
	type victim struct {
		cand
		quiet  bool          // a quiet close of a spawn waiting on a prompt (#3149)
		turn   bool          // its turn is in flight: end it as promptReaped
		waited time.Duration // how long its prompt has waited (quiet only)
		idle   time.Duration
	}
	var victims []victim
	for _, c := range cands {
		// Use backend stream activity if available (tracks actual CC events),
		// falling back to lastActive (when foci last sent a message).
		lastSeen := c.seenAt
		if ac, ok := delegator.As[delegator.ActivityChecker](c.mb.be); ok {
			if t := ac.LastActivity(); !t.IsZero() && t.After(lastSeen) {
				lastSeen = t
			}
		}
		// A spawn whose turn waits on a prompt nobody has answered keeps its
		// backend until just before the prompt would expire; it is then
		// closed without its end being reported anywhere as a turn, so the
		// expiry's denial never resumes it (#3149). Every other backend
		// (Dick's own chats, a spawn with background work): idle timeout as
		// before, and the expiry denies its prompt.
		c.mb.permMu.Lock()
		pending, since := c.mb.permPending, c.mb.permSince
		c.mb.permMu.Unlock()
		v := victim{cand: c, idle: now.Sub(lastSeen)}
		if pending && quietPromptClose(c.spec, c.mb.be) {
			v.quiet, v.waited = true, now.Sub(since)
			if v.waited < m.promptReapAfter(timeout) {
				continue
			}
			v.turn = c.mb.be.IsTurnInFlight()
		} else if v.idle < timeout {
			continue
		}
		victims = append(victims, v)
	}

	m.mu.Lock()
	type corpse struct {
		key string
		mb  *managedBackend
	}
	var dead []corpse
	for _, v := range victims {
		if cur, ok := m.backends[v.key]; !ok || cur != v.mb || !v.mb.lastActive.Equal(v.seenAt) {
			continue // replaced or used since it was judged
		}
		if v.turn {
			m.promptReaped.Store(v.mb.be, v.waited)
		}
		v.mb.clearPermission()
		m.saveResumeID(v.key, v.mb.be.SessionID())
		if v.quiet {
			m.logger().Infof("closing session %s: its prompt has waited %s unanswered (idle %s, session %s); its turn ends without a report",
				v.key, v.waited.Round(time.Minute), v.idle.Round(time.Minute), v.mb.be.SessionID())
		} else {
			m.logger().Infof("closing idle session %s (idle %s, session %s)",
				v.key, v.idle.Round(time.Minute), v.mb.be.SessionID())
		}
		delete(m.backends, v.key)
		dead = append(dead, corpse{key: v.key, mb: v.mb})
	}
	m.mu.Unlock()

	for _, c := range dead {
		_ = c.mb.be.Close()
		if c.mb.bridge != nil {
			c.mb.bridge.Close()
		}
		c.mb.place.release()
	}
}
