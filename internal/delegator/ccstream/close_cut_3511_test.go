package ccstream

import (
	"bytes"
	"testing"

	"foci/internal/delegator"
)

// #3511: an aborted ask ends its turn as interrupted only when foci was
// closing the process. A /stop (Interrupt with no close) ends it as before,
// and the pre-answer nudge does not run on an answer the close cut.
func TestAbortedAskIsInterruptedOnlyWhenClosing(t *testing.T) {
	t.Parallel()
	for _, closing := range []bool{false, true} {
		var buf bytes.Buffer
		b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
		b.typingFunc = func(bool) {}
		var completed []*delegator.TurnResult
		nudges := 0
		b.beginTurn(&delegator.TurnEvents{
			OnTurnComplete:     func(r *delegator.TurnResult) { completed = append(completed, r) },
			PreAnswerNudgeFunc: func(*delegator.TurnResult) string { nudges++; return "" },
		})
		stateEvent(b, "running")
		b.mu.Lock()
		b.closing = closing
		b.mu.Unlock()
		b.OnResult(&ResultMessage{Subtype: "error_during_execution", IsError: true, TerminalReason: "aborted_tools"})
		stateEvent(b, "idle")

		if len(completed) != 1 {
			t.Fatalf("closing=%v: turn completed %d times, want once", closing, len(completed))
		}
		if got := completed[0].Interrupted != nil; got != closing {
			t.Errorf("closing=%v: Interrupted = %v", closing, completed[0].Interrupted)
		}
		if closing && nudges != 0 {
			t.Error("the pre-answer nudge ran on an answer the close cut")
		}
	}
}
