package app

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"foci/internal/fap"
	"foci/internal/tools"
	"foci/internal/turnevent"
)

// A spawn's tool calls and thinking in its view (#3509).

// spawnRig is a displayRig whose hub is the active one, with the agent's conn
// registered, so SpawnObserver reaches it.
func spawnRig(t *testing.T, store bool) *displayRig {
	t.Helper()
	r := newDisplayRig(t, store)
	r.h.agents["ag"] = r.conn
	setActiveHub(r.h)
	t.Cleanup(func() { setActiveHub(nil) })
	return r
}

// attachSpawn is attach for an app that can show spawn content.
func (r *displayRig) attachSpawn(deviceID string) *wsClient {
	c := contentClient(r.h, deviceID)
	c.features = featureSet([]string{featureToolCalls, featureThinking, featureSpawnContent})
	r.b.attach(c)
	return c
}

// putAll sends a display.put with all four choices.
func (r *displayRig) putAll(t *testing.T, c *wsClient, p fap.DisplayPut) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"t": fap.TypeDisplayPut, "id": fap.NewULID(), "d": p})
	if err != nil {
		t.Fatal(err)
	}
	r.h.dispatchInbound(c, raw)
}

// spawn runs one spawn: thinking, a call and its result, thinking, its answer.
func (r *displayRig) spawn(id string) {
	obs, parent := SpawnObserver{}, r.b.key()
	obs.SpawnStarted(parent, tools.RunningSpawn{ID: id, Name: "worker"}, "do it")
	obs.SpawnContent(parent, id, turnevent.ThinkingDelta{Delta: "let me "})
	obs.SpawnContent(parent, id, turnevent.ThinkingDelta{Delta: "look"})
	obs.SpawnContent(parent, id, turnevent.ToolCall{ID: "t1", Name: "exec", Args: json.RawMessage(`{"command":"ls"}`)})
	obs.SpawnContent(parent, id, turnevent.ToolResult{ID: "t1", Name: "exec", Output: "a"})
	obs.SpawnContent(parent, id, turnevent.ThinkingDelta{Delta: "found it"})
	obs.SpawnText(parent, id, "answer")
	obs.SpawnEnded(parent, id)
}

// spawnShape is a spawn's frames in order, content frames with their mode.
func spawnShape(fs []rawFrame) []string {
	var out []string
	for _, f := range fs {
		switch f.t {
		case fap.TypeToolCall, fap.TypeThinking:
			out = append(out, fmt.Sprintf("%s/%v", f.t, f.d["mode"]))
		case fap.TypeSubagentStart, fap.TypeSubagentText, fap.TypeSubagentEnd:
			out = append(out, f.t)
		}
	}
	return out
}

// Chat Off with spawns on gives the spawn's cards, tagged with the spawn, in
// order with its text; the reverse gives none. Each kind has its own choice,
// and the chat's per-chat override does not touch spawns.
func TestSpawnContent_SeparateFromChat(t *testing.T) {
	r := spawnRig(t, false)
	spawnsOn, chatOn := r.attachSpawn("spawns-on"), r.attachSpawn("chat-on")
	r.putAll(t, spawnsOn, fap.DisplayPut{ToolCalls: "off", Thinking: "off", SpawnToolCalls: "full", SpawnThinking: "preview"})
	r.putAll(t, chatOn, fap.DisplayPut{ToolCalls: "full", Thinking: "full", SpawnToolCalls: "off", SpawnThinking: "off"})

	for _, override := range []string{"", "off", "full"} {
		r.tool = override
		r.spawn("spawn-1")
		got := drainRaw(t, spawnsOn)
		want := []string{"subagent.start", "thinking/preview", "tool.call/full", "tool.call/full", "thinking/preview", "subagent.text", "subagent.end"}
		if s := spawnShape(got); !slices.Equal(s, want) {
			t.Fatalf("override %q: frames = %v, want %v", override, s, want)
		}
		calls := framesOfType(got, fap.TypeToolCall)
		if calls[0].d["toolCallId"] != calls[1].d["toolCallId"] {
			t.Errorf("the call and its result do not share an id: %v", calls)
		}
		for _, f := range contentFrames(got) {
			if f.d["groupKey"] != "spawn-1" || f.d["runIndex"] != float64(1) {
				t.Errorf("%s names spawn %v run %v, want spawn-1 run 1", f.t, f.d["groupKey"], f.d["runIndex"])
			}
		}
		assertNoAudience(t, "spawns-on", got)
		off := drainRaw(t, chatOn)
		if n := len(contentFrames(off)); n != 0 {
			t.Errorf("override %q: a device with spawns off got %d content frames", override, n)
		}
		assertContiguous(t, "chat-on", off)
	}

	r.tool = ""
	r.turn(t)
	if n := len(contentFrames(drainRaw(t, spawnsOn))); n != 0 {
		t.Errorf("chat off: a turn sent %d content frames", n)
	}
	turn := contentFrames(drainRaw(t, chatOn))
	if len(turn) != 4 {
		t.Fatalf("chat full: a turn sent %d content frames, want 4", len(turn))
	}
	for _, f := range turn {
		if _, ok := f.d["groupKey"]; ok {
			t.Errorf("a chat frame names a spawn: %v", f.d)
		}
	}
}

