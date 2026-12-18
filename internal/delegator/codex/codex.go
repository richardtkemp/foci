// Package codex implements an OpenAI Codex CLI backend using the
// `codex app-server` JSON-RPC 2.0 protocol over stdio.
//
// The app-server is a persistent subprocess: foci launches it once, performs
// an initialize handshake, starts a thread, and drives turns via turn/start.
// Events (agent messages, tool calls, approvals) arrive as JSON-RPC
// notifications and server-initiated requests on the same stdout stream.
//
// The app-server connection is pooled like OpenCode's server; each foci
// session gets a Backend facade bound to one Codex thread.
package codex

import (
	"context"
	"foci/internal/usagehold"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/autoapprove"
	"foci/internal/delegator/keyedmutex"
	"foci/internal/delegator/pretool"
	"foci/internal/log"
	"foci/internal/modelcaps"
	"foci/internal/ratelimit"
	"foci/internal/timeutil"
)

func newFromConfig(cfg map[string]any) (delegator.Delegator, error) {
	b := &Backend{}
	b.cfg = cfg
	b.lg = log.NewComponentLogger("codex")
	b.onModelCaps = publishModelCaps
	return b, nil
}

// Backend is the per-foci-session facade over a shared Codex app-server
// connection. The facade owns one thread's turn, approval, callback, and
// metadata state; the shared owner owns the subprocess and JSON-RPC transport.
type Backend struct {
	cfg     map[string]any
	workDir string
	agentID string
	label   string

	lg *log.ComponentLogger

	// Process. These fields belong to the shared app-server owner. A facade
	// has shared pointing at that owner; process() returns the owner.
	cmd    *exec.Cmd
	writer *Writer
	cancel context.CancelFunc
	done   chan struct{}
	shared *Backend

	// State
	mu      sync.Mutex
	running bool
	closing bool
	// facadeClosed makes Close idempotent PER FACADE. sharedPool.refs is a
	// process-level count, so without a per-facade guard a repeated Close on
	// one facade decrements (or, at zero, falsely reports "last") and can tear
	// down an app-server that sibling sessions are still using.
	facadeClosed    bool
	threadID        string
	sessionFilePath string
	// staleRootsLogged suppresses repeated resume diagnostics for this facade/thread.
	staleRootsLogged map[string]bool
	threadStatus     threadStatus
	// lastTurnError is the error message of the most recent failed turn
	// (e.g. "Your workspace is out of credits…"). StatusDetail shows it
	// beside codex's bare thread status ("systemError" says nothing about
	// the cause); the next turn that completes cleanly clears it.
	lastTurnError string
	// onRateLimitNotice is the gateway's HostHooks.OnRateLimitNotice: a
	// usage warning for the session's chat (ratelimits.go).
	onRateLimitNotice func(sessionKey, notice string)
	// onRateLimited is the gateway's HostHooks.EngageRateLimit: it closes the
	// agent's rate-limit gate, pausing periodic/background work (ratelimits.go
	// gateSignal).
	onRateLimited   func(signal ratelimit.Signal)
	onUsageWindow   func(ev usagehold.Event) // HostHooks.OnUsageWindow (#2491)
	usageLevels     func() []int             // HostHooks.UsageWarningLevels (#3145)
	usageSink       delegator.UsageSink      // SetUsageSink: the usage store (#3103)
	model           string
	launchModel     string
	catalogueModels []string
	readyCh         chan struct{}
	readyOnce       sync.Once
	startOpts       delegator.StartOptions

	// onRateLimitReleased is the gateway's HostHooks.ReleaseRateLimit: it
	// reopens the gate onRateLimited closed when an update shows the limit
	// cleared (#3239, ratelimits.go limitCleared).
	onRateLimitReleased func()

	// preToolRules is the gateway's HostHooks.PreToolRules: the agent's live
	// pretool rule set, read at each app-server launch (#3491).
	preToolRules func() []pretool.Rule

	// JSON-RPC request/response correlation
	rpcMu      sync.Mutex
	rpcSeq     int64
	pendingRPC map[int64]chan rpcReply

	// Session-scoped delivery callbacks
	sessionEvents atomic.Pointer[delegator.SessionEvents]

	// Turn state
	turnMu       sync.Mutex
	turnActive   bool
	turnID       string // current turn's id, required as turn/steer's expectedTurnId precondition
	turnEvents   *delegator.TurnEvents
	turnResultCh chan *delegator.TurnResult
	turnText     strings.Builder
	// stashedUsage is the LATEST API cycle's own usage — the final cycle's
	// context fill, which is what compaction and /context read. It is not a
	// turn total and must never be summed (#1855); every cycle is booked in
	// the cost ledger on its own (ledger.go).
	stashedUsage *delegator.TurnUsage
	// usageTurnID is the codex turnId stashedUsage belongs to. codex tags
	// every tokenUsage notification with its turn, so a change is a turn
	// boundary even if no local reset ran (e.g. an autonomous turn foci
	// never opened).
	usageTurnID string
	// threadTotal is the last tokenUsage.total seen per thread, for the
	// running-sum check (#2013). Guarded by turnMu.
	threadTotal map[string]tokenUsageBreakdown

	// expect receives backend-expectation violations; nil means the
	// process-wide delegator.Expectations. Tests inject their own.
	expect *delegator.ExpectationGuard

	// codexVersion is the app-server's version, parsed from the initialize
	// response's userAgent. Set on the process owner; read via version().
	codexVersion string

	// Activity tracking
	lastActivity atomic.Int64

	// Callbacks (set before Start, read-only after)
	// lostThread is the thread of the line being dispatched when it matched
	// no session and was handed to this (owner) facade;
	// lostDeltaThread is the lost thread whose current streamed message has
	// already been marked. Both are touched only on the reader goroutine
	// (dispatch and the handlers it calls synchronously). See lostMarked.
	lostThread       string
	lostDeltaThread  string
	permPromptFn     delegator.PermissionPromptFunc
	onSessionReady   func(sessionID string)
	typingFunc       func(typing bool)
	onPromptsCleared func()
	onModelCaps      func(entries map[string]modelcaps.Caps)

	// Approvals
	permMu           sync.Mutex
	pendingPerms     map[int64]*pendingApproval
	autoApproveRules []autoapprove.Rule
	autoApproveEnv   map[string]string // exact environment inherited by Codex

	// Items stashed by ID from item/started, for correlating approval
	// requests with item details (e.g. file paths for fileChange items).
	itemMu    sync.Mutex
	itemCache map[string]itemEnvelope

	// Compaction. compactDoneCh is the armed wait's one-shot outcome
	// (buffered 1, first outcome wins): nil when the contextCompaction item
	// completes, an error when the compaction turn ends without it (#3172).
	// compactSent is set once thread/compact/start goes out for the armed
	// wait; compactTurnID is the codex turn running that compaction, so a
	// turn/completed for any other turn cannot release the wait.
	compactMu     sync.Mutex
	compactDoneCh chan error
	compactSent   bool
	compactTurnID string

	// Pending control overrides (set by ControlSender, applied on next turn/start)
	pendingModel string
	// modelSwitchPending: a model was chosen that no turn/start has sent yet,
	// so model still names the one before it (LiveModel).
	modelSwitchPending bool
	pendingEffort      string
	pendingApproval    string
	pendingReviewer    string
	contextWindow      int

	// Voice mode (#1445): EnterVoiceMode saves pendingEffort and forces "low"
	// for the next turn; ExitVoiceMode restores it. voiceModeActive guards a
	// duplicate/mismatched Exit from clobbering pendingEffort.
	voiceModeActive      bool
	voiceModeSavedEffort string

	// Thread name (auto-generated by Codex, surfaced via TurnResult)
	threadName string

	// Explicit foci-session to Codex-thread mappings. A backend can multiplex
	// more than one Codex thread; callers must not infer a target from the
	// thread created most recently.
	threadMapMu    sync.RWMutex
	sessionThreads map[string]string
	threadSessions map[string]string
	threadBackends map[string]*Backend
	// forkedThreads holds the threads this app-server forked for foci
	// (ForkSession) that no session has registered yet (#2720). A depth leaf's
	// branch facade resumes its thread only when the leaf runs, which can be
	// hours after the fan-out forked it, and codex streams the fork's first
	// notifications at once; this set is what makes those lines known rather
	// than lost. registerThread and a successful CleanupSession remove the
	// entry. Guarded by threadMapMu.
	forkedThreads map[string]struct{}
	// Pending live forks retain the server until a child facade adopts them.
	ephemeralForks map[string]ephemeralFork
	// releasedThreads holds the threads foci has handed back to codex
	// (thread/unsubscribe, release.go) that codex has not yet unloaded. codex
	// still sends such a thread's status changes — a turn that was running
	// at release runs to its end — and its thread/closed; they are expected,
	// not lost. registerThread (a resume) and thread/closed remove the entry.
	// Guarded by threadMapMu.
	releasedThreads map[string]struct{}
	// deleteRequested holds the threads foci has asked codex to delete
	// (CleanupSession) whose thread/deleted has not arrived (#2867). That
	// notification confirms foci's own request, so it is not a lost message. It
	// is recorded before the request goes out because the reader can see the
	// notification before the caller sees the response. The notification and a
	// reply that the thread was already gone remove the entry; a failed request
	// keeps it, because one that timed out can still complete. Guarded by
	// threadMapMu.
	deleteRequested map[string]struct{}
	// Recycling after a codex upgrade (recycle.go, #3233), on the owner only.
	// binStamp is the executable this app-server was launched from (guarded
	// by mu). retired is set once the owner has left the pool to be
	// restarted; IsRunning then reports false. recycleMu makes recycle's idle
	// check and beginTurn's turn claim exclusive. starting counts the Starts
	// between obtaining this connection and returning (guarded by
	// sharedPool). recycleWaitLogged keeps the "waiting for idle" line to one
	// per process (guarded by mu).
	binStamp binaryStamp
	// launchRulesEnv is the encoded pretool rule set (rulesEnv) this
	// app-server was launched with, "" for none (guarded by mu). A different
	// current value makes the idle owner stale, like a changed binary (#3491).
	// launchHooked: the hook (which enforces them) was installed.
	launchRulesEnv    string
	launchHooked      bool
	retired           atomic.Bool
	recycleMu         sync.Mutex
	starting          int
	recycleWaitLogged bool

	// unclaimed holds the deferred lost-line WARNs (unclaimed.go), on the
	// owner only: lines for a thread that matches no session yet, which codex
	// sends for a fork or resume before foci can register it (#2700).
	unclaimed unclaimedLines
}

