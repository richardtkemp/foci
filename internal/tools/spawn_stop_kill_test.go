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
// spawn ran on for 23 minutes. #3372 split the cure: spawn_stop and /stop
// are gentle (SpawnDeps.QuietBranch: interrupt until idle, the process
// lives), and spawn_kill, or a second stop of a spawn still being stopped,
// ends the branch's backend (SpawnDeps.KillBranch).

// queuedInputSpawnAgent is a delegated (CC) agent whose backend holds a
// message queued before the stop: an interrupt does NOT end its run (CC runs
// the queued message next). Ending the backend (KillBranch) does, as does
// its gentle stop when the quietRecorder says the backend went idle.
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
	ended []string // what each kill names as ended (#3401)

	mu sync.Mutex
	n  int
}

func (k *killRecorder) kill(bk string) []string {
	k.mu.Lock()
	k.n++
	n := k.n
	k.mu.Unlock()
	k.kills <- bk
	if k.endOn > 0 && n >= k.endOn {
		k.agent.end()
	}
	return k.ended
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

// quietRecorder is SpawnDeps.QuietBranch: it records each gentle stop, ends
// the agent's run when endRun is set (the backend went idle), and returns
// when released (the gentle stop ends).
type quietRecorder struct {
	agent   *queuedInputSpawnAgent
	endRun  bool
	quiets  chan string
	release chan struct{}
	once    sync.Once
}

func (q *quietRecorder) quiet(bk string) {
	q.quiets <- bk
	if q.endRun {
		q.agent.end()
	}
	select {
	case <-q.release:
	case <-time.After(30 * time.Second): // a test that never releases fails, not hangs
	}
}

func (q *quietRecorder) done() { q.once.Do(func() { close(q.release) }) }

func (q *quietRecorder) waitQuiet(t *testing.T, what string) string {
	t.Helper()
	select {
	case bk := <-q.quiets:
		return bk
	case <-time.After(10 * time.Second):
		t.Fatalf("%s: no gentle stop ran on the spawn's backend (QuietBranch not called)", what)
		return ""
	}
}

// newStopHarness wires both stop paths: KillBranch (k) and QuietBranch (q).
func newStopHarness(endOn int, quietEndsRun bool) (*followupHarness, *queuedInputSpawnAgent, *killRecorder, *quietRecorder) {
	agent := newQueuedInputSpawnAgent()
	h := newFollowupHarness(agent)
	k := &killRecorder{agent: agent, endOn: endOn, kills: make(chan string, 8)}
	q := &quietRecorder{agent: agent, endRun: quietEndsRun, quiets: make(chan string, 8), release: make(chan struct{})}
	h.spawner.deps.KillBranch = k.kill
	h.spawner.deps.QuietBranch = q.quiet
	return h, agent, k, q
}

// noKill fails if the spawn's backend was killed.
func (k *killRecorder) noKill(t *testing.T, what string) {
	t.Helper()
	select {
	case bk := <-k.kills:
		t.Fatalf("%s killed the backend of %q, want a gentle stop only", what, bk)
	default:
	}
}

// #3372: spawn_stop is gentle. It runs the gentle stop on the spawn's branch
// (QuietBranch: interrupt until idle) and does not kill its process; the run
// then ends and reports stopped. Fail-arm: with #3303's stop every spawn_stop
// called KillBranch and never QuietBranch.
func TestSpawnStop_IsGentle(t *testing.T) {
	t.Parallel()
	h, agent, k, q := newStopHarness(0, true)
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "Stopping spawn "+id) || !strings.Contains(out.Text, "interrupted until idle") {
		t.Fatalf("spawn_stop = %q, %v", out.Text, err)
	}
	if got := q.waitQuiet(t, "spawn_stop"); got != branchKey {
		t.Errorf("gentle stop on %q, want the spawn's branch %q", got, branchKey)
	}
	if msg := h.result(t); !strings.Contains(msg, "was stopped by its parent agent (spawn_stop)") {
		t.Fatalf("result = %q, want stopped by its parent agent", msg)
	}
	k.noKill(t, "spawn_stop")
}

