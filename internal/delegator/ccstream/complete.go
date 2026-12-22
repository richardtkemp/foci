package ccstream

import (
	"strconv"
	"time"

	"foci/internal/delegator"
)

// onSessionIdle handles CC's session_state_changed:idle — the authoritative
// end of CC's internal run loop and therefore of the foci turn. Every ask
// cycle CC ran for this turn (the original message plus any drained steers,
// follow-ups, nudges, aborts and background-agent flushes) has emitted its
// result by now, so the stashed result is the turn's final accounting.
//
// The pre-answer nudge gate runs here, on the final stashed result, rather
// than per-result: with 0/1/N results per turn only idle identifies the
// answer worth verifying. When the gate returns a follow-up it is sent as a
// fresh user message and the turn is held open (redispatchInFlight) — CC
// starts a new run for it, whose result clears the flag and whose idle
// completes the turn with the revised answer. The gate's caller guarantees
// it stops returning a follow-up after the first fire (the turn_delegated
// closure tracks "fired" locally), so the second idle falls through to
// completion.
func (b *Backend) onSessionIdle() {
	b.sweepPendingAtIdle()

	if b.leaveGoneModel() {
		return
	}

	b.turnMu.Lock()
	turn := b.turnEvents
	active := b.turnActive
	redispatch := b.redispatchInFlight
	result := b.stashedResult
	b.turnMu.Unlock()

	if !active {
		// No foci turn is open for this run — a slash-command run, or a run whose
		// autonomous adopt was declined (onAutonomousOpen unset, e.g. tests). A
		// first-class turn — including an adopted autonomous run (#1261) — always
		// sets turnActive before its text flows, so a real user-facing reply never
		// lands here; there is nothing to complete or deliver.
		return
	}
	if redispatch {
		// A pre-answer follow-up is still owed a result — this idle closed
		// the run that ended before CC picked the follow-up up. Keep the
		// turn open; the follow-up's own run ends in the idle that counts.
		b.logger().Debugf("onSessionIdle: pre-answer re-dispatch outstanding; holding turn open")
		return
	}

	if b.tryPreAnswerRedispatch(turn, result) {
		return
	}

	b.completeTurn("idle")
}

// drainEdgeCallbacks fires queued reader-goroutine edge callbacks (the
// autonomous-open enqueued at the running edge, #1261) in FIFO order. fireMu
// serialises drainers so exactly one fires them in order; turnMu is taken only
// to pop each callback and released before firing it (the callbacks re-enter
// the agent — building sinks, taking agent locks — and must not run under
// turnMu). A concurrent drainer blocks on fireMu, then finds an empty queue.
func (b *Backend) drainEdgeCallbacks() {
	b.fireMu.Lock()
	defer b.fireMu.Unlock()
	for {
		b.turnMu.Lock()
		if len(b.edgeCallbacks) == 0 {
			b.turnMu.Unlock()
			return
		}
		fn := b.edgeCallbacks[0]
		b.edgeCallbacks = b.edgeCallbacks[1:]
		b.turnMu.Unlock()
		fn()
	}
}

// tryPreAnswerRedispatch runs the pre-answer nudge gate against the turn's
// final (stashed) result. When the gate returns a follow-up it is sent as a
// fresh user message and the turn is held open for the revised answer;
// returns true so the caller skips completion. A send failure degrades to
// completing with the first-round result (returns false). Shared by
// onSessionIdle (the normal path) and OnResult's legacy fallback, so the
// verification nudge behaves identically with and without session-state
// events.
func (b *Backend) tryPreAnswerRedispatch(turn *delegator.TurnEvents, result *delegator.TurnResult) bool {
	if turn == nil || turn.PreAnswerNudgeFunc == nil || result == nil {
		return false
	}
	b.turnMu.Lock()
	cut := b.turnCutByClose
	b.turnMu.Unlock()
	if cut {
		return false // no answer to verify, and stdin is closing
	}
	followUp := turn.PreAnswerNudgeFunc(result)
	if followUp == "" {
		return false
	}
	if err := b.sendFold(trackedInput{text: followUp, source: "preanswer-nudge"}, ""); err != nil {
		b.logger().Errorf("pre-answer re-dispatch: send user: %v — completing with first-round result", err)
		return false
	}
	b.turnMu.Lock()
	b.redispatchInFlight = true
	// The revision supersedes the first-round answer: reset the text
	// accumulator so the final result carries only the revised reply. The
	// token and cost accumulators are NOT reset — the re-dispatch is more ask
	// cycles inside the same turn, exactly like a mid-turn steer, and the turn
	// writes one api.db row whose output/turn_* sum every cycle of both rounds
	// while input/cache stay the final cycle's context fill (#1856).
	b.turnText.Reset()
	b.turnNotice.Reset()
	b.turnMu.Unlock()
	if b.typingFunc != nil {
		b.typingFunc(true)
	}
	b.touchActivity()
	b.logger().Debugf("turn_lifecycle event=preanswer_redispatch followup_len=%d round1_textlen=%d",
		len(followUp), len(result.Text))
	return true
}

// closedMidTurn is the notice of a turn foci's own Close cut.
const closedMidTurn = "Session closed while turn was in flight"