// An app that predates spawn content shows a spawn as before: it reports no
// spawn choice, and even another device's frames reach it only as acks.
func TestSpawnContent_OldAppGetsNone(t *testing.T) {
	r := spawnRig(t, true)
	old := r.attach("old")
	r.put(t, old, "full", "full")
	r.spawn("spawn-1")
	if got := drainRaw(t, old); len(contentFrames(got)) != 0 || len(framesOfType(got, fap.TypeConversationAck)) != 0 {
		t.Fatalf("nobody chose spawn content, yet frames = %v", rawTypes(got))
	}

	now := r.attachSpawn("new")
	r.putAll(t, now, fap.DisplayPut{SpawnToolCalls: "full", SpawnThinking: "full"})
	r.spawn("spawn-2")
	if n := len(contentFrames(drainRaw(t, now))); n != 4 {
		t.Fatalf("new app got %d content frames, want 4", n)
	}
	got := drainRaw(t, old)
	if len(contentFrames(got)) != 0 {
		t.Fatalf("old app got spawn content: %v", rawTypes(got))
	}
	assertContiguous(t, "old", got)

	// A downgraded app: its device once chose, the build cannot show it.
	r.b.detachIf(now)
	downgraded := r.attach("new")
	r.spawn("spawn-3")
	if n := len(contentFrames(drainRaw(t, downgraded))); n != 0 {
		t.Fatalf("a build without the feature got %d content frames", n)
	}
	r.put(t, downgraded, "full", "full")
	r.b.detachIf(downgraded)
	if r.h.httpView("new").has(featureSpawnContent) {
		t.Error("HTTP replay offers spawn content to a device whose app reports no spawn choice")
	}
}

// The audience is fixed when the spawn starts: a change applies to the next.
func TestSpawnContent_ChoiceFixedAtStart(t *testing.T) {
	r := spawnRig(t, false)
	c := r.attachSpawn("phone")
	r.putAll(t, c, fap.DisplayPut{SpawnToolCalls: "off", SpawnThinking: "off"})
	obs, parent := SpawnObserver{}, r.b.key()
	obs.SpawnStarted(parent, tools.RunningSpawn{ID: "s"}, "p")
	r.putAll(t, c, fap.DisplayPut{SpawnToolCalls: "full", SpawnThinking: "full"})
	obs.SpawnContent(parent, "s", turnevent.ToolCall{ID: "t", Name: "exec"})
	obs.SpawnEnded(parent, "s")
	if n := len(contentFrames(drainRaw(t, c))); n != 0 {
		t.Fatalf("a spawn already running sent %d content frames after the change", n)
	}
	r.spawn("s")
	if n := len(contentFrames(drainRaw(t, c))); n != 4 {
		t.Fatalf("the next run sent %d content frames, want 4", n)
	}
	obs.SpawnContent(parent, "s", turnevent.ToolCall{ID: "late", Name: "exec"})
	if n := len(contentFrames(drainRaw(t, c))); n != 0 {
		t.Fatalf("an ended spawn sent %d content frames", n)
	}
	if n := len(r.h.spawnContent.runs); n != 0 {
		t.Errorf("%d emitters kept after their spawns ended", n)
	}
}

// Spawn content passes the chat's redaction and size limits.
func TestSpawnContent_RedactedAndBounded(t *testing.T) {
	r := spawnRig(t, false)
	r.conn.redact = func(s string) string { return strings.ReplaceAll(s, "hunter2", "[REDACTED]") }
	c := r.attachSpawn("phone")
	r.putAll(t, c, fap.DisplayPut{SpawnToolCalls: "full", SpawnThinking: "full"})
	obs, parent := SpawnObserver{}, r.b.key()
	long := "hunter2 " + strings.Repeat("x", thinkingTextMax)
	obs.SpawnStarted(parent, tools.RunningSpawn{ID: "s"}, "p")
	obs.SpawnContent(parent, "s", turnevent.ThinkingBlock{Text: long})
	obs.SpawnContent(parent, "s", turnevent.ToolCall{ID: "t", Name: "exec", Args: json.RawMessage(long)})
	obs.SpawnContent(parent, "s", turnevent.ToolResult{ID: "t", Name: "exec", Output: long})
	obs.SpawnEnded(parent, "s")
	got := contentFrames(drainRaw(t, c))
	if len(got) != 3 {
		t.Fatalf("content frames = %v, want 3", rawTypes(got))
	}
	for i, tc := range []struct {
		field string
		max   int
	}{{"text", thinkingTextMax}, {"args", toolCallArgsMax}, {"result", toolCallResultMax}} {
		s := str(got[i].d[tc.field])
		if len(s) != tc.max || got[i].d[tc.field+"Truncated"] != true || strings.Contains(s, "hunter2") || !strings.HasPrefix(s, "[REDACTED]") {
			t.Errorf("%s: %d bytes, truncated %v, starts %.20q", tc.field, len(s), got[i].d[tc.field+"Truncated"], s)
		}
	}
}

// A frame store from before #3509 gains the spawn columns; its devices have no
// spawn choice until their app reports one, which then outlives a restart.
func TestSpawnContent_ChoiceStored(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frames.db")
	open := func() *frameStore {
		fs, err := newFrameStore(path, 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		return fs
	}
	fs := open()
	for _, q := range []string{
		`ALTER TABLE app_device_display DROP COLUMN spawn_tool_calls`,
		`ALTER TABLE app_device_display DROP COLUMN spawn_thinking`,
		`INSERT INTO app_device_display (device_id, tool_calls, thinking) VALUES ('phone', 'full', 'preview')`,
	} {
		if _, err := fs.db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	fs.Close()

	fs = open()
	want := deviceDisplay{ToolCalls: "full", Thinking: "preview"}
	if got := fs.loadDeviceDisplays()["phone"]; !reflect.DeepEqual(got, want) {
		t.Fatalf("migrated choice = %+v, want %+v", got, want)
	}
	want.SpawnToolCalls, want.SpawnThinking = "off", "full"
	fs.putDeviceDisplay("phone", want)
	fs.Close()

	fs = open()
	defer fs.Close()
	if got := fs.loadDeviceDisplays()["phone"]; got != want {
		t.Fatalf("stored choice = %+v, want %+v", got, want)
	}
}
