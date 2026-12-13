// Package agent — Inbox subsystem.
//
// The Inbox is the agent's per-session message intake. Each session key gets
// its own inbox struct (channel + steer buffer + in-flight flag + worker
// goroutine) lazy-spawned on first Enqueue. Different sessions run their
// turns in parallel; each session serialises its own turns.
//
// Architecture (Phase 6 of the injection refactor):
//
//   bot receives msg
//     → bot filters (require_mention, throttle, IsGroupChat)   [platform]
//     → bot resolves session key                               [platform]
//     → bot builds Envelope (with platform-supplied Driver)
//     → bot calls agent.Enqueue(env)                           [hand-off]
//     → agent routes per-session:                              [agent]
//         - in-flight (a user or work turn, never a protected system
//           one, #2591/#3120)
//           + steer-eligible + CC backend → Inject(SourceSteer)
//         - in-flight + steer-eligible + API backend → AppendSteer
//         - a user-input injection (an ask answer) → the same steer
//           paths, else push to session channel
//         - otherwise → push to session channel
//     → per-session worker passes the relogin/in-flight/compaction
//       gates, takes a turn-limit slot (#2281: the agent's cap first,
//       then the gateway-wide cap; injections exempt), re-checks the
//       gates once granted, then drains, batches, calls Driver.Drive.
//       A system inject held by the pending-work gate parks on the
//       inbox's held list instead of blocking the worker, so user
//       messages keep running (#2233; see inbox_gate.go)
//                                                              [agent]
//
// The Driver interface lets the platform-specific renderer/tracker stay
// platform-side while the agent owns the queueing, batching, and routing.

package agent

import (
	"context"
	"errors"
	"fmt"
	"foci/internal/account"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/config"
	"foci/internal/convo"
	"foci/internal/delegator"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/relogin"
	"foci/internal/session"
	"foci/internal/turn"
	"foci/internal/turnevent"
	"foci/internal/usagehold"
)

// Envelope is a session-resolved, platform-neutral message ready for the
// agent's per-session worker. Constructed by the bot after inbound filtering
// and session-key resolution; consumed by the worker to drive a turn.
type Envelope struct {
	SessionKey  string
	Text        string
	Attachments []platform.Attachment
	UserID      string
	Username    string
	SenderName  string
	ChatID      int64 // platform-side chat/channel ID; opaque to the agent, used by the Driver for renderer/tracker setup
	IsGroupChat bool
	ReceivedAt  time.Time

	// Voice marks Text as having been produced by transcribing a voice
	// attachment (speech-to-text) rather than typed by the sender. RunTurn
	// tags the whole turn's trigger "voice" when any envelope in the batch
	// sets this — so [meta] via= reflects how the content was actually
	// produced, not the transport (app/telegram/…) it arrived over (#1436).
	// A message that mixes transcribed voice with typed text still counts as
	// voice.
	Voice bool

	// Steer is the sender's per-message steer/queue choice; SteerDefault
	// when the platform offers none. See platform.SteerPreference.
	Steer platform.SteerPreference

	// Human marks the message as sent by a human through a non-interactive
	// surface (HTTP /send --human, #1130/#1318). RunTurn applies
	// WithHumanSource when any envelope in the batch sets it, so the turn's
	// entry write bumps last_user_activity_at.
	Human bool

	// Automated marks a user envelope sent by automation: a choice-carrying
	// HTTP /send WITHOUT the #1130 human declaration (cron scripts, anything
	// holding the API key). It folds or queues like any user message, but it
	// never answers for the human — the typed-answer intercepts (CC re-login
	// code, plan-cancel feedback, foci_ask answer capture in Enqueue and
	// RunTurn) skip it. Platform envelopes never set it, so a Telegram or
	// Discord reply still captures.
	Automated bool

	// Original is the platform-specific raw message (e.g. *gotgbot.Message
	// for telegram, *discordgo.Message for discord). Opaque to the agent;
	// the Driver type-asserts to recover it for renderer/reply targeting.
	// Mirrors platform.QueuedMessage.Original.
	Original any

	// Driver is the platform-specific turn execution callback. The
	// session worker invokes Driver.Drive after batching. Set by the
	// bot at Enqueue time so the right platform driver runs the turn
	// (an agent serving telegram + discord has one Driver per platform;
	// each Envelope carries a reference to the Driver from its origin).
	Driver Driver

	// Ref names this message on its platform (the app's conversation and
	// client message id), so a backend that confirms consumption can report
	// it back — the app's ✓✓ (#2050). Zero for platforms without delivery
	// ticks.
	Ref delegator.InputRef

	// Inject, when non-nil, marks this as a system injection (keepalive,
	// reflection, compaction-resume, inter-session notify, tmux-watch, …)
	// rather than a platform message. The worker runs Inject.Run instead of
	// Driver.Drive, serialising it with this session's platform turns, and
	// (for non-control triggers) defers it while a foci_ask is pending.
	Inject *InjectMeta

	// heldSince is when the pending-work gate first parked this injection;
	// zero for one it never parked. Background work holds an injection for
	// at most maxPendingHold from then (#2792, see pendingHoldExpired).
	heldSince time.Time

	// askHeldSince is when an open foci_ask first deferred this injection;
	// zero for one no ask deferred. Asks hold an injection for at most
	// maxAskHold from then (#2828, see askHoldExpired).
	askHeldSince time.Time

	// peerSteerFailed is set when a parked SkipHolds injection's steer into
	// a running turn failed (#3114). The held watch then stops reading that
	// run as a reason to release it, so a backend that keeps refusing the
	// fold cannot spin the worker; it waits for its hold to clear instead.
	peerSteerFailed bool

	// jumpQueue marks a SkipHolds injection on a backend with no native
	// mid-turn steer (#3114, Q45): it runs right after the current turn,
	// ahead of everything else queued. pushPending places it after the
	// queue's other jumpQueue entries (FIFO among them) and before the rest.
	jumpQueue bool

	// enqSeq is the session-local order Enqueue put this envelope on the
	// channel in (1-based; 0 = never queued through Enqueue). User messages
	// and injections share the series (#3121), so the loop top can release
	// held injections and usage-held user messages in arrival order. A /stop
	// that drops a queued batch drops every user message queued up to it,
	// including ones the worker had not yet pulled into the batch (#2337) —
	// see sessionInbox.stopThrough.
	enqSeq uint64

	// usageHeldID names this input in the session's stored held list while a
	// usage hold parks it (#2491, usage_hold_store.go); set on a copy restored
	// after a restart. usageResume marks the hidden "resume what you were
	// doing" line of a turn the hold interrupted: it heads the session's
	// folded turn at lift and no client shows it.
	usageHeldID string
	usageResume bool
	// usageHeldAt is when the usage hold first held this input; zero when
	// it never did. Its delivery then tells the session it is late (#3360,
	// usage_hold_late.go).
	usageHeldAt time.Time

	// queuedID names this user message in the session's queued-input store
	// (#2999, queued_input_store.go) from the moment Enqueue queues it until
	// its turn starts or it is dropped; set on a copy restored after a
	// restart. restartResume marks the hidden resume line of a turn a restart
	// cut (restart_resume.go): no client shows it.
	queuedID      string
	restartResume bool

	// usageForce marks a limit-break message ("/lb <text>", #3128): Enqueue
	// stripped the word, and the usage hold does not park this message (it
	// runs now) nor interrupt its turn. The hold stays on for everything
	// else. See usage_hold_force.go.
	usageForce bool
}

// EnvelopeFromQueuedMessage builds the Envelope for a turn driven by a queued
// platform message: every sender-visible QueuedMessage field — text,
// attachments, the voice and steer markers, receipt time, the raw original —
// is copied verbatim and bound to sk and the originating bot as Driver. The
// ONE QueuedMessage→Envelope mapping: both bots' handoff paths go through it,
// so a QueuedMessage field can never reach the agent on one platform but be
// silently dropped on the other (discord's handoff was missing Voice until
// this was unified, #1318).
func EnvelopeFromQueuedMessage(sk string, qm platform.QueuedMessage, driver Driver) Envelope {
	return Envelope{
		SessionKey:  sk,
		Text:        qm.Text,
		Attachments: qm.Attachments,
		UserID:      qm.UserID,
		SenderName:  qm.SenderName,
		ChatID:      qm.ChatID,
		IsGroupChat: qm.IsGroupChat,
		ReceivedAt:  qm.ReceivedAt,
		Voice:       qm.Voice,
		Steer:       qm.Steer,
		Original:    qm.Original,
		Driver:      driver,
	}
}

// InjectMeta carries a system injection's execution closure and classification.
// Run is built where the platform wiring lives (cmd/foci-gw) and does the whole
// HandleMessage + delivery/relay; the worker only decides WHEN to call it, so no
// platform coupling leaks into the agent package.
type InjectMeta struct {
	Trigger string
	// HoldPermit lets the injection run through a usage HOLD (#2491): the
	// reflection and compaction the hold itself starts. A stop still holds it.
	HoldPermit bool
	// Durable is the injection's serialisable form, nil when it has none. A
	// usage hold that parks a Durable injection stores it, so it survives a
	// restart (usage_hold_store.go).
	Durable *DurableInject
	// KeepUntilRun stores Durable from the moment the injection is queued
	// until it runs, as an ask answer's is (#3197), so a shutdown that
	// declines to run it, or a restart while it waits at any gate, does not
	// lose it: the next process restores it (RestoreUsageHeld). Set by a
	// producer that has already told its caller the input was accepted and
	// has no other record of it: an async HTTP /send or /webhook, answered
	// 202 "queued" (#3343). Ignored when Durable is nil.
	KeepUntilRun bool
	Run          func()
	// AskReqID names the foci_ask this injection is the RESULT of (empty for a
	// proactive injection that no ask produced). Ask-deferral is keyed to it:
	// a verdict for ask N is not a proactive interruption of ask N+1, so it is not
	// held behind it (#1712). Set by the ask tool's delivery path only.
	AskReqID string
	// Refused, if set, is called instead of Run when the inbox declines to run
	// an injection it already accepted: the agent is shutting down (#2059), or a
	// full queue refused its release from an ask or login hold (#2847). A caller
	// waiting on Run's effect is released rather than left waiting forever.
	// Enqueue itself does not call it: a false return is the caller's to handle.
	Refused func()
	// UserInput marks the injection as the user's own action — a foci_ask
	// answer (#2233). Envelope.Text carries the message so the steer path can
	// fold it; the injection steers like typed text, is never held by the
	// pending-work gate, and waits only for the user-turn gates. It never runs
	// the plan-cancel or pending-ask captures (injections skip them by
	// construction), and never answers a backend prompt.
	UserInput bool
	// SkipHolds marks a message sent within this agent (a spawn to its
	// parent or to another spawn, send_to_session between the agent's own
	// sessions, a [SPAWN RESULT], [DEPTH RESULTS]) or an async tool result
	// (#3114, Dick 2026-11-14). It skips the holds a system injection waits
	// for: it steers into a running user turn or adopted autonomous run
	// (Envelope.Text carries the message), and an open foci_ask does not
	// defer it. A running protected system turn is never steered (a work
	// turn is, #3120): the message runs
	// right after it (#2591). The usage hold and a CC re-login still hold
	// it. Background work with no run in flight still parks it, because a
	// system turn begun in that window swallows the coming autonomous run's
	// output (#1068); it then steers into that run when it starts, or runs
	// when the window closes (or the #2792 limit passes). With Text empty
	// (a reply_to=caller target turn, whose reply must be captured) it never
	// steers and skips only the ask hold.
	SkipHolds bool
	// Steered, if set, is called when the inbox folds the injection into a
	// running turn instead of running Run: the work Run would have done
	// around the turn (a chit, a completion hook) is done here. Only a
	// SkipHolds injection steers.
	Steered func()
}

// controlInjectTriggers are exempt from ask-deferral: they resume/drive the agent
// and must not be held behind a pending ask (which can outlive a compaction).
var controlInjectTriggers = map[string]bool{
	"compaction-resume": true,
	"plan-command":      true,
	TriggerRedelivery:   true,
}

// IsControlInjectTrigger reports whether an injection trigger is a control
// injection (exempt from ask-deferral).
func IsControlInjectTrigger(trigger string) bool { return controlInjectTriggers[trigger] }

// platformApp is the PlatformName reported by the native-app connection
// (internal/app.appConn.PlatformName). The app answers asks via interactive
// frames, so its typed messages bypass the typed-text ask-capture gates.
const platformApp = "app"

// platformName returns the originating platform ("telegram"/"discord"/"app")
// via the Driver's Connection, or "" when unavailable — a nil Driver or a
// Driver exposing no Connection (system-injected envelopes, non-interactive
// drivers, test stubs). "" never matches platformApp, so the default behaviour
// (capture typed answers) is preserved whenever the source can't be resolved.
func (e Envelope) platformName() string {
	if e.Driver == nil {
		return ""
	}
	conn := e.Driver.Connection()
	if conn == nil {
		return ""
	}
	return conn.PlatformName()
}

// Driver is the platform-side handle the per-session worker uses to set up
// rendering and lifecycle for a turn. Each platform bot supplies its own
// implementation (see telegram/discord packages).
//
// The agent worker is platform-agnostic: it batches Envelopes, calls
// Driver.Drive once per batch, and drains orphan steers/late extras as
// follow-up turns. The Driver owns everything platform-specific:
// renderer/tracker construction, sink wiring, cancellable turn context
// (for /stop), OnTurnEnd / OnTurnComplete lifecycle hooks, error
// sanitisation and logging.
type Driver interface {
	// WrapTurn invokes fn (which the agent supplies — typically a closure
	// over Agent.RunTurn) inside whatever platform-side lifecycle the
	// driver wants: typing-active flag, post-turn notification drain,
	// platform-specific OnTurnEnd / OnTurnComplete hooks, error
	// sanitisation, etc. The agent owns the cancellable turn ctx and
	// per-session cancellation; the platform owns its own ancillary
	// state.
	//
	// ctx is the per-turn cancellable context. Implementations may
	// consult ctx.Err() after fn returns to distinguish user cancellation
	// from genuine errors, or thread it into platform-side calls that
	// should cancel when the turn cancels.
	//
	// Implementations should:
	//   - flip any "turn active" indicator on entry and off via defer
	//   - run fn() to execute the turn
	//   - fire post-turn lifecycle hooks (drain notifications, OnTurnEnd,
	//     OnTurnComplete) in whatever order they prefer
	//   - return nil on user cancellation (ctx.Err() != nil after fn
	//     returned) since "Stopped." has already been delivered
	//   - return fn's error otherwise so the agent logs it
	WrapTurn(ctx context.Context, fn func() error) error

	// NewTurnSink constructs the per-turn rendering sink (renderer + tool
	// tracker + streaming sink) for a turn seeded by env. Returns the
	// sink plus a cleanup closure (typically renderer.Cleanup) that the
	// agent invokes via defer after the turn completes.
	//
	// Returning a nil sink signals that the platform can't render this
	// envelope — usually because env.Original isn't the platform's
	// expected message type (e.g. discord receiving a telegram envelope).
	// RunTurn skips silently in that case.
	NewTurnSink(env Envelope) (turnevent.Sink, func())

	// Connection exposes the platform's delivery interface. Used by the
	// agent for session-scoped sinks (late-delivery, notify flows),
	// platform-name discrimination in turn metadata, and cross-session
	// dispatch. Bots typically return themselves.
	Connection() platform.Connection
}

// SteerEntry is a buffered steer message together with the time it was
// received. Preserving receipt time lets orphaned steers (drained after a
// turn completes and rebuilt as follow-up turns) show accurate meta header
// timestamps. Automated carries Envelope.Automated through the buffer, so an
// orphan rebuilt by buildFollowUp keeps it and still never answers for the
// human (RunTurn's ask capture skips it). UserID, Username and ChatID are
// the sender's, and RecvText the text as a turn would record it
// (attributedText), for the recv row written when the turn drains it (#2661).
type SteerEntry struct {
	Text       string
	ReceivedAt time.Time
	Automated  bool
	UserID     string
	Username   string
	ChatID     int64
	RecvText   string
	// Ref names the platform message, so its delivery can be reported when
	// the entry is drained into the running turn (#2992). Zero = none.
	Ref delegator.InputRef
}