// spawn_kill ends the branch's backend at once (#3303's hard kill), so a run
// an interrupt would not end ends, and reports stopped. Fail-arm: without
// spawn_kill's stopKill mode the first stop is gentle and never kills.
func TestSpawnKill_KillsBranchBackend(t *testing.T) {
	t.Parallel()
	h, agent, k, q := newStopHarness(1, false)
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	out, err := h.spawner.KillTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "Killing spawn "+id) {
		t.Fatalf("spawn_kill = %q, %v", out.Text, err)
	}
	if got := k.waitKill(t, "spawn_kill"); got != branchKey {
		t.Errorf("killed %q, want the spawn's branch %q", got, branchKey)
	}
	if msg := h.result(t); !strings.Contains(msg, "was stopped by its parent agent (spawn_kill)") {
		t.Fatalf("result = %q, want stopped by spawn_kill", msg)
	}
	select {
	case bk := <-q.quiets:
		t.Errorf("spawn_kill also ran a gentle stop on %q", bk)
	default:
	}
}

// A second spawn_stop while the spawn is still being stopped kills it (#3372,
// Dick's /stop ruling applied to spawn_stop too). Fail-arm: without the
// "again" escalation in stopLocked the second stop is gentle again.
func TestSpawnStop_SecondStopKills(t *testing.T) {
	t.Parallel()
	h, agent, k, q := newStopHarness(1, false) // the gentle stop does not end the run
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	if _, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	q.waitQuiet(t, "first spawn_stop")
	k.noKill(t, "first spawn_stop")
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "killed it") {
		t.Fatalf("second spawn_stop = %q, %v; want it killed", out.Text, err)
	}
	if got := k.waitKill(t, "second spawn_stop"); got != branchKey {
		t.Errorf("second stop killed %q, want %q", got, branchKey)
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
	h, agent, _, q := newStopHarness(0, false) // the run goes on after the stop
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	<-agent.started
	if _, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	q.waitQuiet(t, "spawn_stop")
	if msg := h.sendRefused(t, id, "add one check to your report"); !strings.Contains(msg, "is being stopped") {
		t.Errorf("refusal = %q, want it being stopped", msg)
	}
	if got := agent.steers(); len(got) != 0 {
		t.Errorf("steered %q into a stopped spawn's turn, want nothing", got)
	}
}

