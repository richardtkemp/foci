package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/platform"
)

// memSpawnStore is an in-memory SpawnStore (agent_metadata rows).
type memSpawnStore struct {
	mu   sync.Mutex
	rows map[string]map[string]string // agent → key → value
}

func newMemSpawnStore() *memSpawnStore {
	return &memSpawnStore{rows: map[string]map[string]string{}}
}

func (m *memSpawnStore) SetAgentMetadata(agentID, key, value string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.rows[agentID] == nil {
		m.rows[agentID] = map[string]string{}
	}
	m.rows[agentID][key] = value
	return nil
}

func (m *memSpawnStore) DeleteAgentMetadata(agentID, key string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.rows[agentID], key)
	return nil
}

func (m *memSpawnStore) AgentMetadataByPrefix(agentID, prefix string) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]string{}
	for k, v := range m.rows[agentID] {
		if strings.HasPrefix(k, prefix) {
			out[k] = v
		}
	}
	return out, nil
}

// record returns the persisted record of spawn id, if any.
func (m *memSpawnStore) record(t *testing.T, id string) (spawnRecord, bool) {
	t.Helper()
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.rows["test"][spawnMetaPrefix+id]
	if !ok {
		return spawnRecord{}, false
	}
	var rec spawnRecord
	if err := json.Unmarshal([]byte(v), &rec); err != nil {
		t.Fatalf("record %s: %v", id, err)
	}
	return rec, true
}

func (m *memSpawnStore) put(t *testing.T, rec spawnRecord) {
	t.Helper()
	b, err := json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	_ = m.SetAgentMetadata("test", spawnMetaPrefix+rec.ID, string(b))
}

// delivery is one InjectToAgentThen call: the test decides whether the
// parent's turn took it.
type delivery struct {
	session, msg string
	done         func(bool)
}

type persistHarness struct {
	spawner    *Spawner
	tracker    *SpawnTracker
	store      *memSpawnStore
	deliveries chan delivery
	notices    chan string
	ctx        context.Context
	// convs keeps API one-shots' conversations (newOneShotHarness); nil
	// otherwise.
	convs *storeConversations
}

func newPersistHarness(agent SpawnAgent, deps func(*SpawnDeps)) *persistHarness {
	h := &persistHarness{
		tracker: NewSpawnTracker(), store: newMemSpawnStore(),
		deliveries: make(chan delivery, 8), notices: make(chan string, 8),
	}
	h.tracker.SetStore(h.store)
	notifier := NewAsyncNotifier(func(sk, msg, _, _ string, _ *AgentOrigin) {
		h.deliveries <- delivery{session: sk, msg: msg, done: func(bool) {}}
	}).WithDeliverThen(func(sk, msg, _ string, _ func(), done func(bool)) {
		h.deliveries <- delivery{session: sk, msg: msg, done: done}
	})
	d := SpawnDeps{
		Sessions:   &mockSessionBrancher{},
		AgentID:    "test",
		MaxInherit: 2,
		Notifier:   notifier,
		Tracker:    h.tracker,
		Notice:     func(sk, text string) { h.notices <- sk + "\n" + text },
	}
	if deps != nil {
		deps(&d)
	}
	h.spawner = NewSpawner(d, func() SpawnAgent { return agent })
	h.ctx = WithSessionKey(context.Background(), "test/imain")
	return h
}

func (h *persistHarness) spawn(t *testing.T, prompt string) string {
	t.Helper()
	params, _ := json.Marshal(map[string]any{"name": "persis1", "prompt": prompt, "context": "clone"})
	res, err := h.spawner.SpawnTool().Execute(h.ctx, params)
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	m := spawnIDRe.FindStringSubmatch(res.Text)
	if m == nil {
		t.Fatalf("no spawn id in %q", res.Text)
	}
	return m[1]
}

func (h *persistHarness) nextDelivery(t *testing.T) delivery {
	t.Helper()
	select {
	case d := <-h.deliveries:
		return d
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for a delivery to the parent")
		return delivery{}
	}
}

func (h *persistHarness) noDelivery(t *testing.T) {
	t.Helper()
	select {
	case d := <-h.deliveries:
		t.Fatalf("unexpected delivery to %s: %q", d.session, d.msg)
	case <-time.After(100 * time.Millisecond):
	}
}

