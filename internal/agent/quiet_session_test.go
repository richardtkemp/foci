package agent

import (
	"context"
	"testing"
	"time"
)

// quietMock is a backend with a gentle stop (delegator.Quieter) that runs
// until released.
type quietMock struct {
	*mockBackendDM
	started chan struct{}
	release chan struct{}
}

func (q *quietMock) Quiet(ctx context.Context) error {
	close(q.started)
	select {
	case <-q.release:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// #3372: while a spawn's gentle stop runs, its backend is not closed as idle
// (a graceful close would let Claude Code run its queued input with no
// interrupt to stop it); once the stop returns it is. Fail-arm: without the
// isQuieting check in evictable the backend is evictable throughout.
func TestQuietSession_BackendNotEvictableMeanwhile(t *testing.T) {
	const k = "test-agent/b1"
	q := &quietMock{mockBackendDM: &mockBackendDM{running: true}, started: make(chan struct{}), release: make(chan struct{})}
	mb := &managedBackend{be: q}
	m := &DelegatedManager{backends: map[string]*managedBackend{k: mb}}
	if !m.evictable(k, mb) {
		t.Fatal("an idle backend is not evictable before the gentle stop")
	}
	done := make(chan bool, 1)
	go func() { done <- m.QuietSession(context.Background(), k) }()
	select {
	case <-q.started:
	case <-time.After(10 * time.Second):
		t.Fatal("QuietSession never called the backend's Quiet")
	}
	if m.evictable(k, mb) {
		t.Fatal("the backend is evictable while its gentle stop runs")
	}
	close(q.release)
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("QuietSession = false for a mapped backend")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("QuietSession did not return when Quiet did")
	}
	if !m.evictable(k, mb) {
		t.Fatal("the backend is still not evictable after its gentle stop ended")
	}
}

// A backend without the quiet capability is interrupted once.
func TestQuietSession_FallsBackToOneInterrupt(t *testing.T) {
	const k = "test-agent/b2"
	be := &mockBackendDM{running: true}
	m := &DelegatedManager{backends: map[string]*managedBackend{k: {be: be}}}
	if !m.QuietSession(context.Background(), k) {
		t.Fatal("QuietSession = false for a mapped backend")
	}
	be.mu.Lock()
	interrupted := be.interrupted
	be.mu.Unlock()
	if !interrupted {
		t.Fatal("a backend without Quiet was not interrupted")
	}
	if m.QuietSession(context.Background(), "test-agent/none") {
		t.Fatal("QuietSession = true with no backend")
	}
}
