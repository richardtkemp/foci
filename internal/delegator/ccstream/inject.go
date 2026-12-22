package ccstream

import (
	"context"
	"encoding/base64"
	"fmt"
	"time"

	"foci/internal/delegator"
)

// AttachSessionEvents installs the session-scoped delivery callbacks. Stored
// in atomic.Pointer so concurrent readers (text/tool emission paths) don't
// take turnMu. Idempotent — re-attachment replaces the previous events,
// which is useful in tests and in the AttachSessionEvents-per-Get pattern
// the agent layer uses.
func (b *Backend) AttachSessionEvents(events *delegator.SessionEvents) {
	b.sessionEvents.Store(events)
}

// beginTurn initialises all turn-related state for a new turn. turn carries
// the per-turn bookkeeping callbacks (OnTurnComplete, nudges); may be nil
// for fire-and-forget paths (slash commands, tests) that don't need
// completion signalling.
//
// A turn spans CC's whole run loop: everything CC drains into the run this
// message starts (steers, follow-ups, nudges) belongs to this turn, and the
// turn completes on CC's session_state_changed:idle (see onSessionIdle). A
// begin-turn therefore only happens at CC-idle — Inject routes in-flight
// messages to the fold path instead.
func (b *Backend) beginTurn(turn *delegator.TurnEvents) {
	b.turnMu.Lock()
	b.beginTurnLocked(turn)
	b.turnMu.Unlock()
	b.drainEdgeCallbacks()
	b.resetTurnScratch()
}

// tryBeginTurn begins a new system turn only if none is in flight and no
// background work is pending, returning ErrTurnInFlight otherwise. The idle
// check and the turn begin happen under one turnMu hold, so two racing
// SourceSystem injects cannot both begin and clobber each other's TurnEvents —
// exactly one wins; the loser waits for completion and retries.
func (b *Backend) tryBeginTurn(turn *delegator.TurnEvents) error {
	return b.tryBegin(turn, false)
}

// tryBeginTurnIgnoringPending is tryBeginTurn minus the pending-work refusal:
// for a SourceSystem inject flagged PendingWorkExempt (a keepalive, #2233).
// The active-turn and post-run-grace refusals still apply — they guard turn
// exclusivity and the autonomous chain gap, not the pending-work window.
func (b *Backend) tryBeginTurnIgnoringPending(turn *delegator.TurnEvents) error {
	return b.tryBegin(turn, true)
}

// tryBegin is the shared exclusive begin: the pending-work gate (unless
// pendingExempt), then under turnMu the active-turn check and the post-run
// chain grace (#1048).
func (b *Backend) tryBegin(turn *delegator.TurnEvents, pendingExempt bool) error {
	// Pending background work (a spawned subagent or run_in_background Bash not
	// yet completed) will chain an autonomous run that owns delivery, so a
	// SourceSystem turn must not begin during the pending window (spec §4).
	// Checked before turnMu — Pending() takes the tracker's own lock, and the
	// retry loop re-checks, so the TOCTOU gap is benign.
	if !pendingExempt && b.agents.Pending() > 0 {
		return delegator.ErrTurnInFlight
	}
	b.turnMu.Lock()
	if b.turnActive {
		b.turnMu.Unlock()
		return delegator.ErrTurnInFlight
	}
	// Grace after an autonomous run: CC often chains back-to-back autonomous
	// runs with a sub-second idle between them. Deferring here keeps a
	// SourceSystem inject (reflection) out of that gap so it can't steal the
	// next run into its silent sink (#1048).
	if !b.lastAutonomousEnd.IsZero() && time.Since(b.lastAutonomousEnd) < autonomousInjectGrace {
		// Reaching here means Pending()==0 and no active run (earlier returns),
		// so the pending-work gate would NOT have blocked this — the grace is the
		// sole guard. Log once per window (Phase 4 instrument-for-removal, #1048):
		// if production never shows this line, the grace is redundant and can go.
		if !b.lastAutonomousEnd.Equal(b.lastGraceLogEnd) {
			b.lastGraceLogEnd = b.lastAutonomousEnd
			b.logger().Infof("autonomous grace blocked a system inject the pending-work gate would not have (%.1fs since last run end) — #1048 grace instrumented for removal",
				time.Since(b.lastAutonomousEnd).Seconds())
		}
		b.turnMu.Unlock()
		return delegator.ErrTurnInFlight
	}
	b.beginTurnLocked(turn)
	b.turnMu.Unlock()
	b.drainEdgeCallbacks()
	b.resetTurnScratch()
	return nil
}