// A running spawn is persisted with its task; its result stays persisted
// until the parent's turn has taken it, so a refused or lost delivery is not
// the end of it (#2589).
func TestSpawnPersistedUntilParentTakesResult(t *testing.T) {
	t.Parallel()
	agent := newScriptedSpawnAgent(1)
	h := newPersistHarness(agent, nil)
	id := h.spawn(t, "count the stars")
	<-agent.started

	rec, ok := h.store.record(t, id)
	if !ok || !rec.Running || rec.Prompt != "count the stars" || rec.Parent != "test/imain" || rec.BranchKey == "" {
		t.Fatalf("running spawn record = %+v (ok %v), want running with its prompt", rec, ok)
	}

	close(agent.gates[0])
	d := h.nextDelivery(t)
	if !strings.Contains(d.msg, "[SPAWN RESULT]") || !strings.Contains(d.msg, "completed") {
		t.Fatalf("delivered %q, want a completed [SPAWN RESULT]", d.msg)
	}
	rec, ok = h.store.record(t, id)
	if !ok || rec.Running || rec.Result != d.msg {
		t.Fatalf("record while the parent has not taken the result = %+v (ok %v), want the result kept", rec, ok)
	}

	d.done(false) // refused: still kept
	if _, ok := h.store.record(t, id); !ok {
		t.Fatal("a refused result was forgotten")
	}
	d.done(true)
	if rec, ok := h.store.record(t, id); ok {
		t.Fatalf("record after the parent took the result = %+v, want none", rec)
	}
}

// errAgent fails its turn once its context ends or release is closed, as a
// delegated turn does when the shutdown closes its backend.
type errAgent struct {
	started chan struct{}
	release chan struct{}
	err     error // the run's error; nil = "backend closed"
}

func (a *errAgent) HandleMessage(ctx context.Context, _ string, _ []string, _ []platform.Attachment) error {
	a.started <- struct{}{}
	select {
	case <-a.release:
	case <-ctx.Done():
	}
	if a.err != nil {
		return a.err
	}
	return errors.New("backend closed")
}

// A run cut short once foci is shutting down is neither reported failed nor
// forgotten: its record stays running for the next process to resume.
func TestSpawnCutByShutdownLeftForNextProcess(t *testing.T) {
	t.Parallel()
	agent := &errAgent{started: make(chan struct{}, 1), release: make(chan struct{})}
	h := newPersistHarness(agent, nil)
	id := h.spawn(t, "long task")
	<-agent.started

	h.tracker.BeginShutdown()
	close(agent.release)

	h.noDelivery(t)
	rec, ok := h.store.record(t, id)
	if !ok || !rec.Running || rec.Result != "" {
		t.Fatalf("record after a shutdown cut = %+v (ok %v), want still running", rec, ok)
	}
}

// #3149: a run the idle reaper ended while its turn waited on a prompt nobody
// answered, just before it expired, is reported to nobody: a [SPAWN RESULT] would start a turn
// in the parent (seen 2026-11-17 03:36 on the work Mac), and Dick ruled the
// reap must not trigger one. The spawn ends failed, and no persisted result is
// left for a restart to deliver.
func TestSpawnPromptReapedEndsWithoutResult(t *testing.T) {
	t.Parallel()
	agent := &errAgent{started: make(chan struct{}, 1), release: make(chan struct{}),
		err: fmt.Errorf("turn: %w", delegator.PromptReaped(delegator.TurnInterrupted("Session closed while turn was in flight"), 170*time.Minute))}
	h := newPersistHarness(agent, nil)
	id := h.spawn(t, "long task")
	<-agent.started
	close(agent.release)

	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, ok := h.store.record(t, id); !ok {
			break
		}
		if time.Now().After(deadline) {
			rec, _ := h.store.record(t, id)
			t.Fatalf("persisted record after a prompt reap = %+v, want it gone (no result to deliver)", rec)
		}
		time.Sleep(10 * time.Millisecond)
	}
	h.noDelivery(t)
	h.tracker.mu.Lock()
	s := h.tracker.spawns["test/imain"][id]
	outcome := ""
	if s != nil {
		outcome = s.outcome
	}
	h.tracker.mu.Unlock()
	if outcome != "failed" {
		t.Errorf("spawn outcome = %q, want failed", outcome)
	}
}

