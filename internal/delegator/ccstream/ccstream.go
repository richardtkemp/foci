// Package ccstream implements a Claude Code backend using the stream-json
// NDJSON protocol (--input-format stream-json --output-format stream-json).
// This replaces the tmux-based backend with structured stdin/stdout
// communication — no pane management, no screen scraping, no JSONL file watching.
package ccstream

import (
	"context"
	"encoding/json"
	"fmt"
	"foci/internal/usagehold"
	"os/exec"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/clock"
	"foci/internal/delegator"
	"foci/internal/delegator/pretool"
	"foci/internal/delegator/stoprule"
	"foci/internal/ratelimit"
	"foci/internal/timeutil"
)

// autonomousInjectGrace is how long after an autonomous run goes idle that
// SourceSystem injects (reflection/keepalive) keep deferring. It bridges the
// sub-second gap before CC starts the next back-to-back autonomous run, so
// reflection can't slip in and get its silent sink to swallow that run —
// hardening #1047's core fix (#1048). A var so tests can shorten it.
var autonomousInjectGrace = 5 * time.Second

// idleRetiredRunWait bounds how long a background task that ended while no
// turn ran counts as an autonomous run about to start (AwaitingAutonomousRun,
// #3322). CC opens the run reacting to it within a second or so; the bound
// only keeps a run that never comes (CC declined it, or is wedged) from
// holding the session as busy for ever.
const idleRetiredRunWait = 15 * time.Second

func newFromConfig(cfg map[string]any) (delegator.Delegator, error) {
	b := &Backend{
		readyCh:        make(chan struct{}),
		pendingPerms:   make(map[string]*pendingPermission),
		pendingElicits: make(map[string]*pendingElicitation),
		outstanding:    delegator.NewOutstandingRegistry(),
		rlThrottle:     NewRateLimitThrottle(), // per-Backend default; Start binds the agent's shared one
	}
	b.cfg = cfg
	return b, nil
}

// resolveBinary returns the executable to spawn: the "binary" config knob
// if set (integration tests point this at cc-stub; real deployments can
// override it too), else "claude" resolved via $PATH. Start and
// CheckReady/queryAuthStatus both call this rather than each reading
// cfg["binary"] independently — a prior split (readiness.go left on a
// deprecated cfg key after lifecycle.go migrated off it) silently made
// the L2 test harness's stub override invisible to the auth-status probe.
func (b *Backend) resolveBinary() string {
	if v, ok := b.cfg["binary"].(string); ok && v != "" {
		return v
	}
	return "claude"
}

