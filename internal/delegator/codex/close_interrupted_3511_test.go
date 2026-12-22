package codex

import (
	"errors"
	"testing"

	"foci/internal/delegator"
)

// #3511: closing a facade under its running turn sends turn/interrupt, and
// codex's turn/completed for it usually arrives before the facade completes
// the turn itself. That answer must end the turn as interrupted too; a turn
// codex finished, or one interrupted with no close (a /stop), must not.
func TestTurnCompletedWhileClosing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, status string
		closing      bool
		want         bool
	}{
		{"interrupted by the close", "interrupted", true, true},
		{"finished as the close began", "completed", true, false},
		{"interrupted by a stop", "interrupted", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			b := newTestBackend(t)
			var got []*delegator.TurnResult
			applySessionAndTurn(b, &delegator.SessionEvents{}, &delegator.TurnEvents{
				OnTurnComplete: func(r *delegator.TurnResult) { got = append(got, r) },
			})
			b.mu.Lock()
			b.facadeClosed = tc.closing
			b.mu.Unlock()
			b.turnMu.Lock()
			b.turnText.WriteString("half an answer")
			b.turnMu.Unlock()

			b.dispatchLocal(turnCompletedLine("tu_1", tc.status, ""))

			if len(got) != 1 {
				t.Fatalf("turn completed %d times, want once", len(got))
			}
			if got[0].Text != "half an answer" {
				t.Errorf("Text = %q, want the text kept", got[0].Text)
			}
			if is := errors.Is(got[0].Interrupted, delegator.ErrTurnInterrupted); is != tc.want {
				t.Errorf("Interrupted = %v, want interrupted=%v", got[0].Interrupted, tc.want)
			}
		})
	}
}
