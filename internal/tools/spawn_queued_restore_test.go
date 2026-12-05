package tools

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
)

// queueEventObserver records the SpawnObserver events a queued spawn's
// restart touches (#3250), as "<kind> <id> <text>": "started" with the shown
// name and prompt, "queued"/"unqueued", "ended".
type queueEventObserver struct {
	mu     sync.Mutex
	events []string
}

func (o *queueEventObserver) add(e string) {
	o.mu.Lock()
	defer o.mu.Unlock()
	o.events = append(o.events, e)
}

func (o *queueEventObserver) snapshot() []string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.events)
}

func (o *queueEventObserver) SpawnStarted(_ string, s RunningSpawn, prompt string) {
	o.add("started " + s.ID + " name=" + s.Label() + " prompt=" + prompt)
}
func (o *queueEventObserver) SpawnText(string, string, string)      {}
func (o *queueEventObserver) SpawnTool(string, string, string)      {}
func (o *queueEventObserver) SpawnPrompt(string, string, string)    {}
func (o *queueEventObserver) SpawnModel(string, string, string)     {}
func (o *queueEventObserver) SpawnRetry(string, string, int64, int) {}
func (o *queueEventObserver) SpawnEnded(_ string, id string)        { o.add("ended " + id) }
func (o *queueEventObserver) SpawnQueued(_ string, id string, q bool) {
	if q {
		o.add("queued " + id)
	} else {
		o.add("unqueued " + id)
	}
}

// restartedHarness is a new process over a copy of h's persisted spawns.
func restartedHarness(h *persistHarness, agent SpawnAgent, deps func(*SpawnDeps)) *persistHarness {
	h2 := newPersistHarness(agent, deps)
	h2.store = copyStore(h.store)
	h2.tracker.SetStore(h2.store)
	return h2
}

// #3250 (Dick 2026-12-05: "it should started with the prompt it's parent
// provided, exactly the same as if foci did not restart"): a background spawn
// queued at the spawn limit that a restart interrupts before it ever ran is
// started by the next process with exactly the input its launch gave it (its
// labelled task, then the message queued for it), no restart notice, no
// "(resumed after restart)" label and no resume counted. Its branch has no
// conversation yet, which does not make it lost. The app shows it queued
// until it gets its slot.
func TestRestoredQueuedSpawnStartsAsLaunched(t *testing.T) {
	t.Parallel()
	first := newPersistHarness(newScriptedSpawnAgent(0), func(d *SpawnDeps) { d.MaxInherit = 1 })
	_ = first.spawner.slots.acquire(context.Background()) // the only slot is taken
	id := first.spawn(t, "count the stars")
	if _, err := first.spawner.SendTool().Execute(first.ctx, json.RawMessage(`{"id":"persis1","message":"also the moons"}`)); err != nil {
		t.Fatalf("spawn_send to the queued spawn: %v", err)
	}
	label := spawnMessageLabel("test/imain")
	rec, ok := first.store.record(t, id)
	if !ok || !rec.Running || !rec.Queued || !rec.QueuedFirst || rec.QueuedAt.IsZero() {
		t.Fatalf("record of the queued spawn = %+v (ok %v), want running, queued for its first run", rec, ok)
	}

	agent := newScriptedSpawnAgent(1)
	obs := &queueEventObserver{}
	second := restartedHarness(first, agent, func(d *SpawnDeps) {
		d.Observer = obs
		d.MaxInherit = 1
		d.CanResume = func(string) bool { return false } // the branch never ran
		d.TakeUndelivered = func(string) []string { return nil }
	})
	_ = second.spawner.slots.acquire(context.Background()) // still at the limit after the restart
	second.spawner.RestoreSpawns()
	n := <-second.notices
	if !strings.Contains(n, "Still queued") || !strings.Contains(n, id) || strings.Contains(n, "Resumed") || strings.Contains(n, "Could not resume") {
		t.Fatalf("restart notice = %q, want %s listed as still queued, not resumed or lost", n, id)
	}
	if snap, ok := second.tracker.Lookup("test/imain", id, 0); !ok || !snap.Queued || snap.Resumes != 0 {
		t.Fatalf("tracker while it waits = %+v (ok %v), want queued, no resume", snap, ok)
	}
	if got := obs.snapshot(); len(got) != 2 || got[0] != "started "+id+" name=persis1 prompt=count the stars" || got[1] != "queued "+id {
		t.Fatalf("app events while it waits = %q, want it shown started (no restart label) and queued", got)
	}

	second.spawner.slots.release()
	<-agent.started
	calls, _ := agent.turns()
	want := []string{label + "count the stars", label + "also the moons"}
	if !slices.Equal(calls[0], want) {
		t.Fatalf("first turn inputs = %q, want exactly %q", calls[0], want)
	}
	if got, ok := second.store.record(t, id); !ok || got.Queued || got.Resumes != 0 {
		t.Fatalf("record during its run = %+v (ok %v), want no longer queued, Resumes 0", got, ok)
	}
	if got := obs.snapshot(); len(got) != 3 || got[2] != "unqueued "+id {
		t.Fatalf("app events = %q, want it unqueued when its run starts, and not started again", got)
	}
	close(agent.gates[0])
	d := second.nextDelivery(t)
	if !strings.Contains(d.msg, "completed") || strings.Contains(d.msg, "resumed") {
		t.Fatalf("delivered %q, want a completed result that names no restart resume", d.msg)
	}
	d.done(true)
}