// Backend implements delegator.Delegator using Claude Code's stream-json
// NDJSON protocol. CC runs as a subprocess with structured stdin/stdout
// communication — no tmux, no pane scraping, no JSONL file watching.
type Backend struct {
	// Configuration (immutable after Start)
	cfg          map[string]any
	workDir      string
	agentID      string
	label        string
	model        string
	systemPrompt string
	startOpts    delegator.StartOptions // saved for Restart
	// probeClock times the readiness probe's hard cap, so a test can fire the
	// cap with a clock.Fake once its probe is running (#3475). Nil means real.
	probeClock clock.Clock

	// Process
	cmd     *exec.Cmd
	writer  *Writer
	cancel  context.CancelFunc // cancels reader goroutine + keep-alive
	done    chan struct{}      // closed when reader goroutine exits
	waitCh  chan error         // receives cmd.Wait() result (reaps zombie)
	exitCh  chan struct{}      // closed when exitErr is set
	exitErr error              // set by waiter goroutine when process exits

	// State
	mu      sync.Mutex
	running bool
	closing bool // set by Close() before shutdown; tells OnReaderStopped this is expected
	// killing is set by Kill (#3303): Close skips its grace wait, and the
	// input CC never consumed is dropped, not handed back for redelivery.
	killing bool
	// endTree is set by Kill and EndAll (#3401): Close ends every process CC
	// started, descendants included, once CC has exited; ended names them.
	endTree   bool
	ended     []string
	sessionID string        // from init message
	initMsg   *InitMessage  // from init message
	permMode  string        // permission mode (from init, updated on /mode)
	readyCh   chan struct{} // closed when init received
	readyOnce sync.Once     // ensures readyCh closed once
	initReqID string        // request_id of the initialize control request

	// interruptedTurn is set by Interrupt and cleared when a turn begins: the
	// current or last turn was cancelled by foci (a timed-out keepalive, a
	// /stop). CC stuck in an API retry loop then does not exit on close or
	// SIGTERM, so Close logs the SIGTERM/SIGKILL rungs at INFO (#3353).
	interruptedTurn atomic.Bool

	// effortLevel is foci's own record of the effort level CC is currently
	// running at — set at cold launch (opts.Effort) and updated on every live
	// apply_flag_settings effortLevel push (mid-session /effort). CC never
	// echoes effort back on the wire, so this field is the only source of
	// truth EnterVoiceMode/ExitVoiceMode have for "what to restore" (#1445).
	effortLevel string
	// voiceModeSavedEffort holds the effortLevel EnterVoiceMode saved before
	// switching to "low"; ExitVoiceMode restores it and clears
	// voiceModeActive. voiceModeActive guards against a mismatched/duplicate
	// Exit (or an Exit with no prior Enter) clobbering effortLevel.
	voiceModeActive      bool
	voiceModeSavedEffort string

	// finalizeOnce gates the dead-process cleanup so it runs exactly once,
	// regardless of whether the waiter goroutine (cmd.Wait returned) or the
	// reader goroutine (scanner EOF / ctx cancel) notices first. See
	// finalizeExit. Reset in Restart() before relaunching the subprocess.
	finalizeOnce sync.Once

	// finalized records that finalizeExit has run, i.e. the subprocess has
	// been declared dead. Written under mu alongside `running` so a caller
	// still inside Start cannot resurrect a corpse by setting running=true
	// after a finalize path already set it false (Start's initialize write
	// races the waiter/reader goroutines when CC dies pre-handshake).
	// finalizeOnce alone can't answer "has it run?", hence the flag.
	finalized bool

	// closeOnce gates the shutdown kill-ladder so it runs exactly once and is
	// driven off the subprocess being started, NOT the `running` flag — a
	// finalize path can flip running=false on a still-alive process, and Close
	// must still reap it (P1-9). Reset in Restart() before relaunching.
	closeOnce sync.Once

	// Session-scoped delivery callbacks. Set once by AttachSessionEvents
	// when the backend is acquired for a session, then live for the
	// session's lifetime. Reads are atomic.Pointer-protected so concurrent
	// readers (OnAssistant, OnTextDelta, OnThinkingDelta, hook dispatch)
	// don't need to take turnMu. Never nil after the first attach — text
	// and tool delivery never drop on a nil handler.
	sessionEvents atomic.Pointer[delegator.SessionEvents]

	// Turn state
	turnMu     sync.Mutex
	turnActive bool
	// turnAutonomous marks a turn foci did NOT open with a send: CC started the
	// run itself (a background-agent completion, task-notification, or back-to-
	// back continuation) and foci adopted it as a first-class turn (#1261). Set
	// by AdoptRunningTurn, read in completeTurn to arm the post-run grace window
	// (lastAutonomousEnd). Cleared at completion alongside turnActive.
	turnAutonomous bool
	// lastAutonomousEnd is when the most recent autonomous (CC-initiated) turn
	// completed. For a short grace after it (autonomousInjectGrace), SourceSystem
	// injects still defer in tryBeginTurn — see there. This bridges the gap
	// between one autonomous turn's idle and a possible back-to-back continuation
	// (whose own running edge would re-arm turnActive), so a reflection/keepalive
	// can't slip in and have its silent-sink turn swallow the continuation (#1047).
	lastAutonomousEnd time.Time
	// lastGraceLogEnd dedups the Phase 4 grace-instrumentation log to one line
	// per grace window (guarded by turnMu) rather than one per inject retry.
	lastGraceLogEnd time.Time
	turnEvents      *delegator.TurnEvents // current turn's bookkeeping (OnTurnComplete, nudges); nil between turns
	turnResultCh    chan *ResultMessage   // buffered(1), receives result
	// compactCh is armed by ArmCompactionWait and carries the resolved outcome:
	// nil on compact_boundary (success), delegator.ErrCompactionNoBoundary on
	// idle-without-boundary (CC refused /compact). A single value-carrying,
	// buffered(1) channel rather than two separate signal channels — see
	// resolveCompactionWait for why that matters (#1526).
	compactCh chan error
	// compactDeferred is set while ImmediateInject(SourceCompact) waits for an
	// in-flight turn to end before sending /compact (#2147). The idle that ends
	// that turn is not the /compact run's idle, so signalCompactionAbort must
	// not read it as "backend declined". Guarded by turnMu.
	compactDeferred bool
	// compactTranscript/compactTranscriptOff record the transcript and its
	// size when ArmCompactionWait ran, so CompactionSummary reads only the
	// summary written by THIS compaction, never an earlier one (#1390).
	compactTranscript    string
	compactTranscriptOff int64
	compactStartCh       chan struct{}   // buffered(1), armed by ArmCompactionStartWait; fired on status="compacting"
	turnText             strings.Builder // accumulates text across assistant messages
	// turnNotice accumulates the text of top-level messages CC synthesised
	// itself (model <synthetic>: an API or network error after the retries,
	// #3352) during a foci turn. It is kept out of turnText and is never
	// streamed as the agent's text: OnResult appends it to the result's Text
	// and names it TurnResult.Notice, so the app shows it as a system message.
	turnNotice strings.Builder
	// Idle-keyed turn completion (#813 successor). The turn boundary is CC's
	// own `session_state_changed` running/idle SDK stream (enabled via
	// CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS=1 at launch): running/idle bracket
	// CC's entire internal run loop — every ask cycle, every drained
	// steer/follow-up, the background-agent wait, and the held-result flush —
	// so one foci turn == one CC run and `idle` is the authoritative "no more
	// results are coming" signal. `result` events are per-internal-ask-cycle
	// data carriers, NOT turn boundaries: a "now" steer aborts the current ask
	// and mints an extra result, a steer landing mid-tool folds and mints
	// none, and results are withheld (and can be silently dropped) while
	// background agents run — so no amount of result counting can recover the
	// turn boundary. OnResult stashes; OnSystem(idle) completes. See
	// docs/WIRING.md → "Idle-keyed turn completion".
	stashedResult    *delegator.TurnResult // latest per-ask-cycle result this turn; delivered at idle
	stashedResultMsg *ResultMessage        // raw message of the stash, for WaitForTurn signalling
	turnOutputTokens int                   // output tokens summed across this turn's ask cycles
	turnCalls        int                   // ask cycles (result events) observed this turn
	// turnModelReplied is set when a top-level assistant frame of a real
	// model call (not CC's synthetic model) arrived this turn: the turn
	// produced output, so an API failure later in it is not an outage that
	// lost the whole turn (#3355).
	turnModelReplied bool
	// turnCutByClose is set when an ask of this turn was aborted while foci
	// closes the process: the turn ends as interrupted, whatever result or
	// idle follows before the exit (#3511).
	turnCutByClose bool
	// turnRowID is TurnEvents.TurnID for the turn currently open — the agent
	// layer's durable turn identity, which the ledger adapter books this
	// turn's calls on, and a subagent's on the turn that SPAWNED it (#1924).
	turnRowID string
	// ledger is this process's ledger adapter (ccledger.go), or nil before
	// the first Start.
	ledger atomic.Pointer[ccLedger]

	redispatchInFlight bool // a follow-up is being sent at idle (pre-answer, or leaveGoneModel's retry); hold the turn open until its result arrives
	modelGone          bool // the ask failed because the remembered model is gone; leaveGoneModel acts on it at idle (#3508)
	stateEventsSeen    bool // CC emitted ≥1 session_state_changed this session; gates the legacy complete-on-result fallback
	fallbackWarned     bool // one-shot Warnf when falling back to complete-on-result
	// ccRunning is CC's run loop state, from its last session_state_changed
	// (running/idle). quiet is the gentle stop in progress (Quiet, #3372),
	// or nil. Both guarded by turnMu.
	ccRunning bool
	quiet     *quietRun

	// Pending control responses (request_id → channel)
	pendingControlMu sync.Mutex
	pendingControls  map[string]chan json.RawMessage
	// suggestionControls holds the request ids of prompt suggestion switch
	// writes, each with the value it sent, so CC's answer is logged (#2931).
	// Guarded by pendingControlMu.
	suggestionControls map[string]bool

	// Permissions
	permMu       sync.Mutex
	pendingPerms map[string]*pendingPermission

	// Elicitations (MCP user-input requests). Separate from pendingPerms
	// because elicitations aren't keyed to tool_use_ids and have a richer
	// lifecycle (sequential field walks, URL completion notifications).
	elicMu         sync.Mutex
	pendingElicits map[string]*pendingElicitation

	// Context tracking (from result/assistant messages)
	contextWindow int // from modelUsage.contextWindow
	// The model CC's process last named: system/init, a top-level assistant
	// message, or a get_context_usage response. A confirmed set_model clears
	// it (the old id is stale) until one of those restates the new one. Read
	// for TurnResult.Model and LiveModel.
	lastModel string
	// ownModel is the model foci put this process on, as CC resolved it: the
	// first one CC named after the launch or after a confirmed set_model. It
	// keeps its value when CC moves the session to another model by itself
	// (a refusal fallback), which lastModel follows (OwnModel, #3508).
	ownModel string
	// modelFallback is StartOptions.FallbackModel until a set_model is
	// confirmed: the model name to move to when CC reports that the
	// remembered model it was launched on is gone (conversation_model.go).
	modelFallback string
	// autoCompactCeiling: this process runs with foci's own
	// CLAUDE_CODE_AUTO_COMPACT_WINDOW (autoCompactWindowCeiling), so an
	// autocompactSource of "env" is the model's own window, clamped (#3350).
	// Set at each launch.
	autoCompactCeiling bool
	lastUsage          *TokenUsage              // per-call usage from last assistant message
	onUsageWindow      func(ev usagehold.Event) // HostHooks.OnUsageWindow (#2491)
	// account is the login this instance runs on (SetAccount, #3186); the
	// zero value is the host's.
	account    delegator.AccountSpec
	usageSink  delegator.UsageSink // SetUsageSink: the usage store (#3103)
	rlThrottle *RateLimitThrottle  // OnRateLimit throttle; shared per agent and account (agentThrottle)

	// prevModelUsage is this process's previous result's modelUsage, for the
	// monotonic check (checkModelUsageMonotonic); nil until its first result.
	// Guarded by mu.
	prevModelUsage map[string]ModelUsage

	// expect receives backend-expectation violations (#2013). nil means the
	// process-wide delegator.Expectations; tests inject their own so the
	// shared rate limit cannot couple parallel tests.
	expect *delegator.ExpectationGuard

	// Auto-approve rules (compiled from config, immutable after Start)
	autoApproveRules []autoApproveRule
	autoApproveEnv   map[string]string // exact environment inherited by Claude

	// skipPermissions: a skip_permissions or batch session, so no one is
	// there to answer a prompt (set in Start, immutable after). Launch flags:
	// unattendedPermissionArgs.
	skipPermissions bool

	// requestedPermMode is the --permission-mode foci launched CC with ("" when
	// it passed none). checkPermissionMode compares it with the mode CC's init
	// reports (set in Start, immutable after).
	requestedPermMode string

	// Hook install state. Set by prepareHooks at Start so
	// handleHookResponse can filter events belonging to this backend from
	// events belonging to user-configured hooks. hookCmd is the full
	// shell-command string passed to CC via --settings; hookInstallID is
	// the unique ID bound into it and echoed back by foci-cc-hook. No
	// file state — CC receives the hook config as a JSON argv and the
	// subprocess-scoped temp file CC derives from it vanishes with the
	// process. See hooks.go for the full flow.
	hookCmd       string
	hookInstallID string

	// preToolRules yields the resolved pretool rules (#2028) baked into the
	// PreToolUse hook command at each Start. Set via SetHostHooks.
	preToolRules func() []pretool.Rule
	// claudeAISkills yields backend_config.claude_ai_skills (#2953), read at
	// every Start; nil = false (the claude.ai skills are hidden).
	claudeAISkills func() bool
	// addDirs yields backend_config.add_dirs (#3123), read at every Start;
	// nil = no extra working directories.
	addDirs func() []string
	// usageWarningLevels yields [notify] usage_warning_levels (#3145), read
	// at each rate_limit_event; nil = delegator.DefaultUsageWarningLevels.
	usageWarningLevels func() []int
	// stopRules yields the agent's stop rules (#2089) baked into the Stop
	// hook command at each Start. Set via SetHostHooks.
	stopRules func() []stoprule.Rule
	// depthLeaf is StartOptions.DepthLeaf of the last Start (#2625): the
	// session is a depth leaf, so prepareHooks adds depthLeafRules.
	depthLeaf bool
	// noTools is StartOptions.NoTools of the last Start (#3402): a JIT judge
	// fork, so prepareHooks adds noToolsRules and Start refuses to launch
	// without them.
	noTools bool

	// Agent tracking (shared tracker implementation: AgentTracker).
	agents delegator.SubagentTracker

	// Subagent reactivation tracking (#1355). A subagent can run more than once:
	// the initial Agent spawn, then any number of SendMessage resumes. The STABLE
	// identity across resumes is the task_id (the tool_use_id CHANGES per run); the
	// group key the app collapses all runs under is the ORIGINAL Agent tool_use_id.
	// subagentRuns maps task_id -> run state; agentLabels/agentPrompts stash the
	// Agent block's description/prompt keyed by its tool_use_id (= groupKey) so
	// the first task_started can bind the label and, when the PreToolUse hook
	// never fires, supply the fallback SubagentStart's content (#1425).
	// subagentStarted is the run-1 start dedup guard: a groupKey is marked the
	// first time EITHER the PreToolUse hook or the task_started fallback emits
	// its SubagentStart, so whichever fires first wins and the other no-ops —
	// exactly one start per groupKey regardless of arrival order (#1423/#1425).
	// A reactivation's start marks it too, so the set also answers "did the app
	// get a group here?", which gates SubagentEnd (#2010).
	// Touched only from the single stdout-stream goroutine (handlers), but
	// guarded for safety. See handlers.go.
	subagentRunsMu  sync.Mutex
	subagentRuns    map[string]*subagentRun // task_id -> run
	agentLabels     map[string]string       // Agent tool_use_id (groupKey) -> label
	agentPrompts    map[string]string       // Agent tool_use_id (groupKey) -> prompt
	subagentStarted map[string]bool         // Agent tool_use_id (groupKey) -> SubagentStart already emitted
	// trackedTaskIDs maps a tracker key (a subagent's groupKey, or a background
	// Bash's tool_use_id) to its CC task_id, recorded at task_started: the
	// stop_task control request names a task, the tracker names a key (#2138).
	trackedTaskIDs map[string]string
	// taskDescs maps a task_id to its task_started description, kept until the
	// task's terminal task_notification. A subagent's can_use_tool carries that
	// task_id as agent_id, so its permission prompt can name the subagent
	// (#2522). Covers nested subagents too, which have no subagentRuns entry.
	taskDescs map[string]string
	// mainShellCalls holds the tool_use ids of the main thread's FOREGROUND
	// shell calls still running, so /stop commands can stop them without
	// ending the turn (#2140). A call CC registered as a task (task_started;
	// any call that runs past a couple of seconds) leaves at its
	// task_notification; one it never registered is dropped at turn end.
	mainShellCalls map[string]struct{}
	// Nested subagents (#1554): a subagent that itself calls the Agent tool.
	// CC's task_* events carry no parentage, so a grandchild's lifecycle is only
	// recognisable from what was recorded at SPAWN. See nested_subagents.go.
	nestedAgents map[string]string // nested Agent tool_use_id -> spawner's groupKey ("" = spawner unresolved)
	nestedTasks  map[string]string // nested task_id -> its own Agent tool_use_id

	// subagentRetrying holds the subagent group keys in a logged API retry
	// streak, so the frame that ends one logs a recovery and ordinary Agent
	// heartbeats do not (#2260, logSubagentRetry).
	subagentRetryMu  sync.Mutex
	subagentRetrying map[string]bool

	// subagentTails tails foreground subagent transcript files and forwards
	// their assistant text as subagent progress (foreground subagent text is
	// otherwise absent from the parent stdout stream). Lazily created on first
	// use via subagentTailMgr; nil-safe. See subagent_tail.go.
	subagentTailMu  sync.Mutex
	subagentTailMgr *subagentTailManager

	// Activity tracking — updated on every inbound stream event.
	lastActivity atomic.Int64 // unix nanos of most recent stream event

	// Callbacks (set before Start, read-only after)
	permPromptFn    delegator.PermissionPromptFunc
	questionFn      delegator.PermissionPromptFunc // the agent asking its own user (AskUserQuestion, elicitation); nil = share permPromptFn (#2275)
	onSessionReady  func(sessionID string)
	typingFunc      func(typing bool)
	onAuthFailure   func(detail string)             // fired when CC reports a 401 auth failure (#843)
	onLoginExpiry   func(expiresAt time.Time)       // fired with each sign-in end date CC reports (#2864)
	onLoginEmail    func(email string)              // fired with the account's email from the startup probe (#3104)
	onRateLimited   func(sessionKey, detail string) // fired with a rate_limit_event warning notice; sessionKey is this Backend's owning foci session (#1211/#1238/#1857)
	onModelFallback func(sessionKey, notice string) // fired with a model refusal fallback notice for the session's chat (#2200)
	onSessionLimit  func(signal ratelimit.Signal)   // fired when CC reports a session limit synthetic message
	onModelBlocked  func(sessionKey, detail string) // fired when CC reports the session's model needs usage credits (#3106)
	// promptSuggestions records that this process was launched with
	// --prompt-suggestions: only then is there a switch to work (#2922).
	// suggestionsOn is the switch's last written value; see setPromptSuggestions.
	promptSuggestions bool
	suggestionsOn     atomic.Bool
	// suggestMu serialises deciding and writing the switch, which both the
	// inject path and the reader (rate-limit events) do (#2931). It guards
	// the fields below.
	suggestMu sync.Mutex
	// suggestWanted is what the last turn asked for (Inject.PromptSuggestion);
	// the switch is on only while the usage gate also allows it.
	suggestWanted bool
	// suggestMaxUsage is the turn's usage percent limit (default 90).
	suggestMaxUsage int
	// rateLimitStatus is the status of CC's last rate_limit_event
	// ("allowed", "allowed_warning", "rejected").
	rateLimitStatus string
	// windowUsage is each rate-limit window's last reported utilization
	// (0-1) and reset time, keyed by rateLimitType. An "allowed" event
	// carries none and means that window is below CC's warning level: it is
	// stored as 0. A window past its reset no longer counts.
	windowUsage map[string]windowReading

	// onAutonomousOpen is fired when the backend detects CC has begun a run foci
	// did not open (session_state=running while !turnActive). The agent wires it
	// to openAutonomousTurn, which adopts the in-flight run as a first-class foci
	// turn (#1261): registers the platform streaming sink, builds TurnEvents, and
	// calls AdoptRunningTurn so the run streams + accounts + completes like any
	// turn. Enqueued onto edgeCallbacks at the running edge (under turnMu) and
	// fired by drainEdgeCallbacks (off turnMu, still synchronous on the reader
	// goroutine — so the sink is registered before the first delta is read).
	// Set before Start, read-only after.
	//
	// It is passed the run's triggers: the keys of the background tasks whose
	// terminal task_notification arrived while no turn was running
	// (idleRetiredTasks), i.e. the results CC opened the run to react to. The
	// agent uses them to keep a reaction to a non-delivered turn's background
	// work out of the chat (#2093).
	onAutonomousOpen func(triggers []string)

	// idleRetiredTasks collects, between runs, the group key of every background
	// task that ended (terminal task_notification) while no turn was active. The
	// running edge hands it to onAutonomousOpen and resets it. A task ending
	// inside a turn is not collected: that turn consumes the result. Guarded by
	// turnMu.
	idleRetiredTasks []string
	// idleRetiredAt is when the latest entry of idleRetiredTasks was added.
	// Guarded by turnMu.
	idleRetiredAt time.Time
	// autonomousOpening is set from the running edge that enqueues an
	// autonomous open until that open's callback has returned: the run is
	// CC's, and foci is still adopting it (#3322). Guarded by turnMu.
	autonomousOpening bool

	// edgeCallbacks is the FIFO of pending reader-goroutine callbacks (the
	// autonomous-open at the running edge). Appended under turnMu (so enqueue
	// order == true state-transition order); drainEdgeCallbacks fires them under
	// fireMu in that order, off turnMu.
	edgeCallbacks []func()

	// pendingInputs are the user-role writes CC has not yet confirmed
	// consuming, in write order; inputsClosed refuses new ones once
	// finalizeExit has begun. Both guarded by turnMu. See delivery.go (#2050).
	pendingInputs []delegator.PendingInput
	inputsClosed  bool
	// deliveryHooks receive pending/consumed/undelivered reports
	// (delegator.DeliveryTracker). Nil until SetDeliveryHooks.
	deliveryHooks atomic.Pointer[delegator.DeliveryHooks]
	// fireMu serialises drainEdgeCallbacks so exactly one goroutine fires the
	// queued edges, in order. Distinct from turnMu — never held across turnMu,
	// and the fired callbacks (markInFlight) are agent-side, so no lock cycle.
	fireMu sync.Mutex

	// outstanding tracks every prompt awaiting a user response (permissions,
	// AskUserQuestion sequences, MCP elicitations) under one lifecycle layer.
	// The kind-specific stores (pendingPerms, pendingElicits) keep their own
	// state — the registry coordinates registration, resolution, cancellation,
	// and the "all clear" drain hook used by DelegatedManager.WaitForPermission.
	outstanding *delegator.OutstandingRegistry
}

