package agent

import (
	"context"
	"testing"
	"time"

	"foci/internal/delegator"
)

func noneRetry(attempt int) delegator.APIRetry {
	return delegator.APIRetry{Endpoint: "Claude Code", Attempt: attempt, MaxRetries: 15, Delay: time.Second, Status: 0, Category: "unknown"}
}

// TestLastAPIRetry is #3353: a timed-out keepalive's WARN carries its turn's
// last API retry. The keepalive runs on a fork (parent/bN), the record
// outlives the turn's end, output clears it, and a retry before the
// keepalive started is not its cause.
func TestLastAPIRetry(t *testing.T) {
	a := &Agent{}
	const parent = "cam/c1"
	const fork = parent + "/b7"
	start := time.Now()

	if _, _, ok := a.LastAPIRetry(parent, start); ok {
		t.Fatal("no retry reported: ok")
	}

	done := a.markInFlight(fork, false)
	a.noteBackendRetry(fork, noneRetry(2))
	a.noteBackendRetry(fork, noneRetry(3))
	done() // the turn ends; the record stays for the caller's WARN

	r, _, ok := a.LastAPIRetry(parent, start)
	if !ok || r.Attempt != 3 {
		t.Fatalf("retry on a fork of the session: got %+v ok=%v, want attempt 3", r, ok)
	}
	if got := r.LogFields(); got != "attempt=3 max_retries=15 status=none error=unknown" {
		t.Errorf("LogFields = %q", got)
	}
	if _, _, ok := a.LastAPIRetry("cam/c", start); ok {
		t.Error("a key that only shares a prefix (cam/c vs cam/c1) matched")
	}
	if _, _, ok := a.LastAPIRetry(parent, time.Now().Add(time.Second)); ok {
		t.Error("a retry seen before since: matched")
	}

	a.noteBackendProgress(fork)
	if _, _, ok := a.LastAPIRetry(parent, start); ok {
		t.Error("output after the retry: still reported")
	}
}

// TestLastAPIRetry_DropsStale: records older than lastAPIRetryMaxAge go when
// another retry is recorded, so closed forks do not pile up.
func TestLastAPIRetry_DropsStale(t *testing.T) {
	a := &Agent{}
	now := time.Now()
	a.inFlightMu.Lock()
	a.noteLastAPIRetryLocked("cam/c1/b1", noneRetry(1), now.Add(-lastAPIRetryMaxAge-time.Minute))
	a.noteLastAPIRetryLocked("cam/c2", noneRetry(1), now)
	n := len(a.lastAPIRetry)
	a.inFlightMu.Unlock()
	if n != 1 {
		t.Errorf("records = %d, want 1 (the stale fork's dropped)", n)
	}
}

// TestTurnEndQueryExcuse is #3353: a get_context_window that fails right after
// a turn that ended in an API retry loop, or cancelled, logs at INFO with the
// reason; otherwise it is a WARN.
func TestTurnEndQueryExcuse(t *testing.T) {
	a := &Agent{}
	start := time.Now()
	ts := &TurnState{SessionKey: "cam/c1/b2", StartedAt: start, Ctx: context.Background()}
	if got := a.turnEndQueryExcuse(ts); got != "" {
		t.Errorf("healthy turn: excuse %q, want none", got)
	}
	a.noteBackendRetry(ts.SessionKey, noneRetry(4))
	if got := a.turnEndQueryExcuse(ts); got != "the backend was retrying an API call: attempt=4 max_retries=15 status=none error=unknown" {
		t.Errorf("retrying turn: excuse %q", got)
	}
	a.noteBackendProgress(ts.SessionKey)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	ts.Ctx = ctx
	if got := a.turnEndQueryExcuse(ts); got != "the turn was cancelled" {
		t.Errorf("cancelled turn: excuse %q", got)
	}
}