// #3250: a spawn_send that resumed a finished spawn at the limit, queued when
// the restart came, is run by the next process with its message alone, as
// the resume would have run it: no restart notice and no restart label.
func TestRestoredQueuedResumeRunsItsMessageOnly(t *testing.T) {
	t.Parallel()
	first := newPersistHarness(newScriptedSpawnAgent(0), func(d *SpawnDeps) { d.MaxInherit = 1 })
	id := first.spawn(t, "count the stars")
	d := first.nextDelivery(t)
	d.done(true)
	waitFor(t, "the finished spawn's record to go", func() bool { _, ok := first.store.record(t, id); return !ok })
	_ = first.spawner.slots.acquire(context.Background()) // the only slot is taken
	res, err := first.spawner.SendTool().Execute(first.ctx, json.RawMessage(`{"id":"persis1","message":"go on please"}`))
	if err != nil || !strings.Contains(res.Text, "QUEUED") {
		t.Fatalf("spawn_send at the limit = %q, %v; want queued", res.Text, err)
	}
	label := spawnMessageLabel("test/imain")
	rec, ok := first.store.record(t, id)
	if !ok || !rec.Running || !rec.Queued || rec.QueuedFirst || !slices.Equal(rec.Pending, []string{label + "go on please"}) {
		t.Fatalf("record of the queued resume = %+v (ok %v), want running, queued (not a first run), its message pending", rec, ok)
	}

	agent := newScriptedSpawnAgent(1)
	obs := &queueEventObserver{}
	second := restartedHarness(first, agent, func(d *SpawnDeps) {
		d.Observer = obs
		d.CanResume = func(string) bool { return true }
		d.TakeUndelivered = func(string) []string { return nil }
	})
	second.spawner.RestoreSpawns()
	<-second.notices
	<-agent.started
	calls, _ := agent.turns()
	if want := []string{label + "go on please"}; !slices.Equal(calls[0], want) {
		t.Fatalf("resumed turn inputs = %q, want exactly %q", calls[0], want)
	}
	got := obs.snapshot()
	if len(got) < 3 || got[0] != "started "+id+" name=persis1 prompt=go on please" || got[1] != "queued "+id || got[2] != "unqueued "+id {
		t.Fatalf("app events = %q, want started with its message (no restart label), queued, unqueued", got)
	}
	close(agent.gates[0])
	if d := second.nextDelivery(t); strings.Contains(d.msg, "resumed 1 time") {
		t.Fatalf("delivered %q, want no restart resume named", d.msg)
	} else {
		d.done(true)
	}
}

// #3250: the app is told a spawn queued at the limit is queued, and that it
// is not once its run starts.
func TestQueuedSpawnShownQueuedInApp(t *testing.T) {
	t.Parallel()
	obs := &queueEventObserver{}
	h := newPersistHarness(newScriptedSpawnAgent(0), func(d *SpawnDeps) { d.MaxInherit = 1; d.Observer = obs })
	_ = h.spawner.slots.acquire(context.Background())
	id := h.spawn(t, "count the stars")
	if got := obs.snapshot(); len(got) != 2 || got[1] != "queued "+id {
		t.Fatalf("app events while queued = %q, want started then queued", got)
	}
	h.spawner.slots.release()
	h.nextDelivery(t).done(true)
	got := obs.snapshot()
	if !slices.Contains(got, "unqueued "+id) || slices.Index(got, "unqueued "+id) > slices.Index(got, "ended "+id) {
		t.Fatalf("app events = %q, want it unqueued before it ends", got)
	}
}