var sharedPool = struct {
	sync.Mutex
	servers map[string]*Backend
	refs    map[string]int
}{servers: make(map[string]*Backend), refs: make(map[string]int)}

// acquireLocks serialises Start's acquire-or-launch PER AGENT (#1718).
// sharedPool guards the maps; this guards the decision. See package keyedmutex
// and the comment at the acquire site in lifecycle.go.
var acquireLocks keyedmutex.Map

// process returns the shared app-server owner. Each Backend facade retains
// its own thread/turn/callback state; only transport and RPC correlation are
// shared.
func (b *Backend) process() *Backend {
	if b.shared != nil {
		return b.shared
	}
	return b
}

func (b *Backend) facadeForThread(id string) *Backend {
	p := b.process()
	p.threadMapMu.RLock()
	f := p.threadBackends[id]
	p.threadMapMu.RUnlock()
	return f
}

// pendingApproval tracks an outstanding server-initiated approval request.
type pendingApproval struct {
	rpcID   int64
	itemID  string
	command string
}

// IsRunning reports whether the Codex app-server subprocess is alive.
func (b *Backend) IsRunning() bool {
	p := b.process()
	if p.retired.Load() {
		// Retired after a codex upgrade (recycle.go): the process is being
		// stopped, and the manager must respawn this session on a new one.
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.running
}

// IsTurnInFlight reports whether a turn callback is registered but hasn't
// fired yet.
func (b *Backend) IsTurnInFlight() bool {
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	return b.turnActive
}

// SessionID returns the Codex thread ID.
func (b *Backend) SessionID() string {
	b.mu.Lock()
	key := b.startOpts.SessionKey
	b.mu.Unlock()
	if key == "" {
		return ""
	}
	return b.threadForSession(key)
}

// SessionIDFor resolves a Codex thread for an explicit foci session key.
func (b *Backend) SessionIDFor(fociSessionID string) string {
	b.mu.Lock()
	own := b.startOpts.SessionKey
	b.mu.Unlock()
	if fociSessionID != own {
		return ""
	}
	return b.threadForSession(own)
}

// ConsumeThreadName clears the cached auto-generated thread name once the
// caller has durably applied it (e.g. set as a chat alias). Without this,
// b.threadName — set once by the thread/name/updated notification and
// otherwise never cleared — resurfaces in every subsequent TurnResult,
// making the caller re-run its whole alias read+write path every turn for
// the rest of the session. Implements delegator.ThreadNameConsumer.
func (b *Backend) ConsumeThreadName() {
	b.mu.Lock()
	b.threadName = ""
	b.mu.Unlock()
}

// SessionFilePath returns the on-disk path of this session's transcript,
// reported by Codex in the thread metadata.
func (b *Backend) SessionFilePath() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessionFilePath
}