// #3372: the run can end before the gentle stop does (the interrupt ended
// foci's turn, the backend has not gone idle yet). Until it does, spawn_send
// is still refused (it would resume the spawn into the stop) and a second
// stop kills. Fail-arm: without quieting in the snapshot's Stopping the send
// resumes the spawn.
func TestSpawnSend_RefusedWhileGentleStopOutlivesRun(t *testing.T) {
	t.Parallel()
	h, agent, k, q := newStopHarness(0, true) // the gentle stop ends the run, then holds
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	<-agent.started
	if _, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`)); err != nil {
		t.Fatal(err)
	}
	q.waitQuiet(t, "spawn_stop")
	h.result(t) // the run has ended, stopped
	if msg := h.sendRefused(t, id, "carry on"); !strings.Contains(msg, "is being stopped") {
		t.Errorf("refusal = %q, want it being stopped", msg)
	}
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "killed it") {
		t.Fatalf("stop during the gentle stop = %q, %v; want it killed", out.Text, err)
	}
	k.waitKill(t, "stop during the gentle stop")
}

// The user's /stop (SpawnTracker.Stop) is gentle; a repeated /stop while the
// spawn still runs kills it (Dick 2026-12-05, Q3: "First /stop is gentle;
// pressing it again while the spawn still runs kills it").
func TestTrackerStop_GentleThenKill(t *testing.T) {
	t.Parallel()
	h, agent, k, q := newStopHarness(0, false)
	defer agent.end()
	defer q.done()
	h.start(t, "a long clone")
	branchKey := <-agent.started
	if n := h.tracker.Stop("test/imain"); n != 1 {
		t.Fatalf("Stop = %d, want 1", n)
	}
	if got := q.waitQuiet(t, "/stop"); got != branchKey {
		t.Errorf("gentle stop on %q, want %q", got, branchKey)
	}
	k.noKill(t, "first /stop")
	if n := h.tracker.Stop("test/imain"); n != 1 {
		t.Fatalf("second Stop = %d, want 1: the spawn still runs", n)
	}
	if got := k.waitKill(t, "second /stop"); got != branchKey {
		t.Errorf("second /stop killed %q, want %q", got, branchKey)
	}
}

// A run its backend starts by itself while the spawn's gentle stop runs is
// not the spawn's: it does not mark the spawn running again, so it reports
// no [SPAWN RESULT] (the stop interrupts it). Fail-arm: without the quieting
// case claimRun marks the finished spawn running (claimFinished).
func TestClaimRun_WhileQuietingIsAdrift(t *testing.T) {
	t.Parallel()
	tr := NewSpawnTracker()
	tr.Add("test/imain", RunningSpawn{ID: "spawn-q", BranchKey: "test/imain/b1"}, func() {})
	tr.mu.Lock()
	s := tr.spawns["test/imain"]["spawn-q"]
	s.running, s.stopped, s.quieting = false, true, true
	tr.mu.Unlock()
	r := &spawnAutonomousSink{}
	if how := tr.claimRun("test/imain", "spawn-q", r); how != claimQuieting {
		t.Fatalf("claimRun = %v, want claimQuieting", how)
	}
	tr.mu.Lock()
	running := s.running
	tr.mu.Unlock()
	if running || r.owned.Load() {
		t.Errorf("running = %v, owned = %v; want the spawn left ended and the run unowned", running, r.owned.Load())
	}
}

// #3406: a gentle stop of a spawn whose agent has no gentle stop to run (no
// SpawnDeps.QuietBranch: an API agent, or a test harness) stops quieting
// before spawn_stop returns. Before, its quieting ended on a goroutine, so
// the run could end and report before it did, and a second spawn_stop then
// found the spawn "already being stopped" and killed it instead of saying it
// is not running (TestSpawnStopBackgroundSpawn, about 1 run in 125).
// Fail-arm: run the nil work on the goroutine (as before) and the quieting
// read straight after the stop finds it still set.
func TestSpawnStop_NoQuietBranchEndsQuietingAtOnce(t *testing.T) {
	t.Parallel()
	agent := newScriptedSpawnAgent(1) // the first turn blocks until stopped
	h := newFollowupHarness(agent)
	id := h.start(t, "a long clone")
	waitStarted(t, agent, 0)
	h.tracker.mu.Lock()
	sp := h.tracker.spawns["test/imain"][id]
	h.tracker.mu.Unlock()
	if sp == nil {
		t.Fatalf("spawn %s is not tracked under test/imain", id)
	}
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "Stopping spawn "+id) {
		t.Fatalf("spawn_stop = %q, %v", out.Text, err)
	}
	h.tracker.mu.Lock()
	quieting := sp.quieting
	h.tracker.mu.Unlock()
	if quieting {
		t.Errorf("quieting after spawn_stop returned; want it ended at once with no gentle stop to run")
	}
	h.result(t)
	out, err = h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "is not running") {
		t.Errorf("second spawn_stop = %q, %v; want not running", out.Text, err)
	}
}

// endRecorder is SpawnDeps.EndBranch and BranchProcesses: the branch's
// backend runs procs until it is ended (#3401).
type endRecorder struct {
	procs []string
	ends  chan string
}

func (e *endRecorder) end(bk string) []string {
	e.ends <- bk
	return e.procs
}

func (e *endRecorder) list(string) []string { return e.procs }

// newEndHarness is newStopHarness with the end of a stopped spawn wired
// (EndBranch, BranchProcesses), as a delegated agent's host has it.
func newEndHarness(endOn int, quietEndsRun bool) (*followupHarness, *queuedInputSpawnAgent, *killRecorder, *quietRecorder, *endRecorder) {
	h, agent, k, q := newStopHarness(endOn, quietEndsRun)
	e := &endRecorder{procs: []string{"pid 101: bash ./night.sh", "pid 102: python bench.py"}, ends: make(chan string, 8)}
	k.ended = e.procs
	h.spawner.deps.EndBranch = e.end
	h.spawner.deps.BranchProcesses = e.list
	return h, agent, k, q, e
}

// spawnLogText is every entry of the spawn's activity log, one per line.
func (h *followupHarness) spawnLogText(id string) string {
	h.tracker.mu.Lock()
	defer h.tracker.mu.Unlock()
	var b strings.Builder
	for _, e := range h.tracker.spawns["test/imain"][id].log {
		b.WriteString(e.Text + "\n")
	}
	return b.String()
}

// #3401 (Dick 2026-12-16: "Shells die, whole tree, stop names them"): a
// gentle stop ends the spawn once its backend is idle: EndBranch ends the
// backend with every process it started. spawn_stop names those processes,
// and the spawn's log names what was ended. Fail-arm: without the EndBranch
// call in quietStoppedBranch the gentle stop ends with the backend and its
// shells left running (NUC 7 Dec; work Mac 15 Dec).
func TestSpawnStop_GentleStopEndsSpawnAndItsProcesses(t *testing.T) {
	t.Parallel()
	h, agent, k, q, e := newEndHarness(0, true)
	defer agent.end()
	id := h.start(t, "a long clone")
	branchKey := <-agent.started
	out, err := h.spawner.StopTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "bash ./night.sh") || !strings.Contains(out.Text, "python bench.py") {
		t.Fatalf("spawn_stop = %q, %v; want it to name the spawn's processes", out.Text, err)
	}
	q.waitQuiet(t, "spawn_stop")
	h.result(t)
	select {
	case bk := <-e.ends:
		t.Fatalf("ended %q before its gentle stop returned", bk)
	default:
	}
	q.done()
	select {
	case bk := <-e.ends:
		if bk != branchKey {
			t.Errorf("ended %q, want the spawn's branch %q", bk, branchKey)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the gentle stop never ended the spawn (EndBranch not called)")
	}
	k.noKill(t, "spawn_stop")
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(h.spawnLogText(id), "its stop ended 2 process(es)") {
		if time.Now().After(deadline) {
			t.Fatalf("spawn log = %q, want the ended processes named", h.spawnLogText(id))
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// spawn_kill names the processes it ends, and the spawn's log names what
// was ended. Fail-arm: drop noteEnded from killStoppedBranch and the log
// names nothing.
func TestSpawnKill_NamesProcesses(t *testing.T) {
	t.Parallel()
	h, agent, k, q, _ := newEndHarness(1, false)
	defer agent.end()
	defer q.done()
	id := h.start(t, "a long clone")
	<-agent.started
	out, err := h.spawner.KillTool().Execute(h.ctx, json.RawMessage(`{"id":"`+id+`"}`))
	if err != nil || !strings.Contains(out.Text, "pid 101: bash ./night.sh") {
		t.Fatalf("spawn_kill = %q, %v; want it to name the spawn's processes", out.Text, err)
	}
	k.waitKill(t, "spawn_kill")
	h.result(t)
	deadline := time.Now().Add(10 * time.Second)
	for !strings.Contains(h.spawnLogText(id), "its stop ended 2 process(es)") {
		if time.Now().After(deadline) {
			t.Fatalf("spawn log = %q, want the ended processes named", h.spawnLogText(id))
		}
		time.Sleep(10 * time.Millisecond)
	}
}