// InboxRefusedNotice is what a chat is told when Enqueue refuses a user message
// that the front end has already shown as sent (#2762).
const InboxRefusedNotice = "⚠️ That message was not delivered to the agent. Send it again."

// inboxChanSize is the per-session channel buffer. Matches the legacy
// MessageQueue default; over-quota sessions get drop+warn rather than
// blocking the receive path.
const inboxChanSize = 64

// compactionHoldPoll is how often the session worker re-checks IsCompacting
// while holding a dequeued envelope during a /compact turn (#856). Poll, not
// event-wait: clearCompacting has no broadcast and the IsCompacting latch
// self-heals, so a poll cannot miss-wake-wedge. Compaction is brief, so the
// added dispatch latency is bounded by one interval.
const compactionHoldPoll = 100 * time.Millisecond

// sessionInbox is one session's intake — channel, steer buffer, in-flight
// flag, worker goroutine lifecycle. Lazy-created in Agent.getOrCreateInbox
// on first Enqueue for that session key.
//
// Each session runs its own worker goroutine so different sessions on the
// same agent (e.g. multiple users in DMs) proceed in parallel. The worker
// is spawned exactly once via workerStarted (sync.Once) and lives until
// agent shutdown or until the session has been idle for 3h (#2283,
// inbox_evict.go): the reaper checks every 10 minutes and asks an idle
// session's worker to evict itself; the worker, at its idle point, stops,
// drops the a.inboxes entry and the session's refilling bookkeeping, and the
// next message on the key creates a new inbox and worker. A session with
// anything queued, held, deferred or running is never evicted, and an
// Enqueue that has found the inbox pins it (evictMu) until it has written.
type sessionInbox struct {
	// steered reports the refs of steer-buffer entries drained into the
	// running turn (#2992). nil = not reported.
	steered func(refs []delegator.InputRef)

	sk         string
	ch         chan Envelope
	steerMu    sync.Mutex
	steer      []SteerEntry
	turnActive atomic.Bool

	// injMu guards deferredInjects: proactive injections held while a foci_ask
	// was pending on this session, drained (re-enqueued) when THAT ask resolves.
	injMu           sync.Mutex
	deferredInjects []deferredInject

	// held is the list of injections parked by the pending-work gate (#2233),
	// in arrival order; entries whose own hold clears may run past still-held
	// earlier ones (a keepalive past a pending-held sibling — requirement 4).
	// Worker-goroutine-confined: every access (dispatchInject, releaseHeld,
	// refuseHeld) runs on the session worker, so no lock is needed.
	held []Envelope

	// heldGen counts parks. The gate watcher is armed for one generation;
	// ensureHeldWatch re-arms whenever an inject parks past it, so the watch
	// always covers every parked entry's OWN hold (#2233 review F1: a
	// keepalive parking behind a pending-held sibling must wake when its
	// adopted-run half clears, not when the sibling's hold does). Releases
	// need no bump: an unspent watch keeps covering the remaining entries,
	// and a spent one is stopped, so the next ensure re-arms on nil.
	// Worker-confined.
	heldGen      int
	heldWatchGen int

	// heldWatch is the gate watcher watching over `held` (worker-confined;
	// see inbox_gate.go). Started the moment an inject parks — wherever the
	// worker happens to be — and stopped when the list empties or its signal
	// is consumed.
	heldWatch *gateWatch

	// pending is the worker's queue (#2362): envelopes pulled off ch by a
	// drain but not yet run — user messages and injections alike — in
	// enqueue order. The worker runs its head before it reads ch again, so
	// an injection that an earlier drain pulled off the channel keeps its
	// place ahead of every user message enqueued after it. Written only by
	// the worker; pendMu is for InboxHasPendingInput's cross-goroutine read.
	pendMu  sync.Mutex
	pending []Envelope

	// usageHeld are the user messages the usage hold parked (#2491), in
	// arrival order; usageRelease is the tail of a released set, taken into
	// the batch its head starts. Worker-confined.
	usageHeld    []Envelope
	usageRelease []Envelope
	// usageHeldMu guards usageHeld: the worker writes it, and a bare /lb
	// (LimitBreakHeld, #3182) takes its newest message from another
	// goroutine. usageRelease stays worker-confined.
	usageHeldMu sync.Mutex
	// heldQueuedSeq is the enqSeq of the newest plain user message Enqueue
	// queued on ch while the usage hold held it (the worker parks it on
	// dequeue) (#3182, usage_hold_force.go).
	// userTakenThrough is the highest enqSeq of a user message the worker
	// has taken off its queue (takeUser); usageForceThrough is the highest a
	// bare /lb marked: a non-automated user message numbered at or below it
	// runs past the hold when the worker takes it. Both under usageHeldMu.
	heldQueuedSeq     atomic.Uint64
	userTakenThrough  uint64
	usageForceThrough uint64
	// userInjectForceThrough is the enqSeq a bare /lb covered for user
	// injections (an ask answer, a redelivery): one numbered at or below it
	// runs past the usage hold (userInjectForced, #3195). userInjectsHeld
	// counts the user injections parked on the held list, for LimitBreakHeld
	// (written by the worker in syncUsageHeldMirror).
	userInjectForceThrough atomic.Uint64
	userInjectsHeld        atomic.Int32
	// usageResume is set when a usage hold interrupted this session's turn:
	// the worker parks the hidden resume line at the head of usageHeld at
	// its next loop top (takeUsageResume). usageKick wakes an idle worker for
	// it. Neither goes through ch, so the resume line is never queued input
	// that a compaction guard or a steer could see.
	usageResume atomic.Bool
	usageKick   chan struct{}
	// usageForcing is set while the worker runs a batch headed by a
	// limit-break message (#3128): a hold start does not interrupt it
	// (interruptTurns reads it from the registry's goroutine).
	usageForcing atomic.Bool

	// busy is >0 while the worker is inside a turn (driveOnce for a user
	// batch, Inject.Run for an injection) — NOT during the waits around it.
	// holdActive reads it cross-goroutine to keep a turn the worker itself
	// runs from reading as a pending-work hold: the reporting half of the
	// gate only.
	busy atomic.Int32

	// pendingExempt is set while runInject runs an injection whose
	// pending-work hold ran out (#2792): RunInference begins that turn
	// PendingWorkExempt, so the backend does not refuse it for the same
	// background work the inbox gate just stopped waiting for.
	pendingExempt atomic.Bool

	workerStarted sync.Once

	// cancelMu guards turnCancel and waitCancel. turnCancel is set by the
	// session worker before each turn and cleared on turn return; waitCancel
	// is set while the worker waits for turn-limit slots (#2281) for a
	// queued batch and cleared once the slots are acquired. Agent.CancelSession
	// reads both under the mutex to fire /stop with race safety against the
	// worker's turn boundaries: firing waitCancel drops the still-waiting
	// batch, firing turnCancel stops the running turn. They never overlap on
	// one worker — waitCancel is cleared before the batch drives, at which
	// point turnCancel is still nil.
	cancelMu   sync.Mutex
	turnCancel context.CancelFunc
	waitCancel context.CancelFunc

	// injectCtx and injectCancel are set (under cancelMu) while runInject
	// runs an injection's turn (#3120 Q59: "/stop interrupts whatever turn
	// runs, system turns included"). CancelSession fires injectCancel; an
	// API-transport turn listens on injectCtx (bindInjectCancel), and a
	// delegated one is stopped by its backend's interrupt. Kept apart from
	// turnCancel, which names a running USER batch to the usage hold's
	// interrupt (inboxTurnsRunning).
	injectCtx    context.Context
	injectCancel context.CancelFunc

	// foldArmed is set while runInject runs an injection (#3120 Q60): when
	// that injection's turn begins, foldQueuedInjects folds the messages
	// within the agent queued right behind it into it, once.
	foldArmed atomic.Bool

	// enqSeq numbers the envelopes Enqueue puts on ch, user messages and
	// injections alike (the last number handed out; #3121). stopThrough is
	// the highest of those a /stop of a queued
	// batch covered: CancelSession sets it while it fires waitCancel. The
	// worker drops a user message numbered at or below it when it dequeues
	// one — a message accepted before the /stop that the waiting worker had
	// not yet pulled into the batch (Enqueue only queues on ch, and the
	// worker's select picks at random between that message and the /stop).
	// Without it such a message outlived the /stop and ran as a fresh turn
	// (#2337). Messages queued after the /stop are numbered above it and run.
	enqSeq      atomic.Uint64
	stopThrough atomic.Uint64

	// overflow holds SkipHolds injections that found ch full, in arrival
	// order; pumping says pumpOverflow is moving them onto ch (#3163,
	// inbox_overflow.go). Both under overflowMu.
	overflowMu sync.Mutex
	overflow   []Envelope
	pumping    bool

	// Idle eviction (#2283, inbox_evict.go). evictMu is read-locked by an
	// Enqueue from finding this inbox until it has written to it (pinInbox),
	// and write-locked (TryLock only) by tryEvictInbox, which sets evicted
	// under it; an evicted inbox is never written to again. evictReq carries
	// the reaper's request to the worker. lastUsed is when Enqueue last
	// accepted an envelope or the worker last finished a batch or an
	// injection (unix nanoseconds).
	evictMu  sync.RWMutex
	evicted  bool
	evictReq chan struct{}
	lastUsed atomic.Int64

	log *log.ComponentLogger
}

func newSessionInbox(sk string, lg *log.ComponentLogger) *sessionInbox {
	inb := &sessionInbox{
		sk:        sk,
		ch:        make(chan Envelope, inboxChanSize),
		evictReq:  make(chan struct{}, 1),
		usageKick: make(chan struct{}, 1),
		log:       lg,
	}
	inb.touch()
	return inb
}

func (inb *sessionInbox) appendSteer(e SteerEntry) {
	inb.steerMu.Lock()
	inb.steer = append(inb.steer, e)
	inb.steerMu.Unlock()
}

// steerEntryFor is the one Envelope→SteerEntry mapping for the steer buffer.
func steerEntryFor(env Envelope) SteerEntry {
	return SteerEntry{Text: env.Text, ReceivedAt: env.ReceivedAt, Automated: env.Automated,
		UserID: env.UserID, Username: env.Username, ChatID: env.ChatID, RecvText: attributedText(env), Ref: env.Ref}
}

// recordSteerRecv writes the recv row for a message that folded into the
// running turn as a steer (#2661). A folded message never becomes a turn of
// its own, so LogConversationRecv never sees it: this is its only record.
// Call it only once the fold has landed. A steer that falls back to the
// channel, and an API-mode orphan rebuilt by buildFollowUp, become a turn
// whose LogConversationRecv records them; recording them here as well would
// write the message twice. A later redelivery of a folded input (#2050) is
// not recorded again either (LogConversationRecv skips redeliveries).
//
// A steer only ever folds into a user turn (trySteer, #2591), so the row
// carries no turn kind, like the recv row of the turn it joined.
func recordSteerRecv(sk, userID, username string, chatID int64, text string) {
	if chatID == 0 {
		chatID = session.ChatIDFromKey(sk)
	}
	convo.Record(convo.Entry{
		Direction: "recv",
		UserID:    userID,
		Username:  username,
		ChatID:    chatID,
		Text:      text,
		Session:   sk,
	})
}

func (inb *sessionInbox) drainSteer() []SteerEntry {
	inb.steerMu.Lock()
	defer inb.steerMu.Unlock()
	if len(inb.steer) == 0 {
		return nil
	}
	out := inb.steer
	inb.steer = nil
	return out
}

// drainSteerTexts is the Steerer-shaped variant: returns text-only entries
// for use by turn.RunTurn's tool-boundary drain. Receipt timestamps are
// discarded — mid-turn paste doesn't render a meta header. The entries fold
// into the running turn here, so this is where each gets its recv row
// (#2661); entries drainSteer takes as orphans are recorded by their
// follow-up turn instead.
func (inb *sessionInbox) drainSteerTexts() []string {
	entries := inb.drainSteer()
	if len(entries) == 0 {
		return nil
	}
	out := make([]string, len(entries))
	var refs []delegator.InputRef
	for i, e := range entries {
		out[i] = e.Text
		recordSteerRecv(inb.sk, e.UserID, e.Username, e.ChatID, e.RecvText)
		if e.Ref.MessageID != "" {
			refs = append(refs, e.Ref)
		}
	}
	// Drained here, the entries join the running turn at a tool boundary
	// (#2992): they were steered into it.
	if inb.steered != nil && len(refs) > 0 {
		inb.steered(refs)
	}
	return out
}

// drainAvailable non-blockingly drains all immediately available envelopes
// from this session's channel. Used by the worker to batch consecutive
// messages into one turn.
func (inb *sessionInbox) drainAvailable() []Envelope {
	var out []Envelope
	for {
		select {
		case env := <-inb.ch:
			out = append(out, env)
		default:
			return out
		}
	}
}

// pushPending appends envs to the worker's queue (#2362), in order. A
// jumpQueue envelope (#3114) goes ahead of every entry that is not one.
func (inb *sessionInbox) pushPending(envs ...Envelope) {
	if len(envs) == 0 {
		return
	}
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	for _, env := range envs {
		if !env.jumpQueue {
			inb.pending = append(inb.pending, env)
			continue
		}
		i := 0
		for i < len(inb.pending) && inb.pending[i].jumpQueue {
			i++
		}
		inb.pending = slices.Insert(inb.pending, i, env)
	}
}

// unshiftPending puts envs, in order, at the head of the worker's queue
// (a bare /lb's released messages, LimitBreakHeld).
func (inb *sessionInbox) unshiftPending(envs ...Envelope) {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	inb.pending = slices.Insert(inb.pending, 0, envs...)
}

// popPending removes and returns the head of the worker's queue.
func (inb *sessionInbox) popPending() (Envelope, bool) {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	if len(inb.pending) == 0 {
		return Envelope{}, false
	}
	env := inb.pending[0]
	inb.pending[0] = Envelope{}
	inb.pending = inb.pending[1:]
	return env, true
}

// pendingHeadIsInject reports whether the head of the worker's queue is an
// injection: then it runs next, and no queued user message may join the
// batch or follow-up being built (#2362).
func (inb *sessionInbox) pendingHeadIsInject() bool {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	return len(inb.pending) > 0 && inb.pending[0].Inject != nil
}

// takePendingUsers removes every user message from the worker's queue and
// returns them in order; the injections stay queued, in their order (#2362:
// a user message at the head takes every queued user message into its batch,
// including those enqueued after a still-queued injection).
func (inb *sessionInbox) takePendingUsers() []Envelope {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	var users []Envelope
	kept := inb.pending[:0]
	for _, env := range inb.pending {
		if env.Inject == nil {
			users = append(users, env)
		} else {
			kept = append(kept, env)
		}
	}
	for i := len(kept); i < len(inb.pending); i++ {
		inb.pending[i] = Envelope{}
	}
	inb.pending = kept
	return users
}

// hasPendingUser reports whether the worker's queue holds a user message.
func (inb *sessionInbox) hasPendingUser() bool {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	for _, env := range inb.pending {
		if env.Inject == nil {
			return true
		}
	}
	return false
}

// takeAllPending empties the worker's queue (shutdown).
func (inb *sessionInbox) takeAllPending() []Envelope {
	inb.pendMu.Lock()
	defer inb.pendMu.Unlock()
	out := inb.pending
	inb.pending = nil
	return out
}

// setWaitCancel registers cancel as this inbox's queued-batch cancel — the
// handle CancelSession fires to drop a batch still waiting for turn-limit
// slots (#2281). Cleared by clearWaitCancel the moment the slots are acquired.
func (inb *sessionInbox) setWaitCancel(cancel context.CancelFunc) {
	inb.cancelMu.Lock()
	inb.waitCancel = cancel
	inb.cancelMu.Unlock()
}

