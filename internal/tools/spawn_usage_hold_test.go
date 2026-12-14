package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/platform"
)

// holdSpawnAgent is a spawn agent with a scriptable usage hold: its first
// turn blocks until its context ends (a step in flight when the hold
// starts); later turns finish at once.
type holdSpawnAgent struct {
	mu      sync.Mutex
	calls   [][]string
	turns   map[*context.CancelCauseFunc]*bool
	holding bool
	lift    chan struct{}
	paused  map[string]bool
	warm    bool
	started chan struct{}
}

func newHoldSpawnAgent(warm bool) *holdSpawnAgent {
	return &holdSpawnAgent{turns: map[*context.CancelCauseFunc]*bool{}, paused: map[string]bool{}, warm: warm, started: make(chan struct{}, 4)}
}

func (h *holdSpawnAgent) HandleMessage(ctx context.Context, _ string, texts []string, _ []platform.Attachment) error {
	h.mu.Lock()
	h.calls = append(h.calls, texts)
	first := len(h.calls) == 1
	h.mu.Unlock()
	h.started <- struct{}{}
	if first {
		<-ctx.Done()
		return ctx.Err()
	}
	return nil
}

func (h *holdSpawnAgent) UsageHoldTurn(ctx context.Context, _, _ string) (context.Context, func() bool) {
	c, cancel := context.WithCancelCause(ctx)
	hit := false
	h.mu.Lock()
	h.turns[&cancel] = &hit
	h.mu.Unlock()
	return c, func() bool {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.turns, &cancel)
		cancel(nil)
		return hit
	}
}

func (h *holdSpawnAgent) startHold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = true
	h.lift = make(chan struct{})
	for cancel, hit := range h.turns {
		*hit = true
		(*cancel)(context.Canceled)
	}
}

func (h *holdSpawnAgent) liftHold() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.holding = false
	close(h.lift)
}

func (h *holdSpawnAgent) UsageHoldActive(string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.holding
}

// The fakes implement the optional interfaces the spawner type-asserts, so a
// signature change must break the build here, not the tests' behaviour.
var (
	_ UsageHoldPauser  = (*holdSpawnAgent)(nil)
	_ UsageHoldRefuser = (*heldSpawnAgent)(nil)
)

func (h *holdSpawnAgent) WaitUsageLift(ctx context.Context, _ string) bool {
	h.mu.Lock()
	lift, holding := h.lift, h.holding
	h.mu.Unlock()
	if !holding {
		return true
	}
	select {
	case <-lift:
		return true
	case <-ctx.Done():
		return false
	}
}

func (h *holdSpawnAgent) UsageHoldPause(key, _ string, on bool) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.paused[key] = on
}

func (h *holdSpawnAgent) CacheExpiry(_ string, at time.Time) time.Time {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.warm {
		return at.Add(time.Hour)
	}
	return time.Time{}
}

func (h *holdSpawnAgent) Calls() [][]string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([][]string(nil), h.calls...)
}

func (h *holdSpawnAgent) anyPaused() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, on := range h.paused {
		if on {
			return true
		}
	}
	return false
}

// startHoldSpawn starts one background clone spawn on ag and
// returns its tracker and result channel.
func startHoldSpawn(t *testing.T, ag *holdSpawnAgent) (*SpawnTracker, chan string) {
	t.Helper()
	results := make(chan string, 4)
	notifier := NewAsyncNotifier(func(_, msg, _, _ string, _ *AgentOrigin) { results <- msg })
	tracker := NewSpawnTracker()
	deps := SpawnDeps{Sessions: &mockSessionBrancher{}, AgentID: "test", FallbackModel: "anthropic/claude-haiku-4-5",
		FallbackFormat: "anthropic", MaxInherit: 2, Notifier: notifier, Tracker: tracker}
	tool := NewSpawner(deps, func() SpawnAgent { return ag }).SpawnTool()
	params, _ := json.Marshal(map[string]any{"name": "held", "prompt": "long task", "context": "clone"})
	if _, err := tool.Execute(WithSessionKey(context.Background(), "test/imain"), params); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	select {
	case <-ag.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the spawn's first step never started")
	}
	return tracker, results
}