// AwaitingAutonomousRun reports whether a delivering autonomous run is pending
// (a spawned background task not yet completed) or imminently expected: a
// task ended while no turn ran and CC has not yet opened the run reacting to
// it, CC has opened that run and foci is still adopting it (#3322), or the
// post-run chain grace. The inbox consults this to hold system injects across
// the whole background-work window (spec §4); a spawn's watcher and the
// finished-session close read it too, through BackgroundWorkInFlight.
// Pending() is read before turnMu to avoid nesting the tracker lock under
// turnMu.
func (b *Backend) AwaitingAutonomousRun() bool {
	if b.agents.Pending() > 0 {
		return true
	}
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	// An active autonomous run is now a first-class turn (turnActive), covered by
	// the normal in-flight gate; here we only report the pending/imminent window
	// (background work not yet begun as a turn, or the post-run chain grace).
	//
	// The tracker drops a finished task before CC opens the run that reacts
	// to it, and the open callback does real work before the run is a turn:
	// without these two, both gaps read as "nothing running" (#3322).
	if b.autonomousOpening {
		return true
	}
	if len(b.idleRetiredTasks) > 0 && time.Since(b.idleRetiredAt) < idleRetiredRunWait {
		return true
	}
	return !b.lastAutonomousEnd.IsZero() && time.Since(b.lastAutonomousEnd) < autonomousInjectGrace
}

// beginTurnLocked initialises per-turn state. Caller must hold turnMu.
func (b *Backend) beginTurnLocked(turn *delegator.TurnEvents) {
	b.turnActive = true
	b.interruptedTurn.Store(false)
	b.turnEvents = turn
	b.turnRowID = ""
	if turn != nil {
		b.turnRowID = turn.TurnID
	}
	b.turnText.Reset()
	b.turnNotice.Reset()
	b.turnResultCh = make(chan *ResultMessage, 1)
	b.stashedResult = nil
	b.stashedResultMsg = nil
	b.turnOutputTokens = 0
	b.turnCalls = 0
	b.turnModelReplied = false
	b.turnCutByClose = false
	b.redispatchInFlight = false
	// Claimed: tell the agent before the input is written (#3067).
	turn.Began()
}

// AdoptRunningTurn opens a first-class foci turn around a CC run that CC started
// itself (autonomous — no foci send). Mirrors sendToPane minus the SendUser:
// begins the turn (turnActive + turnAutonomous, fresh accumulators) so the
// in-flight run's events, completion, accounting, meta, and nudges flow through
// the normal turn path (#1261). Returns false without adopting if a turn is
// already active — a foci-initiated turn raced this open and owns the run — so
// the caller can unwind the sink/turn-events it prepared. Called by the agent's
// openAutonomousTurn from the running-edge callback, off turnMu.
func (b *Backend) AdoptRunningTurn(turn *delegator.TurnEvents) bool {
	b.turnMu.Lock()
	if b.turnActive {
		b.turnMu.Unlock()
		return false
	}
	b.beginTurnLocked(turn)
	b.turnAutonomous = true
	b.turnMu.Unlock()
	b.resetTurnScratch()
	if b.typingFunc != nil {
		b.typingFunc(true)
	}
	return true
}

// resetTurnScratch clears the non-turnMu turn-start state: cached usage
// (guarded by b.mu) and the activity timestamp seed so the idle reaper has
// an initial deadline rather than polling indefinitely when no events arrive.
func (b *Backend) resetTurnScratch() {
	b.mu.Lock()
	b.lastUsage = nil
	b.mu.Unlock()

	b.touchActivity()
}

// cancelTurn reverses beginTurn on send failure.
func (b *Backend) cancelTurn() {
	b.turnMu.Lock()
	b.turnActive = false
	b.turnEvents = nil
	b.turnMu.Unlock()
}