// clearWaitCancel unregisters the queued-batch cancel (see setWaitCancel).
func (inb *sessionInbox) clearWaitCancel() {
	inb.cancelMu.Lock()
	inb.waitCancel = nil
	inb.cancelMu.Unlock()
}

// claimWaitCancel atomically unregisters the queued-batch cancel handle and
// reports whether its wait was already cancelled — i.e. whether a /stop
// whose CancelSession already returned true landed while the batch's slots
// were being granted. CancelSession fires the handle under the same mutex,
// so the two cannot miss each other: a true here must be honoured (the
// batch is dropped, its slots released); a false means no /stop can find
// the handle anymore and the batch may drive.
func (inb *sessionInbox) claimWaitCancel(waitCtx context.Context) bool {
	inb.cancelMu.Lock()
	defer inb.cancelMu.Unlock()
	inb.waitCancel = nil
	return waitCtx.Err() != nil
}

// --- Agent integration ---

// SetInboxBackend installs a custom backend resolver. Production code does
// not need this — Agent.Enqueue resolves backends via DelegatedManager
// directly. Tests use this to inject mock delegators without constructing
// a full DelegatedManager.
func (a *Agent) SetInboxBackend(fn func(ctx context.Context, sk string) (delegator.Delegator, error)) {
	a.inboxBackend = fn
}

// SetInboxSteerMode toggles urgent-steer dispatch. When true, mid-turn
// text-only messages route via Backend.ImmediateInject(SourceSteer) (CC-backend) or
// the steer buffer (API-backend). When false, all messages queue to the
// next turn (matches legacy steer_mode=false). Set during agent setup
// from config; default false.
func (a *Agent) SetInboxSteerMode(v bool) {
	a.inboxSteerMode = v
}

// StartInbox initialises the inbox subsystem. ctx is the parent context
// for all per-session worker goroutines — workers exit on its
// cancellation. Idempotent: subsequent calls are no-ops.
//
// Must be called before Enqueue; otherwise envelopes will be buffered in
// orphaned inboxes that never spawn workers (defensive: routing still
// works, the buffer just doesn't drain until StartInbox runs).
func (a *Agent) StartInbox(ctx context.Context) {
	a.inboxesMu.Lock()
	defer a.inboxesMu.Unlock()
	if a.inboxStarted {
		return
	}
	ctx, a.inboxCancel = context.WithCancel(ctx)
	a.inboxCtx = ctx
	if a.inboxes == nil {
		a.inboxes = make(map[string]*sessionInbox)
	}
	a.inboxStarted = true
	// Spawn workers for any inboxes that were created before
	// StartInbox (defensive: tests sometimes Enqueue before Start).
	for _, inb := range a.inboxes {
		inb := inb
		inb.workerStarted.Do(func() {
			go a.sessionWorker(a.inboxCtx, inb)
		})
	}
	// Idle-inbox reaper (#2283): exits with the workers on ctx.
	go a.inboxReaper(ctx)
}

// StopInbox ends the session workers and the idle reaper, for the live stop
// of this one agent (#2787); the rest of the process runs on. Call it after
// the agent's turns have drained and its backends closed: an envelope
// enqueued afterwards is never processed (the agent is no longer
// registered, so nothing routes to it). The inbox is not started again.
func (a *Agent) StopInbox() {
	a.inboxesMu.Lock()
	cancel := a.inboxCancel
	a.inboxesMu.Unlock()
	if cancel != nil {
		cancel()
	}
}

// Enqueue accepts a fully-resolved envelope and routes it to the right
// per-session inbox. The session inbox + worker are lazy-created on first
// call for a given session key, and recreated after an idle eviction
// (#2283): Enqueue pins the inbox it found (pinInbox) until it has written,
// so an envelope is never left on an evicted inbox and is processed exactly
// once. An accepted envelope marks the session used (touch). Enqueue never
// blocks on a full channel, and its pin holds up no other session.
//
// Enqueue is THE entry point for input to an agent session — the "when" half
// of the pair it forms with delegator.ImmediateInject (the "how": the raw
// write to the backend, which Enqueue's routing and the turn transport call
// once dispatch is safe). Anything that wants a session to process input —
// platform messages, system injections, HTTP sends — comes through here so it
// serialises with in-flight turns, defers behind pending asks, and holds
// through compaction. Only the routing below (urgent steer) and the turn
// transport reach ImmediateInject directly.
//
// Routing:
//
//	in-flight user turn + text-only + CC   → Backend.ImmediateInject(SourceSteer)
//	in-flight protected turn (#2591)       → push to channel (runs after it)
//	in-flight + text-only + API backend    → AppendSteer (drained at tool boundary)
//	user-input injection (an ask answer)   → the same steer paths, else push to channel (#2233)
//	otherwise (idle, or has attachments)   → push to session's channel
//
// A front end that has already shown a user's message as sent reports a false
// result in that chat, with InboxRefusedNotice (#2762).
//
// Returns true when the envelope was accepted — queued, dispatched, or
// intentionally consumed (steer, plan-cancel, ask answer, re-login code) —
// and false when it was dropped (empty session key, full queue, failed
// dispatch). Fire-and-forget callers may ignore the result;
// callers that wait on the envelope's effect (EnqueueInjectWait) must not.
//
// Drops envelopes with empty session keys (logged) — caller is expected
// to resolve the session key before calling Enqueue.
func (a *Agent) Enqueue(env Envelope) (accepted bool) {
	if env.SessionKey == "" {
		a.logger().Warnf("inbox: enqueue with empty session key, dropping (text=%dB)", len(env.Text))
		return false
	}
	// A limit-break message (#3128) loses its word here, before anything
	// reads or stores its text: the agent sees only the user's own words.
	markUsageForce(&env)
	if a.enqueueObserver != nil {
		a.enqueueObserver(env)
	}

	// CC re-login gate (#843). A 401 on a Claude Code account's credential
	// pauses every agent on that account (Account.Login, #3104) while
	// an automated re-login runs. DelegatedManager != nil
	// is the cheap "this is a delegated (CC) agent" test — it avoids spinning up
	// a backend just to classify. The one capture window diverts the triggering
	// agent's next message as the pasted-back login code; everything else
	// queues straight to the worker, which holds dispatch until the gate
	// releases (#1932 — this used to drop, after the front end had already
	// shown the message as sent). Mid-turn routing (steer, plan-cancel, ask
	// capture) is skipped: the backend it would write to cannot authenticate.
	// Only a human's user message can be the code. An injection (a plain HTTP
	// /send, a proactive warning) has no Text, and capturing one submitted an
	// empty code and failed the attempt (#2384). A choice-carrying HTTP /send
	// (#1318) is a user envelope WITH Text, so it is excluded by Automated
	// unless the caller declared a human sender (#1130). An explicitly-queued
	// message (SteerNever) is a turn, never the code — the same carve-out as
	// plan-cancel and ask capture below.
	// The code comes from a chat that has the sign-in link. A user message in
	// any other chat gets the same link repeated there and is held; that
	// chat's next user message is then the code (#3011). The same test of a
	// user-typed message guards both, so background and system sources never
	// cause a repeat.
	reloginHold := false
	if g := a.loginGate(env.SessionKey); a.UsesCCLogin() && g.Active() {
		if env.Inject == nil && !env.Automated && env.Steer != platform.SteerNever &&
			strings.TrimSpace(env.Text) != "" {
			if g.CaptureCode(a.AgentID, env.SessionKey, env.Text) {
				a.logger().Infof("inbox: captured CC login code sk=%s", env.SessionKey)
				return true
			}
			if g.OfferLink(a.AgentID, env.SessionKey, a.ReloginLinkTarget) {
				a.logger().Infof("inbox: repeated the CC sign-in link sk=%s", env.SessionKey)
			}
		}
		reloginHold = true
	}

	inb := a.pinInbox(env.SessionKey)
	defer inb.evictMu.RUnlock()
	defer func() {
		if accepted {
			inb.touch()
		}
	}()

	// Injections skip all user-message routing (plan-cancel, ask-capture, steer)
	// — they are system turns, not user input. Queue straight to the worker.
	// The ONE exception is a user-input injection (an ask answer, #2233): it
	// takes the steer path a typed message takes before queueing.
	if env.Inject != nil {
		return a.enqueueInjection(inb, env, reloginHold)
	}
	if reloginHold {
		a.storeQueuedInput(&env)
		env.enqSeq = inb.enqSeq.Add(1)
		select {
		case inb.ch <- env:
			a.logger().Infof("inbox: holding message during CC re-login sk=%s (%dB)", env.SessionKey, len(env.Text))
			a.reportDelivery(env.SessionKey, envRefs(env), DeliveryQueued, "")
			return true
		default:
			a.logger().Warnf("inbox: queue full for sk=%s during CC re-login, dropping message (%dB)", env.SessionKey, len(env.Text))
			a.forgetQueuedInput(env)
			return false
		}
	}

	// Usage hold (#2491): a user message must not steer into, answer for or
	// cancel the plan of the turn running now (a keepalive, a remind fire,
	// or one being interrupted). It goes to the worker, which parks it. A
	// held message restored after a restart never steers either: it runs as
	// its own turn, which takes it off the restart store. So does a message
	// restored from the queued-input store and a restart's resume line
	// (#2999): each is a turn of its own, never a fold.
	//
	// A limit-break message (#3128) is not held: it takes the normal routing
	// below, so it steers into a running work turn (#3120 Q57, e.g. the remind
	// wake a hold lets through) instead of waiting it out, and still waits
	// out a protected turn as any user message does (trySteer). #3131: it
	// used to queue here and wait ten minutes behind a wake turn.
	if (a.usageHoldsTrigger(env.SessionKey, "user", false) && !env.usageForce) || env.usageHeldID != "" || env.queuedID != "" || env.restartResume {
		fresh := env.usageHeldID == "" && env.queuedID == "" && !env.restartResume && !env.Automated
		a.storeQueuedInput(&env)
		env.enqSeq = inb.enqSeq.Add(1)
		if fresh {
			inb.heldQueuedSeq.Store(env.enqSeq)
		}
		select {
		case inb.ch <- env:
			a.reportDelivery(env.SessionKey, envRefs(env), DeliveryQueued, "")
			return true
		default:
			a.logger().Warnf("inbox: queue full for sk=%s during a usage hold, dropping message (%dB)", env.SessionKey, len(env.Text))
			a.forgetQueuedInput(env)
			return false
		}
	}

	isActive := a.sessionTurnActive(inb, env.SessionKey)
	// Compaction hold (#856): a /compact turn is rewriting CC's transcript.
	// Steering or folding a message now makes CC absorb the raw text into the
	// compaction turn (it arrives unframed — no [meta] header). Route to the
	// channel instead; the worker dispatches it as a clean fresh turn once
	// compaction completes.
	compacting := a.IsCompacting(env.SessionKey)

	// Plan-cancel-by-message (#858). A pending ExitPlanMode permission blocks the
	// session: CC waits for Allow/Deny and ignores stdin until it answers. UNLIKE
	// normal permissions — which keep queuing behind WaitForPermission — a typed
	// message during plan approval is revision feedback: deny the plan with the
	// text so CC revises and re-presents, and edit the buttons away (handled by
	// the prompt's cancel listener). Runs before steer/queue routing so it catches
	// the message whether steer mode is on (would otherwise hit ignored stdin) or
	// off (would otherwise queue). Attachments / empty text fall through.
	//
	// SteerNever carve-out: a message the sender explicitly marked "queue" is a
	// turn, not feedback — it must not be consumed here. It queues below and
	// waits for the plan flow (and turn) to resolve.
	//
	// Automated carve-out: a send that did not declare a human sender must not
	// deny the plan on the human's behalf (see Envelope.Automated).
	if isActive && env.Steer != platform.SteerNever && !env.Automated && env.Text != "" && len(env.Attachments) == 0 {
		if be, err := a.resolveSessionBackend(a.inboxCtx, env.SessionKey); err == nil && be != nil {
			if pr, ok := delegator.As[delegator.PlanResponder](be); ok {
				if reqID := pr.HasPendingPlanPermission(); reqID != "" {
					if err := pr.CancelPlanWithFeedback(reqID, env.Text); err != nil {
						a.logger().Warnf("inbox: plan-cancel-by-message failed sk=%s reqID=%s: %v (falling through)", env.SessionKey, reqID, err)
					} else {
						a.logger().Infof("inbox: plan approval cancelled by follow-up message sk=%s reqID=%s", env.SessionKey, reqID)
						a.reportDelivery(env.SessionKey, envRefs(env), DeliveryPlanFeedback, a.LiveTurnID(env.SessionKey))
						return true
					}
				}
			}
		}
	}

	// Pending-ask-by-message (#884). When a foci_ask is pending (and not /paused)
	// for this session, a typed reply is an ANSWER to it — even while a turn is in
	// flight. Without this, an active turn makes the message steer-eligible below
	// and it folds into the running turn (SourceSteer) instead of answering the
	// ask: the answer-capture in run_turn.go only fires on the IDLE path of a NEW
	// turn, so a pending ask would otherwise lose to ANY in-flight turn (e.g. the
	// user multitasking with the agent while a quiz ask waits). Runs before steer
	// routing, mirroring plan-cancel above; /pause is the escape hatch to steer
	// mid-ask. Idle messages fall through to the channel → run_turn's own capture
	// (gated on isActive here so we don't double-handle the idle case).
	//
	// Platform carve-out: the native app delivers ask-answers out-of-band via
	// interactive-form frames (InteractiveResponse → handleBatchResponse), so a
	// typed message there is ALWAYS meant for the agent, never an answer. Skip
	// typed-text capture for app-sourced turns so quizzes don't swallow ordinary
	// app messages (telegram/discord still capture, since their only "Other"
	// free-text answer channel IS a typed reply).
	//
	// SteerNever carve-out: an explicitly-queued message is a turn, never an
	// answer — same rationale as the plan-cancel carve-out above. Automated
	// carve-out: likewise, an automated send never answers for the human.
	if isActive && env.Steer != platform.SteerNever && !env.Automated && env.Text != "" && len(env.Attachments) == 0 && env.platformName() != platformApp &&
		a.AskRouter != nil && a.AskRouter.PendingForSession != nil && a.AskRouter.HandleResponse != nil {
		if reqID := a.AskRouter.PendingForSession(env.SessionKey); reqID != "" &&
			!(a.AskRouter.IsPaused != nil && a.AskRouter.IsPaused(env.SessionKey)) {
			if answer := strings.TrimSpace(env.Text); answer != "" {
				a.logger().Debugf("inbox: routing mid-turn typed reply to pending ask sk=%s req=%s", env.SessionKey, reqID)
				a.AskRouter.HandleResponse(reqID, answer)
				return true
			}
		}
	}

	if a.trySteer(inb, env, isActive, compacting) {
		return true
	}

	// Push to this session's channel; drop with warning if full. Stored
	// first (#2999): a restart before its turn starts runs it then.
	a.storeQueuedInput(&env)
	env.enqSeq = inb.enqSeq.Add(1)
	select {
	case inb.ch <- env:
		if isActive {
			// It waits for the running turn (#2992); the turn it then
			// starts or joins is reported when that happens.
			a.reportDelivery(env.SessionKey, envRefs(env), DeliveryQueued, "")
		}
		return true
	default:
		a.logger().Warnf("inbox: queue full for sk=%s, dropping message (%dB)", env.SessionKey, len(env.Text))
		a.forgetQueuedInput(env)
		return false
	}
}

// sessionTurnActive reports whether a turn is active on inb's session for
// Enqueue's routing: the worker's own turnActive flag (flipped on
// primary-written, #777) or, on a delegated agent, a backend turn in flight the
// worker is not driving — an adopted autonomous run, whose registration a
// fresh turn would clobber (#1274). The backend flag flips at primary-written
// time for a normal turn — the same instant inb.turnActive does — so this adds
// no new pre-primary steer window, only the autonomous case.
func (a *Agent) sessionTurnActive(inb *sessionInbox, sk string) bool {
	if inb.turnActive.Load() {
		return true
	}
	if a.DelegatedManager == nil {
		return false
	}
	return a.DelegatedManager.BackendTurnInFlight(sk)
}