// Without a shutdown the same failure is reported to the parent as before.
func TestSpawnFailureWithoutShutdownStillReported(t *testing.T) {
	t.Parallel()
	agent := &errAgent{started: make(chan struct{}, 1), release: make(chan struct{})}
	h := newPersistHarness(agent, nil)
	h.spawn(t, "long task")
	<-agent.started
	close(agent.release)
	if d := h.nextDelivery(t); !strings.Contains(d.msg, "failed") {
		t.Fatalf("delivered %q, want a failed [SPAWN RESULT]", d.msg)
	}
}

func runningRecord(id string) spawnRecord {
	return spawnRecord{
		ID: id, Parent: "test/imain", BranchKey: "test/imain/b" + id,
		Description: "count the stars", Prompt: "count the stars",
		Started: time.Now().Add(-time.Minute),
		Running: true, Pending: []string{spawnMessageLabel("test/imain") + "also the moons"},
	}
}

// A spawn the last process left running is resumed on its branch: a restart
// notice restating its task, its backend's unconsumed inputs, then the parent
// messages that were waiting. The parent still gets its result, and the user
// is told it was resumed.
func TestRestoreSpawnsResumesRunningSpawn(t *testing.T) {
	t.Parallel()
	agent := newScriptedSpawnAgent(1)
	var took []string
	h := newPersistHarness(agent, func(d *SpawnDeps) {
		d.TakeUndelivered = func(bk string) []string {
			took = append(took, bk)
			return []string{"unconsumed input"}
		}
	})
	rec := runningRecord("spawn-aa")
	h.store.put(t, rec)

	h.spawner.RestoreSpawns()
	if len(took) != 1 || took[0] != rec.BranchKey {
		t.Fatalf("TakeUndelivered calls = %v, want the branch once, before RestoreSpawns returns", took)
	}
	select {
	case n := <-h.notices:
		if !strings.HasPrefix(n, "test/imain\n") || !strings.Contains(n, "Resumed 1") || !strings.Contains(n, "spawn-aa") {
			t.Fatalf("notice = %q, want the parent's user told spawn-aa was resumed", n)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("no restart notice for the user")
	}

	<-agent.started
	if got, ok := h.store.record(t, rec.ID); !ok || got.Resumes != 1 || !got.Running {
		t.Fatalf("record during the resumed run = %+v (ok %v), want running with Resumes 1", got, ok)
	}
	calls, keys := agent.turns()
	if keys[0] != rec.BranchKey {
		t.Fatalf("resumed on %q, want branch %q", keys[0], rec.BranchKey)
	}
	texts := calls[0]
	if len(texts) != 3 || !strings.Contains(texts[0], "FOCI RESTARTED") || !strings.Contains(texts[0], "count the stars") ||
		texts[1] != "unconsumed input" || texts[2] != rec.Pending[0] {
		t.Fatalf("resume turn inputs = %q, want notice+task, unconsumed input, pending message", texts)
	}
	if snap, ok := h.tracker.Lookup("test/imain", rec.ID, 0); !ok || !snap.Running || snap.Resumes != 1 {
		t.Fatalf("tracker after restore = %+v (ok %v), want it running and resumed once", snap, ok)
	}

	close(agent.gates[0])
	d := h.nextDelivery(t)
	if d.session != "test/imain" || !strings.Contains(d.msg, "completed") || !strings.Contains(d.msg, "resumed 1 time(s)") {
		t.Fatalf("delivered %q to %s, want the parent's completed result naming the resume", d.msg, d.session)
	}
	d.done(true)
	if _, ok := h.store.record(t, rec.ID); ok {
		t.Fatal("record kept after the parent took the result")
	}
}

// A spawn that cannot be resumed is reported to its parent and its user as
// lost, never dropped silently.
func TestRestoreSpawnsReportsUnresumableAsLost(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		resumes   int
		canResume bool
		reason    string
	}{
		{"no saved conversation", 0, false, "no saved conversation"},
		{"too many restarts", maxSpawnRestartResumes, true, "interrupted it 3 times"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := newScriptedSpawnAgent(0)
			obs := &recordingSpawnObserver{}
			h := newPersistHarness(agent, func(d *SpawnDeps) {
				d.CanResume = func(string) bool { return tc.canResume }
				d.Observer = obs
			})
			rec := runningRecord("spawn-bb")
			rec.Resumes = tc.resumes
			h.store.put(t, rec)

			h.spawner.RestoreSpawns()
			d := h.nextDelivery(t)
			if !strings.Contains(d.msg, "[SPAWN RESULT]") || !strings.Contains(d.msg, "lost in a foci restart") ||
				!strings.Contains(d.msg, tc.reason) || !strings.Contains(d.msg, "count the stars") {
				t.Fatalf("parent got %q, want a lost [SPAWN RESULT] with the reason and the task", d.msg)
			}
			if n := <-h.notices; !strings.Contains(n, "Could not resume 1") || !strings.Contains(n, "spawn-bb") {
				t.Fatalf("notice = %q, want the user told spawn-bb was lost", n)
			}
			select {
			case <-agent.started:
				t.Fatal("an unresumable spawn was run")
			case <-time.After(50 * time.Millisecond):
			}
			if snap, ok := h.tracker.Lookup("test/imain", rec.ID, 0); !ok || snap.Running || snap.Outcome != "lost" {
				t.Fatalf("tracker = %+v (ok %v), want it known as lost", snap, ok)
			}
			// The app's chit for it ends: no later frame ever would (#3127).
			obs.mu.Lock()
			ended, parents := slices.Clone(obs.ended), slices.Clone(obs.parents)
			obs.mu.Unlock()
			if !slices.Equal(ended, []string{rec.ID}) || len(parents) != 0 {
				t.Fatalf("observer ended %v (started for %v), want spawn-bb ended once and nothing started", ended, parents)
			}
			d.done(true)
			if _, ok := h.store.record(t, rec.ID); ok {
				t.Fatal("record kept after the parent took the lost report")
			}
		})
	}
}