// sendToPane is the internal begin-turn primitive: starts a fresh turn
// with the given bookkeeping callbacks and sends a plain text user message.
// Called from Inject's begin-turn path (SourceUser/Steer/System at idle);
// not part of the public Delegator surface. exclusive selects tryBeginTurn
// (SourceSystem: fail with ErrTurnInFlight rather than clobber a turn that
// began in a race window) over the unconditional beginTurn.
func (b *Backend) sendToPane(_ context.Context, inj delegator.Inject, exclusive bool) error {
	return b.beginTrackedTurn(inj, exclusive, func(id string) error {
		m := NewUserMessage(inj.Text)
		m.UUID = id
		b.logger().Debugf("sendToPane: calling writer.Send (%d bytes)", len(inj.Text))
		return b.timedSend("sendToPane", m)
	})
}

// beginTrackedTurn registers the turn-starting input, begins the turn, and
// writes it. Registration comes first so a backend whose process has already
// exited refuses before any turn state is touched. A begin that loses the race
// to another turn (exclusive) or a failed write abandons the registration and
// unwinds the turn. An exclusive begin honours inj.PendingWorkExempt (#2233):
// the exempt variant keeps the active-turn and grace refusals but skips the
// pending-work one.
func (b *Backend) beginTrackedTurn(inj delegator.Inject, exclusive bool, write func(id string) error) error {
	p, err := b.registerInput(trackedInputFor(inj))
	if err != nil {
		return err
	}
	if exclusive {
		begin := b.tryBeginTurn
		if inj.PendingWorkExempt {
			begin = b.tryBeginTurnIgnoringPending
		}
		if err := begin(inj.Turn); err != nil {
			b.abandonInput(p)
			return err
		}
	} else {
		b.beginTurn(inj.Turn)
	}

	if b.typingFunc != nil {
		b.typingFunc(true)
	}

	// After the begin, so a refused system turn leaves the running turn's
	// switch alone; before the write, so CC reads it ahead of this turn's end.
	b.setPromptSuggestionsLimit(inj.PromptSuggestion, inj.PromptSuggestionMaxUsage)

	if err := b.writeInput(p, write); err != nil {
		b.cancelTurn()
		return fmt.Errorf("ccstream: send user message: %w", err)
	}
	return nil
}

// timedSend writes msg, warning when the write is slow enough to suggest a
// blocked stdin or writer-mutex contention.
func (b *Backend) timedSend(what string, msg interface{}) error {
	sendStart := time.Now()
	if err := b.writer.Send(msg); err != nil {
		return err
	}
	if elapsed := time.Since(sendStart); elapsed > 5*time.Second {
		b.logger().Warnf("%s: writer.Send took %s (slow — possible mutex contention or blocked stdin)", what, elapsed.Round(time.Millisecond))
	} else {
		b.logger().Debugf("%s: writer.Send returned in %s", what, elapsed.Round(time.Millisecond))
	}
	return nil
}

// trackedInputFor describes an Inject for delivery tracking.
func trackedInputFor(inj delegator.Inject) trackedInput {
	return trackedInput{
		id:           inj.ID,
		text:         inj.Text,
		attachments:  inj.Attachments,
		refs:         inj.Refs,
		source:       inj.Source.String(),
		redeliveries: inj.Redeliveries,
	}
}

// sendToPaneWithAttachments is the internal begin-turn primitive for
// prompts that carry images/documents: a single user message whose content
// blocks are the text followed by each attachment. Called from Inject's
// begin-turn path when len(inj.Attachments) > 0. exclusive as in sendToPane.
func (b *Backend) sendToPaneWithAttachments(_ context.Context, inj delegator.Inject, exclusive bool) error {
	blocks := b.contentBlocks("sendToPaneWithAttachments", inj.Text, inj.Attachments)
	return b.beginTrackedTurn(inj, exclusive, func(id string) error {
		m := NewUserMessageBlocks(blocks)
		m.UUID = id
		b.logger().Debugf("sendToPaneWithAttachments: calling writer.Send (%d blocks)", len(blocks))
		return b.timedSend("sendToPaneWithAttachments", m)
	})
}