// trySteer is Enqueue's urgent-steer block, extracted so a user-input injection
// (an ask answer, #2233) can take the identical path. When env is
// steer-eligible — a turn active, steer mode on (the per-message
// SteerAlways/SteerNever preference applied), not compacting, and text or
// foldable attachments present — it dispatches to the backend
// (ImmediateInject(SourceSteer)) or the API steer buffer and reports whether
// the message was consumed. A declined or failed steer returns false so the
// caller falls back to the channel, exactly as a user message does: steering is
// an optimisation, never a place to lose input.
func (a *Agent) trySteer(inb *sessionInbox, env Envelope, active, compacting bool) bool {
	// Per-message preference beats the agent's steer_mode config: SteerAlways
	// steers even with the config off, SteerNever queues even with it on. The
	// compaction hold still applies — a SteerAlways message can't be folded
	// into a compaction transcript.
	steerMode := a.steerMode()
	switch env.Steer {
	case platform.SteerAlways:
		steerMode = true
	case platform.SteerNever:
		steerMode = false
	}
	hasAttachments := len(env.Attachments) > 0
	if !(steerMode && active && !compacting && (env.Text != "" || hasAttachments)) {
		return false
	}
	// A running protected system turn is never steered (#2591, Dick's ruling
	// 2026-10-31): the message queues and runs as its own turn once the
	// keepalive / reflection / cron / notification turn ends. A work turn
	// (#3120 Q57: a spawn result, inter-session reply, remind wake or
	// compaction wake) is not protected, so the message steers into it.
	if a.DelegatedManager.ProtectedTurnInFlight(env.SessionKey) {
		a.logger().Infof("inbox: message waits for the in-flight protected system turn sk=%s — not steering into it (#2591)", env.SessionKey)
		return false
	}
	be, err := a.resolveSessionBackend(a.inboxCtx, env.SessionKey)
	switch {
	case err != nil && hasAttachments:
		a.logger().Warnf("inbox: backend lookup failed sk=%s: %v (queueing message with attachments for a fresh turn)", env.SessionKey, err)
	case err != nil:
		a.logger().Warnf("inbox: backend lookup failed sk=%s: %v (falling back to buffer)", env.SessionKey, err)
		inb.appendSteer(steerEntryFor(env))
		a.reportDelivery(env.SessionKey, envRefs(env), DeliveryQueued, "")
		return true
	case be == nil && hasAttachments:
		// API mode: the steer buffer is text-only, so a message with
		// attachments waits for a fresh turn.
	case be == nil:
		// API-mode fallback: buffer for next tool-boundary drain.
		inb.appendSteer(steerEntryFor(env))
		a.logger().Debugf("inbox: buffered steer sk=%s %dB", env.SessionKey, len(env.Text))
		// Waits in the steer buffer: steered when drained at a tool
		// boundary, else a follow-up turn of its own (#2992).
		a.reportDelivery(env.SessionKey, envRefs(env), DeliveryQueued, "")
		return true
	case !a.backendSteersMidTurn():
		// The backend cannot fold a message into a running turn (opencode,
		// #3115): the message goes to the queue and runs as the next turn,
		// in arrival order. Never aborts the running turn to deliver it.
		a.logger().Debugf("inbox: backend has no mid-turn steer sk=%s — queueing for the next turn", env.SessionKey)
	default:
		if a.steerToBackend(be, env) {
			return true
		}
	}
	return false
}

// enqueueInjection routes one injection into the session's queue. A user-input
// injection (an ask answer, #2233) first takes the steer path a typed message
// takes — when a turn is in flight and steer mode is on it folds into the
// running turn, with the same compaction carve-out and the same declined-steer
// fallback to the queue. It never runs the plan-cancel (#858) or pending-ask
// (#884) captures: those live in the user-message path above, which injections
// skip; an ask answer IS the answer, not a reply to be captured. Skipped under
// a re-login hold, as for user messages — the backend it would write to cannot
// authenticate.
func (a *Agent) enqueueInjection(inb *sessionInbox, env Envelope, reloginHold bool) bool {
	// A message within this agent or an async tool result (#3114) steers
	// into a running user turn or adopted run, like typed text; otherwise it
	// queues, and the worker runs it after the turn in flight.
	if env.Inject.SkipHolds && !reloginHold && a.steerPeerInject(inb, env) {
		return true
	}
	// On a backend with no native mid-turn steer (Q45) it is never steered:
	// it runs right after the current turn, ahead of the queue.
	if env.Inject.SkipHolds && !a.backendSteersMidTurn() {
		env.jumpQueue = true
	}
	if env.Inject.UserInput && !reloginHold {
		active := a.sessionTurnActive(inb, env.SessionKey)
		if a.trySteer(inb, env, active, a.IsCompacting(env.SessionKey)) {
			// A restored copy reached the model: it leaves the store.
			a.forgetUsageHeld(env)
			return true
		}
	}
	// A user injection with a serialisable form (an ask answer) is stored
	// from here until it runs (runInject forgets it), so a restart while it
	// queues or waits at any gate (usage hold, re-login, compaction, an open
	// ask) does not lose it (#3197). RestoreUsageHeld brings it back. So is
	// one whose producer asks for it (KeepUntilRun: an async HTTP send whose
	// caller was told "queued", #3343), which also covers the shutdown drain
	// declining to run it.
	if (userInject(env.Inject) || env.Inject.KeepUntilRun) && env.Inject.Durable != nil {
		a.storeUsageHeld(&env)
	}
	// Numbered in the same series as user messages, so a release can keep
	// held injections and held user messages in arrival order (#3121).
	env.enqSeq = inb.enqSeq.Add(1)
	// A SkipHolds injection that finds the channel full waits in the
	// overflow list instead of being dropped (#3163, inbox_overflow.go).
	if !a.sendInjection(inb, env) {
		a.forgetUsageHeld(env) // dropped, as a user message is (forgetQueuedInput)
		return false
	}
	return true
}

// steerToBackend folds env into the backend's in-flight turn
// (ImmediateInject(SourceSteer)). It returns false when the message must go to
// the channel instead: its attachments can't ride a fold on this backend, the
// turn ended underneath it, or the dispatch failed.
func (a *Agent) steerToBackend(be delegator.Delegator, env Envelope) bool {
	inj, ok := a.steerInject(be, env)
	if !ok {
		a.logger().Infof("inbox: mid-turn message with %d attachment(s) can't fold into the running turn on this backend sk=%s — queueing for a fresh turn", len(env.Attachments), env.SessionKey)
		return false
	}
	// User input folding into the running turn: its reply shows typing
	// (#2320). The turn is never a protected one (trySteer, #2591), but may be a
	// work turn (#3120) or an
	// adopted run whose typing was off. Restored below if the fold does not
	// land. A SkipHolds message (#3114) is not user input: it leaves typing as
	// the running turn set it.
	userInput := isUserSteer(env)
	var prevTyping bool
	if userInput {
		prevTyping = a.DelegatedManager.SetTypingAllowed(env.SessionKey, true)
	}
	err := be.ImmediateInject(a.inboxCtx, inj)
	if err != nil && userInput {
		a.DelegatedManager.SetTypingAllowed(env.SessionKey, prevTyping)
	}
	switch {
	case err == nil:
		a.logger().Debugf("inbox: urgent dispatch sk=%s sent %dB attachments=%d", env.SessionKey, len(inj.Text), len(inj.Attachments))
		if userInput {
			a.noteUserInputDelivered(env.SessionKey)
		}
		if env.Inject == nil && !env.Automated {
			a.jitOnSteeredUserMessage(env.SessionKey, env.Text) // #3175
		}
		a.reportDelivery(env.SessionKey, envRefs(env), DeliverySteered, a.LiveTurnID(env.SessionKey))
		// The sender's text as a turn records it (attributedText), not
		// inj.Text: a fresh turn's recv row holds what the sender wrote, not
		// the attachment notes prepended to it.
		recordSteerRecv(env.SessionKey, env.UserID, env.Username, env.ChatID, attributedText(env))
		return true
	case errors.Is(err, delegator.ErrTurnNotInFlight):
		// The turn finished between the turnActive check and the inject
		// landing. Re-route to the normal idle path so the message starts a
		// properly-tracked turn instead of an untracked one inside the
		// backend.
		a.logger().Debugf("inbox: steer raced turn completion sk=%s, re-routing to idle path", env.SessionKey)
	default:
		// Steering is an optimisation, never a place to lose input: a failed
		// dispatch (dead stdin, protocol error) falls through to the channel
		// push, so the message runs as a fresh turn once the worker gets to it
		// instead of being dropped.
		a.logger().Warnf("inbox: urgent dispatch sk=%s failed: %v — queueing for a fresh turn instead", env.SessionKey, err)
	}
	return false
}

// isUserSteer reports whether a steer of env carries the user's input: a
// platform message or an ask answer (#2233). A SkipHolds injection (#3114) is
// not: it neither turns typing on nor asks for a prompt suggestion.
func isUserSteer(env Envelope) bool {
	return env.Inject == nil || env.Inject.UserInput
}

// steerInject builds the SourceSteer inject for env. A text-only message is
// its text. A message with attachments folds only on a
// delegator.FoldAttachmentCarrier that accepts every binary attachment
// (#2099); ok is false otherwise. Its attachments get the same normalisation as
// a fresh turn's (prepareAttachments): converted documents lead the text, then
// the saved-to-disk notes, then the sender's text.
func (a *Agent) steerInject(be delegator.Delegator, env Envelope) (inj delegator.Inject, ok bool) {
	inj = delegator.Inject{Source: delegator.SourceSteer, Text: env.Text,
		PromptSuggestion: a.wantsPromptSuggestion(isUserSteer(env), env.SessionKey), PromptSuggestionMaxUsage: a.promptSuggestionMaxUsage()}
	if env.Ref.MessageID != "" {
		inj.Refs = []delegator.InputRef{env.Ref}
	}
	if len(env.Attachments) == 0 {
		return inj, true
	}
	carrier, isCarrier := delegator.As[delegator.FoldAttachmentCarrier](be)
	if !isCarrier {
		return inj, false
	}
	var texts []string
	for _, pa := range a.prepareAttachments(env.SessionKey, env.Attachments) {
		if pa.Text != "" {
			texts = append(texts, pa.Text)
			continue
		}
		if !carrier.FoldsAttachment(pa.MimeType) {
			return delegator.Inject{}, false
		}
		inj.Attachments = append(inj.Attachments, delegator.Attachment{MimeType: pa.MimeType, Data: pa.Data})
	}
	for _, t := range []string{attachmentPathNotes(env.Attachments), env.Text} {
		if t != "" {
			texts = append(texts, t)
		}
	}
	inj.Text = strings.Join(texts, "\n\n")
	if inj.Text == "" && len(inj.Attachments) == 0 {
		// Nothing survived normalisation; let a fresh turn say so.
		return delegator.Inject{}, false
	}
	return inj, true
}

