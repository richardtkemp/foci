package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"
)

// finishSpawn registers a spawn of parent and ends its run at once.
func finishSpawn(t *testing.T, tr *SpawnTracker, parent, id, name string) {
	t.Helper()
	tr.add(parent, RunningSpawn{ID: id, Name: name, BranchKey: parent + "/b" + id, Started: time.Now()}, func() {})
	if end := tr.finishOrNext(parent, id, false); !end.done {
		t.Fatal("finish with nothing pending must be done")
	}
}

// ageSpawn moves a spawn's end time back by d.
func ageSpawn(tr *SpawnTracker, parent, id string, d time.Duration) {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	tr.spawns[parent][id].ended = time.Now().Add(-d)
}

// The #3217 repro: many spawns end in one session within minutes. A spawn
// that finished a few minutes ago stays known, however many others ended
// after it (the count limit of 20 used to push it out).
func TestSpawnRetention_RecentFinishedSurvivesManyEnds(t *testing.T) {
	t.Parallel()
	tr := NewSpawnTracker()
	finishSpawn(t, tr, "p", "spawn-first", "due-minutes-repair-nil")
	ageSpawn(tr, "p", "spawn-first", 7*time.Minute)
	for i := range 61 {
		finishSpawn(t, tr, "p", fmt.Sprintf("spawn-%02d", i), fmt.Sprintf("other %d", i))
	}
	if _, ok := tr.Lookup("p", "spawn-first", 0); !ok {
		t.Fatal("a spawn that finished 7 minutes ago was forgotten after 61 others ended")
	}
	if n := len(tr.List("p")); n != 62 {
		t.Errorf("kept %d finished spawns, want all 62", n)
	}
}

// A finished spawn older than finishedSpawnKeep is dropped at the next spawn
// end, and spawn_send, spawn_status (by id and by name), spawn_stop and the
// spawn_status list all say it was dropped by the retention limit, not that
// a restart forgot it.
func TestSpawnRetention_AgedSpawnDroppedAndReported(t *testing.T) {
	t.Parallel()
	h := newFollowupHarness(newScriptedSpawnAgent(0))
	const parent = "test/imain"
	finishSpawn(t, h.tracker, parent, "spawn-old", "old job")
	finishSpawn(t, h.tracker, parent, "spawn-recent", "recent job")
	ageSpawn(h.tracker, parent, "spawn-old", finishedSpawnKeep+time.Minute)
	ageSpawn(h.tracker, parent, "spawn-recent", finishedSpawnKeep-time.Minute)
	finishSpawn(t, h.tracker, parent, "spawn-new", "new job") // its end prunes

	if _, ok := h.tracker.Lookup(parent, "spawn-old", 0); ok {
		t.Fatal("a spawn that finished over an hour ago is still known")
	}
	if _, ok := h.tracker.Lookup(parent, "spawn-recent", 0); !ok {
		t.Fatal("a spawn that finished 59 minutes ago was dropped")
	}

	wantDropped := func(what string, err error) {
		t.Helper()
		if err == nil {
			t.Fatalf("%s: no error, want the dropped-spawn error", what)
		}
		msg := err.Error()
		for _, want := range []string{"dropped by the retention limit", "spawn-old", "old job", "finished more than 1h ago"} {
			if !strings.Contains(msg, want) {
				t.Errorf("%s: error %q lacks %q", what, msg, want)
			}
		}
		if strings.Contains(msg, "restart") {
			t.Errorf("%s: error %q blames a restart", what, msg)
		}
	}
	send, _ := json.Marshal(map[string]string{"id": "spawn-old", "message": "hi"})
	_, err := h.spawner.SendTool().Execute(h.ctx, send)
	wantDropped("spawn_send by id", err)
	send, _ = json.Marshal(map[string]string{"id": "old job", "message": "hi"})
	_, err = h.spawner.SendTool().Execute(h.ctx, send)
	wantDropped("spawn_send by name", err)
	st, _ := json.Marshal(map[string]string{"id": "spawn-old"})
	_, err = h.spawner.StatusTool().Execute(h.ctx, st)
	wantDropped("spawn_status by id", err)
	_, err = h.spawner.stop(parent, "old job", stopGentle)
	wantDropped("spawn_stop by name", err)

	res, err := h.spawner.StatusTool().Execute(h.ctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(res.Text, "1 finished spawn(s) dropped by the retention limit") || !strings.Contains(res.Text, "spawn-old") {
		t.Errorf("status list does not note the dropped spawn:\n%s", res.Text)
	}

	// Another session does not see this session's dropped spawn.
	if _, ok := h.tracker.droppedFor("test/iother", "spawn-old"); ok {
		t.Error("another session sees this session's dropped spawn")
	}
	// A spawn that never existed keeps the plain error.
	send, _ = json.Marshal(map[string]string{"id": "spawn-nope", "message": "hi"})
	if _, err := h.spawner.SendTool().Execute(h.ctx, send); err == nil || !strings.Contains(err.Error(), "no spawn") || strings.Contains(err.Error(), "dropped") {
		t.Errorf("unknown spawn: err = %v, want the plain no-spawn error", err)
	}
}

// The count backstop: beyond maxFinishedSpawns recent finished spawns, the
// oldest go, and their record says the count dropped them.
func TestSpawnRetention_CountBackstop(t *testing.T) {
	t.Parallel()
	tr := NewSpawnTracker()
	for i := range maxFinishedSpawns + 3 {
		finishSpawn(t, tr, "p", fmt.Sprintf("spawn-%03d", i), "")
	}
	if n := len(tr.List("p")); n != maxFinishedSpawns {
		t.Errorf("kept %d, want %d", n, maxFinishedSpawns)
	}
	d, ok := tr.droppedFor("p", "spawn-000")
	if !ok || !strings.Contains(d.Why, fmt.Sprintf("more than %d finished spawns", maxFinishedSpawns)) {
		t.Errorf("dropped record = %+v, %v; want the count reason", d, ok)
	}
	if got := len(tr.droppedList("p")); got != 3 {
		t.Errorf("%d dropped recorded, want 3", got)
	}
}

// A finished spawn with a zero end time sorts first and is never aged out;
// it must not stop the age check for the spawns behind it.
func TestSpawnRetention_ZeroEndTimeDoesNotBlockAgePrune(t *testing.T) {
	t.Parallel()
	tr := NewSpawnTracker()
	finishSpawn(t, tr, "p", "spawn-zero", "zero end")
	finishSpawn(t, tr, "p", "spawn-old", "old job")
	tr.mu.Lock()
	tr.spawns["p"]["spawn-zero"].ended = time.Time{}
	tr.mu.Unlock()
	ageSpawn(tr, "p", "spawn-old", finishedSpawnKeep+time.Minute)
	finishSpawn(t, tr, "p", "spawn-new", "new job") // its end prunes
	if _, ok := tr.Lookup("p", "spawn-old", 0); ok {
		t.Fatal("a spawn that finished over an hour ago is still known behind a zero end time")
	}
	if _, ok := tr.Lookup("p", "spawn-zero", 0); !ok {
		t.Fatal("a spawn with a zero end time was aged out")
	}
}