// contentBlocks builds a user message's content: text first (when non-empty),
// then each attachment as a base64 image/document block. An attachment with no
// block type (attachmentBlockType) is logged and skipped; what names the
// caller in that log line.
func (b *Backend) contentBlocks(what, text string, atts []delegator.Attachment) []ContentBlock {
	var blocks []ContentBlock
	if text != "" {
		blocks = append(blocks, ContentBlock{Type: "text", Text: text})
	}
	for _, att := range atts {
		blockType, ok := attachmentBlockType(att.MimeType)
		if !ok {
			b.logger().Warnf("%s: skipping %s attachment (%d bytes): the API accepts no base64 block of that type", what, att.MimeType, len(att.Data))
			continue
		}
		blocks = append(blocks, ContentBlock{
			Type: blockType,
			Source: &ContentBlockSource{
				Type:     "base64",
				MimeType: att.MimeType,
				Data:     base64.StdEncoding.EncodeToString(att.Data),
			},
		})
	}
	return blocks
}

// FoldsAttachment implements delegator.FoldAttachmentCarrier: only images
// survive a mid-turn fold. Probed live on CC 2.1.280 (#2099): a user message
// written mid-turn carrying an image block and a PDF document block is stored
// intact as a queued_command, but only the image reaches the model — the PDF
// is silently lost, while the same PDF block in a turn-starting message is
// read fine. A PDF therefore waits for a fresh turn.
func (b *Backend) FoldsAttachment(mimeType string) bool {
	blockType, ok := attachmentBlockType(mimeType)
	return ok && blockType == "image"
}

var _ delegator.FoldAttachmentCarrier = (*Backend)(nil)

// attachmentBlockType returns the CC content block type for a MIME type, and
// false for a type the API rejects as a base64 block. It is an allowlist, not
// "image/* else document": a document block of any type but PDF is a 400, and
// on CC < 2.1.284 a malformed block fails every later turn of the session
// (#2095). The agent layer converts documents to text before they get here;
// this is the backstop for anything that still slips through.
func attachmentBlockType(mimeType string) (string, bool) {
	switch mimeType {
	case "image/jpeg", "image/png", "image/gif", "image/webp":
		return "image", true
	case "application/pdf":
		return "document", true
	}
	return "", false
}

// WaitForTurn blocks until the current turn completes (session idle observed,
// or the legacy complete-on-result fallback / process-exit cleanup fired).
// Returns immediately if no turn is in progress.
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

// IsTurnInFlight reports whether a turn callback is registered but hasn't
// fired yet.
func (b *Backend) IsTurnInFlight() bool {
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	return b.turnActive
}

// sendUserMessage writes a slash command to CC at the default priority. Slash
// commands are commands to CC rather than conversation input, so they are not
// delivery-tracked (#2050).
func (b *Backend) sendUserMessage(text string) error {
	return b.writer.SendUser(text)
}

// sendFold writes an in-flight input at the given queue priority ("" = CC's
// default, "next"), delivery-tracked. CC's classes ("now" > "next" > "later",
// messageQueueManager.ts): "now" additionally aborts the in-flight ask
// (abort('interrupt')) so it is answered immediately in a fresh ask cycle;
// "next" folds at the next mid-turn drain (tool boundary); "later" sits out
// the run entirely (CC uses it for its own background task notifications).
//
// SourceSteer currently sends "next" — same fold point as a follow-up, but
// dequeued through the explicit-priority path so the intent (and this seam)
// stays visible. Using "now" for steers is deliberately NOT wired: it should
// be gated on per-message steer tagging or an aggressive-steer config mode
// (both NYI) — interrupting mid-generation is too disruptive to be every
// steer's default, and "stop right now" already has /reset hard.
//
// Attachments ride along as content blocks after the text, but only images
// reach the model from a fold (see FoldsAttachment); the agent layer queues
// anything else for a fresh turn instead of steering it.
func (b *Backend) sendFold(in trackedInput, priority string) error {
	return b.trackWrite(in, func(id string) error {
		m := NewUserMessagePriority(in.text, priority)
		if len(in.attachments) > 0 {
			m = NewUserMessageBlocks(b.contentBlocks("sendFold", in.text, in.attachments))
			m.Priority = priority
		}
		m.UUID = id
		return b.writer.Send(m)
	})
}