// EnqueueInjectWait enqueues a system injection on sessionKey's inbox and
// blocks until its run closure has completed (or ctx ends). This is the
// synchronous counterpart of enqueueing an Envelope with Inject set: the
// injection serialises with the session's platform turns and defers behind a
// pending foci_ask, so system input never steers an in-flight turn — while
// the caller still gets "the turn has finished" semantics (HTTP /send --sync,
// reflection/keepalive passes that must complete before their scheduler
// continues).
//
// Must NOT be called from the session's own inbox worker (an Inject.Run
// closure or a platform Driver turn): the worker cannot dequeue the new
// envelope while blocked here, so the wait would deadlock. Worker-context
// and nested-turn callers (e.g. the pre-compaction memory hook, which runs
// inside the outer turn's post-turn phase) call HandleMessage directly.
//
// Returns ctx.Err() if ctx ends first; the injection still runs when the
// worker reaches it (Run closures are not cancellable once queued). Returns
// ErrShuttingDown if the worker declined to run it because the agent is
// draining (#2059), and an error if the inbox refused it, at enqueue or at
// release from a hold (#2847).
func (a *Agent) EnqueueInjectWait(ctx context.Context, sessionKey, trigger string, run func()) error {
	done := make(chan struct{})
	refused := make(chan struct{})
	accepted := a.Enqueue(Envelope{
		SessionKey: sessionKey,
		Inject: &InjectMeta{Trigger: trigger, HoldPermit: usagehold.Permitted(ctx), Run: func() {
			defer close(done)
			run()
		}, Refused: func() { close(refused) }},
	})
	rejected := fmt.Errorf("inbox rejected injection for session %s (trigger=%s)", sessionKey, trigger)
	if !accepted {
		return rejected
	}
	select {
	case <-done:
		return nil
	case <-refused:
		// Only a full queue refuses while the inbox is still running (#2847).
		// ErrShuttingDown tells a caller that the next process re-fires this.
		if !a.ShuttingDown() && a.inboxCtx != nil && a.inboxCtx.Err() == nil {
			return rejected
		}
		return ErrShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
}

// resolveSessionBackend returns the delegated backend for sk, or nil for
// API-mode sessions. Test seam: SetInboxBackend overrides this; production
// uses DelegatedManager directly.
func (a *Agent) resolveSessionBackend(ctx context.Context, sk string) (delegator.Delegator, error) {
	if a.inboxBackend != nil {
		return a.inboxBackend(ctx, sk)
	}
	if a.DelegatedManager != nil {
		return a.DelegatedManager.Get(ctx, sk)
	}
	return nil, nil
}

// loginGate is the gate of the interactive login of sessionKey's account
// (Account.Login). Never nil.
func (a *Agent) loginGate(sessionKey string) *relogin.Gate {
	return a.AccountFor(sessionKey).Login()
}

// UsesCCLogin reports whether this agent runs on a Claude Code credential
// that a login gate (Account.Login) guards: a delegated agent whose backend declares CapRelogin
// (ReloginTrigger is set only then). Only these agents are held by a Claude
// Code login (#3014, Dick 2026-11-10): API agents and the codex and opencode
// backends do not use that credential, so a CC login neither holds their
// messages, pauses their injections, marks them unavailable, nor blocks their
// background work, and their turns say nothing about whether it works again.
func (a *Agent) UsesCCLogin() bool {
	return a.DelegatedManager != nil && a.ReloginTrigger != nil
}

// reloginHoldClosed reports whether a CC re-login is in progress on an agent
// that uses the CC login (#843/#1932): its account's OAuth credential is dead
// until it completes, so dispatching now would only 401 again. Other agents
// are never held (UsesCCLogin).
func (a *Agent) reloginHoldClosed(sk string) bool {
	return a.UsesCCLogin() && a.loginGate(sk).Active()
}

// reloginPendingAttempt reports, for an agent that uses the CC login, the
// current re-login attempt number and whether a login is pending (#2384).
// Other agents: false, so their turns never end the pending state (#3014).
func (a *Agent) reloginPendingAttempt(sk string) (uint64, bool) {
	if !a.UsesCCLogin() {
		return 0, false
	}
	return a.loginGate(sk).PendingAttempt()
}

// retryReloginAfterUserTurn starts one new login attempt when a user-typed
// message's turn met an auth failure while a login was pending: the link of
// the last attempt expired, and the user is here now (#3015, Dick
// 2026-11-10). The new link goes to this message's chat. An automated
// envelope (an HTTP /send without the human declaration, a restart or usage
// resume) is not the user, so it starts nothing, like every background and
// system source (#3006). Whether the turn met a failure, and whether another
// attempt started meanwhile, the gate decides (StartAfterUserFailure).
func (a *Agent) retryReloginAfterUserTurn(env Envelope, attempt uint64) {
	if env.Inject != nil || env.Automated || a.ReloginRetry == nil {
		return
	}
	if a.ReloginRetry(env.SessionKey, attempt) {
		a.logger().Infof("inbox: a user message met the expired CC login: new attempt sk=%s", env.SessionKey)
	}
}

// reloginHeldBy is the deferredInject.heldBy tag for an injection paused while
// a CC login is pending (#2384). A NUL prefix keeps it apart from any ask
// requestID.
const reloginHeldBy = "\x00relogin"

// DrainReloginDeferred re-enqueues every injection paused while a login of
// acct was pending, on all of this agent's sessions on acct (#2384).
// Registered with acct's login gate's OnComplete by each agent that uses the
// CC login, on its first injection paused for that account.
func (a *Agent) DrainReloginDeferred(acct *account.Account) {
	a.inboxesMu.Lock()
	keys := make([]string, 0, len(a.inboxes))
	for sk := range a.inboxes {
		keys = append(keys, sk)
	}
	a.inboxesMu.Unlock()
	for _, sk := range keys {
		if a.AccountFor(sk) == acct {
			a.DrainDeferredInjects(sk, reloginHeldBy)
		}
	}
}

// waitReloginGate blocks while a CC re-login is in progress for an agent that
// uses the CC login (#843/#1932, #3014). Its account's OAuth credential is dead until it completes,
// so dispatching now would only 401 again; the envelope is held instead and
// runs once the gate releases (success or abort — the driver always releases).
// Event-driven via the gate's Released. Returns false if ctx ends while waiting.
func (a *Agent) waitReloginGate(ctx context.Context, sk string) bool {
	if !a.UsesCCLogin() {
		return true
	}
	g := a.loginGate(sk)
	if g.Active() {
		log.Extra("inbox", "gate_wait sk=%s reason=cc_relogin — holding dispatch until re-login ends (#1932)", sk)
	}
	for g.Active() {
		select {
		case <-ctx.Done():
			return false
		case <-g.Released():
		}
	}
	return true
}

// refuseDroppedInject and the pending-work gate machinery it serves live in
// inbox_gate.go.

// InboxTurnActive reports whether the given session has a turn in flight,
// according to the per-session inbox flag. Returns false for unknown
// sessions. Used by tests and diagnostics.
func (a *Agent) InboxTurnActive(sk string) bool {
	inb := a.lookupInbox(sk)
	if inb == nil {
		return false
	}
	return inb.turnActive.Load()
}

// InboxHasPendingInput reports whether the session has user input waiting —
// queued envelopes on the channel, a user message on the worker's queue
// (#2362), or buffered steer text not yet
// drained. Used by the #845 compaction-resume nudge to avoid self-injecting
// when the user already queued a follow-up (which drives continuation itself).
//
// Best-effort: a message racing in just after this check is harmless — it
// simply queues behind the resume nudge and runs next.
func (a *Agent) InboxHasPendingInput(sk string) bool {
	inb := a.lookupInbox(sk)
	if inb == nil {
		return false
	}
	if len(inb.ch) > 0 || inb.hasPendingUser() {
		return true
	}
	inb.steerMu.Lock()
	defer inb.steerMu.Unlock()
	return len(inb.steer) > 0
}

// DrainInboxSteerTexts returns and clears the API-mode mid-turn buffer for
// the given session. Used as the Steerer for that session's RunTurn call.
// Returns nil for unknown sessions.
func (a *Agent) DrainInboxSteerTexts(sk string) []string {
	inb := a.lookupInbox(sk)
	if inb == nil {
		return nil
	}
	return inb.drainSteerTexts()
}

func (a *Agent) lookupInbox(sk string) *sessionInbox {
	a.inboxesMu.Lock()
	defer a.inboxesMu.Unlock()
	return a.inboxes[sk]
}

// getOrCreateInbox returns sk's inbox in a.inboxes, creating it (and starting
// its worker once the inbox subsystem has started) if there is none — the
// first message on the key, or the first after an idle eviction (#2283). It
// does not pin the inbox: a caller that writes to it uses pinInbox.
func (a *Agent) getOrCreateInbox(sk string) *sessionInbox {
	a.inboxesMu.Lock()
	defer a.inboxesMu.Unlock()
	if a.inboxes == nil {
		a.inboxes = make(map[string]*sessionInbox)
	}
	if inb, ok := a.inboxes[sk]; ok {
		return inb
	}
	inb := newSessionInbox(sk, a.logger())
	inb.steered = func(refs []delegator.InputRef) {
		a.reportDelivery(sk, refs, DeliverySteered, a.LiveTurnID(sk))
	}
	a.inboxes[sk] = inb
	if a.inboxStarted {
		inb.workerStarted.Do(func() {
			go a.sessionWorker(a.inboxCtx, inb)
		})
	}
	return inb
}

// sessionWorker drains one session's channel, batches incoming envelopes,
// drives the turn via the platform Driver, then drains orphan steers and
// late-arriving messages as follow-up turns. One goroutine per session.
//
// The worker exits on inboxCtx cancellation (agent shutdown). turnActive
// is flipped around each Driver.Drive call so Enqueue's routing decisions
// see "in-flight" while a turn is running and "idle" between turns.
//
// Run order (#2362): the worker runs the head of its own queue
// (sessionInbox.pending — envelopes a drain pulled off the channel but has not
// run) before it reads the channel again, so queued items run in enqueue
// order: an injection at the head runs before any user message enqueued after
// it; a user message at the head takes every queued user message into its
// batch (runUserBatch, driveAndDrainOrphans). See docs/WIRING.md "Inbox run
// order".
//
// A system inject held by the pending-work gate no longer blocks the worker
// (#2233): it is parked on the inbox's held list (dispatchInject) and the
// worker keeps serving the channel, so a later user message runs as a normal
// user turn while the inject waits. The inbox's heldWatch runs one gate wait
// per parked inject (waitHeldGate — each entry's OWN hold, so a keepalive
// parked behind a sibling held by pending work is released the moment its
// adopted run ends, even while other background work is still outstanding)
// with the first completion signalling. The signal is only a hint (the worker
// may be busy, or an entry's hold may still be active), so it is consumed by
// dropping the spent watch, re-checking each held inject against the hold
// right before it runs and starting a fresh watch only after that re-check —
// here via the loop-top releaseHeld, and inside waitTurnSlot's slot wait
// (which has no loop top to return to) via consumeHeldHint.
func (a *Agent) sessionWorker(ctx context.Context, inb *sessionInbox) {
	a.logger().Debugf("inbox: session worker started sk=%s", inb.sk)
	a.inboxWorkers.Add(1)
	defer a.inboxWorkers.Add(-1)
	defer func() {
		stopHeldWatch(inb)
		a.refuseHeld(inb)
		// Injections still queued (#2362) are refused like held ones; user
		// envelopes dropped at shutdown have no waiter (refuseDroppedInject).
		for _, env := range inb.takeAllPending() {
			a.refuseDroppedInject(env)
		}
		a.logger().Debugf("inbox: session worker exiting sk=%s", inb.sk)
	}()
	for {
		// Taken before the release reads the phase, so a change that lands
		// after that read still wakes the select below.
		usageChanged := a.usageHoldChanged()
		if !a.releaseHeldInArrivalOrder(ctx, inb) {
			return
		}
		if len(inb.held) > 0 {
			a.ensureHeldWatch(ctx, inb)
		} else {
			stopHeldWatch(inb)
		}
		// The worker's queue first (#2362): an envelope an earlier drain
		// pulled off the channel runs before anything still on it, so every
		// item runs in enqueue order (a user batch excepted: it takes every
		// queued user message with it).
		if ctx.Err() != nil {
			return
		}
		// What the channel holds joins the queue first, in order, so a
		// jumpQueue envelope (#3114) that arrived during the last turn runs
		// before anything queued ahead of it.
		inb.pushPending(inb.drainAvailable()...)
		if env, ok := inb.popPending(); ok {
			if !a.handleDequeued(ctx, inb, env) {
				return
			}
			inb.touch()
			continue
		}
		var openCh <-chan bool
		if inb.heldWatch != nil {
			openCh = inb.heldWatch.open
		}
		var usageCh <-chan struct{}
		if inb.usageHeldLen() > 0 || inb.userInjectsHeld.Load() > 0 {
			// A parked user injection (#3195) runs at the lift too.
			usageCh = usageChanged
		}
		select {
		case <-ctx.Done():
			return
		case <-usageCh:
			// The usage hold changed: the loop top releases what it may.
		case <-inb.usageKick:
			// A usage hold interrupted this session: the loop top parks
			// its resume line. Or a bare /lb took a held message
			// (LimitBreakHeld): the mirror catches up.
			a.syncUsageHeldMirror(inb)
		case <-openCh:
			// Gate signalled open — a hint. Drop the watch (it is spent: one
			// result per watch) and loop: releaseHeld re-checks the head
			// inject against the hold, and the next iteration starts a fresh
			// watch only if it is still held (which is what keeps a spurious
			// hint from spinning). Without the drop the spent watch would sit
			// in heldWatch and ensureHeldWatch would never re-arm — a head
			// that stays held after a hint would then wait forever. The slot
			// wait has no loop top to return to, so waitTurnSlot consumes its
			// hints with consumeHeldHint instead — same protocol, inline.
			stopHeldWatch(inb)
		case env := <-inb.ch:
			if !a.handleDequeued(ctx, inb, env) {
				return
			}
			inb.touch()
		case <-inb.evictReq:
			// The reaper's idle-eviction request (#2283). Checked here, at
			// the worker's idle point, so nothing this worker has taken can
			// be stranded; an eviction that does not apply changes nothing.
			if a.tryEvictInbox(inb) {
				return
			}
		}
	}
}

// handleDequeued runs one envelope the worker took from the head of its queue
// or off the channel: an injection through dispatchInject, a user message as
// the head of a user batch. It returns false when the worker must stop.
func (a *Agent) handleDequeued(ctx context.Context, inb *sessionInbox, env Envelope) bool {
	inb.takeUser(&env)
	// Queued before a /stop that dropped this session's waiting
	// batch, but not yet pulled into it: the /stop covers it too
	// (#2337, see stopThrough). Injections are never dropped here.
	if a.stoppedQueued(inb, env) {
		return true
	}
	// Re-login hold (#1932): no turn or injection may reach a backend
	// that cannot authenticate. Further arrivals accumulate in inb.ch
	// and batch via drainAvailable once the gate opens, as with the
	// compaction hold below.
	if !a.waitReloginGate(ctx, env.SessionKey) {
		a.refuseDroppedInject(env)
		return false
	}
	// System injection: run it serialised with this session's platform
	// turns (the worker is idle between turns here) rather than in a
	// detached goroutine that races them. dispatchInject is the one
	// decision path — user-input injects and redeliveries wait the user
	// gates, gated system injects park on the held list, everything else
	// runs. Injections never take a turn-limit slot (#2281) — a turn
	// holding a slot can be blocked in EnqueueInjectWait on another
	// session's injection, so counting them would deadlock at small limits.
	if env.Inject != nil {
		return a.dispatchInject(ctx, inb, env)
	}
	// The account-wide usage hold (#2491): a user message waits — the sender
	// is told — and runs at lift, folded with the session's other held
	// messages into one turn (releaseUsageHeld). A limit-break message
	// (#3128) runs now, as does the message a bare /lb marked (#3182,
	// takeUser at the top).
	if !env.usageForce && a.usageHoldsTrigger(inb.sk, "user", false) {
		a.parkUsageHeld(inb, env)
		return true
	}
	// A login is owed (#2384): if this user turn ends with no new
	// attempt started, the credential works again, so the pending
	// state ends and paused injections resume.
	attempt, loginPending := a.reloginPendingAttempt(inb.sk)
	if !a.runUserBatch(ctx, inb, env) {
		return false
	}
	if loginPending && !a.loginGate(inb.sk).ClearPendingIf(attempt) {
		a.retryReloginAfterUserTurn(env, attempt)
	}
	// Injections the batch's drains pulled off the channel stay on the
	// worker's queue, in their place (#2362), and run from the loop top.
	// The just-finished platform turn may have spawned background work
	// (a subagent / run_in_background Bash) whose autonomous run now owns
	// delivery — each still goes through dispatchInject there: it runs,
	// or parks on the held list until the gate opens.
	return true
}

// stoppedQueued reports (and logs) a user envelope that a /stop already
// covered (#2337, stopThrough). Injections are never dropped here.
func (a *Agent) stoppedQueued(inb *sessionInbox, env Envelope) bool {
	if env.Inject == nil && env.enqSeq != 0 && env.enqSeq <= inb.stopThrough.Load() {
		a.logger().Infof("inbox: /stop dropped queued message sk=%s seq=%d", inb.sk, env.enqSeq)
		a.forgetQueuedInput(env)
		return true
	}
	return false
}

// takeQueuedUsers moves what the channel holds now onto the worker's queue
// and returns every queued user message that a /stop has not covered: the
// messages a user batch or follow-up headed by a user message takes with it
// (#2362). Injections stay queued in their place.
func (a *Agent) takeQueuedUsers(inb *sessionInbox) []Envelope {
	inb.pushPending(inb.drainAvailable()...)
	var out []Envelope
	for _, env := range inb.takePendingUsers() {
		inb.takeUser(&env)
		if !a.stoppedQueued(inb, env) {
			out = append(out, env)
		}
	}
	return out
}

// userTurnGatesClosed reports whether any pre-dispatch hold is active on sk
// right now that a USER turn must wait out before it may drive:
//
//   - a CC re-login in progress (#1932);
//   - a turn in flight whose sink does not deliver to a user-facing
//     platform (#767);
//   - a compaction in flight (#856).
//
// runUserBatch checks it before the turn-limit wait AND re-checks after the
// slots are granted: the wait can outlast any turn, so a gate may close
// while the batch queues, and driving past it would reintroduce exactly the
// bug each gate prevents (#856's mid-compaction write, #767's discarded
// response, #1932's dispatch into a dead credential).
//
// force is set for a batch headed by a limit-break message (#3128): the usage
// hold does not hold it.
func (a *Agent) userTurnGatesClosed(sk string, force bool) bool {
	return a.reloginHoldClosed(sk) ||
		(!force && a.usageHoldsTrigger(sk, "user", false)) ||
		(a.IsTurnInFlight(sk) && !a.IsInFlightDelivering(sk)) ||
		a.IsCompacting(sk)
}

// waitUserTurnGates blocks until no userTurnGatesClosed hold is active on
// sk. Envelopes that arrive while the worker waits accumulate in the session
// channel and batch afterwards (via waitTurnSlot's joiner path or
// drainAvailable). Returns false when ctx ends while waiting; the worker
// returns, like every other gate.
//
// force skips the usage-hold wait (a limit-break batch, #3128).
func (a *Agent) waitUserTurnGates(ctx context.Context, sk string, force bool) bool {
	// Re-login hold (#1932): no turn may reach a backend that cannot
	// authenticate. waitReloginGate is the same gate the dequeue path
	// applies; re-waiting it here covers a re-login that started while a
	// previous slot wait was in flight.
	if !a.waitReloginGate(ctx, sk) {
		return false
	}
	// Usage hold (#2491): a user turn (an ask answer, a redelivery, a batch
	// whose hold closed while it queued) waits for the lift.
	for !force {
		// Taken before the check, so a change between the two is not missed.
		changed := a.usageHoldChanged()
		if !a.usageHoldsTrigger(sk, "user", false) {
			break
		}
		select {
		case <-ctx.Done():
			return false
		case <-changed:
		case <-time.After(a.gatePollInterval()):
		}
	}
	// Sink-delivery gate (TODO #767): if a turn is currently in
	// flight on this session base AND its sink does NOT deliver to
	// a user-facing platform (reflection, keepalive, compaction-
	// memory, session-end-memory — all of which dispatch via
	// handleDelegatedBranch with no sink on ctx), folding this
	// envelope into that turn via the existing RunInference inject
	// path would discard the response. Wait for the non-delivering
	// turn to clear before dispatching a fresh turn whose own sink
	// reaches the user.
	//
	// Each query is independent — the combination "in flight AND
	// NOT delivering = wait" is visible at the call site rather
	// than baked into a single overloaded predicate. While we wait,
	// further envelopes accumulate in inb.ch (buffered) and will
	// be batched together via drainAvailable once the gate opens.
	// In-flight tracking keys directly by session key. A facet
	// envelope gates on the facet's OWN in-flight turn, not the
	// parent root's (a facet runs on its own backend; coupling it to
	// root would be the #719 bug). Root-injected reflection/memory
	// turns run under the root key, so a root envelope still sees
	// them.
	if a.IsTurnInFlight(sk) && !a.IsInFlightDelivering(sk) {
		log.Extra("inbox", "gate_wait sk=%s ifk=%s reason=in_flight_non_delivering — holding fresh turn until non-delivering turn clears (#767)", sk, sk)
	}
	for a.IsTurnInFlight(sk) && !a.IsInFlightDelivering(sk) {
		wait := a.InFlightWaitCh(sk)
		select {
		case <-ctx.Done():
			return false
		case <-wait:
			// State changed — re-check the predicate.
		}
	}
	// Compaction hold (#856). While a /compact turn is in flight,
	// dispatching a fresh turn writes CC's stdin mid-compaction and the
	// text folds into the compaction transcript unframed. Hold until it
	// clears, then dispatch as a clean turn — further arrivals accumulate
	// in inb.ch and batch via drainAvailable once the gate opens (same as
	// the #767 gate above). Poll rather than event-wait: clearCompacting
	// has no broadcast and the IsCompacting latch self-heals (delegatedCompactTimeout
	// expiry), so a poll cannot miss-wake-wedge. Compaction is rare and
	// brief; in the common auto path the worker is already past compaction
	// by the time it dequeues, so this never spins.
	for a.IsCompacting(sk) {
		select {
		case <-ctx.Done():
			return false
		case <-time.After(compactionHoldPoll):
		}
	}
	return true
}

// runUserBatch runs one user (platform) batch on the session worker: the
// re-login/#767/compaction gates, the turn-limit slot step (#2281), the
// batching, the driven turn plus its follow-ups (driveAndDrainOrphans), and
// the turnActive bookkeeping around them. It returns whether the worker
// should keep going; false means the inbox ctx ended and the worker must
// return. Injections its drains pull off the channel are not run here: they
// stay on the worker's queue in their place (#2362) and run, slot-free, from
// the worker's loop top before any user message enqueued after them.
//
// The gates and the slot step alternate: the slot wait can last as long as
// any turn, long enough for a gate to close while the batch queues, so the
// grants are re-checked against userTurnGatesClosed before the batch drives.
// A closed gate hands the slots back and is waited out before re-acquiring —
// the batch never drives past a hold, and a slot is never parked through one
// (a compaction can hold for minutes; the slot belongs to a turn that runs).
//
// The turn-limit slot is released via defer when runUserBatch returns —
// every exit path (normal return, /stop of the running turn, ctx done,
// panic) gives it back — so one slot covers the batch AND the follow-up
// turns driveAndDrainOrphans builds from orphan steers and late arrivals,
// and the post-batch injections run without holding it.
func (a *Agent) runUserBatch(ctx context.Context, inb *sessionInbox, env Envelope) (keepGoing bool) {
	batch := append([]Envelope{env}, inb.takeUsageRelease()...)
	// Held input that runs now leaves the restart store (#2491).
	a.forgetUsageHeld(batch...)
	// A limit-break message (#3128) heads a batch the usage hold neither
	// holds nor interrupts; only other limit-break messages join it while
	// the hold is on (keepForcedOnly).
	force := env.usageForce
	if force {
		inb.usageForcing.Store(true)
		defer inb.usageForcing.Store(false)
	}
	var notified bool
	var release turnSlotRelease
	for {
		if !a.waitUserTurnGates(ctx, env.SessionKey, force) {
			return false
		}
		var outcome turnSlotOutcome
		release, batch, outcome = a.acquireTurnSlots(ctx, inb, batch, &notified)
		switch outcome {
		case slotShutdown:
			return false
		case slotDropped:
			return true
		}
		if !a.userTurnGatesClosed(env.SessionKey, force) {
			break
		}
		if release != nil {
			release()
		}
		release = nil
	}
	if release != nil {
		defer release()
	}
	if force {
		batch = a.keepForcedOnly(inb, batch)
	}
	// turnActive flips true only after the transport has written
	// the primary message to the backend, not the moment we
	// dequeue (TODO #777). This closes the reorder race where a
	// fast follow-up Enqueue could match the steer predicate and
	// reach ccstream's stdin via ImmediateInject(SourceSteer) before the
	// primary's own Inject call completed inside RunInference,
	// stripping the [meta] header off the displaced message. See
	// clutch/docs/inbox-steer-reorder-bug.md.
	//
	// One sync.Once spans the entire driveAndDrainOrphans call so
	// follow-up turns inside the orphan-drain loop don't reset the
	// flag — once the backend has primary, steering stays open for
	// the duration of this batch's processing.
	var once sync.Once
	workerCtx := WithOnPrimaryWritten(ctx, func() {
		once.Do(func() { inb.turnActive.Store(true) })
	})
	// Batch every queued platform message into this turn (#2362: the
	// batch's head takes every queued user message, including those
	// enqueued after a still-queued injection). Injections are never folded
	// in — an inject has no Driver and no Text, so its Run would never fire —
	// they stay on the worker's queue, in their place, and run after it.
	extra := a.takeQueuedUsers(inb)
	if force {
		extra = a.keepForcedOnly(inb, extra)
	}
	if len(extra) > 0 {
		a.forgetUsageHeld(extra...)
		batch = append(batch, extra...)
	}
	steerer := turnevent.SteererFunc(inb.drainSteerTexts)
	a.driveAndDrainOrphans(workerCtx, inb, batch, steerer, env)
	inb.turnActive.Store(false)
	return true
}

// turnSlotOutcome classifies how acquireTurnSlots ended.
type turnSlotOutcome int

const (
	// slotAcquired: the batch holds its slots — run it.
	slotAcquired turnSlotOutcome = iota
	// slotDropped: /stop cancelled the wait — the batch is dropped and the
	// worker continues with later envelopes as normal.
	slotDropped
	// slotShutdown: the inbox ctx ended — the worker must return, like the
	// other gates.
	slotShutdown
)

// turnSlotRelease returns every slot acquireTurnSlots took, in reverse order.
type turnSlotRelease func()

// acquireTurnSlots takes the turn-limit slots (#2281) a user batch needs
// before it may drive: the agent's own cap first, then the shared
// gateway-wide cap, so releases mirror acquisitions. A limiter that is nil
// (limit 0) is skipped entirely — no wait, no notice, no log.
//
// seed is the batch so far (the dequeued envelope plus any joiners earlier
// gate waits already collected); platform envelopes that arrive while the
// worker waits are appended to it by waitTurnSlot (what drainAvailable would
// have batched). notified suppresses a second queued notice when runUserBatch
// re-acquires after a gate re-check bounced the batch.
//
// On abort, every limiter already held is released and no slot is kept; the
// outcome distinguishes /stop (drop the batch, keep the worker) from
// inbox-ctx cancellation (worker returns) by the PARENT ctx — waitCtx is
// cancelled by both, only the parent ends on shutdown.
//
// A /stop can also land AFTER the slots were granted but BEFORE the wait
// handle is unregistered; its CancelSession already returned true and logged
// the drop, so the grants are settled against it (claimWaitCancel, under
// cancelMu) and the batch is dropped rather than run — the stop is never
// lost to the race. The grant observer (test seam) fires inside that exact
// window so the race is exercisable deterministically.
func (a *Agent) acquireTurnSlots(ctx context.Context, inb *sessionInbox, seed []Envelope, notified *bool) (turnSlotRelease, []Envelope, turnSlotOutcome) {
	// Fast path (requirement 9): no limiter at all is exactly today's
	// behaviour — no waitCtx, no registered cancel, no notice, no log.
	if a.TurnLimit == nil && a.GlobalTurnLimit == nil {
		return nil, seed, slotAcquired
	}
	waitCtx, waitCancel := context.WithCancel(ctx)
	inb.setWaitCancel(waitCancel)
	defer func() {
		waitCancel()
		inb.clearWaitCancel()
	}()
	batch := seed
	var held []*TurnLimiter
	abort := func() turnSlotOutcome {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Release()
		}
		if ctx.Err() != nil {
			return slotShutdown
		}
		a.logger().Infof("inbox: /stop dropped queued turn sk=%s envelopes=%d", inb.sk, len(batch))
		a.forgetQueuedInput(batch...) // dropped: it must not run after a restart (#2999)
		return slotDropped
	}
	for _, step := range []struct {
		lim   *TurnLimiter
		scope string
	}{
		{a.TurnLimit, "agent"},
		{a.GlobalTurnLimit, "global"},
	} {
		if step.lim == nil {
			continue
		}
		granted, aborted := a.waitTurnSlot(ctx, waitCtx, inb, step.lim, step.scope, &batch, notified)
		if aborted {
			return nil, nil, abort()
		}
		if granted {
			held = append(held, step.lim)
		}
	}
	if a.turnSlotGrantObserver != nil {
		a.turnSlotGrantObserver()
	}
	if inb.claimWaitCancel(waitCtx) {
		return nil, nil, abort()
	}
	release := func() {
		for i := len(held) - 1; i >= 0; i-- {
			held[i].Release()
		}
	}
	return release, batch, slotAcquired
}