// A result the last process could not hand over is delivered by the next one.
func TestRestoreSpawnsDeliversUntakenResult(t *testing.T) {
	t.Parallel()
	agent := newScriptedSpawnAgent(0)
	h := newPersistHarness(agent, nil)
	rec := runningRecord("spawn-cc")
	rec.Running, rec.Result = false, "[SPAWN RESULT] Branch x (spawn spawn-cc) completed:\n\n42"
	h.store.put(t, rec)

	h.spawner.RestoreSpawns()
	d := h.nextDelivery(t)
	if d.msg != rec.Result {
		t.Fatalf("delivered %q, want the persisted result", d.msg)
	}
	select {
	case n := <-h.notices:
		t.Fatalf("notice %q for a restart that resumed nothing", n)
	default:
	}
	d.done(true)
	if _, ok := h.store.record(t, rec.ID); ok {
		t.Fatal("record kept after delivery")
	}
}

// /stop reaches a restored spawn while it still waits for a slot.
func TestRestoredSpawnStoppableBeforeItRuns(t *testing.T) {
	t.Parallel()
	agent := newScriptedSpawnAgent(0)
	h := newPersistHarness(agent, func(d *SpawnDeps) { d.MaxInherit = 1 })
	_ = h.spawner.slots.acquire(context.Background()) // the only slot is taken
	rec := runningRecord("spawn-dd")
	h.store.put(t, rec)

	h.spawner.RestoreSpawns()
	<-h.notices
	if n := h.tracker.Stop("test/imain"); n != 1 {
		t.Fatalf("Stop stopped %d, want the waiting restored spawn", n)
	}
	h.spawner.slots.release()
	d := h.nextDelivery(t)
	if !strings.Contains(d.msg, "stopped by the user") {
		t.Fatalf("delivered %q, want stopped", d.msg)
	}
}

// A restored spawn's waiting inputs (its backend's unconsumed inputs and the
// parent messages it had queued) stay in its persisted record until its
// resumed run takes them. A second restart while it still waits for a slot
// resumes it with them, each once (#3071).
func TestRestoredSpawnKeepsInputsAcrossSecondRestart(t *testing.T) {
	t.Parallel()
	// The first process: the only slot is taken, so the restored spawn waits.
	first := newPersistHarness(newScriptedSpawnAgent(0), func(d *SpawnDeps) {
		d.MaxInherit = 1
		d.TakeUndelivered = func(string) []string { return []string{"unconsumed input"} }
	})
	_ = first.spawner.slots.acquire(context.Background())
	rec := runningRecord("spawn-ee")
	first.store.put(t, rec)
	first.spawner.RestoreSpawns()
	<-first.notices

	got, ok := first.store.record(t, rec.ID)
	if !ok || !got.Running || len(got.Pending) != 2 || got.Pending[0] != "unconsumed input" || got.Pending[1] != rec.Pending[0] {
		t.Fatalf("record while the restored spawn waits for a slot = %+v (ok %v), want running with its unconsumed input and its queued message pending", got, ok)
	}

	// The second process: the backend's inputs were already taken by the
	// first, so only the record still holds them.
	agent := newScriptedSpawnAgent(1)
	second := newPersistHarness(agent, func(d *SpawnDeps) {
		d.TakeUndelivered = func(string) []string { return nil }
	})
	second.store = first.store
	second.tracker.SetStore(first.store)
	second.spawner.RestoreSpawns()
	<-second.notices
	<-agent.started
	calls, _ := agent.turns()
	texts := calls[0]
	if len(texts) != 3 || !strings.Contains(texts[0], "FOCI RESTARTED") || texts[1] != "unconsumed input" || texts[2] != rec.Pending[0] {
		t.Fatalf("resume turn inputs after the second restart = %q, want notice, unconsumed input, queued message, each once", texts)
	}
	if got, ok := second.store.record(t, rec.ID); !ok || len(got.Pending) != 0 || got.Resumes != 2 {
		t.Fatalf("record during the resumed run = %+v (ok %v), want its inputs taken (no pending) and Resumes 2", got, ok)
	}
	close(agent.gates[0])
	d := second.nextDelivery(t)
	if !strings.Contains(d.msg, "completed") {
		t.Fatalf("delivered %q, want the completed result", d.msg)
	}
	d.done(true)
}