// newRequestID generates a simple unique request ID for control messages.
// Not a real UUID, but unique within a process lifetime which is sufficient
// for request correlation. timeutil.UniqueNano, not time.Now().UnixNano():
// the macOS clock steps in microseconds, so the latter repeats.
func newRequestID() string {
	return fmt.Sprintf("%d", timeutil.UniqueNano())
}

// IsRunning reports whether the Claude Code subprocess is alive.
func (b *Backend) IsRunning() bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.running
}

// SessionID returns the CC session identifier.
func (b *Backend) SessionID() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sessionID
}

// SessionFilePath returns the on-disk path of this session's Claude Code
// transcript (<agent's CC config dir>/projects/<slug>/<sessionID>.jsonl,
// ccLocation), or "" if the
// session id isn't known yet. Unlike SessionID(), which callers use to resume,
// this path lets foci's session-index sweeps (ArchiveSweep, PruneOrphans)
// manage CC transcripts on the same lifecycle as native session files: old
// inactive transcripts get gzipped, and index rows for manually-deleted
// transcripts get pruned. The path is derived (not stored) from the session id
// and workdir — the same construction ForkSession uses to locate a parent.
//
// Until CC's system/init has reported the session id, the id is inferred from
// the one foci resumed (#2469): a cold-started process is ready before init
// arrives, so a /compact sent as its first message would otherwise arm its
// wait with no transcript. The id from CC, once known, wins.
func (b *Backend) SessionFilePath() string {
	b.mu.Lock()
	sid := b.sessionID
	b.mu.Unlock()
	if sid == "" {
		sid = b.startOpts.ResumeSessionID
	}
	if sid == "" || b.workDir == "" {
		return ""
	}
	loc, err := b.ccLocation()
	if err != nil {
		return ""
	}
	return loc.TranscriptPath(b.workDir, sid)
}

