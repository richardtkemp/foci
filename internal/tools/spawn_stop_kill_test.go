package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/platform"
	"foci/internal/turnevent"
)

// #3303 (work Mac, 30 Nov): spawn_stop interrupted a CC character spawn's
// turn (#2821), but CC then ran a message the parent had steered in before
// the stop, with 12 more tool calls; a second spawn_stop did nothing. The
// spawn ran on for 23 minutes. A stop must also end the branch's backend
// (SpawnDeps.KillBranch), and a second stop must act again.

// queuedInputSpawnAgent is a delegated (CC) agent whose backend holds a
// message queued before the stop: an interrupt does NOT end its run (CC runs
// the queued message next). Only ending the backend (KillBranch) does.
type queuedInputSpawnAgent struct {
	started chan string
	release chan struct{}
	once    sync.Once

	mu          sync.Mutex
	interrupted []string
	steered     []string
}

func newQueuedInputSpawnAgent() *queuedInputSpawnAgent {
	return &queuedInputSpawnAgent{started: make(chan string, 4), release: make(chan struct{})}
}

func (a *queuedInputSpawnAgent) HandleMessage(ctx context.Context, sk string, _ []string, _ []platform.Attachment) error {
	a.started <- sk
	select {
	case <-a.release:
	case <-time.After(30 * time.Second): // a test that never kills fails, not hangs
	}
	turnevent.Emit(ctx, turnevent.TurnComplete{FinalText: "ended"})
	return nil
}

func (a *queuedInputSpawnAgent) InterruptTurn(sk string) error {
	a.mu.Lock()
	a.interrupted = append(a.interrupted, sk)
	a.mu.Unlock()
	return nil // the queued message keeps the run going
}

func (a *queuedInputSpawnAgent) SteerTurn(_ context.Context, _ string, text string) bool {
	a.mu.Lock()
	a.steered = append(a.steered, text)
	a.mu.Unlock()
	return true
}

func (a *queuedInputSpawnAgent) end() { a.once.Do(func() { close(a.release) }) }

func (a *queuedInputSpawnAgent) steers() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.steered...)
}

// killRecorder is SpawnDeps.KillBranch: it records each kill, and ends the
// agent's run from the endOn-th kill on (0: never).
type killRecorder struct {
	agent *queuedInputSpawnAgent
	endOn int
	kills chan string

	mu sync.Mutex
	n  int
}

func (k *killRecorder) kill(bk string) {
	k.mu.Lock()
	k.n++
	n := k.n
	k.mu.Unlock()
	k.kills <- bk
	if k.endOn > 0 && n >= k.endOn {
		k.agent.end()
	}
}

func (k *killRecorder) waitKill(t *testing.T, what string) string {
	t.Helper()
	select {
	case bk := <-k.kills:
		return bk
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: the spawn's backend was never ended (KillBranch not called)", what)
		return ""
	}
}

func newKillHarness(endOn int) (*followupHarness, *queuedInputSpawnAgent, *killRecorder) {
	agent := newQueuedInputSpawnAgent()
	h := newFollowupHarness(agent)
	k := &killRecorder{agent: agent, endOn: endOn, kills: make(chan string, 8)}
	h.spawner.deps.KillBranch = k.kill
	return h, agent, k
}

// spawn_stop ends the branch's backend, so a run an interrupt would not end
// ends, and reports stopped. Fail-arm: with only the #2821 interrupt the run
// goes on and KillBranch is never called.
func TestSpawnStop_KillsBranchBackend(t *testing.T) {
	t.Parallel()
	h, agent, k := newKillHarness(1)
	defer agent.end()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "Stopping spawn "+id) {
		t.Fatalf("spawn_stop = %q, %v", out.Text, err)
	}
	if got := k.waitKill(t, "spawn_stop"); got != branchKey {
		t.Errorf("killed %q, want the spawn's branch %q", got, branchKey)
	}
	if msg := h.result(t); !strings.Contains(msg, "was stopped by its parent agent (spawn_stop)") {
		t.Fatalf("result = %q, want stopped by its parent agent", msg)
	}
}

// A second spawn_stop while the run has not ended acts again: it ends the
// backend again, and says so. Fail-arm: before #3303 it only answered
// "already being stopped" and did nothing.
func TestSpawnStop_SecondStopActsAgain(t *testing.T) {
	t.Parallel()
	h, agent, k := newKillHarness(2) // the first kill does not end the run
	defer agent.end()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	if _, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	k.waitKill(t, "first spawn_stop")
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "stopped it again") {
		t.Fatalf("second spawn_stop = %q, %v; want it stopped again", out.Text, err)
	}
	if got := k.waitKill(t, "second spawn_stop"); got != branchKey {
		t.Errorf("second kill on %q, want %q", got, branchKey)
	}
	if msg := h.result(t); !strings.Contains(msg, "was stopped by its parent agent (spawn_stop)") {
		t.Fatalf("result = %q, want stopped", msg)
	}
}

// A message to a spawn being stopped is refused, not steered into its turn,
// where it would start the work again. Fail-arm: before #3303 SteerTurn took
// it (Cam's "STOP ... End now." was steered in at 08:42:30).
func TestSpawnSend_RefusedWhileStopping(t *testing.T) {
	t.Parallel()
	h, agent, k := newKillHarness(0) // the run goes on after the stop
	defer agent.end()
	id := h.start(t, "a long clone")
	<-agent.started
	if _, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	k.waitKill(t, "spawn_stop")
	if msg := h.sendRefused(t, id, "add one check to your report"); !strings.Contains(msg, "is being stopped") {
		t.Errorf("refusal = %q, want it being stopped", msg)
	}
	if got := agent.steers(); len(got) != 0 {
		t.Errorf("steered %q into a stopped spawn's turn, want nothing", got)
	}
}

// The user's /stop (SpawnTracker.Stop) ends the backend too, and a repeated
// /stop acts again on a spawn whose run has not ended.
func TestTrackerStop_KillsBranchBackend(t *testing.T) {
	t.Parallel()
	h, agent, k := newKillHarness(0)
	defer agent.end()
	h.start(t, "a long clone")
	branchKey := <-agent.started
	if n := h.tracker.Stop("test/imain"); n != 1 {
		t.Fatalf("Stop = %d, want 1", n)
	}
	if got := k.waitKill(t, "/stop"); got != branchKey {
		t.Errorf("killed %q, want %q", got, branchKey)
	}
	if n := h.tracker.Stop("test/imain"); n != 1 {
		t.Fatalf("second Stop = %d, want 1: the spawn still runs", n)
	}
	k.waitKill(t, "second /stop")
}