// stubbornAgent's turn ignores its context and ends only when release is
// closed, as a CC turn that has not yet seen its interrupt does.
type stubbornAgent struct {
	started chan struct{}
	release chan struct{}
}

func (a *stubbornAgent) HandleMessage(context.Context, string, []string, []platform.Attachment) error {
	a.started <- struct{}{}
	<-a.release
	return errors.New("backend closed")
}

// #3226: a stop requested before a restart, while the spawn's run has not
// ended yet, is persisted at once; the next process does not resume the
// spawn but reports it stopped (seen 6 Nov on the work Mac: spawn_stop at
// ~01:16, restart at 01:16:49, spawn "resumed 1 time after a foci restart").
func TestSpawnStoppedBeforeRestartNotResumed(t *testing.T) {
	t.Parallel()
	agent := &stubbornAgent{started: make(chan struct{}, 1), release: make(chan struct{})}
	t.Cleanup(func() { close(agent.release) })
	h := newPersistHarness(agent, nil)
	id := h.spawn(t, "long task")
	<-agent.started

	if known, act := h.tracker.stopOne("test/imain", id, stopGentle); !known || act != stopStarted {
		t.Fatalf("stopOne = known %v, act %v, want the running spawn stopped", known, act)
	}
	rec, ok := h.store.record(t, id)
	if !ok || !rec.Stopped {
		t.Fatalf("record after a stop whose run has not ended = %+v (ok %v), want Stopped persisted", rec, ok)
	}
	h.tracker.BeginShutdown()

	// The next process: same rows, a fresh tracker and spawner.
	next := newScriptedSpawnAgent(0)
	obs := &recordingSpawnObserver{}
	h2 := newPersistHarness(next, func(d *SpawnDeps) { d.Observer = obs })
	h2.store.put(t, rec)
	h2.spawner.RestoreSpawns()

	d := h2.nextDelivery(t)
	if d.session != "test/imain" || !strings.Contains(d.msg, "[SPAWN RESULT]") ||
		!strings.Contains(d.msg, "was stopped by "+stoppedBySpawnStop) {
		t.Fatalf("parent got %q, want a stopped [SPAWN RESULT] naming spawn_stop", d.msg)
	}
	select {
	case <-next.started:
		t.Fatal("a spawn stopped before the restart was resumed")
	case <-time.After(50 * time.Millisecond):
	}
	select {
	case n := <-h2.notices:
		if strings.Contains(n, "Resumed") {
			t.Fatalf("notice %q says the stopped spawn was resumed", n)
		}
	default:
	}
	if snap, ok := h2.tracker.Lookup("test/imain", id, 0); !ok || snap.Running || snap.Outcome != "stopped" || snap.Resumes != 0 {
		t.Fatalf("tracker after restore = %+v (ok %v), want it known as stopped, not running, never resumed", snap, ok)
	}
	obs.mu.Lock()
	ended := slices.Clone(obs.ended)
	obs.mu.Unlock()
	if !slices.Equal(ended, []string{id}) {
		t.Fatalf("observer ended %v, want the stopped spawn's chit ended", ended)
	}
	d.done(true)
	if _, ok := h2.store.record(t, id); ok {
		t.Fatal("record kept after the parent took the stopped report")
	}
}