// waitTurnSlot acquires one limiter's slot for a user batch, serving the
// session channel while it waits (#2281 requirement 4): platform envelopes
// join the batch in arrival order, injections dispatch through the same path
// as the dequeue site — on the PARENT ctx, never waitCtx, so a /stop that
// cancels the user batch's wait can never abandon an injection held in a gate
// (dropped unrun, Refused never called, its producer — cron, a wake, an
// EnqueueInjectWait caller — waiting forever). Without a slot, this is
// the second half of the deadlock rule (a turn holding a slot can be
// blocked in EnqueueInjectWait on another session's injection). A grant
// that lands while the worker is inside an in-wait injection simply waits
// for it to finish; the slot is never re-queued or released because of that.
//
// An injection dispatched here that parks on the inbox's held list is served
// BY this same wait (#2233): the select watches the held-inject watcher too,
// and a gate that opens mid-wait releases the parked injects inline —
// slot-free, exactly as the dequeue path would — via consumeHeldHint. The
// #2281 deadlock rule demands it: a turn holding a slot can be blocked in
// EnqueueInjectWait on this session's injection, so making a released inject
// wait for THIS batch's slot would deadlock the pair. An ungated inject
// always ran inline, before and after the held-list rework.
//
// notified is shared across both limiter steps so the queued notice fires
// once per wait, not once per semaphore: the first step that must block
// fires it, joiners never re-fire it.
func (a *Agent) waitTurnSlot(ctx, waitCtx context.Context, inb *sessionInbox, lim *TurnLimiter, scope string, batch *[]Envelope, notified *bool) (granted bool, aborted bool) {
	if lim.TryAcquire() {
		return true, false
	}
	if !*notified {
		*notified = true
		if a.TurnQueuedNotifyFunc != nil {
			notify := a.TurnQueuedNotifyFunc
			// In its own goroutine, outside every inbox lock: a slow
			// platform must never stall the worker.
			go notify(inb.sk, turnQueuedNotice)
		}
	}
	a.logger().Infof("inbox: turn slot wait sk=%s scope=%s limit=%d", inb.sk, scope, lim.Size())
	start := time.Now()
	grantedCh := make(chan bool, 1)
	go func() { grantedCh <- lim.Acquire(waitCtx) }()
	// abortIfDead drains the child's single result on every abort path and
	// hands back a slot the cancel-vs-grant race already awarded — one place,
	// so no path leaks one.
	abortIfDead := func() (bool, bool) {
		if <-grantedCh {
			lim.Release()
		}
		return false, true
	}
	for {
		// The held watch may have been armed by dispatchInject parking an
		// inject since the last iteration (worker-confined state, so reading
		// it per iteration is safe).
		var openCh <-chan bool
		if inb.heldWatch != nil {
			openCh = inb.heldWatch.open
		}
		select {
		case g := <-grantedCh:
			if g {
				a.logger().Infof("inbox: turn slot acquired sk=%s scope=%s waited=%s", inb.sk, scope, time.Since(start).Round(time.Millisecond))
				return true, false
			}
			return false, true
		case env := <-inb.ch:
			if env.Inject != nil {
				if !a.dispatchInject(ctx, inb, env) {
					// Shutdown while the injection sat in a gate: release its
					// waiter rather than dropping it silently (#2059).
					return abortIfDead()
				}
				continue
			}
			inb.takeUser(&env)
			*batch = append(*batch, env)
		case <-openCh:
			// The gate opened for the parked injects — release them now,
			// inline and slot-free (#2281's deadlock rule; see the comment
			// above). A spurious hint merely re-arms a fresh watch.
			if !a.consumeHeldHint(ctx, inb) {
				return abortIfDead()
			}
		case <-waitCtx.Done():
			return abortIfDead()
		}
	}
}

// deferredInject is one injection held behind a pending ask, tagged with the
// requestID of the ask that is holding it so DrainDeferredInjects can release
// exactly that ask's backlog and nothing else.
type deferredInject struct {
	env    Envelope
	heldBy string
}