// TestSpawn_UsageHoldPausesAndResumes is holdout H9: a background spawn
// running when the hold starts is stopped and paused; its parent gets no
// [SPAWN RESULT] and sees it running; a hold does not
// time it out; at lift its branch gets the resume line, and it then reports
// ONE [SPAWN RESULT].
func TestSpawn_UsageHoldPausesAndResumes(t *testing.T) {
	t.Parallel()
	ag := newHoldSpawnAgent(true)
	tracker, results := startHoldSpawn(t, ag)

	ag.startHold()
	select {
	case msg := <-results:
		t.Fatalf("a [SPAWN RESULT] arrived during the hold: %q", msg)
	case <-time.After(1500 * time.Millisecond): // the hold must not finish the spawn
	}
	if running := tracker.Running("test/imain"); len(running) != 1 {
		t.Fatalf("running spawns during the hold = %d, want the paused one", len(running))
	}
	if !ag.anyPaused() {
		t.Error("the paused spawn is not in the paused (warm) set")
	}

	ag.liftHold()
	select {
	case msg := <-results:
		if !strings.Contains(msg, "[SPAWN RESULT]") || !strings.Contains(msg, "completed") {
			t.Errorf("result = %q, want a completed [SPAWN RESULT]", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no [SPAWN RESULT] after the lift")
	}
	calls := ag.Calls()
	if len(calls) != 2 || len(calls[1]) == 0 || calls[1][0] != UsageResumeLine {
		t.Fatalf("turns = %q, want the first step then the resume line", calls)
	}
	select {
	case msg := <-results:
		t.Errorf("a second [SPAWN RESULT]: %q", msg)
	case <-time.After(200 * time.Millisecond):
	}
	if ag.anyPaused() {
		t.Error("the spawn is still in the paused set after the lift")
	}
}

// TestSpawn_UsageHoldColdNotResumed is the paused-spawn-gone-cold ruling
// (Dick 2026-11-02): at lift a paused spawn whose cache is cold gets no
// resume turn and ends with one [SPAWN RESULT] that says why.
func TestSpawn_UsageHoldColdNotResumed(t *testing.T) {
	t.Parallel()
	ag := newHoldSpawnAgent(false)
	tracker, results := startHoldSpawn(t, ag)
	ag.startHold()
	time.Sleep(100 * time.Millisecond)
	ag.liftHold()
	select {
	case msg := <-results:
		if !strings.Contains(msg, "[SPAWN RESULT]") || !strings.Contains(msg, "not resumed") || !strings.Contains(msg, "cold") {
			t.Errorf("result = %q, want a stopped-by-the-hold, gone-cold [SPAWN RESULT]", msg)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("no [SPAWN RESULT] for the cold paused spawn")
	}
	if calls := ag.Calls(); len(calls) != 1 {
		t.Errorf("turns = %q, want no resume turn", calls)
	}
	if running := tracker.Running("test/imain"); len(running) != 0 {
		t.Errorf("still running after its stop: %+v", running)
	}
}

// heldSpawnAgent is a warm cacheSpawnAgent whose account may hold.
type heldSpawnAgent struct {
	*cacheSpawnAgent
	mu      sync.Mutex
	refusal string
}

func (a *heldSpawnAgent) UsageHoldRefusal(string) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.refusal
}
func (a *heldSpawnAgent) hold(msg string) { a.mu.Lock(); a.refusal = msg; a.mu.Unlock() }

// TestSpawnSend_RefusedDuringUsageHold is the spawn_send half of holdout H8
// and worked example K: during a hold, spawn_send to a WARM finished spawn
// (one the cold rule would resume) is refused with the hold message and
// starts no turn; after the lift the same send resumes it.
func TestSpawnSend_RefusedDuringUsageHold(t *testing.T) {
	t.Parallel()
	agent := &heldSpawnAgent{cacheSpawnAgent: &cacheSpawnAgent{scriptedSpawnAgent: newScriptedSpawnAgent(0),
		expiry: func(now time.Time) time.Time { return now.Add(50 * time.Minute) }}}
	h := newFollowupHarness(agent)
	id := h.start(t, "find the bug")
	waitStarted(t, agent.scriptedSpawnAgent, 0)
	h.result(t)

	agent.hold("the usage hold is on (only keepalives and reminders run) until Tue 3 Nov 04:00.")
	got := h.sendRefused(t, id, "now fix it")
	if !strings.Contains(got, "NOT delivered") || !strings.Contains(got, "usage hold") {
		t.Errorf("send during a hold = %q, want NOT delivered naming the usage hold", got)
	}
	time.Sleep(100 * time.Millisecond)
	if calls, _ := agent.turns(); len(calls) != 1 {
		t.Errorf("turns = %d, want 1 (no turn during the hold)", len(calls))
	}

	agent.hold("")
	if got := h.send(t, id, "now fix it"); !strings.Contains(got, "resumed") {
		t.Fatalf("send after the lift = %q, want it resumed", got)
	}
	waitStarted(t, agent.scriptedSpawnAgent, 1)
}

// TestSpawn_RefusedDuringUsageHold: a new spawn is refused during a hold with
// the hold message and starts no turn (requirement 2).
func TestSpawn_RefusedDuringUsageHold(t *testing.T) {
	t.Parallel()
	agent := &heldSpawnAgent{cacheSpawnAgent: &cacheSpawnAgent{scriptedSpawnAgent: newScriptedSpawnAgent(0),
		expiry: func(now time.Time) time.Time { return now.Add(time.Hour) }}}
	agent.hold("the usage hold is on (only keepalives and reminders run) until Tue 3 Nov 04:00.")
	tool := NewSpawner(SpawnDeps{Sessions: &mockSessionBrancher{}, AgentID: "test", MaxInherit: 2,
		Notifier: NewAsyncNotifier(func(string, string, string, string, *AgentOrigin) {}), Tracker: NewSpawnTracker()},
		func() SpawnAgent { return agent }).SpawnTool()
	params, _ := json.Marshal(map[string]any{"name": "nope", "prompt": "task", "context": "clone"})
	res, err := tool.Execute(WithSessionKey(context.Background(), "test/imain"), params)
	if err == nil {
		t.Fatalf("spawn during a hold = %q, want a refusal as Execute's error (#2849)", res.Text)
	}
	if got := err.Error(); !strings.Contains(got, "NOT started") || !strings.Contains(got, "usage hold") || !strings.Contains(got, "04:00") {
		t.Errorf("spawn during a hold = %q, want NOT started naming the hold and its lift", got)
	}
	if calls, _ := agent.turns(); len(calls) != 0 {
		t.Errorf("turns = %d, want none", len(calls))
	}
}

// heldRecordingObserver records the usage-hold pauses shown for spawns
// (#3256), on top of the recording observer.
type heldRecordingObserver struct {
	recordingSpawnObserver
	hmu  sync.Mutex
	held []spawnHeldCall
}

type spawnHeldCall struct {
	id      string
	held    bool
	untilMs int64
}

var _ SpawnHoldObserver = (*heldRecordingObserver)(nil)

func (o *heldRecordingObserver) SpawnHeld(_, id string, held bool, untilMs int64) {
	o.hmu.Lock()
	defer o.hmu.Unlock()
	o.held = append(o.held, spawnHeldCall{id, held, untilMs})
}

func (o *heldRecordingObserver) heldCalls() []spawnHeldCall {
	o.hmu.Lock()
	defer o.hmu.Unlock()
	return append([]spawnHeldCall(nil), o.held...)
}

// liftHoldSpawnAgent is a holdSpawnAgent that tells when its hold lifts.
type liftHoldSpawnAgent struct {
	*holdSpawnAgent
	liftAt time.Time
}

var _ UsageHoldLifter = (*liftHoldSpawnAgent)(nil)

func (l *liftHoldSpawnAgent) UsageHoldLiftAt(string) time.Time { return l.liftAt }

// TestSpawn_UsageHoldShowsHeld proves a paused spawn is shown held with the
// hold's lift time while paused, and not held after the lift (#3256): the
// app then shows the chat as held, not as running.
func TestSpawn_UsageHoldShowsHeld(t *testing.T) {
	t.Parallel()
	inner := newHoldSpawnAgent(true)
	liftAt := time.UnixMilli(1_800_000_000_000)
	ag := &liftHoldSpawnAgent{holdSpawnAgent: inner, liftAt: liftAt}
	obs := &heldRecordingObserver{}
	results := make(chan string, 4)
	notifier := NewAsyncNotifier(func(_, msg, _, _ string, _ *AgentOrigin) { results <- msg })
	tracker := NewSpawnTracker()
	deps := SpawnDeps{Sessions: &mockSessionBrancher{}, AgentID: "test", FallbackModel: "anthropic/claude-haiku-4-5",
		FallbackFormat: "anthropic", MaxInherit: 2, Notifier: notifier, Tracker: tracker, Observer: obs}
	tool := NewSpawner(deps, func() SpawnAgent { return ag }).SpawnTool()
	params, _ := json.Marshal(map[string]any{"name": "held", "prompt": "long task", "context": "clone"})
	if _, err := tool.Execute(WithSessionKey(context.Background(), "test/imain"), params); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the spawn's first step never started")
	}

	inner.startHold()
	deadline := time.Now().Add(2 * time.Second)
	for len(obs.heldCalls()) == 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	calls := obs.heldCalls()
	if len(calls) != 1 || !calls[0].held || calls[0].untilMs != liftAt.UnixMilli() {
		t.Fatalf("held calls during the hold = %+v, want one held call with the lift time %d", calls, liftAt.UnixMilli())
	}

	inner.liftHold()
	select {
	case <-results:
	case <-time.After(3 * time.Second):
		t.Fatal("no [SPAWN RESULT] after the lift")
	}
	calls = obs.heldCalls()
	if len(calls) != 2 || calls[1].held || calls[1].id != calls[0].id {
		t.Fatalf("held calls after the lift = %+v, want the pause ended", calls)
	}
}

// TestSpawn_UsageHoldStatusSaysPaused is #3381: while the usage hold pauses a
// spawn, spawn_status says it is paused by the hold and when the hold lifts,
// not "running"; after the lift it reads running again. No app observer is
// set: spawn_status must not depend on one.
func TestSpawn_UsageHoldStatusSaysPaused(t *testing.T) {
	t.Parallel()
	inner := newHoldSpawnAgent(true)
	liftAt := time.Date(2026, 12, 6, 13, 10, 0, 0, time.UTC)
	ag := &liftHoldSpawnAgent{holdSpawnAgent: inner, liftAt: liftAt}
	results := make(chan string, 4)
	notifier := NewAsyncNotifier(func(_, msg, _, _ string, _ *AgentOrigin) { results <- msg })
	tracker := NewSpawnTracker()
	deps := SpawnDeps{Sessions: &mockSessionBrancher{}, AgentID: "test", FallbackModel: "anthropic/claude-haiku-4-5",
		FallbackFormat: "anthropic", MaxInherit: 2, Notifier: notifier, Tracker: tracker}
	tool := NewSpawner(deps, func() SpawnAgent { return ag }).SpawnTool()
	params, _ := json.Marshal(map[string]any{"name": "held", "prompt": "long task", "context": "clone"})
	if _, err := tool.Execute(WithSessionKey(context.Background(), "test/imain"), params); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	select {
	case <-inner.started:
	case <-time.After(2 * time.Second):
		t.Fatal("the spawn's first step never started")
	}
	list := func() string { return formatSpawnList(tracker.List("test/imain"), nil, time.Now()) }
	if got := list(); !strings.Contains(got, "running") || strings.Contains(got, "paused") {
		t.Fatalf("spawn_status before the hold = %q, want running and not paused", got)
	}

	inner.startHold()
	want := "paused by the usage hold until " + FormatUsageLift(liftAt)
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(list(), want) && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	got := list()
	if !strings.Contains(got, want) {
		t.Fatalf("spawn_status during the hold = %q, want %q", got, want)
	}
	if strings.Contains(got, "  running ") {
		t.Errorf("spawn_status during the hold = %q, still reads running", got)
	}
	snaps := tracker.List("test/imain")
	if len(snaps) != 1 || !snaps[0].UsagePaused || !snaps[0].PauseLift.Equal(liftAt) {
		t.Fatalf("snapshot during the hold = %+v, want UsagePaused with the lift time", snaps)
	}

	inner.liftHold()
	select {
	case <-results:
	case <-time.After(3 * time.Second):
		t.Fatal("no [SPAWN RESULT] after the lift")
	}
	if snaps := tracker.List("test/imain"); len(snaps) != 1 || snaps[0].UsagePaused {
		t.Fatalf("snapshot after the lift = %+v, want the pause cleared", snaps)
	}
}

// TestSpawnState_UsagePaused pins the paused wording (#3381): with a lift
// time, with none known, and with the running age and pending messages kept.
func TestSpawnState_UsagePaused(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 12, 6, 10, 18, 0, 0, time.UTC)
	lift := time.Date(2026, 12, 6, 13, 10, 0, 0, time.UTC)
	snap := SpawnSnapshot{Running: true, UsagePaused: true, PausedSince: now.Add(-47 * time.Minute), PauseLift: lift, Pending: 2}
	snap.Started = now.Add(-82 * time.Minute)
	got := spawnState(snap, now)
	for _, want := range []string{"paused by the usage hold until " + FormatUsageLift(lift), "paused 47m", "started 1h22m ago", "2 message(s) waiting"} {
		if !strings.Contains(got, want) {
			t.Errorf("spawnState = %q, lacks %q", got, want)
		}
	}
	if strings.HasPrefix(got, "running") {
		t.Errorf("spawnState = %q, starts with running", got)
	}
	snap.PauseLift = time.Time{}
	if got := spawnState(snap, now); !strings.Contains(got, "paused by the usage hold until the window resets") {
		t.Errorf("spawnState with no lift time = %q", got)
	}
}