// subagentTails returns the lazily-created foreground subagent transcript
// tailer for this backend. The deliver closure reads the current SessionEvents
// on each call so text always routes through the live session sink.
func (b *Backend) subagentTails() *subagentTailManager {
	b.subagentTailMu.Lock()
	defer b.subagentTailMu.Unlock()
	if b.subagentTailMgr == nil {
		b.subagentTailMgr = newSubagentTailManager(func(groupKey, text string) {
			if se := b.sessionEvents.Load(); se != nil && se.OnSubagentText != nil {
				se.OnSubagentText(groupKey, text, b.runIndexForGroup(groupKey))
			}
		}, b.logger())
		b.subagentTailMgr.ledgerLine = func(groupKey string, line []byte) {
			if l, _ := parseCCRecord(line); l != nil {
				// The transcript names the model the subagent really runs on;
				// show that in place of the requested alias (#2138). No-op for
				// an untracked key. "<synthetic>" marks a CC-generated
				// message, not a model.
				if !strings.HasPrefix(l.model, "<") {
					b.agents.SetModel(groupKey, l.model)
				}
				b.ledger.Load().enqueue(ccEvent{kind: ccSubLine, agent: groupKey, turn: b.openTurnRowID(), line: l})
			} else if sig := parseCCSignal(line); sig != ccSignalNone {
				b.ledger.Load().enqueue(ccEvent{kind: ccSubSignal, agent: groupKey, signal: sig})
			}
		}
		b.subagentTailMgr.ledgerEvent = func(e ccEvent) { b.ledger.Load().enqueue(e) }
		b.subagentTailMgr.ledgerTail = func(groupKey string, open bool) {
			kind := ccTailClosed
			if open {
				kind = ccTailOpened
			}
			b.ledger.Load().enqueue(ccEvent{kind: kind, agent: groupKey, turn: b.openTurnRowID()})
		}
	}
	return b.subagentTailMgr
}

// openTurnRowID is TurnEvents.TurnID of the turn open now, or "".
func (b *Backend) openTurnRowID() string {
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	return b.turnRowID
}

// touchActivity records the current time as the most recent stream event.
// Called from every On* handler to track backend liveness.
func (b *Backend) touchActivity() {
	b.lastActivity.Store(time.Now().UnixNano())
}

// LastActivity returns the time of the most recent stream event from CC.
// Implements delegator.ActivityChecker.
func (b *Backend) LastActivity() time.Time {
	ns := b.lastActivity.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

// logComponent returns the log component string for this backend.
func (b *Backend) logComponent() string {
	if b.label != "" {
		return "ccstream:" + b.label
	}
	return "ccstream"
}