// runInject executes a system injection's closure inside the worker goroutine,
// recovering from panics so a bad injection can't take down the session worker.
// A proactive (non-control) injection arriving while a foci_ask is pending is
// deferred instead — buffered and re-enqueued when THAT ask resolves (via
// DrainDeferredInjects) — so it can't race the pending ask.
//
// The gate is keyed to the pending ask's requestID (#1712). An injection carrying
// an AskReqID is the RESULT of that ask — an answer batch or a grader verdict —
// and once that ask has resolved it is not racing anything: holding it behind the
// NEXT ask left the agent permanently one verdict behind, and unbounded if the
// user stopped answering (the held verdict was the very thing that would have told
// the agent the previous batch was graded). An injection whose AskReqID matches the
// ask still pending is still deferred: that is the same-ask race the gate was
// written for, and it stays closed.
//
// A proactive injection is deferred for at most maxAskHold (#2828): a timer
// re-enqueues it then, and it runs although the ask is still open.
func (a *Agent) runInject(inb *sessionInbox, env Envelope) {
	// Drain gate (#2059): an injection is a new system turn, and none begins
	// once shutdown has started. It is dropped unrun — its producer's durable
	// record (a scheduled wake's row) is still pending, so the next process
	// re-fires it; running it now would start a turn on a backend about to be
	// closed under it and consume the record for nothing.
	// A stored one (usageHeldID set: an ask answer, a KeepUntilRun send, a
	// parked one) keeps its record, and the next process runs it (#3343).
	if a.ShuttingDown() {
		kept := ""
		if env.usageHeldID != "" && env.Inject.Durable != nil {
			kept = " (stored: the next process runs it)"
		}
		a.logger().Infof("inbox: injection not run sk=%s trigger=%s: shutting down%s", inb.sk, env.Inject.Trigger, kept)
		if env.Inject.Refused != nil {
			env.Inject.Refused()
		}
		return
	}
	// CC login pending (#2384): the attempt has ended (the worker waited out
	// the active gate before getting here) but failed, so the credential is
	// still dead. Running this would 401 and start another attempt with a new
	// sign-in link. Every injection is paused, control ones included (they
	// drive the same backend); DrainReloginDeferred resumes them.
	if acct := a.AccountFor(inb.sk); a.UsesCCLogin() && acct.Login().Pending() {
		g := acct.Login()
		if _, registered := a.reloginDrains.LoadOrStore(acct, true); !registered {
			g.OnComplete(func() { a.DrainReloginDeferred(acct) })
		}
		inb.injMu.Lock()
		inb.deferredInjects = append(inb.deferredInjects, deferredInject{env: env, heldBy: reloginHeldBy})
		inb.injMu.Unlock()
		a.logger().Infof("inbox: paused injection sk=%s trigger=%s: CC login pending", inb.sk, env.Inject.Trigger)
		// The login may have completed between the check and the append,
		// after its drain ran: release it now rather than strand it.
		if !g.Pending() {
			a.DrainDeferredInjects(inb.sk, reloginHeldBy)
		}
		return
	}
	// A message within this agent or an async tool result is not deferred
	// by an open ask (#3114).
	if pending := a.pendingAskFor(env.SessionKey); pending != "" && !IsControlInjectTrigger(env.Inject.Trigger) && !env.Inject.SkipHolds &&
		(env.Inject.AskReqID == "" || env.Inject.AskReqID == pending) {
		if a.askHoldExpired(env) {
			// Held by asks for maxAskHold already (#2828): delivered as
			// normal although an ask is still open.
			a.logger().Infof("inbox: injection sk=%s trigger=%s delivered after %s held by ask %s (limit %s, #2828)",
				inb.sk, env.Inject.Trigger, time.Since(env.askHeldSince).Round(time.Second), pending, a.askHoldLimit())
		} else {
			capped := env.Inject.AskReqID == ""
			if capped && env.askHeldSince.IsZero() {
				env.askHeldSince = time.Now()
			}
			inb.injMu.Lock()
			inb.deferredInjects = append(inb.deferredInjects, deferredInject{env: env, heldBy: pending})
			inb.injMu.Unlock()
			a.logger().Debugf("inbox: deferred injection sk=%s trigger=%s (held by ask %s)", inb.sk, env.Inject.Trigger, pending)
			if capped {
				a.armAskHoldRelease(inb.sk, env.askHeldSince)
			}
			return
		}
	}
	defer func() {
		if r := recover(); r != nil {
			a.logger().Errorf("inbox: inject panic sk=%s trigger=%s: %v", inb.sk, env.Inject.Trigger, r)
		}
	}()
	// One the usage hold held is told it is late (#3360); read before its
	// stored record goes.
	heldAt := a.usageHeldSince(env)
	// A stored held injection runs now: it leaves the restart store (#2491).
	a.forgetUsageHeld(env)
	if !heldAt.IsZero() && env.Inject.Run != nil {
		defer a.setLateNote(inb.sk, a.lateDeliveryNote(inb.sk, heldAt, 1, time.Now()))()
	}
	if env.Inject.Run != nil {
		// busy marks the injected turn itself (see sessionInbox.busy): the
		// Run closure drives a whole HandleMessage turn synchronously.
		// Deferred, so the recovered panic above cannot strand the counter
		// at 1 — a stuck counter permanently blinds holdActive's busy
		// refinement, and the worker would never read idle again, masking
		// every later adopted delivering run from the pending-work gate
		// (#1068, #2233 review F4).
		inb.busy.Add(1)
		defer inb.busy.Add(-1)
		// /stop reaches this turn (#3120 Q59, CancelSession), and the
		// messages queued behind it fold into it once it begins (Q60).
		injCtx, injCancel := context.WithCancel(context.Background())
		inb.cancelMu.Lock()
		inb.injectCtx, inb.injectCancel = injCtx, injCancel
		inb.cancelMu.Unlock()
		inb.foldArmed.Store(true)
		defer func() {
			inb.foldArmed.Store(false)
			inb.cancelMu.Lock()
			inb.injectCtx, inb.injectCancel = nil, nil
			inb.cancelMu.Unlock()
			injCancel()
		}()
		if a.pendingHoldExpired(env) {
			a.logger().Infof("inbox: injection sk=%s trigger=%s delivered after %s held by background work (limit %s, #2792)",
				inb.sk, env.Inject.Trigger, time.Since(env.heldSince).Round(time.Second), a.pendingHoldLimit())
			inb.pendingExempt.Store(true)
			defer inb.pendingExempt.Store(false)
		}
		env.Inject.Run()
	}
}

// pendingAskFor returns the requestID of the unpaused foci_ask awaiting an answer
// on sk, or "" when none is. Only the session's PRIMARY (on-screen) ask counts —
// a queued ask is on nobody's screen and can be answered by nothing, so it defers
// nothing (#1711 ruling Q4).
func (a *Agent) pendingAskFor(sk string) string {
	r := a.AskRouter
	if r == nil || r.PendingForSession == nil {
		return ""
	}
	reqID := r.PendingForSession(sk)
	if reqID == "" {
		return ""
	}
	if r.IsPaused != nil && r.IsPaused(sk) {
		return ""
	}
	return reqID
}

// maxAskHold is the longest open foci_asks may hold one proactive system inject
// (#2828, Dick 2026-11-03: "Hold up to 5 min, like the #2792 cap"). An ask can
// sit unanswered for hours, and a spawn result, send_to_spawner message, cron
// or wake must not wait that long. Counted per inject from when an ask first
// deferred it (Envelope.askHeldSince), across asks: one released by an ask's
// resolution and deferred again by the next keeps its first stamp. Only a
// proactive inject (no AskReqID) is limited: the result of the ask still on
// screen is the same-ask race of #1712 and waits for that ask. Not
// configurable: Dick set the value; Agent.askHoldMax is a test seam only.
const maxAskHold = 5 * time.Minute

// askHoldLimit is the ask-hold limit this agent applies.
func (a *Agent) askHoldLimit() time.Duration {
	if a.askHoldMax > 0 {
		return a.askHoldMax
	}
	return maxAskHold
}

// askHoldExpired reports whether open asks have held env for at least
// maxAskHold (#2828). False for an inject no ask deferred, and always false
// for the result of an ask (AskReqID set), which never gets a stamp.
func (a *Agent) askHoldExpired(env Envelope) bool {
	return !env.askHeldSince.IsZero() && time.Since(env.askHeldSince) >= a.askHoldLimit()
}

// armAskHoldRelease schedules releaseExpiredAskHolds for sk at the moment an
// inject stamped heldSince reaches the ask-hold limit.
func (a *Agent) armAskHoldRelease(sk string, heldSince time.Time) {
	wait := time.Until(heldSince.Add(a.askHoldLimit()))
	if wait < 0 {
		wait = 0
	}
	time.AfterFunc(wait, func() { a.releaseExpiredAskHolds(sk) })
}

// releaseExpiredAskHolds re-enqueues every ask-deferred inject on sk whose
// ask-hold limit has run out (#2828). runInject then runs it past the open
// ask (askHoldExpired); it still passes the pending-work gate and the
// backend's active-turn refusal like any system inject, so it never
// interrupts a turn that is running. Entries paused for a CC login stay
// paused: that hold is not an ask's.
func (a *Agent) releaseExpiredAskHolds(sk string) {
	a.inboxesMu.Lock()
	inb := a.inboxes[sk]
	a.inboxesMu.Unlock()
	if inb == nil {
		return
	}
	inb.injMu.Lock()
	held := inb.deferredInjects
	kept := held[:0:0]
	var release []Envelope
	for _, d := range held {
		if d.heldBy != reloginHeldBy && a.askHoldExpired(d.env) {
			release = append(release, d.env)
			continue
		}
		kept = append(kept, d)
	}
	inb.deferredInjects = kept
	inb.injMu.Unlock()
	a.requeueDeferred(release)
}

// requeueDeferred re-enqueues injections just taken off the deferred list. This
// call is their only owner, so a refused one fires its Refused exactly once
// (#2847): enqueueInjection has logged the drop, and the producer accepted at
// enqueue is still holding state on the assumption that it runs.
func (a *Agent) requeueDeferred(release []Envelope) {
	for _, env := range release {
		if !a.Enqueue(env) {
			a.refuseDroppedInject(env)
		}
	}
}

// DrainDeferredInjects re-enqueues the injections that ask reqID was holding on
// sk, so they run now that it has resolved. Called per-ask from the ask-resolve
// hook. Safe on a nil/unknown session.
//
// Keyed, not blanket (#1712): with two asks live on one session, resolving one
// must not release what the OTHER is still holding — that would reintroduce
// exactly the race the deferral exists to prevent. Entries held by a different,
// still-live ask stay buffered until that one resolves.
func (a *Agent) DrainDeferredInjects(sk, reqID string) {
	a.inboxesMu.Lock()
	inb := a.inboxes[sk]
	a.inboxesMu.Unlock()
	if inb == nil {
		return
	}
	inb.injMu.Lock()
	held := inb.deferredInjects
	kept := held[:0:0]
	release := make([]Envelope, 0, len(held))
	for _, d := range held {
		if d.heldBy == reqID {
			release = append(release, d.env)
			continue
		}
		kept = append(kept, d)
	}
	inb.deferredInjects = kept
	inb.injMu.Unlock()
	a.requeueDeferred(release)
}

// SetTurnObserver installs a callback fired before each driver.WrapTurn
// invocation, with the batch being driven. Test-only — production wires
// nil. Replaces the recordingDriver.Drive batch-capture pattern after
// TODO #746 Stage C moved batch ownership into the agent.
func (a *Agent) SetTurnObserver(fn func(sk string, batch []Envelope)) {
	a.turnObserver = fn
}

// SetTurnSlotGrantObserver installs a callback fired after a queued batch
// has been granted its turn-limit slots and before the grants are settled
// against a concurrent /stop (#2281) — the exact grant-vs-stop race window,
// exposed so tests can act inside it deterministically. Test-only —
// production wires nil.
func (a *Agent) SetTurnSlotGrantObserver(fn func()) {
	a.turnSlotGrantObserver = fn
}

// SetEnqueueObserver installs a callback fired at the top of Enqueue for
// every envelope with a session key, before any routing decision. Test-only —
// production wires nil. Lets wiring tests outside this package observe the
// envelope a delivery route produced (an ask answer's user-input marker and
// text, #2233) without reaching into the session inbox.
func (a *Agent) SetEnqueueObserver(fn func(Envelope)) {
	a.enqueueObserver = fn
}

// SetTurnLifecycleHooks wires the session-lifecycle callbacks fired at the
// turn boundary in HandleMessage — onTurnComplete after the turn's completion
// event, onTurnEnd last. Fired for every backend turn regardless of origin
// (platform or system injection), which is why they live on the Agent rather
// than the platform Driver's WrapTurn (injections bypass WrapTurn). Either may
// be nil. Wired once at gateway setup.
func (a *Agent) SetTurnLifecycleHooks(onComplete, onEnd func()) {
	a.onTurnComplete = onComplete
	a.onTurnEnd = onEnd
}

// SetOnPromptSuggestion wires the callback that receives the backend's predicted
// next prompt for a session (#2916). It reports whether a conversation took it.
// Set once at gateway setup, before any backend starts.
func (a *Agent) SetOnPromptSuggestion(fn func(sessionKey, text string) bool) {
	a.onPromptSuggestion = fn
}

// SetOnSubagentActivity wires the callback that hears each step of a
// session's subagents (#2960): kind "text", "tool" or "end". Set once at
// gateway setup, before any backend starts.
func (a *Agent) SetOnSubagentActivity(fn func(sessionKey, groupKey, kind, text string)) {
	a.onSubagentActivity = fn
}

// subagentToolLine is a subagent tool call as one activity line: the tool name,
// then its raw input. The receiver collapses whitespace and caps the length.
func subagentToolLine(name, input string) string {
	if input = strings.TrimSpace(input); input == "" || input == "{}" {
		return name
	}
	return name + " " + input
}

// noteSubagentActivity reports one subagent step to the activity callback,
// when one is wired.
func (a *Agent) noteSubagentActivity(sk, groupKey, kind, text string) {
	if a.onSubagentActivity != nil && groupKey != "" {
		a.onSubagentActivity(sk, groupKey, kind, text)
	}
}

// SetOnPromptSuggestionStale wires the callback that hears the user's input
// reached a session's backend (#2924). Set once at gateway setup, before any
// backend starts.
func (a *Agent) SetOnPromptSuggestionStale(fn func(sessionKey string)) {
	a.onPromptSuggestionStale = fn
}

// noteUserInputDelivered takes down a session's predicted prompt: the user has
// answered it (#2924). Only user input does this, by the #2320 definition, so a
// background turn with nothing to show leaves the prediction up.
func (a *Agent) noteUserInputDelivered(sessionKey string) {
	if a.onPromptSuggestionStale != nil {
		a.onPromptSuggestionStale(sessionKey)
	}
}

// SetPromptSuggestionSurface wires the check that a session can show a predicted
// prompt (#2922). Set once at gateway setup, before any backend starts.
func (a *Agent) SetPromptSuggestionSurface(fn func(sessionKey string) bool) {
	a.promptSuggestionSurface = fn
}

// wantsPromptSuggestion says whether the turn or fold carrying this input should
// be followed by a predicted next prompt (#2922): the user started it (the #2320
// definition the typing gate uses) and the session has somewhere to show it. The
// surface is read per turn, so a session that moves to the app needs no relaunch.
//
// The decision is logged at DEBUG, so a missing suggestion can be traced to it
// (#2931).
func (a *Agent) wantsPromptSuggestion(userInput bool, sessionKey string) bool {
	if a.promptSuggestionSurface == nil {
		return false
	}
	if !userInput {
		a.logger().Debugf("session=%s prompt suggestion wanted=false: the user did not start this input", sessionKey)
		return false
	}
	if !a.promptSuggestionSurface(sessionKey) {
		a.logger().Debugf("session=%s prompt suggestion wanted=false: no app conversation is bound", sessionKey)
		return false
	}
	if a.promptSuggestionMaxUsage() <= 0 {
		a.logger().Debugf("session=%s prompt suggestion wanted=false: behavior.prompt_suggestion_max_usage is 0", sessionKey)
		return false
	}
	a.logger().Debugf("session=%s prompt suggestion wanted=true", sessionKey)
	return true
}

// promptSuggestionMaxUsage is the live behavior.prompt_suggestion_max_usage
// (#2931): the plan usage percent at or above which the backend predicts
// nothing. Read per turn, so a config edit applies at the next turn.
func (a *Agent) promptSuggestionMaxUsage() int {
	if a.LiveConfigFn != nil {
		return a.LiveConfigFn().Behavior.PromptSuggestionMaxUsage
	}
	return config.DefaultPromptSuggestionMaxUsage
}

// noteTurnReply records whether a session's finished turn gave a reply. CC starts
// its prediction as the turn's result arrives, before foci can read the reply, so
// a silent turn still pays for one; this keeps it off the chip. The reader handles
// the turn's end before the prediction's line, so the note is always in time.
func (a *Agent) noteTurnReply(sessionKey, finalText string) {
	if platform.IsSilent(finalText) {
		a.silentTurnEnded.Store(sessionKey, struct{}{})
	} else {
		a.silentTurnEnded.Delete(sessionKey)
	}
}

// SetOnCacheExpiry wires the callback fired whenever a session's cache warmth
// changes (see the onCacheExpiry field). Wired once at gateway setup to
// app.SetCacheExpiry so the client's warmth indicator tracks the DB value.
func (a *Agent) SetOnCacheExpiry(fn func(sessionKey string, expiryMs int64)) {
	a.onCacheExpiry = fn
}

// SetOnAliasChanged wires the callback fired when a backend-generated thread
// name becomes a chat's alias (see the onAliasChanged field).
func (a *Agent) SetOnAliasChanged(fn func(agentID, platform string, chatID int64)) {
	a.onAliasChanged = fn
}

// CancelSession cancels the in-flight turn for sk, if any. Used by /stop
// (and any other consumer that needs per-session cancellation precision).
// With no turn running it still drops a batch waiting for a turn-limit slot
// (#2281); no-op if the session has no inbox and neither is pending.
//
// The queued-batch cancel is fired UNDER cancelMu so the worker's
// claimWaitCancel (the post-grant settle in acquireTurnSlots) either
// observes the cancel or finds the handle already unregistered: a /stop
// that returns true is never lost to the grant race — the batch it stopped
// never runs.
//
// Replaces the old per-bot cancelTurn() which was a single field for all
// sessions on a shared bot — TODO #743's per-session /stop precision.
func (a *Agent) CancelSession(sk string) bool {
	// A compaction wait is not a turn: the auto path runs it in the
	// post-turn phase under context.Background, so no turn cancel reaches
	// it. End it here too, or the session holds its input until the
	// compaction timeout (#3172).
	stoppedCompaction := a.stopCompaction(sk)
	a.inboxesMu.Lock()
	inb, ok := a.inboxes[sk]
	a.inboxesMu.Unlock()
	if !ok {
		return stoppedCompaction
	}
	inb.cancelMu.Lock()
	waitCancel := inb.waitCancel
	cancel := inb.turnCancel
	if waitCancel != nil {
		// Cover the messages queued so far that the worker has not pulled
		// into the batch yet (see stopThrough). Set before the cancel fires,
		// so the worker sees it once it observes the drop.
		inb.stopThrough.Store(inb.enqSeq.Load())
		// Under the mutex — see claimWaitCancel.
		waitCancel()
	}
	inb.cancelMu.Unlock()
	if waitCancel != nil {
		a.logger().Infof("CancelSession sk=%s dropping queued turn", sk)
		return true
	}
	if cancel == nil {
		// An injection's turn (#3120 Q59): a system turn is stopped too.
		inb.cancelMu.Lock()
		injCancel := inb.injectCancel
		inb.cancelMu.Unlock()
		if injCancel == nil {
			return stoppedCompaction
		}
		a.logger().Infof("CancelSession sk=%s firing injected-turn cancel", sk)
		injCancel()
		return true
	}
	a.logger().Infof("CancelSession sk=%s firing turn cancel", sk)
	cancel()
	return true
}

