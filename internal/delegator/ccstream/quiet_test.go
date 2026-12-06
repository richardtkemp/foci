package ccstream

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
)

// lockedBuf is a writer the test and Quiet's goroutine can both write to.
type lockedBuf struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedBuf) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedBuf) Close() error { return nil }

// interrupts counts the interrupt control requests written so far.
func (l *lockedBuf) interrupts() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return strings.Count(l.buf.String(), `"subtype":"interrupt"`)
}

// waitInterrupts waits until n interrupts are written.
func (l *lockedBuf) waitInterrupts(t *testing.T, n int, what string) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second) // hang-guard
	for l.interrupts() < n {
		if time.Now().After(deadline) {
			t.Fatalf("%s: %d interrupt(s) written, want %d", what, l.interrupts(), n)
		}
		time.Sleep(time.Millisecond)
	}
}

// quietBackend is a running Backend whose CC is mid-run (session_state
// running), writing to a lockedBuf.
func quietBackend(t *testing.T) (*Backend, *lockedBuf) {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	out := &lockedBuf{}
	b := &Backend{writer: NewWriter(out), workDir: "/work/agent", sessionID: "sess-quiet"}
	b.mu.Lock()
	b.running = true
	b.mu.Unlock()
	stateEvent(b, "running")
	return b, out
}

// runQuiet starts Quiet and returns a channel with its error.
func runQuiet(b *Backend, ctx context.Context) <-chan error {
	done := make(chan error, 1)
	go func() { done <- b.Quiet(ctx) }()
	return done
}

func messageStart(b *Backend) {
	b.OnStreamEvent(json.RawMessage(`{"type":"stream_event","event":{"type":"message_start"}}`))
}

// #3372, the probe's shape (CC 2.1.325): the interrupt ends the ask in
// flight (an error_during_execution result), then CC begins the message it
// had queued as a new ask in the SAME run, with no session_state change; the
// ask's first stream event is the sign. Quiet interrupts that ask at once,
// once, and returns at CC's idle. Fail-arm: without the quietOnAsk hook in
// OnStreamEvent only the first interrupt is written and the queued ask runs.
func TestQuiet_InterruptsQueuedAskUntilIdle(t *testing.T) {
	b, out := quietBackend(t)
	done := runQuiet(b, context.Background())
	out.waitInterrupts(t, 1, "start")

	b.OnResult(&ResultMessage{Subtype: "error_during_execution", ModelUsage: map[string]ModelUsage{}})
	messageStart(b)
	if n := out.interrupts(); n != 2 {
		t.Fatalf("after the queued ask's message_start: %d interrupts, want 2", n)
	}
	messageStart(b) // the same ask again: no second interrupt for it
	if n := out.interrupts(); n != 2 {
		t.Fatalf("a second sign of the same ask wrote another interrupt: %d", n)
	}
	select {
	case err := <-done:
		t.Fatalf("Quiet returned before CC went idle: %v", err)
	default:
	}

	b.OnResult(&ResultMessage{Subtype: "error_during_execution", ModelUsage: map[string]ModelUsage{}})
	stateEvent(b, "idle")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Quiet = %v, want nil at idle", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Quiet did not return at CC's idle")
	}
}

// An input foci wrote that CC has not consumed at idle starts CC's next run:
// Quiet stays on, interrupts that run as it opens, and is done at the idle
// after it. Fail-arm: without the pending check at idle Quiet ends at the
// first idle and the run for the queued input goes uninterrupted.
func TestQuiet_PendingInputAtIdleKeepsQuieting(t *testing.T) {
	b, out := quietBackend(t)
	b.turnMu.Lock()
	b.pendingInputs = append(b.pendingInputs, delegator.PendingInput{ID: "u1", Source: "steer"})
	b.turnMu.Unlock()
	done := runQuiet(b, context.Background())
	out.waitInterrupts(t, 1, "start")

	b.OnResult(&ResultMessage{Subtype: "error_during_execution", ModelUsage: map[string]ModelUsage{}})
	stateEvent(b, "idle")
	select {
	case err := <-done:
		t.Fatalf("Quiet returned at an idle with input unconsumed: %v", err)
	default:
	}
	b.OnInputAck([]string{"u1"})
	stateEvent(b, "running")
	if n := out.interrupts(); n != 2 {
		t.Fatalf("a run CC opened during the gentle stop: %d interrupts, want 2", n)
	}
	stateEvent(b, "idle")
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Quiet = %v", err)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Quiet did not return at the idle after the queued input's run")
	}
}

// A backend already idle needs no gentle stop: Quiet returns at once and
// writes nothing.
func TestQuiet_IdleReturnsAtOnce(t *testing.T) {
	b, out := quietBackend(t)
	stateEvent(b, "idle")
	if err := b.Quiet(context.Background()); err != nil {
		t.Fatalf("Quiet = %v", err)
	}
	if n := out.interrupts(); n != 0 {
		t.Fatalf("Quiet of an idle CC wrote %d interrupts", n)
	}
	// Signs of an ask after it are not interrupted.
	b.OnResult(&ResultMessage{Subtype: "success", ModelUsage: map[string]ModelUsage{}})
	messageStart(b)
	if n := out.interrupts(); n != 0 {
		t.Fatalf("an ask after the gentle stop was interrupted (%d)", n)
	}
}

// Quiet gives up when its ctx ends, and later asks are not interrupted.
func TestQuiet_GivesUpWithCtx(t *testing.T) {
	b, out := quietBackend(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := runQuiet(b, ctx)
	out.waitInterrupts(t, 1, "start")
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Quiet = nil after its ctx ended, want its error")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("Quiet did not return when its ctx ended")
	}
	b.OnResult(&ResultMessage{Subtype: "error_during_execution", ModelUsage: map[string]ModelUsage{}})
	messageStart(b)
	if n := out.interrupts(); n != 1 {
		t.Fatalf("an ask after Quiet gave up was interrupted: %d interrupts", n)
	}
}