// touchActivity records the current time as the most recent event.
func (b *Backend) touchActivity() {
	b.lastActivity.Store(time.Now().UnixNano())
}

// LastActivity returns the time of the most recent event from Codex.
func (b *Backend) LastActivity() time.Time {
	ns := b.lastActivity.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (b *Backend) threadLogPrefix() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.threadID == "" {
		return "thread=<unknown>"
	}
	return "thread=" + b.threadID
}

func (b *Backend) logDebugf(format string, args ...any) {
	b.lg.Debugf("["+b.threadLogPrefix()+"] "+format, args...)
}

func (b *Backend) logInfof(format string, args ...any) {
	b.lg.Infof("["+b.threadLogPrefix()+"] "+format, args...)
}

func (b *Backend) logWarnf(format string, args ...any) {
	b.lg.Warnf("["+b.threadLogPrefix()+"] "+format, args...)
}

// registerThread records a codex thread's owning foci session and facade, and
// publishes the same mapping to the PreToolUse hook (#1557) via the session-env
// file keyed by thread id.
//
// The two must be written together. They are the same fact — "this thread
// belongs to that session" — seen from foci's side and from a spawned bash's
// side, and a thread that has one without the other runs its shell tools under
// whichever session happened to launch the shared app-server. That was a live
// gap: bindThreadEnv used to be called by hand next to two of this function's
// four call sites, so the old batch threads and threads first seen via a
// thread/started notification (handlers.go) were registered with no env of
// their own. Keeping the two writes in one place makes the drift impossible
// rather than merely fixed.
func (b *Backend) registerThread(fociSessionID, codexThreadID string) {
	if codexThreadID == "" {
		return
	}
	p := b.process()
	p.threadMapMu.Lock()
	if p.sessionThreads == nil {
		p.sessionThreads = make(map[string]string)
	}
	if p.threadSessions == nil {
		p.threadSessions = make(map[string]string)
	}
	if p.threadBackends == nil {
		p.threadBackends = make(map[string]*Backend)
	}
	if fociSessionID != "" {
		p.sessionThreads[fociSessionID] = codexThreadID
	}
	p.threadSessions[codexThreadID] = fociSessionID
	p.threadBackends[codexThreadID] = b
	delete(p.forkedThreads, codexThreadID) // a fork is now its session's
	delete(p.releasedThreads, codexThreadID)
	p.threadMapMu.Unlock()
	// Its early lines (sent before this registration) were not lost.
	b.claimUnclaimed(codexThreadID)

	// Outside the map lock: this writes a file, and nothing reads it through
	// threadMapMu.
	b.bindThreadEnv(codexThreadID)
}