// Inject is the canonical entry point for delivering a user-role event to
// CC. It subsumes SendToPane / SendToPaneWithAttachments / SendCommand —
// the routing decision (begin turn vs queue follow-up vs interrupt+queue
// vs slash command) lives in one place rather than being scattered across
// callsites.
//
// Routing matrix:
//
//	Source   | Turn state | Action
//	---------|------------|--------------------------------------------
//	User     | idle       | begin turn (with attachments if provided)
//	User     | in-flight  | SendUser at default priority; CC folds via mid-turn drain
//	Steer    | in-flight  | SendUser at priority "next"; CC folds via mid-turn drain
//	Steer    | idle       | begin turn — degrades to User-idle
//	System   | idle       | begin turn, atomically (tryBeginTurn)
//	System   | in-flight  | ErrTurnInFlight — never folds; caller waits + retries
//	Compact  | idle       | begin turn (nil events) + send slash command
//	Compact  | in-flight  | wait for the turn to end, then as idle (#2147)
//	Pass     | any        | send slash command (fire-and-forget)
//
// All in-flight injections land inside CC's current run loop — folded
// into the running ask at the next drain point (tool boundary). The
// response belongs to the current foci turn, which completes at the
// run's session_state_changed:idle (see onSessionIdle).
//
// inj.Turn is required for SourceUser/Steer at idle (a fresh turn needs an
// OnTurnComplete sink). Ignored for in-flight injections (the existing
// TurnEvents persists) and for slash commands. Delivery (text, tool events)
// flows through the SessionEvents installed via AttachSessionEvents — not
// inj.Turn.
//
// inj.Attachments become structured content blocks alongside the text, both
// when beginning a new turn and on an in-flight fold — though a fold delivers
// only the types FoldsAttachment accepts.
func (b *Backend) ImmediateInject(ctx context.Context, inj delegator.Inject) error {
	inFlight := b.IsTurnInFlight()
	b.logger().Debugf("Inject: source=%s text_bytes=%d attachments=%d in_flight=%v suggest=%v",
		inj.Source, len(inj.Text), len(inj.Attachments), inFlight, inj.PromptSuggestion)

	switch inj.Source {
	case delegator.SourceUser:
		if !inFlight {
			return b.beginTurnWithText(ctx, inj, false)
		}
		// In-flight follow-up: SendUser at default priority ("next"). CC
		// drains it into the running turn (at the next tool boundary, or as
		// a fresh ask cycle in the same run) — either way it stays inside
		// the current run, so the reply belongs to the current foci turn and
		// the turn completes at that run's idle. inj.Turn is intentionally
		// ignored.
		b.raisePromptSuggestions(inj)
		return b.sendFold(trackedInputFor(inj), "")

	case delegator.SourceSteer:
		if !inFlight {
			// Steer at idle — the turn this steer meant to interrupt finished
			// in the window between the inbox's turnActive check and this
			// dispatch. The inbox builds steers with no inj.Turn, so beginning
			// a turn here would run it untracked (nil TurnEvents → no
			// OnTurnComplete, lost usage/compaction). Decline and let the caller
			// re-route through the normal idle path, which supplies a Turn.
			// If a steer *does* carry its own Turn, it is safe to begin.
			if inj.Turn == nil {
				b.logger().Debugf("Inject(Steer): no turn in flight and no inj.Turn, returning ErrTurnNotInFlight for re-route")
				return delegator.ErrTurnNotInFlight
			}
			b.logger().Debugf("Inject(Steer): no turn in flight, beginning tracked turn from inj.Turn")
			return b.beginTurnWithText(ctx, inj, false)
		}
		// In-flight steer: SendUser at priority "next" — CC folds it into
		// the running ask at the next mid-turn drain (tool boundary),
		// matching CC's own class for user input. It stays inside the
		// current run, so no bookkeeping is needed here: the turn completes
		// at the run's idle. Priority "now" (abort the in-flight ask, answer
		// immediately) is deliberately not used — see sendFold
		// for the NYI gating it should live behind. "Stop right now"
		// semantics live in /reset hard, not Steer.
		b.raisePromptSuggestions(inj)
		return b.sendFold(trackedInputFor(inj), "next")

	case delegator.SourceSystem:
		// System-initiated text (foci send, cron, notifications, error and
		// restart injections) never folds into a running turn — only real
		// user input may steer. tryBeginTurn makes the idle check and turn
		// begin atomic; when a turn is in flight the caller receives
		// ErrTurnInFlight, waits for completion, and retries.
		return b.beginTurnWithText(ctx, inj, true)

	case delegator.SourceCompact:
		// The /compact slash command. Fire-and-forget in the sense that no
		// OnTurnComplete delivers a reply to the user — but the run it starts
		// must still claim turnActive before CC transitions to "running", or
		// that transition looks identical to a spontaneous CC-initiated run
		// and the running-edge autonomous-adoption path (onAutonomousOpen)
		// adopts it as a first-class turn (#1266). That adoption
		// unconditionally Registers its own sink on the session router,
		// clobbering the registration the CALLER's still-in-flight turn owns
		// (compaction runs synchronously inside that turn's post-turn hook,
		// see agent.RunCompaction) — so when the caller's own deferred
		// TurnComplete eventually fires (after compaction finishes), the
		// router has already been cleared by the adopted run and the event
		// falls through to the late-delivery fallback, re-sending the
		// already-delivered pre-compaction reply as a duplicate message.
		// beginTurn(nil) claims turnActive with no TurnEvents — no
		// bookkeeping or delivery is needed for compaction's own output —
		// and the existing nil-turn path in completeTurn/onSessionIdle
		// clears it normally once CC's compaction idle fires.
		return b.sendCompact(ctx, inj.Text)

	case delegator.SourcePass:
		// Other slash commands (/context, /model, etc). Fire-and-forget:
		// response (if any) flows through the agent's normal stream events.
		if inFlight {
			b.logger().Warnf("Inject(%s): called with turn in flight — slash command will queue behind active turn", inj.Source)
		}
		return b.sendUserMessage(inj.Text)
	}
	return fmt.Errorf("ccstream: Inject: unknown source %d", inj.Source)
}