// completeTurn fires OnTurnComplete for the current turn with the stashed
// result and resets turn state. Callers: onSessionIdle (the normal path) and
// OnResult's legacy fallback when CC emits no session-state events. The claim
// of turnEvents happens in one turnMu critical section, so a racing
// finalizeExit (which claims the same way) fires at most one completion; the
// agent layer's sync.Once is the hard backstop.
//
// A turn foci's own Close cut ends as interrupted here too, as finalizeExit
// ends one whose process exits first (#3070): CC usually answers the close's
// interrupt before it exits, so this path normally wins (#3511).
func (b *Backend) completeTurn(reason string) {
	b.mu.Lock()
	closing := b.closing
	b.mu.Unlock()
	b.turnMu.Lock()
	if !b.turnActive {
		b.turnMu.Unlock()
		return
	}
	turn := b.turnEvents
	result := b.stashedResult
	msg := b.stashedResultMsg
	resultCh := b.turnResultCh
	cycles := b.turnCalls
	modelReplied := b.turnModelReplied
	autonomous := b.turnAutonomous
	cut := b.turnCutByClose || (closing && result == nil)
	b.turnEvents = nil
	b.turnActive = false
	b.turnAutonomous = false
	b.stashedResult = nil
	b.stashedResultMsg = nil
	b.redispatchInFlight = false
	if autonomous {
		// Arm the post-run grace: for a short window after a CC-initiated turn
		// completes, SourceSystem injects still defer (tryBeginTurn) so a
		// reflection/keepalive can't slip in between this turn's idle and a
		// possible back-to-back continuation whose running edge re-arms turnActive.
		b.lastAutonomousEnd = time.Now()
	}
	b.turnMu.Unlock()

	if result == nil {
		// Idle with no result at all this turn (CC aborted before any ask
		// cycle finished). Complete empty so the orchestrator releases.
		result = &delegator.TurnResult{}
	}
	if cut {
		result.Interrupted = delegator.TurnInterrupted(closedMidTurn)
		if result.Text == "" {
			result.Text = closedMidTurn
		}
	}
	// A turn that ended on an API outage before any real model call replied
	// did not run its input (#3355).
	if !modelReplied && resultAPIOutage(msg) {
		result.APIUnavailable = true
		b.logger().Warnf("turn ended on an API outage with no model reply (api_error=%q status=%s): its input did not run",
			msg.APIError, apiErrorStatusText(msg.APIErrorStatus))
	}

	b.logger().Debugf("turn complete (%s): had_turn_events=%v cycles=%d textlen=%d",
		reason, turn != nil, cycles, len(result.Text))
	b.logger().Debugf("turn_lifecycle event=complete reason=%s had_turn_events=%v cycles=%d textlen=%d out_total=%d",
		reason, turn != nil, cycles, len(result.Text), resultOutputTokens(result))

	// Background agents outlive the turn that spawned them, so they are NOT
	// cleared here — they persist across turns and are removed individually by
	// task_notification (or the tracker's max-age prune). ClearAll now runs
	// only on session exit (lifecycle finalizeExit).

	// The turn's activity closes in the ledger once nothing of it is still
	// spending: a background subagent can outlive it (R8).
	if turn != nil {
		b.ledger.Load().turnEnded(turn.TurnID)
	}
	// Fire OnTurnComplete OUTSIDE any lock, once the turn's main-thread calls
	// are in the ledger: the agent layer reads the turn's total from it.
	if turn != nil && turn.OnTurnComplete != nil {
		b.ledger.Load().flush()
		turn.OnTurnComplete(result)
	}

	if b.typingFunc != nil {
		b.typingFunc(false)
	}

	// Signal WaitForTurn (non-blocking). msg may be nil when the turn had no
	// result; the channel signal alone is what waiters block on.
	if resultCh != nil {
		select {
		case resultCh <- msg:
		default:
		}
	}
}

// resultOutputTokens is a nil-safe accessor for logging.
func resultOutputTokens(r *delegator.TurnResult) int {
	if r == nil || r.Usage == nil {
		return 0
	}
	return r.Usage.OutputTokens
}

// outageAPIErrors are the CC api_error kinds of a call that failed because the
// API could not be reached in time: worth running again once it is back
// (#3355). Read from CC 2.1.325's own list of kinds.
var outageAPIErrors = map[string]bool{
	"connection_failed":   true,
	"stream_idle_timeout": true,
	"computer_slept":      true,
}

// resultAPIOutage reports whether msg ends a run on an API outage: CC's last
// call failed (terminal_reason "api_error") with no connection, a stream
// timeout, or an HTTP 408, 5xx or 529 overload. A request CC or the API
// refused (a 400, an auth failure, a 429 rate limit) is not an outage: running
// it again would fail the same way, or another path (the re-login, the usage
// gate) handles it.
func resultAPIOutage(msg *ResultMessage) bool {
	if msg == nil || msg.TerminalReason != "api_error" {
		return false
	}
	if outageAPIErrors[msg.APIError] {
		return true
	}
	if s := msg.APIErrorStatus; s != nil {
		return *s == 408 || *s >= 500
	}
	return false
}

// apiErrorStatusText renders an api_error_status for a log line.
func apiErrorStatusText(s *int) string {
	if s == nil {
		return "none"
	}
	return strconv.Itoa(*s)
}