// registerFork records that thread id was forked for foci and awaits the
// session that will resume it (#2720), and forgets any lost-line WARN its
// early lines (sent during thread/fork) left pending.
func (b *Backend) registerFork(id string) {
	if id == "" {
		return
	}
	p := b.process()
	p.threadMapMu.Lock()
	if p.forkedThreads == nil {
		p.forkedThreads = make(map[string]struct{})
	}
	p.forkedThreads[id] = struct{}{}
	p.threadMapMu.Unlock()
	b.claimUnclaimed(id)
}

// forgetFork drops thread id from the forked-thread set: the thread was
// deleted, so a later line for it is an orphan again.
func (b *Backend) forgetFork(id string) {
	p := b.process()
	p.threadMapMu.Lock()
	delete(p.forkedThreads, id)
	p.threadMapMu.Unlock()
}

// requestDelete records that foci is asking codex to delete thread id.
func (b *Backend) requestDelete(id string) {
	p := b.process()
	p.threadMapMu.Lock()
	if p.deleteRequested == nil {
		p.deleteRequested = make(map[string]struct{})
	}
	p.deleteRequested[id] = struct{}{}
	p.threadMapMu.Unlock()
}

// takeDeleteRequest reports whether foci has asked codex to delete thread id,
// and forgets the request: one request explains one thread/deleted.
func (b *Backend) takeDeleteRequest(id string) bool {
	p := b.process()
	p.threadMapMu.Lock()
	defer p.threadMapMu.Unlock()
	_, ok := p.deleteRequested[id]
	delete(p.deleteRequested, id)
	return ok
}

// isPendingFork reports whether thread id was forked for foci and no session
// has registered it yet.
func (b *Backend) isPendingFork(id string) bool {
	p := b.process()
	p.threadMapMu.RLock()
	defer p.threadMapMu.RUnlock()
	_, ok := p.forkedThreads[id]
	return ok
}

func (b *Backend) threadForSession(fociSessionID string) string {
	p := b.process()
	p.threadMapMu.RLock()
	defer p.threadMapMu.RUnlock()
	return p.sessionThreads[fociSessionID]
}