// sessionRouter returns sk's delivery router, building it once (shared across
// every turn on the session and bound into SessionEvents once at backend
// acquisition — #1068 Phase 1). Its fallback (resolvingLateSink) resolves the
// delivering connection at Emit time, so the router is correct for a session
// that connects, disconnects, or reconnects after it was built — no Driver in
// scope, no rebuild.
func (a *Agent) sessionRouter(sk string) *sessionRouter {
	a.routersMu.Lock()
	defer a.routersMu.Unlock()
	return a.sessionRouterLocked(sk)
}

// sessionRouterLocked is sessionRouter's body; callers already holding
// routersMu (AttachDelivery) use it to build the router and SessionEvents in
// one critical section.
func (a *Agent) sessionRouterLocked(sk string) *sessionRouter {
	if r := a.routers[sk]; r != nil {
		return r
	}
	if a.routers == nil {
		a.routers = make(map[string]*sessionRouter)
	}
	r := newSessionRouter(resolvingLateSink{a: a, sk: sk})
	r.warnf = a.logger().Warnf
	r.divert = func(ev turnevent.Event, current turnevent.Sink) turnevent.Sink {
		return a.bgOriginSink(sk, ev, current)
	}
	a.routers[sk] = r
	return r
}

// AttachDelivery binds sk's session-scoped delivery callbacks to be. Built once
// per session key (around sk's router) and cached, so a respawned backend
// re-attaches the same closures — the attach happens at backend acquisition
// (setBackendCallbacks), never per turn. Delivery flows through the router;
// thinking deltas also accumulate into a session-scoped buffer that DrainThinking
// empties per turn, and tool starts/ends into the session's toolTally. Replaces the per-RunInference attach that bound to the ctx
// sink and poisoned concurrent autonomous runs (#1068 Phase 1).
func (a *Agent) AttachDelivery(be delegator.Delegator, sk string) {
	a.routersMu.Lock()
	se := a.sessionEvents[sk]
	if se == nil {
		if a.sessionEvents == nil {
			a.sessionEvents = make(map[string]*delegator.SessionEvents)
		}
		if a.thinkingBufs == nil {
			a.thinkingBufs = make(map[string]*strings.Builder)
		}
		router := a.sessionRouterLocked(sk)
		buf := &strings.Builder{}
		a.thinkingBufs[sk] = buf
		tally := a.toolTallyLocked(sk)
		se = &delegator.SessionEvents{
			OnText: func(text string) {
				a.noteBackendProgress(sk)
				a.noteCutTurnOutput(sk)
				router.Emit(context.Background(), turnevent.TextBlock{Text: text, Phase: turnevent.PhaseIntermediate})
			},
			OnSubagentStart: func(groupKey, label, prompt string, runIndex int) {
				router.Emit(context.Background(), turnevent.SubagentStart{GroupKey: groupKey, Label: label, RunIndex: runIndex, Prompt: prompt})
			},
			OnSubagentText: func(groupKey, text string, runIndex int) {
				a.noteSubagentActivity(sk, groupKey, "text", text)
				router.Emit(context.Background(), turnevent.SubagentText{GroupKey: groupKey, Text: text, RunIndex: runIndex})
			},
			OnSubagentTool: func(groupKey, name, input string) {
				// Not through the router: activity for the app's Stop view
				// (#2960), never a message.
				a.noteSubagentActivity(sk, groupKey, "tool", subagentToolLine(name, input))
				a.OwnMemory.Observe(sk, input)
			},
			OnSubagentEnd: func(groupKey string, runIndex int) {
				a.noteSubagentActivity(sk, groupKey, "end", "")
				router.Emit(context.Background(), turnevent.SubagentEnd{GroupKey: groupKey, RunIndex: runIndex})
			},
			OnSubagentPrompt: func(groupKey, prompt string, runIndex int) {
				router.Emit(context.Background(), turnevent.SubagentPrompt{GroupKey: groupKey, Prompt: prompt, RunIndex: runIndex})
			},
			OnTextDelta: func(delta string) {
				a.noteBackendProgress(sk)
				a.noteCutTurnOutput(sk)
				router.Emit(context.Background(), turnevent.TextDelta{Delta: delta})
			},
			OnThinkingDelta: func(delta string) {
				a.noteBackendProgress(sk)
				a.noteCutTurnOutput(sk)
				router.Emit(context.Background(), turnevent.ThinkingDelta{Delta: delta})
				buf.WriteString(delta)
			},
			OnToolStart: func(id, name, input string) {
				a.noteBackendProgress(sk)
				a.noteCutTurnOutput(sk)
				tally.start(id, name)
				a.OwnMemory.Observe(sk, input)
				router.Emit(context.Background(), turnevent.ToolCall{ID: id, Name: name, Args: []byte(input)})
			},
			OnToolEnd: func(id, name, output string, isError bool) {
				tally.end(id, name)
				if !isError {
					a.OwnMemory.Observe(sk, output)
				}
				router.Emit(context.Background(), turnevent.ToolResult{ID: id, Name: name, Output: output, IsError: isError})
			},
			OnToolEndNotReported: func(id, name string, isError bool) {
				// No output to index: the own-material index is untouched (#3188).
				tally.end(id, name)
				router.Emit(context.Background(), turnevent.ToolResult{ID: id, Name: name, IsError: isError, OutputNotReported: true})
			},
			OnAPIRetry: func(r delegator.APIRetry) {
				a.noteBackendRetry(sk, r)
				// A BackendRetry, never a RetryNotice: only the app shows it (#2260).
				router.Emit(context.Background(), turnevent.BackendRetry{Endpoint: r.Endpoint, Attempt: r.Attempt,
					MaxRetries: r.MaxRetries, Delay: r.Delay, Status: r.Status, Category: r.Category})
			},
			OnPromptSuggestion: func(text string) {
				// Not through the router: this arrives between turns, when no
				// turn's sink is there to take it.
				if a.onPromptSuggestion == nil {
					return
				}
				if _, silent := a.silentTurnEnded.Load(sk); silent {
					a.logger().Debugf("session=%s prompt suggestion dropped: its turn gave no reply", sk)
					return
				}
				if a.Redact != nil {
					text = a.Redact(text)
				}
				if a.onPromptSuggestion(sk, text) {
					a.logger().Debugf("session=%s prompt suggestion delivered (%d bytes)", sk, len(text))
				} else {
					a.logger().Debugf("session=%s prompt suggestion not delivered: no app conversation bound", sk)
				}
			},
		}
		a.sessionEvents[sk] = se
	}
	a.routersMu.Unlock()
	be.AttachSessionEvents(se)
}

// DrainThinking returns and clears sk's accumulated thinking text (the thinking
// deltas streamed since the last drain). Called at turn completion to log the
// turn's thinking to the conversation DB. Safe without extra synchronisation on
// the buffer: the backend dispatches thinking deltas and OnTurnComplete on the
// same stream-reader goroutine, so writes and this drain never overlap.
func (a *Agent) DrainThinking(sk string) string {
	a.routersMu.Lock()
	defer a.routersMu.Unlock()
	buf := a.thinkingBufs[sk]
	if buf == nil {
		return ""
	}
	s := buf.String()
	buf.Reset()
	return s
}

// resolvingLateSink is the session router's fallback — where events go when no
// per-turn sink is registered (an autonomous run, or text arriving after a turn
// cleared, the rearm-counter scenario from TODO #745). It resolves the current
// delivering connection at Emit time via Agent.ResolveLateConn (route.ConnFor);
// a connection-less session logs the orphaned final text rather than silently
// dropping it (#1038).
type resolvingLateSink struct {
	a  *Agent
	sk string
}

func (s resolvingLateSink) Emit(ctx context.Context, ev turnevent.Event) {
	var conn platform.Connection
	if s.a.ResolveLateConn != nil {
		conn = s.a.ResolveLateConn(s.sk)
	}
	if conn == nil {
		if tc, ok := ev.(turnevent.TurnComplete); ok && strings.TrimSpace(tc.FinalText) != "" {
			s.a.logger().Warnf("late-delivery: no delivering connection for sk=%s — discarded a %d-char reply (it reached no chat)", s.sk, len(tc.FinalText))
		}
		return
	}
	logFn := func(trigger string, err error) {
		s.a.logger().Warnf("late-delivery send failed sk=%s trigger=%s: %v", s.sk, trigger, err)
	}
	// Best-effort conversation-DB logging; no per-turn metadata at this scope.
	newLoggingSink(
		turn.NewSessionSink(conn, s.sk, "late-delivery", turn.WithSessionSinkErrorHandler(logFn)),
		s.a, 0, &TurnMetadata{}, s.sk,
	).Emit(ctx, ev)
}

func (s resolvingLateSink) DeliversToPlatform() bool {
	return s.a.ResolveLateConn != nil && s.a.ResolveLateConn(s.sk) != nil
}

// driveAndDrainOrphans runs a single batched turn plus the orphan/extras
// drain loop. Split out so the worker stays readable. After the primary
// turn completes, any orphan steers (text the user sent during the turn
// that was buffered for tool-boundary drain but never drained because the
// turn was text-only) plus any late arrivals on the channel get
// re-dispatched as follow-up turns until both drains are empty.
//
// The order rule applies again after every turn (#2362, Dick 2026-10-28):
// late arrivals join the worker's queue behind what is already queued; when
// the queue's head is an injection, no queued user message joins a follow-up
// and the loop ends, so the injection runs (from the worker's loop top)
// before every user message enqueued after it. A held injection whose hold
// has opened ends the loop the same way (heldReleasable, #3121): it parked
// at the queue's head, so it arrived before every queued user message. When
// a user message heads the queue it takes every queued user message with it,
// as one follow-up.
// Orphan steers still run right after the turn they were sent during.
// Injections are never folded into a follow-up platform batch: its Run
// closure would never fire, and an inject carries no Text for the turn to
// deliver.
func (a *Agent) driveAndDrainOrphans(ctx context.Context, inb *sessionInbox, batch []Envelope, steerer turnevent.Steerer, seed Envelope) {
	driver := seed.Driver
	if driver == nil {
		a.logger().Warnf("inbox: no driver on envelope sk=%s, dropping batch (%d msgs)", inb.sk, len(batch))
		a.forgetQueuedInput(batch...)
		return
	}
	router := a.sessionRouter(inb.sk)
	a.driveOnce(ctx, inb, batch, steerer, router, driver)
	for {
		// A usage hold that started during the turn (#2491) holds the
		// follow-ups: buffered steers are parked as held messages, and the
		// worker parks what is still queued.
		if a.usageHoldsTrigger(inb.sk, "user", false) {
			for _, env := range buildFollowUp(seed, inb.drainSteer(), nil) {
				a.parkUsageHeld(inb, env)
			}
			return
		}
		orphans := inb.drainSteer()
		inb.pushPending(inb.drainAvailable()...)
		// A held injection whose hold opened during the turn arrived before
		// every queued user message too (it parked at the queue's head): it
		// also ends the loop, so the loop top releases it first (#3121).
		var extras []Envelope
		if !inb.pendingHeadIsInject() && !a.heldReleasable(inb) {
			extras = a.takeQueuedUsers(inb)
		}
		if len(orphans) == 0 && len(extras) == 0 {
			return
		}
		followUp := buildFollowUp(seed, orphans, extras)
		a.logger().Infof("inbox: follow-up sk=%s orphans=%d extras=%d", inb.sk, len(orphans), len(extras))
		a.driveOnce(ctx, inb, followUp, steerer, router, driver)
	}
}

// driveOnce wraps a single turn invocation with a cancellable ctx whose
// cancel func is registered with the inbox so Agent.CancelSession can
// fire it (the per-session /stop path). The cancel is cleared on return
// so post-turn /stop calls become no-ops rather than racing with the
// next turn's setup.
//
// driver.WrapTurn provides the platform-side lifecycle envelope (typing
// indicators, notification drain, OnTurnEnd / OnTurnComplete hooks);
// Agent.RunTurn does the actual turn execution.
func (a *Agent) driveOnce(ctx context.Context, inb *sessionInbox, batch []Envelope, steerer turnevent.Steerer, router *sessionRouter, driver Driver) {
	// busy marks the turn itself (not the waits around it): holdActive's
	// reporting half uses it to keep a turn the worker is running from reading
	// as a pending-work hold (#2233).
	inb.busy.Add(1)
	defer inb.busy.Add(-1)
	turnCtx, cancel := context.WithCancel(ctx)
	inb.cancelMu.Lock()
	inb.turnCancel = cancel
	inb.cancelMu.Unlock()
	defer func() {
		inb.cancelMu.Lock()
		inb.turnCancel = nil
		inb.cancelMu.Unlock()
		cancel()
	}()
	if a.turnObserver != nil {
		a.turnObserver(inb.sk, batch)
	}
	// The batch's queued messages leave the restart store once the turn has
	// them (#2999): at its input's delivery, or when it ends.
	turnCtx = withQueuedInputs(turnCtx, batch)
	defer a.settleDrivenQueuedInput(batch)
	err := driver.WrapTurn(turnCtx, func() error {
		return a.RunTurn(turnCtx, inb.sk, batch, steerer, router, driver)
	})
	switch {
	case err == nil:
	case errors.Is(err, ErrShuttingDown):
		// Refused, not failed: the turn never began (#3231). Its messages
		// stay queued for the next process (settleDrivenQueuedInput).
		a.logger().Infof("inbox: turn not run sk=%s: shutting down", inb.sk)
	case errors.Is(err, context.Canceled) && turnCtx.Err() != nil:
		// foci cancelled this turn itself — a /stop or a follow-up
		// (CancelSession), or the shutdown — so the cancellation the turn
		// reports is the expected outcome, not a fault (#3231, #3216).
		a.logger().Infof("inbox: turn cancelled sk=%s: %v", inb.sk, err)
	default:
		a.logger().Errorf("inbox: driver error sk=%s: %v", inb.sk, err)
	}
}

// buildFollowUp constructs a follow-up batch from orphan steers + late
// extras. Orphan steers inherit the seed envelope's metadata (UserID,
// Username, etc.) because they were buffered fragments of "the same
// conversation"; their receipt timestamps are preserved so meta headers
// render with the original send time, not the drain time. Extras retain
// their own metadata since they're standalone messages that just arrived.
// An orphan's Automated marker is its own (SteerEntry), never the seed's.
func buildFollowUp(seed Envelope, orphans []SteerEntry, extras []Envelope) []Envelope {
	if len(orphans) == 0 && len(extras) == 0 {
		return nil
	}
	out := make([]Envelope, 0, len(orphans)+len(extras))
	for _, s := range orphans {
		out = append(out, Envelope{
			SessionKey:  seed.SessionKey,
			Text:        s.Text,
			UserID:      seed.UserID,
			Username:    seed.Username,
			SenderName:  seed.SenderName,
			ChatID:      seed.ChatID,
			IsGroupChat: seed.IsGroupChat,
			ReceivedAt:  s.ReceivedAt,
			Automated:   s.Automated,
			Original:    seed.Original,
			Driver:      seed.Driver,
			Ref:         s.Ref,
		})
	}
	out = append(out, extras...)
	return out
}
