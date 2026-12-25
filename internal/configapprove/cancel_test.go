package configapprove

// #3479: the requesting agent can withdraw its own pending request.

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func (h *harness) cancel(agentID, id string) Status {
	h.t.Helper()
	st, err := h.svc.Cancel(agentID, id)
	if err != nil {
		h.t.Fatalf("cancel %s by %s: %v", id, agentID, err)
	}
	return st
}

// TestCancel_ClosesPromptAndLaterPressWritesNothing proves a cancel ends the
// request as withdrawn, closes its prompt saying so, and that Approve or Deny
// pressed afterwards writes nothing and leaves the prompt reading withdrawn.
func TestCancel_ClosesPromptAndLaterPressWritesNothing(t *testing.T) {
	h := newHarness(t)
	st := h.set("agent_loop.max_tool_loops", "20")
	got := h.cancel("main", st.ID)
	if got.Outcome != Withdrawn || got.TooLate {
		t.Fatalf("cancel = %+v, want withdrawn", got)
	}
	if len(h.closed) != 1 || !strings.HasPrefix(h.closed[0], st.ID+": ") || !strings.Contains(h.closed[0], "Withdrawn") {
		t.Errorf("closes = %v, want this prompt closed as withdrawn", h.closed)
	}
	for _, approve := range []bool{true, false} {
		if reply := h.prompt(0).OnAnswer(approve); !strings.Contains(reply, "Withdrawn") {
			t.Errorf("press(approve=%v) after cancel edits the prompt to %q", approve, reply)
		}
	}
	h.timers[0]() // the timeout still queued changes nothing either
	if h.file() != baseConfig || len(h.applied) != 0 {
		t.Errorf("a press after the cancel wrote the file or applied %v", h.applied)
	}
	if got := h.outcome(st.ID); got.Outcome != Withdrawn {
		t.Errorf("outcome after later presses = %+v", got)
	}
	if len(h.closed) != 1 {
		t.Errorf("closes = %v, want one", h.closed)
	}
}

// TestCancel_WakesWaiter proves a Wait following the request returns
// withdrawn when it is cancelled, not at the end of its own wait.
func TestCancel_WakesWaiter(t *testing.T) {
	h := newHarness(t)
	st := h.set("agent_loop.max_tool_loops", "20")
	got := make(chan Status, 1)
	go func() {
		s, _ := h.svc.Wait(context.Background(), st.ID, time.Hour)
		got <- s
	}()
	h.cancel("main", st.ID)
	select {
	case s := <-got:
		if s.Outcome != Withdrawn {
			t.Errorf("waiter got %+v", s)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiter did not end")
	}
}

// TestCancel_OtherAgentRefused proves another agent cannot cancel the
// request, pending or ended: the prompt stays live and an Approve applies.
func TestCancel_OtherAgentRefused(t *testing.T) {
	h := newHarness(t)
	st := h.set("agent_loop.max_tool_loops", "20")
	if _, err := h.svc.Cancel("scout", st.ID); !errors.Is(err, ErrNotOwner) {
		t.Fatalf("err = %v, want ErrNotOwner", err)
	}
	if got := h.outcome(st.ID); got.Outcome != Pending || len(h.closed) != 0 {
		t.Fatalf("after a refused cancel: %+v, closes %v", got, h.closed)
	}
	h.prompt(0).OnAnswer(true)
	if got := h.outcome(st.ID); got.Outcome != Applied {
		t.Errorf("outcome = %+v, want applied", got)
	}
	if _, err := h.svc.Cancel("scout", st.ID); !errors.Is(err, ErrNotOwner) {
		t.Errorf("ended request: err = %v, want ErrNotOwner", err)
	}
}

// TestCancel_AlreadyEndedReportsHow proves a cancel of an ended request
// changes nothing and answers with its real outcome and TooLate, and that
// TooLate stays out of the request's own status.
func TestCancel_AlreadyEndedReportsHow(t *testing.T) {
	for _, tc := range []struct {
		want Outcome
		end  func(h *harness, id string)
	}{
		{Applied, func(h *harness, _ string) { h.prompt(0).OnAnswer(true) }},
		{Denied, func(h *harness, _ string) { h.prompt(0).OnAnswer(false) }},
		{TimedOut, func(h *harness, _ string) { h.timers[0]() }},
		{Withdrawn, func(h *harness, id string) { h.cancel("main", id) }},
	} {
		t.Run(string(tc.want), func(t *testing.T) {
			h := newHarness(t)
			st := h.set("agent_loop.max_tool_loops", "20")
			tc.end(h, st.ID)
			closes := len(h.closed)
			if got := h.cancel("main", st.ID); got.Outcome != tc.want || !got.TooLate {
				t.Errorf("cancel = %+v, want %s and too late", got, tc.want)
			}
			if got := h.outcome(st.ID); got.Outcome != tc.want || got.TooLate {
				t.Errorf("status = %+v", got)
			}
			if len(h.closed) != closes {
				t.Errorf("a cancel that came too late edited the prompt: %v", h.closed)
			}
		})
	}
}

// TestCancel_UnknownID proves an id the service does not hold is an error,
// and does not claim that nothing was changed (it may have been applied).
func TestCancel_UnknownID(t *testing.T) {
	h := newHarness(t)
	if _, err := h.svc.Cancel("main", "cfg-nope"); !errors.Is(err, ErrUnknownRequest) || strings.Contains(err.Error(), "nothing was changed") {
		t.Errorf("err = %v", err)
	}
}

// TestCancel_WhileApproving proves the two sides of an approval in progress.
// The action being applied cannot be withdrawn: its cancel answers at once
// (pending, too late) and the action's outcome stands. A second request can be
// withdrawn meanwhile, and an Approve of it then never runs it.
func TestCancel_WhileApproving(t *testing.T) {
	h := newHarness(t)
	running, release := make(chan struct{}), make(chan struct{})
	first := h.action(func() (string, error) { close(running); <-release; return "✅ created", nil })
	secondRuns := 0
	second := h.action(func() (string, error) { secondRuns++; return "", nil })

	done := make(chan struct{})
	go func() { defer close(done); h.prompt(0).OnAnswer(true) }()
	<-running

	if got := h.cancel("main", first.ID); got.Outcome != Pending || !got.TooLate {
		t.Errorf("cancel of the running action = %+v, want pending and too late", got)
	}
	if got := h.cancel("main", second.ID); got.Outcome != Withdrawn || got.TooLate {
		t.Errorf("cancel beside a running approval = %+v, want withdrawn", got)
	}
	close(release)
	<-done
	if got := h.outcome(first.ID); got.Outcome != Applied {
		t.Errorf("running action ended %+v, want applied", got)
	}
	if reply := h.prompt(1).OnAnswer(true); secondRuns != 0 || !strings.Contains(reply, "Withdrawn") {
		t.Errorf("the withdrawn action ran %d times, prompt %q", secondRuns, reply)
	}
}