// unregisterThread is registerThread's exact inverse, including the session-env
// file — a facade that closed used to drop its map entries and leave
// the env file behind.
func (b *Backend) unregisterThread(codexThreadID string) {
	p := b.process()
	p.threadMapMu.Lock()
	delete(p.threadSessions, codexThreadID)
	delete(p.threadBackends, codexThreadID)
	for key, id := range p.sessionThreads {
		if id == codexThreadID {
			delete(p.sessionThreads, key)
		}
	}
	p.threadMapMu.Unlock()

	b.unbindThreadEnv(codexThreadID)
}

func (b *Backend) logErrorf(format string, args ...any) {
	b.lg.Errorf("["+b.threadLogPrefix()+"] "+format, args...)
}

func (b *Backend) StatusDetail() string {
	detail := "sandbox=" + b.sandboxMode()
	b.mu.Lock()
	status := b.threadStatus.String()
	lastErr := b.lastTurnError
	b.mu.Unlock()
	if status != "" {
		detail += " | codex=" + status
	}
	if lastErr != "" {
		detail += " | last turn failed: " + truncateStatusError(lastErr)
	}
	if rl := b.rateLimits().statusLine(timeutil.Now()); rl != "" {
		detail += " | " + rl
	}
	return detail
}

// SetHostHooks implements delegator.HostHooksAcceptor. codex honours
// OnRateLimitNotice (usage warnings, at UsageWarningLevels) and
// EngageRateLimit (pause background work at a reached limit) with
// ReleaseRateLimit (resume when the limit clears), all in ratelimits.go, and
// PreToolRules, enforced through the PreToolUse hook (hooks.go, #3491). It has
// no re-login or stop hooks.
func (b *Backend) SetHostHooks(h delegator.HostHooks) {
	b.mu.Lock()
	b.preToolRules = h.PreToolRules
	b.onRateLimitNotice = h.OnRateLimitNotice
	b.onRateLimited = h.EngageRateLimit
	b.onRateLimitReleased = h.ReleaseRateLimit
	b.onUsageWindow = h.OnUsageWindow
	b.usageLevels = h.UsageWarningLevels
	b.mu.Unlock()
}

// statusErrorMax caps the turn-failure message in the status block: the
// block is a one-line-per-field summary, and the full text is already in the
// chat and the log.
const statusErrorMax = 120

func truncateStatusError(msg string) string {
	msg = strings.Join(strings.Fields(msg), " ")
	r := []rune(msg)
	if len(r) <= statusErrorMax {
		return msg
	}
	return string(r[:statusErrorMax-1]) + "…"
}

const defaultSandboxMode = "workspace-write"
const defaultApprovalsReviewer = "auto_review"

// approvalsReviewer resolves the agent override once for every lifecycle path.
// An omitted or empty value retains the automatic-review default.
func (b *Backend) approvalsReviewer() string {
	if v, ok := b.cfg["approvals_reviewer"].(string); ok && v != "" {
		return v
	}
	return defaultApprovalsReviewer
}

// defaultApprovalPolicy is codex's approval_policy for every session but a
// read-only batch: a command that needs to leave the sandbox asks.
const defaultApprovalPolicy = "on-request"

// readOnlyApprovalPolicy is a read-only batch's approval_policy (#2702,
// Dick 2026-11-01: explore escalations are declined): codex never asks to
// leave the read-only sandbox, so neither its own auto-review nor foci's
// rules can let a command out of it; a command the sandbox stops fails
// back to the model. NOT probed live (codex disabled at the time):
// "never" is codex's documented non-interactive policy. onCommandApproval
// and onFileChangeApproval decline anything that still arrives.
const readOnlyApprovalPolicy = "never"

// approvalPolicy is the approval_policy this session launches and runs every
// turn with.
func (b *Backend) approvalPolicy() string {
	if b.startOpts.BatchAccess == delegator.BatchAccessReadOnly {
		return readOnlyApprovalPolicy
	}
	return defaultApprovalPolicy
}

func (b *Backend) sandboxMode() string {
	// A read-only batch (spawn explore) runs in codex's read-only sandbox,
	// whatever the agent's own sandbox is: its commands can read but never
	// write (verified against codex 0.164.0 — thread/start's sandbox wins
	// over the app-server default).
	if b.startOpts.BatchAccess == delegator.BatchAccessReadOnly {
		return "read-only"
	}
	if v, ok := b.cfg["sandbox"].(string); ok && v != "" {
		return v
	}
	return defaultSandboxMode
}

func (b *Backend) codexBinary() string {
	if v, ok := b.cfg["binary"].(string); ok && v != "" {
		return v
	}
	return "codex"
}

func (b *Backend) WaitForTurn(ctx context.Context) error {
	b.turnMu.Lock()
	ch := b.turnResultCh
	b.turnMu.Unlock()
	if ch == nil {
		return nil
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