// sendCompact claims a turn for the /compact run and sends it. With a turn in
// flight (only reachable when CC is running a turn foci did not start: /compact
// is not an Immediate command, so a foci turn holds the session worker) it first
// waits for that turn to end. Handing /compact to CC's queue instead is unsafe
// (#2147): CC (>= 2.1.287) runs it after the running turn's idle, and that idle
// would resolve the armed compaction wait as "no boundary" ("Nothing to
// compact") while the later /compact run, unclaimed, got adopted as autonomous
// (#1266). compactDeferred keeps that idle from aborting the wait; the turn
// begin and the deferral clear share one turnMu hold, so no idle can slip
// between them. Loops because another turn may begin before this one wakes.
func (b *Backend) sendCompact(ctx context.Context, text string) error {
	for {
		b.turnMu.Lock()
		if !b.turnActive {
			b.compactDeferred = false
			b.beginTurnLocked(nil)
			b.turnMu.Unlock()
			b.drainEdgeCallbacks()
			b.resetTurnScratch()
			b.setPromptSuggestions(false)
			return b.sendUserMessage(text)
		}
		b.compactDeferred = true
		ch := b.turnResultCh
		b.turnMu.Unlock()
		b.logger().Infof("Inject(compact): turn in flight, waiting for it to end before sending /compact")
		select {
		case <-ch:
		case <-ctx.Done():
			b.turnMu.Lock()
			b.compactDeferred = false
			b.turnMu.Unlock()
			return ctx.Err()
		}
	}
}

// beginTurnWithText starts a new turn, dispatching to the attachments path
// when the inject carries them and to plain text otherwise. Internal to
// Inject — callers reach turn-start through Inject(SourceUser/System) at
// idle. exclusive selects the atomic begin-if-idle path (SourceSystem).
func (b *Backend) beginTurnWithText(ctx context.Context, inj delegator.Inject, exclusive bool) error {
	if len(inj.Attachments) > 0 {
		return b.sendToPaneWithAttachments(ctx, inj, exclusive)
	}
	return b.sendToPane(ctx, inj, exclusive)
}
