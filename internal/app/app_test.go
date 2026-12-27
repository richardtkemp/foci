package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/command"
	"foci/internal/config"
	"foci/internal/fap"
	flog "foci/internal/log"
	"foci/internal/platform"
	"foci/internal/question"
	"foci/internal/session"
	"foci/internal/turnevent"
	"foci/internal/voice"

	"golang.org/x/oauth2"
)

// mockVoiceTTS is a stub voice.TTS for testing the app's voice-mode bundling
// (#1439) — the FinalText it's asked to synthesize is recorded so a test can
// assert what text actually got spoken (e.g. the [[NO_RESPONSE]] sentinel
// must never reach it).
type mockVoiceTTS struct {
	data []byte
	err  error
	got  []string // texts passed to Synthesize, in call order
	rate float64  // reported as the applied speech rate on success (#3366); 0 = none
}

var _ voice.TTS = (*mockVoiceTTS)(nil)

func (m *mockVoiceTTS) Synthesize(ctx context.Context, text string) ([]byte, error) {
	m.got = append(m.got, text)
	if m.err != nil {
		return nil, m.err
	}
	if m.rate != 0 {
		voice.ReportAppliedRate(ctx, m.rate)
	}
	return m.data, nil
}

// fakeClient is a wsClient whose send channel we drain in tests.
func fakeClient() *wsClient {
	return &wsClient{
		send:     make(chan []byte, 64),
		done:     make(chan struct{}),
		convByID: make(map[string]*convBinding),
	}
}

// drain decodes every queued wire frame into (t, payload-map) pairs.
func drain(t *testing.T, c *wsClient) []decoded {
	t.Helper()
	var out []decoded
	for {
		select {
		case b := <-c.send:
			var env struct {
				T string          `json:"t"`
				D json.RawMessage `json:"d"`
			}
			if err := json.Unmarshal(b, &env); err != nil {
				t.Fatalf("bad wire frame: %v", err)
			}
			d := map[string]any{}
			if len(env.D) > 0 {
				_ = json.Unmarshal(env.D, &d)
			}
			out = append(out, decoded{t: env.T, d: d})
		default:
			return out
		}
	}
}

type decoded struct {
	t string
	d map[string]any
}

func types(ds []decoded) []string {
	out := make([]string, len(ds))
	for i, d := range ds {
		out[i] = d.t
	}
	return out
}

// TestChatIDForConv_PinnedValues pins the exact int64 chat IDs the FNV-64a
// derivation produces for fixed conversation ids. The literals were computed
// by running chatIDForConv on these inputs, so any change to the hash (or its
// move into chatmeta.StableChatID) that alters app session keys fails here.
// conv-delta's hash has bit 62 set: the derivation masks with 0x7fff…, and
// that pin fails if the mask is ever narrowed (e.g. to 0x3fff…), which would
// silently rename every conversation whose hash has that bit set.
func TestChatIDForConv_PinnedValues(t *testing.T) {
	for _, tc := range []struct {
		conv string
		want int64
	}{
		{"conv-alpha", 720718529578504038},
		{"conv-beta", 3836012143067692060},
		{"conv-delta", 6838516087377924408},
		{"singleton", 4486002201837802786},
	} {
		if got := chatIDForConv(tc.conv); got != tc.want {
			t.Errorf("chatIDForConv(%q) = %d, want %d", tc.conv, got, tc.want)
		}
	}
}

func TestChatIDForConv_DeterministicAndPositive(t *testing.T) {
	a := chatIDForConv("conv-abc")
	b := chatIDForConv("conv-abc")
	c := chatIDForConv("conv-xyz")
	if a != b {
		t.Errorf("not deterministic: %d != %d", a, b)
	}
	if a == c {
		t.Errorf("distinct conversations collided: %d", a)
	}
	if a <= 0 {
		t.Errorf("chatID must be positive, got %d", a)
	}
}

func TestAppSink_StreamingTranslation(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	s.Emit(ctx, turnevent.TextDelta{Delta: "Hel"})
	s.Emit(ctx, turnevent.TextDelta{Delta: "lo"})
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "Hello"})

	got := drain(t, c)
	// Opens with warming-on then typing-on (warming precedes typing at TurnStart);
	// closes with typing-off. Deltas may be batched by the stream pump, so this
	// asserts invariants rather than an exact frame count: one turn.start, one
	// text.end (sharing the turnId), ≥1 delta forming a prefix of the final text,
	// and no whole-message frame (a streamed reply is never re-sent).
	if len(got) < 4 || got[0].t != fap.TypeActivity || got[0].d["kind"] != "warming" {
		t.Fatalf("first frame must be activity warming, got %v", types(got))
	}
	if got[1].t != fap.TypeActivity || got[1].d["kind"] != "typing" {
		t.Fatalf("second frame must be activity typing, got %v", types(got))
	}
	if last := got[len(got)-1]; last.t != fap.TypeActivity || last.d["kind"] != "idle" {
		t.Fatalf("last frame must be activity idle, got %v", types(got))
	}
	var turnStarts, textEnds int
	var startTurnID, endTurnID, deltaText, deltaTurnID, finalText string
	for _, d := range got {
		switch d.t {
		case fap.TypeTurnStart:
			turnStarts++
			startTurnID, _ = d.d["turnId"].(string)
		case fap.TypeTextDelta:
			s, _ := d.d["text"].(string)
			deltaText += s
			deltaTurnID, _ = d.d["turnId"].(string)
		case fap.TypeTextEnd:
			textEnds++
			endTurnID, _ = d.d["turnId"].(string)
			finalText, _ = d.d["finalText"].(string)
		case fap.TypeMessage:
			t.Errorf("streamed reply must not also emit a whole message frame")
		}
	}
	if turnStarts != 1 || textEnds != 1 {
		t.Fatalf("want one turn.start + one text.end, got %d/%d (%v)", turnStarts, textEnds, types(got))
	}
	if startTurnID == "" || startTurnID != endTurnID {
		t.Errorf("turn.start/text.end turnId mismatch: %q vs %q", startTurnID, endTurnID)
	}
	if deltaText == "" || !strings.HasPrefix("Hello", deltaText) {
		t.Errorf("streamed deltas %q must be a non-empty prefix of Hello", deltaText)
	}
	if deltaTurnID != "" && deltaTurnID != startTurnID {
		t.Errorf("delta turnId %q != stream turnId %q", deltaTurnID, startTurnID)
	}
	if finalText != "Hello" {
		t.Errorf("text.end finalText = %q, want Hello", finalText)
	}
}

// #1082: subagent progress must reach the app as a raw subagent.text frame,
// not be dropped (which left the subagent chip showing with empty content).
func TestAppSink_SubagentTextDeliversFrame(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)

	s.Emit(context.Background(), turnevent.SubagentText{GroupKey: "g1", Text: "found it in foo.go"})

	var got string
	for _, d := range drain(t, c) {
		if d.t == fap.TypeSubagentText {
			got, _ = d.d["text"].(string)
		}
	}
	if got != "found it in foo.go" {
		t.Fatalf("SubagentText must reach the app as a raw subagent.text frame; got %q", got)
	}
}

func TestAppSink_InTurnSnapshot(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	if b.info().Activity != "idle" {
		t.Fatal("activity should be idle before any turn")
	}
	s.Emit(ctx, turnevent.TurnStart{})
	if b.info().Activity == "idle" {
		t.Fatal("activity should be non-idle mid-turn")
	}
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "x"})
	if b.info().Activity != "idle" {
		t.Fatal("activity should be idle after TurnComplete")
	}
}

func TestAppSink_CacheExpiryOnTurnComplete(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.cacheExpiryFn = func() int64 { return 1234000 }
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "x"})

	var n int
	var got int64
	for _, d := range drain(t, c) {
		if d.t == fap.TypeCacheExpiry {
			n++
			if v, ok := d.d["expiryMs"].(float64); ok {
				got = int64(v)
			}
		}
	}
	if n != 1 || got != 1234000 {
		t.Fatalf("want one cacheExpiry frame expiryMs=1234000, got n=%d ms=%d", n, got)
	}
	if b.info().CacheExpiryMs != 1234000 {
		t.Fatalf("info snapshot CacheExpiryMs = %d, want 1234000", b.info().CacheExpiryMs)
	}
}

// A turn abandoned without TurnComplete must still clear the snapshot via the
// deferred cleanup, or the roster would report a phantom typing indicator.
func TestAppSink_CleanupClearsInTurn(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)

	s.Emit(context.Background(), turnevent.TurnStart{})
	if b.info().Activity == "idle" {
		t.Fatal("activity should be non-idle mid-turn")
	}
	s.cleanup()
	if b.info().Activity != "idle" {
		t.Fatal("cleanup must clear the activity for an abandoned turn")
	}
}

func TestAppSink_WarmingLifecycle(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	if b.info().Activity != "warming" {
		t.Fatal("activity should be warming at turn start")
	}
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: ""})
	if b.info().Activity != "thinking" {
		t.Fatal("warming should give way to thinking on the first output")
	}
}

func TestAppSink_ToolLifecycle(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.ToolCall{Name: "Bash"})
	if b.info().Activity != "tool" || b.info().ActivityDetail != "Bash" {
		t.Fatalf("activity should be tool/Bash while running, got %q/%q", b.info().Activity, b.info().ActivityDetail)
	}
	s.Emit(ctx, turnevent.ToolResult{Name: "Bash"})
	if b.info().Activity != "warming" || b.info().ActivityDetail != "" {
		t.Fatalf("activity should return to warming after tool result, got %q/%q", b.info().Activity, b.info().ActivityDetail)
	}
}

// TestAppSink_SkillReadEmitsLoadedSkillNotification: a main-agent read of a
// skill's SKILL.md leaves the "Loaded skill" line (#1299) in the transcript as
// a notification frame — the app has no compact tool lines — while a read of
// any other file, and a non-read tool, leave nothing (#2335). The chip is
// ambient: it must not become the conversation-list preview or count as
// activity for push.
func TestAppSink_SkillReadEmitsLoadedSkillNotification(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.ToolCall{Name: "Read", Args: json.RawMessage(`{"file_path":"/home/foci/shared/skills/silent-cron/SKILL.md"}`)})
	s.Emit(ctx, turnevent.ToolCall{Name: "Read", Args: json.RawMessage(`{"file_path":"/home/foci/shared/skills/writing-code/go.md"}`)})
	s.Emit(ctx, turnevent.ToolCall{Name: "Bash", Args: json.RawMessage(`{"command":"cat /x/SKILL.md"}`)})
	s.Emit(ctx, turnevent.ToolCall{Name: "Read", Args: json.RawMessage(`not json`)})

	var notes []string
	for _, d := range drain(t, c) {
		if d.t == fap.TypeNotification {
			text, _ := d.d["text"].(string)
			notes = append(notes, text)
			if _, onWire := d.d["Ambient"]; onWire {
				t.Errorf("Ambient must never reach the wire: %v", d.d)
			}
			if _, onWire := d.d["ambient"]; onWire {
				t.Errorf("ambient must never reach the wire: %v", d.d)
			}
		}
	}
	if len(notes) != 1 || notes[0] != "📖 Loaded skill: silent-cron" {
		t.Fatalf("want exactly one notification %q, got %q", "📖 Loaded skill: silent-cron", notes)
	}
	if b.lastPreview != "" || b.lastActMs != 0 {
		t.Fatalf("an ambient notification must not set the list preview or activity time; got preview=%q act=%d", b.lastPreview, b.lastActMs)
	}
}

// TestAppSink_ShellActivityDescribesCall: a delegated agent's foci tools all
// run through Bash, so the caption says what the call does (its description,
// else its foci command), not just "Bash" (#1110).
func TestAppSink_ShellActivityDescribesCall(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)

	s.Emit(context.Background(), turnevent.ToolCall{Name: "Bash", Args: []byte(`{"command":"foci_todo list","description":"List todos"}`)})
	if got := b.info().ActivityDetail; got != "List todos" {
		t.Fatalf("activity detail = %q, want %q", got, "List todos")
	}
}

// TestConvBinding_ActivityResolver pins the unified resolver precedence
// (subagents > waiting > tool > thinking > warming > typing > idle) and proves
// that setting/clearing each input emits exactly one Activity frame per resolved
// change (the binding-side change-check dedups no-op transitions).
func TestConvBinding_ActivityResolver(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}

	// Turn-scoped thinking is in flight.
	b.setTurnActivity(fap.ActivityKindThinking)
	if k, d := b.info().Activity, b.info().ActivityDetail; k != "thinking" || d != "" {
		t.Fatalf("after thinking: %q/%q, want thinking/", k, d)
	}

	// Subagents outrank the turn-scoped thinking.
	b.setSubagentDetail("build docs, run tests")
	if k, d := b.info().Activity, b.info().ActivityDetail; k != "subagents" || d != "build docs, run tests" {
		t.Fatalf("subagents must outrank thinking: %q/%q", k, d)
	}

	// Waiting is below subagents: the flattened kind stays "subagents", but the
	// agent's own line changes to waiting, so one frame goes out (#2138).
	b.setWaitingDetail("scout")
	if b.info().Activity != "subagents" {
		t.Fatalf("subagents must outrank waiting, got %q", b.info().Activity)
	}

	// Clearing subagents surfaces the waiting state (still above the turn thinking).
	b.setSubagentDetail("")
	if k, d := b.info().Activity, b.info().ActivityDetail; k != "waiting" || d != "scout" {
		t.Fatalf("after clearing subagents: %q/%q, want waiting/scout", k, d)
	}

	// Clearing waiting falls back to the turn-scoped thinking.
	b.setWaitingDetail("")
	if b.info().Activity != "thinking" {
		t.Fatalf("after clearing waiting: %q, want thinking", b.info().Activity)
	}

	// Ending the turn resolves to idle.
	b.setTurnActivity(fap.ActivityKindIdle)
	if b.info().Activity != "idle" {
		t.Fatalf("after idle turn: %q, want idle", b.info().Activity)
	}

	// Exactly one Activity frame per resolved change. The waiting set while
	// subagents were present re-sends kind "subagents": its agentKind changed.
	kinds := activityKinds(drain(t, c))
	want := []string{"thinking", "subagents", "subagents", "waiting", "thinking", "idle"}
	if len(kinds) != len(want) {
		t.Fatalf("emitted kinds = %v, want %v", kinds, want)
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("emitted kinds = %v, want %v", kinds, want)
		}
	}
}

// TestConvBinding_AgentActivityBesideSubagents pins #2138: while subagents run,
// the frame still carries the agent's OWN activity (and the running tool's full
// command) beside the structured subagent list, a tool change under running
// subagents emits a frame, and the backend's detail-only update that follows a
// structured one is deduped rather than sent twice.
func TestConvBinding_AgentActivityBesideSubagents(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	b.setSubagents("researcher", []fap.RunningSubagent{{ID: "toolu_a", Description: "researcher", Kind: "agent", Model: "haiku", StartedMs: 1000}})
	b.setSubagentDetail("researcher") // the detail-only callback that follows: no-op
	s.Emit(ctx, turnevent.ToolCall{Name: "Bash", Args: []byte(`{"command":"make -C /x test","description":"Run tests"}`)})

	info := b.info()
	if info.Activity != "subagents" || info.ActivityAgentKind != "tool" || info.ActivityAgentDetail != "Run tests" ||
		info.ActivityAgentCommand != "make -C /x test" || len(info.Subagents) != 1 || info.Subagents[0].Model != "haiku" {
		t.Fatalf("snapshot = %+v", info)
	}

	var frames []map[string]any
	for _, d := range drain(t, c) {
		if d.t == fap.TypeActivity {
			frames = append(frames, d.d)
		}
	}
	// warming, subagents (list arrives), subagents (agent's tool changed).
	if len(frames) != 3 {
		t.Fatalf("activity frames = %v, want 3", frames)
	}
	last := frames[2]
	if last["kind"] != "subagents" || last["agentKind"] != "tool" || last["agentCommand"] != "make -C /x test" || last["agentShell"] != true {
		t.Fatalf("last frame = %v", last)
	}
	if !info.ActivityAgentShell {
		t.Fatalf("snapshot ActivityAgentShell = false for a Bash call")
	}
	subs, _ := last["subagents"].([]any)
	if len(subs) != 1 {
		t.Fatalf("subagents = %v, want one entry", last["subagents"])
	}
	if sub, _ := subs[0].(map[string]any); sub["id"] != "toolu_a" || sub["startedMs"] != float64(1000) {
		t.Fatalf("subagent entry = %v", subs[0])
	}

	// A non-shell tool is not a command /stop commands can stop (#2140).
	s.Emit(ctx, turnevent.ToolCall{Name: "Read", Args: []byte(`{"file_path":"/x"}`)})
	if b.info().ActivityAgentShell {
		t.Fatalf("ActivityAgentShell still set for a Read call")
	}
}

func TestConvBinding_SpawnsListedAfterSubagents(t *testing.T) {
	// A background foci spawn is listed after the agent's subagents as one more
	// "agent" entry and joins the flattened detail an older client reads; its
	// end drops it (#2139).
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{fakeClient(): {}}}
	b.setSubagents("researcher", []fap.RunningSubagent{{ID: "toolu_a", Description: "researcher", Kind: "agent"}})
	b.addSpawn(fap.RunningSubagent{ID: "spawn-1", Description: "fix the parser", Kind: "agent", Model: "opus", SubagentType: "spawn", StartedMs: 5}, "")

	info := b.info()
	if info.Activity != "subagents" || info.ActivityDetail != "researcher, fix the parser" ||
		len(info.Subagents) != 2 || info.Subagents[1].ID != "spawn-1" {
		t.Fatalf("snapshot = %+v", info)
	}

	b.setSubagents("", nil)
	if info := b.info(); info.Activity != "subagents" || info.ActivityDetail != "fix the parser" || len(info.Subagents) != 1 {
		t.Fatalf("spawn alone: snapshot = %+v", info)
	}
	b.removeSpawn("spawn-1")
	if info := b.info(); info.Activity != "idle" || len(info.Subagents) != 0 {
		t.Fatalf("after the spawn ended: snapshot = %+v", info)
	}
}

func TestConvBinding_DirectSpawnHidesItsShellCall(t *testing.T) {
	// #2685: a direct spawn run inside a background shell call is listed once,
	// as the spawn; its shell call's "background command" entry is hidden while
	// the spawn runs and comes back if the shell call outlives it. Another
	// background command is untouched.
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{fakeClient(): {}}}
	spawnCmd := `foci_spawn --context explore "it's here"; make land`
	b.setSubagents("background command, background command", []fap.RunningSubagent{
		{ID: "toolu_short", Description: "background command", Kind: "command", Command: `foci_spawn --context explore "it's here"`},
		{ID: "toolu_spawn", Description: "background command", Kind: "command", Command: spawnCmd},
		{ID: "toolu_other", Description: "background command", Kind: "command", Command: "sleep 100"},
	})
	// Claude Code runs the command as eval '<command>', each ' as '"'"'.
	shell := `bash -c source snap.sh && eval 'foci_spawn --context explore "it'"'"'s here"; make land' && pwd -P`
	b.addSpawn(fap.RunningSubagent{ID: "spawn-1", Description: "look", Kind: "agent", Model: "opus", SubagentType: "spawn"},
		strings.NewReplacer("'", "", `"`, "").Replace(shell)) // as tools.callerShell normalises it

	ids := func() []string {
		var out []string
		for _, r := range b.info().Subagents {
			out = append(out, r.ID)
		}
		return out
	}
	if got := strings.Join(ids(), ","); got != "toolu_short,toolu_other,spawn-1" {
		t.Fatalf("while the spawn runs: list = %s, want its shell call (the longest match) hidden", got)
	}
	if d := b.info().ActivityDetail; d != "background command, background command, look" {
		t.Fatalf("while the spawn runs: detail = %q", d)
	}
	b.removeSpawn("spawn-1")
	if got := strings.Join(ids(), ","); got != "toolu_short,toolu_spawn,toolu_other" {
		t.Fatalf("after the spawn ended: list = %s, want the shell call back", got)
	}
}

func TestConvBinding_SpawnWithoutShellHidesNothing(t *testing.T) {
	// A spawn with no known caller shell (an API exec, a background spawn)
	// leaves every command listed.
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{fakeClient(): {}}}
	b.setSubagents("background command", []fap.RunningSubagent{{ID: "toolu_a", Description: "background command", Kind: "command", Command: "foci_spawn x"}})
	b.addSpawn(fap.RunningSubagent{ID: "spawn-1", Description: "x", Kind: "agent"}, "")
	if n := len(b.info().Subagents); n != 2 {
		t.Fatalf("list = %+v, want both", b.info().Subagents)
	}
}

func TestAppSink_ThinkingSnapshot(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	if b.info().Activity == "thinking" {
		t.Fatal("activity should not be thinking before any reasoning")
	}
	s.Emit(ctx, turnevent.TurnStart{})
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: "hmm"})
	if b.info().Activity != "thinking" {
		t.Fatal("activity should be thinking mid-reasoning")
	}
	s.Emit(ctx, turnevent.TextDelta{Delta: "answer"})
	if b.info().Activity == "thinking" {
		t.Fatal("activity should leave thinking when text begins")
	}
	// A second reasoning phase (think → tool → think) flips it back on.
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: "more"})
	if b.info().Activity != "thinking" {
		t.Fatal("activity should re-arm thinking on a later reasoning phase")
	}
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "answer"})
	if b.info().Activity == "thinking" {
		t.Fatal("activity should not be thinking after TurnComplete")
	}
}

// activityKinds extracts the ordered kind sequence of Activity frames.
func activityKinds(got []decoded) []string {
	var out []string
	for _, d := range got {
		if d.t == fap.TypeActivity {
			k, _ := d.d["kind"].(string)
			out = append(out, k)
		}
	}
	return out
}

func TestAppSink_ThinkingFrames(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: "a"})
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: "b"}) // deduped: same resolved kind
	s.Emit(ctx, turnevent.TextDelta{Delta: "x"})
	s.Emit(ctx, turnevent.ToolCall{Name: "Read"})
	s.Emit(ctx, turnevent.ThinkingDelta{Delta: "c"})
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "x"})

	got := drain(t, c)
	kinds := activityKinds(got)
	want := []string{"warming", "thinking", "typing", "tool", "thinking", "idle"}
	if len(kinds) != len(want) {
		t.Fatalf("activity kinds = %v, want %v (all: %v)", kinds, want, types(got))
	}
	for i := range want {
		if kinds[i] != want[i] {
			t.Fatalf("activity kinds = %v, want %v", kinds, want)
		}
	}
}

func TestAppSink_NoThinkingFramesWhenAbsent(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	s.Emit(ctx, turnevent.TextDelta{Delta: "hi"})
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "hi"})

	for _, k := range activityKinds(drain(t, c)) {
		if k == "thinking" {
			t.Fatalf("thinking-free turn emitted a thinking activity frame")
		}
	}
}

// TestAppSink_MultiReplyNoDoubleDelivery is the regression test for the
// double-delivery bug: a turn with two replies (reply → tool → reply) must
// render as two distinct finalized bubbles, never re-sending a streamed reply as
// a separate whole-message frame. The CC delegated path fires
// TextBlock{Intermediate} for every reply (including the last), then repeats the
// last reply as TurnComplete.FinalText — which the shared delivered-flag must
// suppress.
func TestAppSink_MultiReplyNoDoubleDelivery(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()

	s.Emit(ctx, turnevent.TurnStart{})
	// reply 1: streams, then completes as an intermediate block.
	s.Emit(ctx, turnevent.TextDelta{Delta: "first"})
	s.Emit(ctx, turnevent.TextBlock{Text: "first", Phase: turnevent.PhaseIntermediate})
	// (a tool call happens here — ignored by the app sink)
	// reply 2: streams, then completes as an intermediate block.
	s.Emit(ctx, turnevent.TextDelta{Delta: "second"})
	s.Emit(ctx, turnevent.TextBlock{Text: "second", Phase: turnevent.PhaseIntermediate})
	// TurnComplete repeats the last reply — must be suppressed, not re-delivered.
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "second"})

	got := drain(t, c)
	var ends []decoded
	for _, d := range got {
		if d.t == fap.TypeMessage {
			t.Fatalf("double delivery: a streamed reply was re-sent as a whole message (%v)", types(got))
		}
		if d.t == fap.TypeTextEnd {
			ends = append(ends, d)
		}
	}
	if len(ends) != 2 {
		t.Fatalf("want 2 text.end frames (one finalized bubble per reply), got %d (%v)", len(ends), types(got))
	}
	if ends[0].d["turnId"] == ends[1].d["turnId"] {
		t.Errorf("the two replies must use distinct turnIds, both %v", ends[0].d["turnId"])
	}
	if ends[0].d["finalText"] != "first" || ends[1].d["finalText"] != "second" {
		t.Errorf("text.end finalTexts = %q,%q want first,second", ends[0].d["finalText"], ends[1].d["finalText"])
	}
}

func TestAppSink_NonStreamedFinalText(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	// No deltas — a single complete reply.
	s.Emit(context.Background(), turnevent.TurnComplete{FinalText: "done"})

	got := drain(t, c)
	if w := types(got); !equal(w, []string{fap.TypeMessage}) {
		t.Fatalf("frames = %v, want [message] (no turn ⇒ no activity change)", w)
	}
	if got[0].d["text"] != "done" || got[0].d["role"] != "agent" {
		t.Errorf("message payload wrong: %v", got[0].d)
	}
}

func TestAppSink_SilentFinalSuppressed(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.Emit(context.Background(), turnevent.TurnComplete{FinalText: "[[NO_RESPONSE]]"})

	got := drain(t, c)
	// No message for a silent turn, and no activity change (idle stayed idle).
	if len(got) != 0 {
		t.Fatalf("frames = %v, want none (silent suppressed, no activity change)", types(got))
	}
}

// #1439: a via=voice app turn's reply must carry a synthesized voice-mode
// audio attachment, BUNDLED with the text — synthesis happens before the
// text is delivered (not a text-then-audio-follow-up), and the resulting
// fap.Media frame is tagged VoiceMode so the client (P3, #1440) knows to
// auto-play it.
func TestAppSink_VoiceTriggerBundlesTTSAttachment(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	tts := &mockVoiceTTS{data: []byte("fake-mp3-bytes")}
	s.tts = tts
	var attached [][]byte
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attached = append(attached, audio)
		return nil
	}

	ctx := agent.WithTrigger(context.Background(), "voice")
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "Hello there"})

	if len(attached) != 1 || string(attached[0]) != "fake-mp3-bytes" {
		t.Fatalf("attachVoice calls = %v, want one call with the synthesized audio", attached)
	}
	if len(tts.got) != 1 || tts.got[0] != "Hello there" {
		t.Fatalf("TTS synthesized %v, want exactly [\"Hello there\"]", tts.got)
	}
	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMessage {
		t.Fatalf("frames = %v, want exactly one message frame (attach happens via attachVoice, not a sink-emitted frame)", types(got))
	}
}

// A normal typed app turn (trigger != "voice") must never get an unsolicited
// voice-mode attachment, even when TTS is configured.
func TestAppSink_TypedTriggerNoVoiceAttachment(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	tts := &mockVoiceTTS{data: []byte("fake-mp3-bytes")}
	s.tts = tts
	attachCalled := false
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attachCalled = true
		return nil
	}

	s.Emit(context.Background(), turnevent.TurnComplete{FinalText: "Hello there"})

	if attachCalled {
		t.Fatal("attachVoice must not fire for a non-voice-triggered turn")
	}
	if len(tts.got) != 0 {
		t.Fatalf("TTS must not be invoked for a non-voice-triggered turn, got %v", tts.got)
	}
}

// Graceful degradation (#1439): no TTS configured -> text only, no error, no
// attach attempt.
func TestAppSink_VoiceTriggerNoTTSConfiguredIsGraceful(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	// s.tts left nil — no TTS provider configured.
	attachCalled := false
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attachCalled = true
		return nil
	}

	ctx := agent.WithTrigger(context.Background(), "voice")
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "Hello there"})

	if attachCalled {
		t.Fatal("attachVoice must not fire when no TTS is configured")
	}
	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMessage || got[0].d["text"] != "Hello there" {
		t.Fatalf("frames = %v, want the text delivered normally despite no TTS", types(got))
	}
}

// A fully-silent reply ([[NO_RESPONSE]]) has no content to speak, even on a
// voice-triggered turn — TTS must not be invoked on the raw sentinel.
func TestAppSink_VoiceTriggerSilentReplyNotSynthesized(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	tts := &mockVoiceTTS{data: []byte("fake-mp3-bytes")}
	s.tts = tts
	attachCalled := false
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attachCalled = true
		return nil
	}

	ctx := agent.WithTrigger(context.Background(), "voice")
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "[[NO_RESPONSE]]"})

	if len(tts.got) != 0 {
		t.Fatalf("TTS must not be invoked for a silent reply, got %v", tts.got)
	}
	if attachCalled {
		t.Fatal("attachVoice must not fire for a silent reply")
	}
}

// A TTS synthesis error degrades gracefully to text-only delivery — it must
// not fail the turn or block the text reply.
func TestAppSink_VoiceTriggerSynthesisErrorIsGraceful(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.tts = &mockVoiceTTS{err: errors.New("synth boom")}
	attachCalled := false
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attachCalled = true
		return nil
	}

	ctx := agent.WithTrigger(context.Background(), "voice")
	s.Emit(ctx, turnevent.TurnComplete{FinalText: "Hello there"})

	if attachCalled {
		t.Fatal("attachVoice must not fire when synthesis errors")
	}
	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMessage || got[0].d["text"] != "Hello there" {
		t.Fatalf("frames = %v, want the text still delivered despite the TTS error", types(got))
	}
}

// #1444: a voice-mode turn shaped text -> tool calls -> text (e.g. a recap
// delivered as an intermediate TextBlock, then a "Filed as #1443" reply after
// the tool call) must synthesize ONE voice clip PER delivered text block —
// matching the two separate app bubbles the user sees — not a single clip
// covering the whole turn. Before the fix, synthesizeVoiceMode fired once on
// TurnComplete.FinalText, which the CC backend accumulates as the
// concatenation of every assistant message this turn (turnText spans
// tool-call boundaries) — so the recap's audio ran on into the next bubble's
// text, unrelated to what was actually delivered as a distinct message.
func TestAppSink_VoiceTriggerMultiBlockTurnSynthesizesPerBlock(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	tts := &mockVoiceTTS{data: []byte("clip")}
	s.tts = tts
	var attached [][]byte
	s.attachVoice = func(audio []byte, _ float64, _ string) error {
		attached = append(attached, audio)
		return nil
	}

	ctx := agent.WithTrigger(context.Background(), "voice")

	// Both the recap and the post-tool-call reply are delivered mid-turn as
	// their own intermediate TextBlock (their own app bubble, one OnReply
	// call each) — mirrors ccstream's OnAssistant calling se.OnText once per
	// assistant message, unconditionally, including the message that ends the
	// turn.
	s.Emit(ctx, turnevent.TextBlock{Text: "That is the whole design settled. Let me capture it.", Phase: turnevent.PhaseIntermediate})
	s.Emit(ctx, turnevent.TextBlock{Text: "Filed as #1443.", Phase: turnevent.PhaseIntermediate})
	// TurnComplete.FinalText carries the WHOLE turn's accumulated text — the
	// ccstream backend's turnText spans tool-call boundaries, joining every
	// assistant message's text with a blank line — so it duplicates content
	// already delivered (and, under the fix, already spoken) via the two
	// intermediate blocks above. Nothing new should be synthesized here.
	s.Emit(ctx, turnevent.TurnComplete{
		FinalText: "That is the whole design settled. Let me capture it.\n\nFiled as #1443.",
	})

	wantTexts := []string{
		// NormalizeForSpeech (#1444) runs before synthesis, so the ticket
		// reference reaches TTS with its mangling '#' already stripped and
		// (#1447) its 3+ digit run voiced digit-by-digit ("#1443" -> "1 4 4 3").
		"That is the whole design settled. Let me capture it.",
		"Filed as 1 4 4 3.",
	}
	if len(tts.got) != len(wantTexts) {
		t.Fatalf("TTS synthesize calls = %v, want %v (one call per delivered block, not one accumulated call)", tts.got, wantTexts)
	}
	for i, want := range wantTexts {
		if tts.got[i] != want {
			t.Errorf("TTS call %d = %q, want %q", i, tts.got[i], want)
		}
	}
	if len(attached) != 2 {
		t.Fatalf("attachVoice calls = %d, want 2 (one voice clip per app bubble)", len(attached))
	}
}

func newTestHub() *Hub {
	blobs := newBlobStore(blobDir(""))
	return &Hub{
		deps:          platform.ProviderDeps{},
		blobs:         blobs,
		images:        loadHeldImages("", blobs, nil),
		tokens:        newPushTokens(),
		devices:       newDeviceStore(""),
		pairKeys:      newPairKeyStore(),
		authLim:       newAuthLimiter(authFailMax, authFailWindow),
		agents:        make(map[string]*appConn),
		convs:         make(map[string]*convBinding),
		bySession:     make(map[string]*convBinding),
		clients:       make(map[*wsClient]struct{}),
		prompts:       make(map[string]*convBinding),
		batchPrompts:  make(map[string]*batchPrompt),
		notifs:        make(map[string]*convBinding),
		wizards:       make(map[string]*wizardSession),
		wizardByScope: make(map[string]string),
		toolCalls:     newToolCallRegistry(),
		phoneWaits:    newPhoneWaits(),
	}
}

// #1439 end-to-end: wires a real Hub (real blobStore) + an appConn carrying a
// TTS provider (as hub.setupAgent's `conn.tts = params.TTS` does in
// production) through conn.NewTurnSink, then drives one voice-triggered turn
// and asserts the client receives the reply text followed by a
// VoiceMode-tagged fap.Media frame whose blob holds the synthesized audio
// bytes. Constructs appConn directly (mirroring TestSendToSession_
// EmitsMessageFrame) rather than via hub.setupAgent, which requires a real
// *agent.Agent Handler unrelated to what this test targets.
func TestAppConn_NewTurnSink_VoiceModeAttachmentEndToEnd(t *testing.T) {
	h := newTestHub()
	const agentID = "arnix"

	b := h.ensureBinding(nil, agentID, "conv-1")
	client := fakeClient()
	b.attach(client)

	conn := &appConn{hub: h, agentID: agentID, tts: &mockVoiceTTS{data: []byte("synth-bytes")}}
	sink, cleanup := conn.NewTurnSink(agent.Envelope{SessionKey: b.key()})
	if sink == nil {
		t.Fatal("NewTurnSink returned a nil sink for a live binding")
	}
	defer cleanup()

	ctx := agent.WithTrigger(context.Background(), "voice")
	sink.Emit(ctx, turnevent.TurnComplete{FinalText: "spoken reply"})

	got := drain(t, client)
	if len(got) != 2 {
		t.Fatalf("frames = %v, want [message, media]", types(got))
	}
	if got[0].t != fap.TypeMessage || got[0].d["text"] != "spoken reply" {
		t.Fatalf("first frame = %v, want the text message", got[0])
	}
	if got[1].t != fap.TypeMedia {
		t.Fatalf("second frame type = %q, want media (bundled right after text)", got[1].t)
	}
	if voiceMode, _ := got[1].d["voiceMode"].(bool); !voiceMode {
		t.Errorf("media frame voiceMode = %v, want true", got[1].d["voiceMode"])
	}
	blobID, _ := got[1].d["blobId"].(string)
	meta, ok := h.blobs.get(blobID)
	if !ok {
		t.Fatalf("blob %q not found in store", blobID)
	}
	data, err := os.ReadFile(meta.path)
	if err != nil {
		t.Fatalf("read blob file: %v", err)
	}
	if string(data) != "synth-bytes" {
		t.Errorf("blob contents = %q, want synth-bytes", data)
	}
}

func TestSendToSession_EmitsMessageFrame(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	b := withIdent(&convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}, "", "ag/c7")
	h.bySession[b.key()] = b

	conn := &appConn{hub: h, agentID: "ag"}
	if err := conn.SendToSession(b.key(), "hi there"); err != nil {
		t.Fatal(err)
	}
	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMessage {
		t.Fatalf("frames = %v, want one message", types(got))
	}
	if got[0].d["text"] != "hi there" {
		t.Errorf("text = %v", got[0].d["text"])
	}
}

// TestEditableMessage_SendThenEditInPlace (#2384): an editable send is a
// system message frame (#3003: a foci notice, not the agent's words) whose id
// a later message.edit names, with the new text, in the same conversation.
func TestEditableMessage_SendThenEditInPlace(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	b := withIdent(&convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}, "", "ag/c7")
	h.bySession[b.key()] = b

	var conn platform.SessionMessageEditor = &appConn{hub: h, agentID: "ag"}
	id, err := conn.SendEditableInjected(b.key(), "link one")
	if err != nil || id == "" {
		t.Fatalf("SendEditableInjected = %q, %v", id, err)
	}
	if err := conn.EditInjectedMessage(b.key(), id, "link two"); err != nil {
		t.Fatal(err)
	}
	got := drain(t, c)
	if len(got) != 2 || got[0].t != fap.TypeMessage || got[1].t != fap.TypeMessageEdit {
		t.Fatalf("frames = %v, want [message, message.edit]", types(got))
	}
	if got[0].d["messageId"] != id || got[0].d["role"] != "system" || got[0].d["text"] != "link one" {
		t.Errorf("message frame = %v", got[0].d)
	}
	if got[1].d["messageId"] != id || got[1].d["conversationId"] != "c1" || got[1].d["text"] != "link two" {
		t.Errorf("edit frame = %v, want id %s, conv c1, text link two", got[1].d, id)
	}
}

func TestSendToSession_FallsBackToDefaultChat(t *testing.T) {
	// An unsolicited send to a session with no binding surfaces in the agent's
	// default app chat instead of vanishing (#959).
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	if err := idx.SetDefaultChat("ag", "app", 42); err != nil {
		t.Fatal(err)
	}
	c := fakeClient()
	def := withIdent(&convBinding{convID: "cdef", chatID: 42, clients: map[*wsClient]struct{}{c: {}}}, "ag", "ag/cdef/9")
	h.convs[def.convID] = def

	conn := &appConn{hub: h, agentID: "ag"}
	if err := conn.SendToSession("ag/never-bound/1", "surfaced"); err != nil {
		t.Fatal(err)
	}
	got := drain(t, c)
	txt, _ := got[0].d["text"].(string)
	if len(got) != 1 || got[0].t != fap.TypeMessage || !strings.Contains(txt, "surfaced") {
		t.Fatalf("want one message containing 'surfaced' on the default chat, got %v", types(got))
	}
	// Session-targeted send whose own conversation was missing → misdelivery
	// banner wraps the payload naming the intended session (Dick, 2026-07-11).
	if !strings.Contains(txt, "Addressed to session ag/never-bound/1") || !strings.Contains(txt, "delivered to cdef") {
		t.Errorf("misdelivery banner missing/incorrect; got text: %q", txt)
	}
	if got[0].d["conversationId"] != "cdef" {
		t.Errorf("routed to conv %v, want cdef (default chat)", got[0].d["conversationId"])
	}
}

func TestSendToSession_MisdeliveryBannerShapeAndBlindSendUnwrapped(t *testing.T) {
	// A session-TARGETED send whose conversation is missing gets a top-and-bottom
	// banner around the original text (Dick, 2026-07-11). A session-BLIND send
	// (sessionKey == "") is normal routing, not a miss — it must NOT be wrapped.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	c := fakeClient()
	def := withIdent(&convBinding{convID: "cland", chatID: 7, clients: map[*wsClient]struct{}{c: {}}}, "ag", "ag/cland")
	h.convs[def.convID] = def
	conn := &appConn{hub: h, agentID: "ag"}

	// Targeted → wrapped, banner top and bottom, original text in the middle.
	if err := conn.SendToSession("ag/c-missing/1", "the payload"); err != nil {
		t.Fatal(err)
	}
	txt, _ := drain(t, c)[0].d["text"].(string)
	banner := "⚠ Addressed to session ag/c-missing/1 — no conversation for it could be found; delivered to cland instead."
	want := banner + "\n———\nthe payload\n———\n" + banner
	if txt != want {
		t.Errorf("banner shape mismatch:\n got: %q\nwant: %q", txt, want)
	}

	// Blind send → unwrapped.
	if err := conn.SendToSession("", "blind hello"); err != nil {
		t.Fatal(err)
	}
	btxt, _ := drain(t, c)[0].d["text"].(string)
	if btxt != "blind hello" {
		t.Errorf("session-blind send must not be wrapped; got %q", btxt)
	}
}

func TestSendToSession_StaleDefaultFallsToLatest(t *testing.T) {
	// Default pinned to a conversation that isn't live → the deliver ladder
	// treats it as absent and the send lands in the most recently active live
	// conversation. The default pin is user-owned and left untouched.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	if err := idx.SetDefaultChat("ag", "app", 42); err != nil {
		t.Fatal(err)
	}
	c := fakeClient()
	other := withIdent(&convBinding{convID: "cother", chatID: 99, clients: map[*wsClient]struct{}{c: {}}}, "ag", "ag/c99")
	h.convs[other.convID] = other

	conn := &appConn{hub: h, agentID: "ag"}
	if err := conn.SendToSession("ag/inever-bound", "lost"); err != nil {
		t.Fatal(err)
	}
	got := drain(t, c)
	txt, _ := got[0].d["text"].(string)
	if len(got) != 1 || got[0].t != "message" || !strings.Contains(txt, "lost") {
		t.Fatalf("send must deliver to the latest live conversation, got %v", types(got))
	}
	if !strings.Contains(txt, "Addressed to session ag/inever-bound") {
		t.Errorf("misdelivery banner missing; got text: %q", txt)
	}
	if got[0].d["conversationId"] != "cother" {
		t.Errorf("routed to conv %v, want cother", got[0].d["conversationId"])
	}
	if dc := idx.DefaultChatForAgent("ag", "app"); dc != 42 {
		t.Errorf("default chat = %d, want 42 unchanged (pins are user-owned)", dc)
	}
}

func TestDeliverBinding_NoConversationsCreates(t *testing.T) {
	// An agent with NO app conversations gets a server-minted one: the send
	// ladder creates a binding (leaving the user-owned default pin unset) and
	// pushes an updated roster to live sockets so a connected device learns
	// it immediately.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	c := fakeClient()
	h.clients[c] = struct{}{}

	conn := &appConn{hub: h, agentID: "ag"}
	if err := conn.SendToSession("", "hello out of nowhere"); err != nil {
		t.Fatal(err)
	}

	h.mu.RLock()
	nConvs := len(h.convs)
	h.mu.RUnlock()
	if nConvs != 1 {
		t.Fatalf("expected 1 server-created conversation, got %d", nConvs)
	}
	if dc := idx.DefaultChatForAgent("ag", "app"); dc != 0 {
		t.Errorf("default chat = %d, want unset (pins are user-owned, never automatic)", dc)
	}
	// The socket saw a roster push (hello) — the created conversation is
	// buffered on its binding, not the socket (nil client at creation).
	sawHello := false
	for _, f := range drain(t, c) {
		if f.t == "hello" {
			sawHello = true
		}
	}
	if !sawHello {
		t.Error("live socket did not receive a roster push after server-side creation")
	}
}

func TestDeliverBinding_SkipsArchived(t *testing.T) {
	// The most-recently-active conversation is archived (hidden from the client);
	// deliverBinding must skip it and return the older non-archived one rather
	// than delivering into a hidden conversation.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}

	live := withIdent(&convBinding{convID: "clive", chatID: 42, lastActMs: 1000}, "ag", "ag/c42")
	arch := withIdent(&convBinding{convID: "carch", chatID: 99, lastActMs: 2000}, "ag", "ag/c99")
	h.convs[live.convID] = live
	h.convs[arch.convID] = arch
	if err := idx.SetArchivedChat("ag", "app", 99, true); err != nil {
		t.Fatal(err)
	}

	b, via := h.deliverBinding("ag")
	if b == nil || b.convID != "clive" {
		t.Fatalf("deliverBinding = %+v (via %q), want clive (archived c99 skipped)", b, via)
	}
}

func TestCreateDefaultConversation_RequiresAppConn(t *testing.T) {
	// createDefaultConversation errors when the agent has no app connection
	// (nothing to push to), and returns a session key once it does.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}

	if _, err := h.createDefaultConversation("ag"); err == nil {
		t.Fatal("expected error for agent with no app connection")
	}

	registerBareAgent(h, "ag")
	c := fakeClient()
	h.clients[c] = struct{}{}
	key, err := h.createDefaultConversation("ag")
	if err != nil {
		t.Fatalf("createDefaultConversation: %v", err)
	}
	if key == "" {
		t.Error("expected a non-empty session key for the created conversation")
	}
}

func TestNotifyUnbound_TargetsDefaultConversationOnly(t *testing.T) {
	// The unbound conn's notifications (broadcast warnings) go to the default
	// conversation via the deliver ladder — NOT a fan-out to every binding.
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	cDef, cOther := fakeClient(), fakeClient()
	def := withIdent(&convBinding{convID: "cdef", chatID: 42, clients: map[*wsClient]struct{}{cDef: {}}}, "ag", "ag/c42")
	other := withIdent(&convBinding{convID: "cother", chatID: 99, clients: map[*wsClient]struct{}{cOther: {}}}, "ag", "ag/c99")
	h.convs[def.convID] = def
	h.convs[other.convID] = other
	if err := idx.SetDefaultChat("ag", "app", 42); err != nil {
		t.Fatal(err)
	}

	conn := &appConn{hub: h, agentID: "ag"}
	if msgID := conn.SendNotificationDirect("⚡ rate limited"); msgID == "" {
		t.Fatal("unbound notification should return an editable messageID")
	}
	if got := drain(t, cDef); len(got) != 1 || got[0].t != "notification" {
		t.Fatalf("default conversation should receive the notification, got %v", types(got))
	}
	if got := drain(t, cOther); len(got) != 0 {
		t.Fatalf("non-default conversation must NOT receive the notification, got %v", types(got))
	}
}

func TestSendToSession_SilentSuppressed(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	b := withIdent(&convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}, "", "ag/c7")
	h.bySession[b.key()] = b

	conn := &appConn{hub: h, agentID: "ag"}
	_ = conn.SendToSession(b.key(), "  [[NO_RESPONSE]]  ")
	if got := drain(t, c); len(got) != 0 {
		t.Fatalf("silent send must emit nothing, got %v", types(got))
	}
}

func TestDispatchPing_RepliesPong(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	c.hub = h
	ping := `{"t":"ping","id":"x"}`
	h.dispatchInbound(c, []byte(ping))
	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypePong {
		t.Fatalf("ping must reply pong, got %v", types(got))
	}
}

// An unknown inbound frame type is still ignored (forward-compat), but leaves
// one log line naming the type and device (#1884) — otherwise a zero-hit grep
// cannot tell "never sent" from "sent and dropped". Prod logs at DEBUG, so the
// line is emitted once per (socket, type): a mismatched client repeating the
// frame every turn must not flood the log.
func TestDispatchUnknownFrame_LoggedOncePerType(t *testing.T) {
	var buf bytes.Buffer
	flog.SetOutput(&buf)
	flog.SetLevel(flog.DEBUG)
	t.Cleanup(func() { flog.SetOutput(os.Stderr); flog.SetLevel(flog.INFO) })

	h := newTestHub()
	c := fakeClient()
	c.hub = h
	c.deviceID = "dev-1884"

	for i := 0; i < 3; i++ {
		h.dispatchInbound(c, []byte(`{"t":"future.thing","id":"u1","d":{}}`))
	}
	h.dispatchInbound(c, []byte(`{"t":"other.thing","id":"u2"}`))

	if got := drain(t, c); len(got) != 0 {
		t.Fatalf("unknown frame must still be ignored, got %v", types(got))
	}
	out := buf.String()
	if n := strings.Count(out, `"future.thing"`); n != 1 {
		t.Fatalf("want exactly one log line for future.thing, got %d:\n%s", n, out)
	}
	if !strings.Contains(out, "dev-1884") {
		t.Fatalf("log line must name the device:\n%s", out)
	}
	if n := strings.Count(out, `"other.thing"`); n != 1 {
		t.Fatalf("a second unknown type must get its own line, got %d:\n%s", n, out)
	}
}

// --- slice 2: interactive prompts ---

// boundConn wires a hub + socket + binding for a conversation and returns an
// appConn whose default session is that conversation, plus the binding/socket.
func boundConn(t *testing.T) (*Hub, *wsClient, *convBinding, *appConn) {
	t.Helper()
	h := newTestHub()
	c := fakeClient()
	c.hub = h
	b := withIdent(&convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}, chatID: 7}, "", "ag/c7")
	h.bySession[b.key()] = b
	c.convByID["c1"] = b
	conn := &appConn{hub: h, agentID: "ag", bound: b.key()}
	return h, c, b, conn
}

func TestPromptIDFromButtons(t *testing.T) {
	id := promptIDFromButtons([]platform.ButtonChoice{{Label: "Allow", Data: "req-9:0"}, {Label: "Deny", Data: "req-9:1"}})
	if id != "req-9" {
		t.Errorf("promptID = %q, want req-9", id)
	}
	// No buttons → a fresh ULID (non-empty), never a panic.
	if got := promptIDFromButtons(nil); len(got) != 26 {
		t.Errorf("empty buttons should yield a ULID, got %q", got)
	}
}

func TestSendTextWithButtons_EmitsInteractive(t *testing.T) {
	h, c, _, conn := boundConn(t)
	msgID, err := conn.SendTextWithButtons("Allow Bash?",
		[]platform.ButtonChoice{{Label: "Allow", Data: "req-1:0"}, {Label: "Deny", Data: "req-1:1"}}, "im:")
	if err != nil {
		t.Fatal(err)
	}
	if msgID != "req-1" {
		t.Errorf("msgID = %q, want req-1 (the promptID)", msgID)
	}
	if h.bindingForPrompt("req-1") == nil {
		t.Errorf("prompt not registered")
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractive {
		t.Fatalf("frames = %v, want [interactive]", types(ds))
	}
	if ds[0].d["promptId"] != "req-1" {
		t.Errorf("promptId = %v", ds[0].d["promptId"])
	}
	choices, _ := ds[0].d["choices"].([]any)
	if len(choices) != 2 {
		t.Fatalf("choices = %v, want 2", ds[0].d["choices"])
	}
	if first, _ := choices[0].(map[string]any); first["data"] != "req-1:0" || first["label"] != "Allow" {
		t.Errorf("choice[0] = %v", choices[0])
	}
}

func TestSendTextWithButtons_OfflineReturnsErr(t *testing.T) {
	h := newTestHub()
	conn := &appConn{hub: h, agentID: "ag", bound: "ag/c7"} // no binding
	if _, err := conn.SendTextWithButtons("x", []platform.ButtonChoice{{Label: "Allow", Data: "r:0"}}, "im:"); err == nil {
		t.Errorf("offline SendTextWithButtons must return an error")
	}
}

// TestAppConn_SetTypingIsNoOp guards the typing-indicator contract: the platform
// TypingFunc path (refresh-and-auto-expire, built for Telegram/Discord) must NOT
// drive the app. appConn.SetTyping is a no-op; the app's typing is owned solely by
// appSink, which brackets each turn exactly once (TurnStart on, TurnComplete off).
// If SetTyping ever emits a frame again, the platform path's periodic re-asserts
// and intermediate cancels leak back as redundant frames and mid-session flicker.
func TestAppConn_SetTypingIsNoOp(t *testing.T) {
	_, c, _, conn := boundConn(t)
	conn.SetTyping(true)
	conn.SetTyping(false)
	conn.SetTyping(true)
	if got := drain(t, c); len(got) != 0 {
		t.Fatalf("appConn.SetTyping must not emit frames (typing owned by appSink), got %v", types(got))
	}
}

// TestInteractive_ButtonRoundTrip drives the real platform interactive
// machinery: present a permission prompt, simulate the app echoing the chosen
// Choice.Data, and assert the callback fired and a resolution edit was emitted.
func TestInteractive_ButtonRoundTrip(t *testing.T) {
	h, c, _, conn := boundConn(t)
	resolve := func() platform.Connection { return conn }

	var chosen string
	_, err := platform.SendInteractiveMessageWithID(resolve, "req-rt", "", "Allow Bash?",
		[]platform.ButtonChoice{{Label: "Allow", Data: "allow"}, {Label: "Deny", Data: "deny"}},
		func(choice platform.ButtonChoice) string { chosen = choice.Data; return "✅ Approved" }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if ds := drain(t, c); len(ds) != 1 || ds[0].t != fap.TypeInteractive {
		t.Fatalf("present frames = %v, want [interactive]", types(ds))
	}

	// User taps Allow → the app echoes Choice.Data ("<promptID>:<index>").
	h.handleInteractiveResponse(c, fap.InteractiveResponse{ConversationID: "c1", PromptID: "req-rt", Data: "req-rt:0"})

	if chosen != "allow" {
		t.Errorf("callback choice = %q, want allow", chosen)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractiveEdit {
		t.Fatalf("after tap frames = %v, want [interactive.edit]", types(ds))
	}
	if ds[0].d["text"] != "✅ Approved" {
		t.Errorf("edit text = %v, want ✅ Approved", ds[0].d["text"])
	}
	if h.bindingForPrompt("req-rt") != nil {
		t.Errorf("registration should be cleared after resolution")
	}
}

// TestNotification_EditInPlace drives the compaction ⏳→✅ flow: a direct
// notification returns a stable messageID, and EditMessageText re-sends a
// notification carrying the SAME messageID so the client replaces the row in
// place (one message, not two — the #899 bug). The registration is consumed.
func TestNotification_EditInPlace(t *testing.T) {
	h, c, _, conn := boundConn(t)

	msgID := conn.SendNotificationDirect("⏳ Compacting context...")
	if msgID == "" {
		t.Fatal("SendNotificationDirect returned empty messageID; cannot edit in place")
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeNotification {
		t.Fatalf("start frames = %v, want [notification]", types(ds))
	}
	if ds[0].d["messageId"] != msgID {
		t.Errorf("start messageId = %v, want %q", ds[0].d["messageId"], msgID)
	}
	if h.bindingForNotification(msgID) == nil {
		t.Errorf("notification not registered for later edit")
	}

	if err := conn.EditMessageText(msgID, "✅ Context compacted"); err != nil {
		t.Fatal(err)
	}
	ds = drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeNotification {
		t.Fatalf("edit frames = %v, want [notification] (same id replaces the row)", types(ds))
	}
	if ds[0].d["messageId"] != msgID {
		t.Errorf("edit messageId = %v, want %q (must match to replace in place)", ds[0].d["messageId"], msgID)
	}
	if ds[0].d["text"] != "✅ Context compacted" {
		t.Errorf("edit text = %v", ds[0].d["text"])
	}
	if h.bindingForNotification(msgID) != nil {
		t.Errorf("registration should be cleared after the edit is consumed")
	}
}

// TestInteractive_BatchRoundTrip: a capable client (advertised "interactiveBatch")
// gets ONE Interactive frame carrying all questions, and its single Answers reply
// fires the registered callback with every answer at once.
func TestInteractive_BatchRoundTrip(t *testing.T) {
	h, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c) // hello→attach caches the capability onto the binding

	var got []string
	batched, err := conn.SendInteractiveBatch("req-b",
		[]platform.BatchQuestion{
			{Text: "Color?", Choices: []platform.ButtonChoice{{Label: "Red", Data: "qa:0"}}},
			{Text: "Size?", Choices: []platform.ButtonChoice{{Label: "Large", Data: "qa:1"}}},
		},
		func(answers []string) { got = answers })
	if err != nil || !batched {
		t.Fatalf("SendInteractiveBatch: batched=%v err=%v; want true,nil", batched, err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractive {
		t.Fatalf("present frames = %v, want [interactive]", types(ds))
	}

	// The app submits both answers positionally in one frame.
	h.handleInteractiveResponse(c, fap.InteractiveResponse{ConversationID: "c1", PromptID: "req-b", Answers: []string{"qa:0", "qa:1"}})

	if len(got) != 2 || got[0] != "qa:0" || got[1] != "qa:1" {
		t.Errorf("callback answers = %v, want [qa:0 qa:1]", got)
	}
	if _, ok := h.batchPromptByID("req-b"); ok {
		t.Errorf("batch registration should be cleared after the reply")
	}
}

// TestInteractive_BatchFrameCarriesQuiz: a quiz question's data (#1316) rides
// the batched frame — correct (0-based), model answer and explanation — so the
// client can hide and reveal locally, while a NON-quiz question's frame omits
// the quiz key entirely (byte-compatible with pre-#1316 clients). Guard test
// (passes as soon as it compiles); mutation arm: drop the Quiz mapping in
// SendInteractiveBatch (or in batchQuestionsFor) and both halves go red.
func TestInteractive_BatchFrameCarriesQuiz(t *testing.T) {
	_, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c)

	quiz := &question.Quiz{Correct: []int{1}, Explanation: "XPLAN-9-reveal-only"}
	batched, err := conn.SendInteractiveBatch("req-q",
		[]platform.BatchQuestion{
			{
				Text:    "Capital?",
				Choices: []platform.ButtonChoice{{Label: "Bergen", Data: "qa:0"}, {Label: "Oslo", Data: "qa:1"}},
				Quiz:    quiz,
			},
			{Text: "Free recall?", Quiz: &question.Quiz{ModelAnswer: "M0DEL-ANSWER"}},
			{Text: "Plain?"},
		},
		func(answers []string) {})
	if err != nil || !batched {
		t.Fatalf("SendInteractiveBatch: batched=%v err=%v; want true,nil", batched, err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractive {
		t.Fatalf("present frames = %v, want [interactive]", types(ds))
	}
	questions, ok := ds[0].d["questions"].([]any)
	if !ok || len(questions) != 3 {
		t.Fatalf("frame questions = %v, want 3", ds[0].d["questions"])
	}
	q0 := questions[0].(map[string]any)["quiz"].(map[string]any)
	if correct, _ := q0["correct"].([]any); len(correct) != 1 || correct[0] != float64(1) {
		t.Errorf("quiz.correct = %v, want [1] (0-based)", q0["correct"])
	}
	if q0["explanation"] != "XPLAN-9-reveal-only" {
		t.Errorf("quiz.explanation = %v", q0["explanation"])
	}
	q1 := questions[1].(map[string]any)["quiz"].(map[string]any)
	if q1["answer"] != "M0DEL-ANSWER" {
		t.Errorf("quiz.answer = %v", q1["answer"])
	}
	if _, has := questions[2].(map[string]any)["quiz"]; has {
		t.Errorf("non-quiz question's frame must omit the quiz key: %v", questions[2])
	}
}

// TestInteractive_BatchFrameCarriesMultiSelect: a multiSelect question (#2308)
// carries "multiSelect":true on the batched frame so the app renders
// checkboxes, and a single-select question omits the key (byte-compatible).
// Mutation arm: drop the MultiSelect mapping in SendInteractiveBatch.
func TestInteractive_BatchFrameCarriesMultiSelect(t *testing.T) {
	_, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c)

	choices := []platform.ButtonChoice{{Label: "A", Data: "qa:0"}, {Label: "B", Data: "qa:1"}}
	if batched, err := conn.SendInteractiveBatch("req-m",
		[]platform.BatchQuestion{{Text: "Which?", Choices: choices, MultiSelect: true}, {Text: "One?", Choices: choices}},
		func(answers []string) {}); err != nil || !batched {
		t.Fatalf("SendInteractiveBatch: batched=%v err=%v", batched, err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractive {
		t.Fatalf("present frames = %v, want [interactive]", types(ds))
	}
	questions, _ := ds[0].d["questions"].([]any)
	if len(questions) != 2 {
		t.Fatalf("frame questions = %v", ds[0].d["questions"])
	}
	if questions[0].(map[string]any)["multiSelect"] != true {
		t.Errorf("multiSelect question frame = %v, want multiSelect:true", questions[0])
	}
	if _, has := questions[1].(map[string]any)["multiSelect"]; has {
		t.Errorf("single-select question's frame must omit multiSelect: %v", questions[1])
	}
}

// TestInteractive_BatchProgressSyncAndStreamedResolve: answers streamed one at a
// time via InteractiveProgress are mirrored to attached clients and accumulated
// server-side, so the completion frame can carry NO answers and still resolve
// from the accumulated set. A Done edit fans out so other clients close the form.
func TestInteractive_BatchProgressSyncAndStreamedResolve(t *testing.T) {
	h, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c)

	var got []string
	conn.SendInteractiveBatch("req-p",
		[]platform.BatchQuestion{
			{Text: "Color?", Choices: []platform.ButtonChoice{{Label: "Red", Data: "qa:0"}}},
			{Text: "Size?", Choices: []platform.ButtonChoice{{Label: "Large", Data: "qa:1"}}},
		},
		func(answers []string) { got = answers })
	drain(t, c) // consume the interactive frame

	// One question answered → mirrored to the attached clients as a progress edit.
	h.handleInteractiveProgress(fap.InteractiveProgress{ConversationID: "c1", PromptID: "req-p", Index: 0, Answer: "qa:0"})
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractiveProgressEdit {
		t.Fatalf("progress frames = %v, want [interactive.progressEdit]", types(ds))
	}
	if ds[0].d["done"] == true {
		t.Errorf("mid-stream progress edit must not be Done")
	}

	// Completion carries NO answers — resolves from the accumulated set.
	h.handleInteractiveResponse(c, fap.InteractiveResponse{ConversationID: "c1", PromptID: "req-p"})
	if len(got) != 2 || got[0] != "qa:0" || got[1] != "" {
		t.Errorf("streamed resolve answers = %v, want [qa:0 <empty>]", got)
	}
	if _, ok := h.batchPromptByID("req-p"); ok {
		t.Error("registration should be cleared after resolve")
	}
	dd := drain(t, c)
	if len(dd) != 1 || dd[0].t != fap.TypeInteractiveProgressEdit || dd[0].d["done"] != true {
		t.Fatalf("resolve frames = %v, want one Done progressEdit", types(dd))
	}
}

// TestInteractive_BatchExpirySweep (#1895): an unanswered batched ask is swept on
// the same schedule as a sequential prompt. Past the cutoff the callback gets the
// question.ExpiredData payload (so the ask layer tells the agent it EXPIRED — not
// that the user cancelled, #2091 — and releases the session's queue), the form is removed
// from every attached client (#2080), and the registration is gone. A younger ask is
// left untouched.
func TestInteractive_BatchExpirySweep(t *testing.T) {
	h, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c)

	qs := []platform.BatchQuestion{{Text: "Q?", Choices: []platform.ButtonChoice{{Label: "A", Data: "qa:0"}}}}
	var oldGot, newGot []string
	oldFired, newFired := false, false
	conn.SendInteractiveBatch("req-old", qs, func(a []string) { oldGot, oldFired = a, true })
	conn.SendInteractiveBatch("req-new", qs, func(a []string) { newGot, newFired = a, true })
	drain(t, c) // consume both interactive frames

	bp, _ := h.batchPromptByID("req-old")
	bp.created = time.Now().Add(-2 * time.Hour)
	h.expireBatchPrompts(time.Now().Add(-time.Hour))

	if !oldFired || len(oldGot) != 1 || oldGot[0] != question.ExpiredData {
		t.Errorf("expired ask callback: fired=%v answers=%v, want [%s]", oldFired, oldGot, question.ExpiredData)
	}
	if _, ok := h.batchPromptByID("req-old"); ok {
		t.Error("expired registration should be removed")
	}
	// #2080: an expired form DISAPPEARS — a remove, not a Done/cancelled edit.
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractiveRemove || ds[0].d["promptId"] != "req-old" {
		t.Fatalf("expiry frames = %v, want one interactive.remove for req-old", types(ds))
	}

	if newFired {
		t.Errorf("younger ask must not be resolved, got %v", newGot)
	}
	if _, ok := h.batchPromptByID("req-new"); !ok {
		t.Error("younger registration must survive the sweep")
	}
}

// TestInteractive_BatchResolvesOnce (#2070): a batched ask is resolved by exactly
// one of its racing resolvers. Two devices can submit the same form (each socket
// has its own reader goroutine) while the hourly expiry sweep runs on its own
// goroutine; only the caller that claims the registration may deliver. The old
// code checked the registry and deleted from it in two separate critical
// sections, so two callers could both pass the check and both deliver.
//
// The window is a few instructions wide and has no seam to park a caller in, so
// the rounds and the extra submitters are what make the old interleaving likely;
// the assertion itself is exact, so a correct claim passes every round
// regardless of scheduling.
func TestInteractive_BatchResolvesOnce(t *testing.T) {
	// Each round logs several INFO lines; 10000 rounds wrote ~7.5 MB into every
	// `make test -v` log (#2350). Keep WARN/ERROR so a real problem still shows.
	// Not parallel, so the process-global level touches no other test.
	flog.SetLevel(flog.WARN)
	t.Cleanup(func() { flog.SetLevel(flog.INFO) })
	h, c, b, _ := boundConn(t)
	const rounds, submitters = 10000, 4
	for i := range rounds {
		id := fmt.Sprintf("req-race-%d", i)
		var delivered atomic.Int32
		h.registerBatchPrompt(id, b, 1, func([]string) { delivered.Add(1) })
		bp, _ := h.batchPromptByID(id)
		bp.created = time.Now().Add(-2 * time.Hour) // due for the sweep too

		start := make(chan struct{})
		var wg sync.WaitGroup
		submit := func() {
			defer wg.Done()
			<-start
			h.handleInteractiveResponse(c, fap.InteractiveResponse{ConversationID: "c1", PromptID: id, Answers: []string{"qa:0"}})
		}
		wg.Add(submitters + 1)
		for range submitters {
			go submit()
		}
		go func() {
			defer wg.Done()
			<-start
			h.expireBatchPrompts(time.Now().Add(-time.Hour))
		}()
		close(start)
		wg.Wait()
		drain(t, c)

		if n := delivered.Load(); n != 1 {
			t.Fatalf("round %d: batched ask delivered %d times, want exactly 1", i, n)
		}
	}
}

// A client that did NOT advertise the capability declines batching, so the ask
// layer falls back to sequential presentation. No frame is emitted here.
func TestInteractive_BatchDeclinedWhenUncapable(t *testing.T) {
	_, c, _, conn := boundConn(t)
	// c.features left nil (no capability advertised).
	batched, err := conn.SendInteractiveBatch("req-x",
		[]platform.BatchQuestion{{Text: "Q?", Choices: []platform.ButtonChoice{{Label: "A", Data: "qa:0"}}}}, func([]string) {})
	if err != nil || batched {
		t.Fatalf("uncapable client: batched=%v err=%v; want false,nil", batched, err)
	}
	if ds := drain(t, c); len(ds) != 0 {
		t.Fatalf("declined batch must emit nothing, got %v", types(ds))
	}
}

// TestInteractive_BatchWhenCapableButOffline: a client that advertised the
// capability and then disconnected still batches — the cached feature set keeps
// supportsFeature true, so the frame is registered + persisted for replay rather
// than degrading to sequential prompts.
func TestInteractive_BatchWhenCapableButOffline(t *testing.T) {
	h, c, b, conn := boundConn(t)
	c.features = map[string]struct{}{featureInteractiveBatch: {}}
	b.attach(c)   // capability cached
	b.attach(nil) // disconnect: b.client nil, cached feature set retained

	batched, err := conn.SendInteractiveBatch("req-off",
		[]platform.BatchQuestion{{Text: "Q?", Choices: []platform.ButtonChoice{{Label: "A", Data: "qa:0"}}}}, func([]string) {})
	if err != nil || !batched {
		t.Fatalf("offline capable client: batched=%v err=%v; want true,nil", batched, err)
	}
	if _, ok := h.batchPromptByID("req-off"); !ok {
		t.Errorf("batch prompt should be registered for replay on reconnect")
	}
}

// TestBinding_RehydratesCapsFromDB: a restart rebuilds bindings with no socket;
// ensureBinding rehydrates the last-advertised caps from chat metadata so a
// capable-but-offline app still resolves capability checks (and batches).
func TestBinding_RehydratesCapsFromDB(t *testing.T) {
	dir := t.TempDir()
	idx, err := session.NewSessionIndex(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatalf("NewSessionIndex: %v", err)
	}
	fs, err := newFrameStore(filepath.Join(dir, "frames.db"), 24*time.Hour)
	if err != nil {
		t.Fatalf("newFrameStore: %v", err)
	}
	h := newTestHub()
	h.deps.SessionIndex = idx
	h.frames = fs

	agentID, convID := "ag", "c1"
	chatID := chatIDForConv(convID)
	if err := idx.SetChatMetadata(agentID, "app", chatID, "features", featureInteractiveBatch); err != nil {
		t.Fatalf("SetChatMetadata: %v", err)
	}

	b := h.ensureBinding(nil, agentID, convID) // StartAll rebuilds bindings with a nil socket
	if !b.supportsFeature(featureInteractiveBatch) {
		t.Fatalf("binding should rehydrate caps from DB across a restart")
	}
}

// TestInteractive_NextQuestionSuppressesEdit verifies the seq-advance guard: a
// callback that re-renders the conversation (e.g. presenting the next question
// of a multi-question ask) must suppress the resolved-prompt edit so the new
// question is not clobbered.
func TestInteractive_NextQuestionSuppressesEdit(t *testing.T) {
	h, c, b, conn := boundConn(t)
	resolve := func() platform.Connection { return conn }

	_, err := platform.SendInteractiveMessageWithID(resolve, "req-mq", "", "Q1?",
		[]platform.ButtonChoice{{Label: "A", Data: "qa:0"}, {Label: "B", Data: "qa:1"}},
		func(choice platform.ButtonChoice) string {
			// Simulate presenting the next question: any frame advances seq.
			b.send(fap.MessageConsumed{ConversationID: "c1", MessageID: "filler"}) // a sequenced filler: activity is transient since #1064 (ruling 2026-10-13)
			return "✅ A"
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	drain(t, c) // consume the present frame

	h.handleInteractiveResponse(c, fap.InteractiveResponse{ConversationID: "c1", PromptID: "req-mq", Data: "req-mq:0"})

	for _, d := range drain(t, c) {
		if d.t == fap.TypeInteractiveEdit {
			t.Errorf("resolved-prompt edit must be suppressed when seq advanced")
		}
	}
	if h.bindingForPrompt("req-mq") == nil {
		t.Errorf("registration must survive a seq-advancing resolution")
	}
}

func TestEditMessageText_EmitsEditAndClears(t *testing.T) {
	h, c, b, conn := boundConn(t)
	h.registerPrompt("p1", b)
	if err := conn.EditMessageText("p1", "❌ cancelled"); err != nil {
		t.Fatal(err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeInteractiveEdit || ds[0].d["text"] != "❌ cancelled" {
		t.Fatalf("frames = %v / text = %v", types(ds), ds[0].d["text"])
	}
	if h.bindingForPrompt("p1") != nil {
		t.Errorf("registration not cleared")
	}
	// Idempotent: an unknown promptID is a silent no-op.
	if err := conn.EditMessageText("nope", "x"); err != nil {
		t.Fatal(err)
	}
	if got := drain(t, c); len(got) != 0 {
		t.Fatalf("unknown edit must emit nothing, got %v", types(got))
	}
}

func TestRemoveClient_PurgesPrompts(t *testing.T) {
	h, c, b, _ := boundConn(t)
	h.addClient(c)
	h.registerPrompt("p1", b)
	h.removeClient(c)
	if h.bindingForPrompt("p1") != nil {
		t.Errorf("prompt registration should be purged on disconnect")
	}
}

// hubClient makes an in-memory wsClient bound to a hub and registered, for
// transport-adjacent tests that don't need a real websocket.
func hubClient(h *Hub, deviceID string) *wsClient {
	c := &wsClient{
		send:     make(chan []byte, 8),
		done:     make(chan struct{}),
		convByID: make(map[string]*convBinding),
		hub:      h,
		deviceID: deviceID,
	}
	h.addClient(c)
	return c
}

func isClosed(done chan struct{}) bool {
	select {
	case <-done:
		return true
	default:
		return false
	}
}

func TestEvictOtherDeviceSockets_ClosesStaleSameDevice(t *testing.T) {
	h := newTestHub()
	old := hubClient(h, "dev-A")
	keep := hubClient(h, "dev-A")
	other := hubClient(h, "dev-B")

	h.evictOtherDeviceSockets(keep, "dev-A")

	if !isClosed(old.done) {
		t.Error("stale same-device socket should be evicted (4409)")
	}
	if isClosed(keep.done) {
		t.Error("the new socket must NOT be evicted")
	}
	if isClosed(other.done) {
		t.Error("a different device's socket must NOT be evicted")
	}

	h.mu.RLock()
	_, oldLive := h.clients[old]
	_, keepLive := h.clients[keep]
	_, otherLive := h.clients[other]
	h.mu.RUnlock()
	if oldLive {
		t.Error("evicted socket should be removed from hub.clients")
	}
	if !keepLive || !otherLive {
		t.Error("surviving sockets should remain in hub.clients")
	}
}

func TestEvictOtherDeviceSockets_EmptyDeviceIDNoOp(t *testing.T) {
	h := newTestHub()
	a := hubClient(h, "")
	b := hubClient(h, "")
	h.evictOtherDeviceSockets(a, "")
	if isClosed(a.done) || isClosed(b.done) {
		t.Error("empty deviceID must evict nothing (un-helloed sockets)")
	}
}

// --- slice 3: reliability (seq / ack / replay / dedup) ---

type envFrame struct {
	t   string
	id  string
	seq int64
	ack int64
}

// drainEnv decodes queued frames capturing envelope seq/ack (not just payload).
func drainEnv(t *testing.T, c *wsClient) []envFrame {
	t.Helper()
	var out []envFrame
	for {
		select {
		case b := <-c.send:
			var env struct {
				T   string `json:"t"`
				ID  string `json:"id"`
				Seq int64  `json:"seq"`
				Ack int64  `json:"ack"`
			}
			if err := json.Unmarshal(b, &env); err != nil {
				t.Fatalf("bad wire frame: %v", err)
			}
			out = append(out, envFrame{t: env.T, id: env.ID, seq: env.Seq, ack: env.Ack})
		default:
			return out
		}
	}
}

// appBackend delivers subagent progress as distinct, seq-tracked
// subagent.start/text/end frames (not blockquoted ordinary messages), so the app
// can collapse a run and open its trace on demand.
func TestAppBackend_SubagentFrames(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	c.hub = h
	b := h.ensureBinding(c, "ag", "conv-1")
	be := newAppBackend(b)

	be.DeliverSubagentStart("toolu_1", "Explore", 1, "")
	be.DeliverSubagentText("toolu_1", "found it", 1)
	be.DeliverSubagentEnd("toolu_1", 1)
	ds := drainEnv(t, c)

	if len(ds) != 3 || ds[0].t != fap.TypeSubagentStart ||
		ds[1].t != fap.TypeSubagentText || ds[2].t != fap.TypeSubagentEnd {
		t.Fatalf("frames = %+v, want [subagent.start subagent.text subagent.end]", ds)
	}
	if !be.SubagentTextRaw() {
		t.Error("app SubagentTextRaw() = false, want true")
	}
}

func TestReliability_SeqSurvivesReconnect(t *testing.T) {
	h := newTestHub()
	c1 := fakeClient()
	c1.hub = h
	b := h.ensureBinding(c1, "ag", "conv-1")
	b.send(fap.MessageConsumed{ConversationID: "conv-1", MessageID: "filler"}) // seq 1 (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
	b.send(fap.MessageConsumed{ConversationID: "conv-1", MessageID: "filler"}) // seq 2 (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
	drainEnv(t, c1)

	h.removeClient(c1) // disconnect; durable state survives
	c2 := fakeClient()
	c2.hub = h
	b2 := h.ensureBinding(c2, "ag", "conv-1")
	if b2 != b {
		t.Fatalf("reconnect must reuse the durable binding")
	}
	b2.send(fap.MessageConsumed{ConversationID: "conv-1", MessageID: "filler"}) // seq must continue at 3 (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
	ds := drainEnv(t, c2)
	if len(ds) != 1 || ds[0].seq != 3 {
		t.Fatalf("post-reconnect frames = %v, want one frame at seq 3", ds)
	}
}

func TestReliability_ReplayOnResume(t *testing.T) {
	h := newTestHub()
	c1 := fakeClient()
	c1.hub = h
	b := h.ensureBinding(c1, "ag", "conv-1")
	for i := 0; i < 3; i++ {
		b.send(fap.MessageConsumed{ConversationID: "conv-1", MessageID: "filler"}) // seq 1,2,3 (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
	}
	drainEnv(t, c1)
	h.removeClient(c1)

	// Reconnect: the client rendered up to seq 1, so resume replays 2 and 3.
	c2 := fakeClient()
	c2.hub = h
	h.resumeConversations(c2, []fap.ResumePoint{{ConversationID: "conv-1", Ack: 1}})
	ds := drainEnv(t, c2)
	if len(ds) != 2 || ds[0].seq != 2 || ds[1].seq != 3 {
		t.Fatalf("replay = %v, want frames at seq [2 3]", ds)
	}
}

func TestReliability_OfflineBuffersThenReplays(t *testing.T) {
	h := newTestHub()
	c1 := fakeClient()
	c1.hub = h
	b := h.ensureBinding(c1, "ag", "conv-1")
	h.removeClient(c1) // offline: binding detached but retained

	b.send(fap.ServerMessage{ConversationID: "conv-1", MessageID: "m1", Role: "agent", Text: "queued offline"})

	c2 := fakeClient()
	c2.hub = h
	h.resumeConversations(c2, []fap.ResumePoint{{ConversationID: "conv-1", Ack: 0}})
	ds := drain(t, c2)
	if len(ds) != 1 || ds[0].t != fap.TypeMessage || ds[0].d["text"] != "queued offline" {
		t.Fatalf("offline frame must replay on resume, got %v", types(ds))
	}
}

func TestReliability_InboundDedup(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", seen: make(map[string]struct{})}
	if !b.acceptInbound(c, "id-1", 1) {
		t.Fatal("first frame must be accepted")
	}
	if b.acceptInbound(c, "id-1", 1) {
		t.Fatal("duplicate id must be rejected")
	}
	if !b.acceptInbound(c, "id-2", 2) {
		t.Fatal("new id must be accepted")
	}
	if got := b.clientStates[c].seqHW; got != 2 {
		t.Errorf("seqHW = %d, want 2", got)
	}
}

func TestReliability_OutboundAckStampsClientSeq(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}, seen: make(map[string]struct{})}
	b.acceptInbound(c, "u1", 7) // this client's inbound seq high-water is 7
	b.send(fap.Activity{ConversationID: "c1", Kind: "typing"})
	ds := drainEnv(t, c)
	if len(ds) != 1 || ds[0].ack != 7 {
		t.Fatalf("outbound ack = %v, want 7 (client seq high-water)", ds)
	}
}

// TestReliability_SendAckDeliversExplicitAck proves convBinding.sendAck
// (#1988) emits a conversation.ack frame carrying this client's own inbound
// high-water, and sends nothing when that high-water is still zero (the
// client hasn't sent anything for this conversation yet, so there is nothing
// to ack).
func TestReliability_SendAckDeliversExplicitAck(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}, seen: make(map[string]struct{})}

	b.sendAck(c) // nothing accepted yet: must send nothing
	if ds := drainEnv(t, c); len(ds) != 0 {
		t.Fatalf("sendAck with zero high-water sent %v, want nothing", ds)
	}

	b.acceptInbound(c, "u1", 5) // this client's inbound seq high-water is 5
	b.sendAck(c)
	ds := drainEnv(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeConversationAck || ds[0].ack != 5 {
		t.Fatalf("sendAck = %v, want one conversation.ack frame with ack=5", ds)
	}
}

// TestReliability_QuietConversationEventuallyAcked is the #1988 regression: a
// client frame on a conversation that then goes QUIET (nothing else is ever
// sent to that client for it — the exact archive shape from the ticket) must
// still eventually be acked, or the client's durable outbox entry is resent
// forever. Before the fix, acks only piggybacked on a LATER server->app frame
// for the same conversation; an archive triggers only a roster broadcast
// (fap.HelloServer via sendRaw, seq=0/ack=0 always — never conversation-
// scoped), so nothing ever carried the archive's own ack. This goes red on
// the pre-fix code: dispatchInbound sends the roster hello (ack=0) but
// nothing with ack=1.
func TestReliability_QuietConversationEventuallyAcked(t *testing.T) {
	h := newTestHub()
	c := fakeClient()
	c.hub = h
	h.clients[c] = struct{}{} // registered live socket, as ServeWS does before readPump
	h.ensureBinding(c, "ag", "conv-1")
	drainEnv(t, c) // discard nothing (no frames sent on binding creation)

	// The client's own archive frame — after this, the conversation goes
	// quiet: handleConversationArchive only broadcasts a non-conversation-
	// scoped roster, and no further per-conversation frame is ever sent.
	h.dispatchInbound(c, []byte(`{"t":"conversation.archive","id":"arch-1","seq":1,"d":{"conversationId":"conv-1","archived":true}}`))

	ds := drainEnv(t, c)
	acked := false
	for _, d := range ds {
		if d.ack == 1 {
			acked = true
		}
	}
	if !acked {
		t.Fatalf("frames after the archive = %v, want one carrying ack=1 — otherwise the client's outbox entry for the archive is never acked and resends forever (#1988)", ds)
	}
}

func TestReliability_AckTrimsBuffer(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}, seen: make(map[string]struct{})}
	for i := 0; i < 5; i++ {
		b.send(fap.MessageConsumed{ConversationID: "c1", MessageID: "filler"}) // seq 1..5 (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
	}
	drainEnv(t, c)
	b.ackInbound(c, 3)
	b.mu.Lock()
	n, first := len(b.buffer), b.buffer[0].seq
	b.mu.Unlock()
	if n != 2 || first != 4 {
		t.Errorf("after ack(3): %d frames starting seq %d, want 2 frames from seq 4", n, first)
	}
}

func TestReliability_BufferTrimsByDepth(t *testing.T) {
	c := fakeClient()
	// Room for every frame: with fakeClient's 64-slot queue the 65th send hit
	// enqueue's two-second stall wait (#2540). This test is about the replay
	// buffer, not socket back-pressure.
	c.send = make(chan []byte, defaultReplayBufferDepth+50)
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}, seen: make(map[string]struct{})}
	// Check the bound after EVERY send, not only at the end: a trim that lets
	// the buffer reach depth+k before cutting it back to depth (e.g. `n >
	// depth+1`) lands on exactly depth whenever the overflow is a multiple of
	// k+1, so an end-only check passes it (#2543).
	for i := 1; i <= defaultReplayBufferDepth+50; i++ {
		b.send(fap.MessageConsumed{ConversationID: "c1", MessageID: "filler"}) // seq i (a sequenced filler: activity is transient since #1064, ruling 2026-10-13)
		b.mu.Lock()
		n, first := len(b.buffer), b.buffer[0].seq
		b.mu.Unlock()
		wantN, wantFirst := min(i, defaultReplayBufferDepth), int64(max(1, i-defaultReplayBufferDepth+1))
		if n != wantN || first != wantFirst {
			t.Fatalf("after send %d: buffer holds %d frames from seq %d, want %d from seq %d", i, n, first, wantN, wantFirst)
		}
	}
	drainEnv(t, c)
}

// --- slice 4: media / blobs ---

func TestBlobStore_PutGetRoundTrip(t *testing.T) {
	s := newBlobStore(blobDir(""))
	meta, err := s.putBytes([]byte("hello"), "document", "f.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	if meta.size != 5 || meta.kind != "document" || meta.mime != "text/plain" {
		t.Errorf("meta = %+v", meta)
	}
	got, ok := s.get(meta.id)
	if !ok || got != meta {
		t.Errorf("get(%q) failed", meta.id)
	}
	data, err := os.ReadFile(meta.path)
	if err != nil || string(data) != "hello" {
		t.Errorf("blob file = %q (%v)", data, err)
	}
}

func TestBlobStore_SizeCap(t *testing.T) {
	s := newBlobStore(blobDir(""))
	s.maxBytes = 4
	if _, err := s.put(bytes.NewReader([]byte("12345")), "document", "x", "text/plain"); !errors.Is(err, errBlobTooLarge) {
		t.Fatalf("over-cap put error = %v, want errBlobTooLarge", err)
	}
	if _, err := s.put(bytes.NewReader([]byte("1234")), "document", "x", "text/plain"); err != nil {
		t.Fatalf("at-cap put: %v", err)
	}
}

// --- slice 4a: blob store rehydration (#1500) ---

func TestBlobStore_Rehydrate_SurvivesRestart(t *testing.T) {
	dir := t.TempDir()
	s1 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	before := time.Now()
	meta, err := s1.putBytes([]byte("hello"), "document", "f.txt", "text/plain")
	after := time.Now()
	if err != nil {
		t.Fatal(err)
	}

	// Simulate a restart: a brand new store over the same directory, with no
	// in-memory state carried over.
	s2 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	s2.rehydrate()

	got, ok := s2.get(meta.id)
	if !ok {
		t.Fatalf("blob %s not rehydrated after simulated restart", meta.id)
	}
	if got.size != 5 {
		t.Errorf("rehydrated size = %d, want 5", got.size)
	}
	// created is decoded from the id's embedded ULID timestamp (ms
	// resolution, captured before the file write), so it must land in
	// [before, after] rather than equal meta.created exactly.
	if got.created.Before(before.Truncate(time.Millisecond)) || got.created.After(after) {
		t.Errorf("rehydrated created = %v, want within [%v, %v]", got.created, before, after)
	}
	data, err := os.ReadFile(got.path)
	if err != nil || string(data) != "hello" {
		t.Errorf("rehydrated blob content = %q (%v), want %q", data, err, "hello")
	}
}

func TestBlobStore_Rehydrate_ExpiredReapedNotResurrected(t *testing.T) {
	dir := t.TempDir()
	s1 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	meta, err := s1.putBytes([]byte("stale"), "document", "old.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}

	// A negative TTL puts the cutoff in the future, so any created time --
	// however recent -- reads as already-expired. Deterministic without
	// needing to hand-craft an old ULID.
	s2 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: -time.Hour, blobs: make(map[string]*blobMeta)}
	s2.rehydrate()

	if _, ok := s2.get(meta.id); ok {
		t.Errorf("expired blob %s was rehydrated instead of reaped", meta.id)
	}
	if _, err := os.Stat(meta.path); !os.IsNotExist(err) {
		t.Errorf("expired blob file %s still on disk after rehydrate, want reaped", meta.path)
	}
}

func TestBlobStore_Rehydrate_IgnoresJunk(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}
	junkPath := filepath.Join(dir, "not-a-ulid-name.txt")
	if err := os.WriteFile(junkPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// A zero-byte file with a genuine ULID name: not junk (put() places no
	// floor on upload size), so it should still come back, just empty.
	zeroID := fap.NewULID()
	if err := os.WriteFile(filepath.Join(dir, zeroID), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	s := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	s.rehydrate() // must not panic or error on the subdir / non-ULID name

	if len(s.blobs) != 1 {
		t.Fatalf("blobs = %d, want 1 (only the zero-byte ULID-named file)", len(s.blobs))
	}
	if m, ok := s.get(zeroID); !ok || m.size != 0 {
		t.Errorf("zero-byte valid-ULID blob not rehydrated cleanly: ok=%v m=%+v", ok, m)
	}
	if _, err := os.Stat(junkPath); err != nil {
		t.Errorf("non-ULID file was touched during rehydrate: %v", err)
	}
	if info, err := os.Stat(filepath.Join(dir, "subdir")); err != nil || !info.IsDir() {
		t.Errorf("subdir was touched during rehydrate: %v", err)
	}
}

// #2171: a blob is stored under its upload name's extension, so an agent's
// suffix-dispatching tool (openpyxl, LibreOffice) can open the SavedPath. The
// name is client-supplied, so only a short alphanumeric extension survives.
func TestBlobStore_PutKeepsSafeExtension(t *testing.T) {
	s := newBlobStore(t.TempDir())
	for _, tc := range []struct{ name, wantExt string }{
		{"upload-123-NEST export.XLSX", ".xlsx"},
		{"notes.txt", ".txt"},
		{"noext", ""},
		{"", ""},
		{"trailingdot.", ""},
		{"x.sh;rm -rf", ""},
		{"x.tar.gz", ".gz"},
		{"x.waytoolongextension", ""},
		{"../../etc/passwd.d/x", ""},
	} {
		meta, err := s.putBytes([]byte("data"), "document", tc.name, "application/octet-stream")
		if err != nil {
			t.Fatalf("put %q: %v", tc.name, err)
		}
		if want := filepath.Join(s.dir, meta.id+tc.wantExt); meta.path != want {
			t.Errorf("put %q: path = %q, want %q", tc.name, meta.path, want)
		}
		if got, err := os.ReadFile(meta.path); err != nil || string(got) != "data" {
			t.Errorf("put %q: file = %q (%v)", tc.name, got, err)
		}
	}
}

// #2171: an extension-named blob comes back after a restart under its bare id,
// at its real path, with the MIME its extension names (the sniff would say
// text/plain for these bytes).
func TestBlobStore_Rehydrate_ExtensionNamedBlob(t *testing.T) {
	dir := t.TempDir()
	s1 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	meta, err := s1.putBytes([]byte("not really a pdf"), "document", "report.pdf", "application/pdf")
	if err != nil {
		t.Fatal(err)
	}
	// An extension put() would never write marks the file as not ours.
	foreign := filepath.Join(dir, fap.NewULID()+".BAD-ext")
	if err := os.WriteFile(foreign, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	s2 := &blobStore{dir: dir, maxBytes: maxBlobBytes, ttl: blobTTL, blobs: make(map[string]*blobMeta)}
	s2.rehydrate()

	got, ok := s2.get(meta.id)
	if !ok {
		t.Fatalf("blob %s not rehydrated; have %v", meta.id, s2.blobs)
	}
	if got.path != meta.path {
		t.Errorf("rehydrated path = %q, want %q", got.path, meta.path)
	}
	if got.mime != "application/pdf" {
		t.Errorf("rehydrated mime = %q, want application/pdf (from the extension)", got.mime)
	}
	if len(s2.blobs) != 1 {
		t.Errorf("blobs = %d, want 1 (the bad-extension file is not ours)", len(s2.blobs))
	}
}

func TestSendPhoto_StoresBlobAndEmitsMedia(t *testing.T) {
	h, c, _, conn := boundConn(t)
	tmp := filepath.Join(t.TempDir(), "pic.png")
	if err := os.WriteFile(tmp, []byte("PNGDATA"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := conn.SendPhoto(tmp, "nice pic"); err != nil {
		t.Fatal(err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeMedia {
		t.Fatalf("frames = %v, want [media]", types(ds))
	}
	d := ds[0].d
	if d["mime"] != "image/png" || d["caption"] != "nice pic" {
		t.Errorf("media payload = %v", d)
	}
	blobID, _ := d["blobId"].(string)
	meta, ok := h.blobs.get(blobID)
	if !ok || meta.size != 7 {
		t.Errorf("blob not stored: ok=%v meta=%+v", ok, meta)
	}
}

func TestResolveAttachments_ReadsBlob(t *testing.T) {
	h := newTestHub()
	meta, err := h.blobs.putBytes([]byte("hello"), "document", "f.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	atts := h.resolveAttachments([]fap.AttachmentRef{{BlobID: meta.id, Kind: "document", MIME: "text/plain", Name: "f.txt"}})
	if len(atts) != 1 {
		t.Fatalf("want 1 attachment, got %d", len(atts))
	}
	if string(atts[0].Data) != "hello" || atts[0].MimeType != "text/plain" || atts[0].SavedPath != meta.path {
		t.Errorf("attachment = %+v", atts[0])
	}
	if got := h.resolveAttachments([]fap.AttachmentRef{{BlobID: "nope"}}); len(got) != 0 {
		t.Errorf("unknown blob must be skipped, got %v", got)
	}
}

func TestBlobHTTP_UploadThenDownload(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev", "")

	up := httptest.NewRequest(http.MethodPost, "/app/blob", strings.NewReader("filedata"))
	up.Header.Set("Authorization", "Bearer "+d.Token)
	up.Header.Set("Content-Type", "image/png")
	up.Header.Set("X-Filename", "p.png")
	uw := httptest.NewRecorder()
	h.ServeBlobPost(uw, up)
	if uw.Code != http.StatusOK {
		t.Fatalf("upload code = %d", uw.Code)
	}
	var res struct {
		BlobID string `json:"blobId"`
		Size   int64  `json:"size"`
		Mime   string `json:"mime"`
	}
	if err := json.Unmarshal(uw.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if res.BlobID == "" || res.Size != 8 || res.Mime != "image/png" {
		t.Fatalf("upload result = %+v", res)
	}

	dn := httptest.NewRequest(http.MethodGet, "/app/blob/"+res.BlobID, nil)
	dn.Header.Set("Authorization", "Bearer "+d.Token)
	dw := httptest.NewRecorder()
	h.ServeBlobGet(dw, dn)
	if dw.Code != http.StatusOK || dw.Body.String() != "filedata" {
		t.Fatalf("download code=%d body=%q", dw.Code, dw.Body.String())
	}
	if ct := dw.Header().Get("Content-Type"); ct != "image/png" {
		t.Errorf("content-type = %q, want image/png", ct)
	}
}

func TestBlobHTTP_Auth(t *testing.T) {
	h := newTestHub()

	noAuth := httptest.NewRequest(http.MethodPost, "/app/blob", strings.NewReader("x"))
	nw := httptest.NewRecorder()
	h.ServeBlobPost(nw, noAuth)
	if nw.Code != http.StatusUnauthorized {
		t.Fatalf("no-bearer code = %d, want 401", nw.Code)
	}

	wrong := httptest.NewRequest(http.MethodGet, "/app/blob/abc", nil)
	wrong.Header.Set("Authorization", "Bearer nope")
	ww := httptest.NewRecorder()
	h.ServeBlobGet(ww, wrong)
	if ww.Code != http.StatusForbidden {
		t.Fatalf("wrong-key code = %d, want 403", ww.Code)
	}
}

// --- slice 5: push (offline wake) ---

func TestPushTokens_SetAndAll(t *testing.T) {
	p := newPushTokens()
	p.set("dev1", "tokA")
	p.set("dev2", "tokB")
	p.set("", "ignored")
	p.set("dev3", "")
	if all := p.targetsExcluding(nil); len(all) != 2 {
		t.Fatalf("tokens = %v, want 2 (empty deviceId/token ignored)", all)
	}
}

func TestPushTokens_RemoveByToken(t *testing.T) {
	p := newPushTokens()
	p.set("dev1", "dead")
	p.set("dev2", "dead") // two devices, same (stale) token
	p.set("dev3", "live")
	p.removeByToken("dead")
	if all := p.targetsExcluding(nil); len(all) != 1 || all["dev3"] != "live" {
		t.Fatalf("after removeByToken(dead) = %v, want [live]", all)
	}
}

func TestPushPreview_Classification(t *testing.T) {
	final := "the answer"
	cases := []struct {
		f      fap.ServerFrame
		wantOK bool
		want   string
	}{
		{fap.ServerMessage{Text: "hello"}, true, "hello"},
		{fap.TextEnd{FinalText: &final}, true, "the answer"},
		{fap.TextEnd{}, true, "New message"},
		{fap.Media{MIME: "image/png"}, true, "Sent a photo"},
		{fap.Media{MIME: "image/png", Caption: "cap"}, true, "cap"},
		{fap.Media{MIME: "application/pdf"}, true, "Sent a file"},
		// #1061: a named file previews with its filename, plus caption when present.
		{fap.Media{MIME: "application/pdf", Name: "report.pdf"}, true, "report.pdf"},
		{fap.Media{MIME: "application/pdf", Name: "report.pdf", Caption: "here you go"}, true, "report.pdf — here you go"},
		// #2975: a voice-mode clip is a presentation of the text before it, not a visible frame.
		{fap.Media{MIME: "audio/mpeg", Name: "voice-mode.mp3", VoiceMode: true}, false, ""},
		// #2161: a user echo carrying files previews from its first attachment.
		{fap.ServerMessage{Role: "user", Attachments: []fap.AttachmentRef{{MIME: "application/pdf", Name: "report.pdf"}}}, true, "report.pdf"},
		{fap.ServerMessage{Role: "user", Text: "see these", Attachments: []fap.AttachmentRef{
			{MIME: "application/pdf", Name: "report.pdf"}, {MIME: "image/png"}, {MIME: "image/png"},
		}}, true, "report.pdf +2 — see these"},
		{fap.ServerMessage{Role: "user", Attachments: []fap.AttachmentRef{{MIME: "image/png"}, {MIME: "image/png"}}}, true, "Sent a photo +1"},
		{fap.Notification{Text: "note"}, true, "note"},
		// #2335: an ambient notification (the "Loaded skill" chip) is stored and
		// shown but is neither a push nor a list preview.
		{fap.Notification{Text: "📖 Loaded skill: x", Ambient: true}, false, ""},
		{fap.Interactive{Text: "approve?"}, true, "approve?"},
		{fap.Interactive{Questions: []fap.Question{{Text: "batched ask?"}}}, true, "batched ask?"},
		{fap.Interactive{}, true, "Question from agent"},
		{fap.Activity{Kind: "typing"}, false, ""},
		{fap.Activity{Kind: "thinking", Detail: "grep"}, false, ""},
		{fap.Meta{}, false, ""},
		{fap.TextDelta{Text: "x"}, false, ""},
	}
	for _, c := range cases {
		got, ok := pushPreview(c.f)
		if ok != c.wantOK || got != c.want {
			t.Errorf("pushPreview(%T) = (%q,%v), want (%q,%v)", c.f, got, ok, c.want, c.wantOK)
		}
	}
}

func TestTruncatePreview(t *testing.T) {
	if got := truncatePreview("  hi  "); got != "hi" {
		t.Errorf("trim = %q, want hi", got)
	}
	got := truncatePreview(strings.Repeat("a", 100))
	if !strings.HasSuffix(got, "…") || len(got) != pushPreviewMax+len("…") {
		t.Errorf("truncated len = %d, want %d with ellipsis", len(got), pushPreviewMax+len("…"))
	}
}

func TestOfflineSend_FiresPushForVisibleFramesOnly(t *testing.T) {
	var got []string
	b := &convBinding{
		convID:        "conv-1",
		seen:          make(map[string]struct{}),
		notifyOffline: func(p pushPayload) { got = append(got, p.Preview) },
	} // client nil → offline
	b.send(fap.ServerMessage{ConversationID: "conv-1", MessageID: "m", Role: "agent", Text: "hello there"})
	b.send(fap.Activity{ConversationID: "conv-1", Kind: "typing"}) // control frame → no push
	if len(got) != 1 || got[0] != "hello there" {
		t.Fatalf("offline previews = %v, want [hello there]", got)
	}
}

// TestSend_VoiceModeClipIsAPresentation (#2975): a voice-mode clip is the
// spoken copy of the text frame just before it, a second presentation of that
// message and not a message of its own. So it never becomes the roster preview
// (live or stored), the activity time, the auto-close sweep's newest message,
// or a wake push, while it is still stored for replay and a read through the
// latest message still covers it.
func TestSend_VoiceModeClipIsAPresentation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "frames.db")
	store, err := newFrameStore(path, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("newFrameStore: %v", err)
	}
	var pushes []string
	b := &convBinding{
		convID:        "conv-1",
		seen:          make(map[string]struct{}),
		store:         store,
		notifyOffline: func(p pushPayload) { pushes = append(pushes, p.Preview) },
	}
	final := "the spoken reply"
	b.send(fap.TextEnd{ConversationID: "conv-1", MessageID: "01M6XZQX9A0000000000000000", FinalText: &final})
	actMs := b.lastActMs
	b.send(fap.Media{ConversationID: "conv-1", MessageID: "01M6XZQX9B0000000000000000", MIME: "audio/mpeg", Name: "voice-mode.mp3", VoiceMode: true})
	if b.lastPreview != final {
		t.Errorf("lastPreview = %q, want %q", b.lastPreview, final)
	}
	if b.lastActMs != actMs {
		t.Errorf("lastActMs moved for the clip: %d -> %d", actMs, b.lastActMs)
	}
	if b.lastMsgID != "01M6XZQX9B0000000000000000" {
		t.Errorf("lastMsgID = %q, want the clip (a read through latest must cover its row)", b.lastMsgID)
	}
	if len(pushes) != 1 || pushes[0] != final {
		t.Errorf("pushes = %q, want only the text's", pushes)
	}

	// The stored history agrees once the async writer has flushed.
	store.Close()
	reopened, err := newFrameStore(path, 30*24*time.Hour)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer reopened.Close()
	if p, _, ok := reopened.LastVisible("conv-1"); !ok || p != final {
		t.Errorf("stored LastVisible = (%q, %v), want %q", p, ok, final)
	}
	if id, ok, err := reopened.LastVisibleMessageID("conv-1"); err != nil || !ok || id != "01M6XZQX9A0000000000000000" {
		t.Errorf("stored LastVisibleMessageID = (%q, %v, %v), want the text's id", id, ok, err)
	}
	if n := reopened.MaxSeq("conv-1"); n != 2 {
		t.Errorf("MaxSeq = %d, want 2 (the clip is stored for replay)", n)
	}
}

func TestOfflineSend_SkipsPushForOwnMessages(t *testing.T) {
	var got []string
	b := &convBinding{
		convID:        "conv-1",
		seen:          make(map[string]struct{}),
		notifyOffline: func(p pushPayload) { got = append(got, p.Preview) },
	} // client nil → offline
	// The user's OWN echoed message (role "user") must NOT fire a wake push — it would
	// only buzz the user's other devices about something they just typed.
	b.send(fap.ServerMessage{ConversationID: "conv-1", MessageID: "m1", Role: "user", Text: "my own message"})
	// An agent reply right after still pushes (and, because the own message never called
	// notify, the pusher's coalesce window was never bumped, so this isn't dropped).
	b.send(fap.ServerMessage{ConversationID: "conv-1", MessageID: "m2", Role: "agent", Text: "agent reply"})
	if len(got) != 1 || got[0] != "agent reply" {
		t.Fatalf("offline previews = %v, want [agent reply] (own message suppressed)", got)
	}
}

func TestSend_FiresNotifyEvenWhenAttached(t *testing.T) {
	c := fakeClient()
	var got []string
	b := &convBinding{
		convID:        "c1",
		clients:       map[*wsClient]struct{}{c: {}},
		seen:          make(map[string]struct{}),
		notifyOffline: func(p pushPayload) { got = append(got, p.Preview) },
	}
	b.send(fap.ServerMessage{ConversationID: "c1", MessageID: "m", Role: "agent", Text: "hi"})
	drain(t, c)
	// An attached client no longer suppresses the wake at the binding level: the
	// pusher excludes connected devices downstream, so a live desktop must not
	// stop an offline phone from being woken. The binding fires on every visible
	// frame regardless of who's attached.
	if len(got) != 1 || got[0] != "hi" {
		t.Fatalf("attached-client send must still fire notify, got %v", got)
	}
}

func TestPusher_Coalesces(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) }))
	defer srv.Close()
	tk := newPushTokens()
	tk.set("dev-1", "tok-1")
	p := &fcmPusher{
		tokens:    tk,
		window:    defaultPushCoalesce,
		lastPush:  make(map[pushKey]time.Time),
		baseURL:   srv.URL,
		projectID: "proj",
		ts:        oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "x"}),
		http:      srv.Client(),
	}
	k := pushKey{convID: "conv-1", deviceID: "dev-1"}
	p.notify(pushPayload{ConvID: "conv-1", Preview: "a"}, nil)
	first := p.lastPush[k]
	if first.IsZero() {
		t.Fatal("first notify with an eligible token must set lastPush")
	}
	p.notify(pushPayload{ConvID: "conv-1", Preview: "b"}, nil) // within window → coalesced
	if !p.lastPush[k].Equal(first) {
		t.Errorf("second notify within window must be coalesced")
	}
}

func TestPusher_ExcludesConnectedDevices(t *testing.T) {
	tk := newPushTokens()
	tk.set("phone", "tok-phone")
	tk.set("tablet", "tok-tablet")
	if got := tk.targetsExcluding(map[string]bool{"tablet": true}); len(got) != 1 || got["phone"] != "tok-phone" {
		t.Errorf("targetsExcluding(tablet) = %v, want [tok-phone]", got)
	}
	if got := tk.targetsExcluding(map[string]bool{"phone": true, "tablet": true}); len(got) != 0 {
		t.Errorf("all connected must yield no wake tokens, got %v", got)
	}
}

// A push where every registered device is already connected must NOT bump the
// coalesce window — otherwise a device that goes offline within it would have
// its wake wrongly coalesced away.
func TestPusher_NoBumpWhenAllConnected(t *testing.T) {
	tk := newPushTokens()
	tk.set("phone", "tok-phone")
	p := &fcmPusher{tokens: tk, window: defaultPushCoalesce, lastPush: make(map[pushKey]time.Time)}
	p.notify(pushPayload{ConvID: "c"}, map[string]bool{"phone": true})
	if len(p.lastPush) != 0 {
		t.Error("no eligible target must not bump the coalesce window")
	}
}

// --- slice 6: multi-agent / session ---

// registerBareAgent registers an appConn without a real *agent.Agent — enough
// for PrimaryBot/roster/binding tests that don't drive a turn.
func registerBareAgent(h *Hub, agentID string) {
	h.agents[agentID] = &appConn{hub: h, agentID: agentID}
	h.agentOrder = append(h.agentOrder, agentID)
}

func TestRoster_AdvertisesNonHiddenCommands(t *testing.T) {
	h := newTestHub()
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "pause", Description: "Pause the active question", Category: "session"})
	reg.Register(&command.Command{Name: "secret", Description: "internal", Hidden: true})
	h.agents["ag"] = &appConn{hub: h, agentID: "ag", commands: reg}
	h.agentOrder = append(h.agentOrder, "ag")

	roster := h.agentRoster()
	if len(roster) != 1 {
		t.Fatalf("roster = %d agents, want 1", len(roster))
	}
	cmds := roster[0].Commands
	if len(cmds) != 1 {
		t.Fatalf("advertised commands = %+v, want 1 (hidden excluded)", cmds)
	}
	if cmds[0].Name != "pause" || cmds[0].Description != "Pause the active question" || cmds[0].Category != "session" {
		t.Errorf("command info = %+v, want pause/description/session", cmds[0])
	}
}

// TestRoster_AdvertisesOnlyAvailableCommands pins #898: the roster palette is
// what a cold-started app shows until a conversation's own Commands frame
// arrives, so it must hold only commands the agent can run. A RequiresBackend
// command on an agent with no delegated backend, and one whose Visible gate is
// false, used to be advertised.
func TestRoster_AdvertisesOnlyAvailableCommands(t *testing.T) {
	h := newTestHub()
	reg := command.NewRegistry()
	reg.Register(&command.Command{Name: "status"})
	reg.Register(&command.Command{Name: "login", Requires: command.RequiresBackend})
	reg.Register(&command.Command{Name: "gated", Visible: func(context.Context, command.Request, command.CommandContext) bool { return false }})
	reg.Register(&command.Command{Name: "pause", ExcludeApp: true})
	h.agents["ag"] = &appConn{hub: h, agentID: "ag", commands: reg}
	h.agentOrder = append(h.agentOrder, "ag")

	cmds := h.agentRoster()[0].Commands
	if len(cmds) != 1 || cmds[0].Name != "status" {
		t.Errorf("advertised commands = %+v, want only status", cmds)
	}
}

func TestConversationOpen_MintsAndAdvertises(t *testing.T) {
	h := newTestHub()
	registerBareAgent(h, "ag")
	c := fakeClient()
	c.hub = h
	// The roster ack for a mint is a broadcast over h.clients (#1558), so the
	// socket must be registered to receive its own. That mirrors production
	// exactly: serveWS calls addClient BEFORE readPump, and readPump is
	// dispatchInbound's only caller — so a socket that can dispatch a frame is
	// always in h.clients. An unregistered fake client is an unreachable state.
	h.clients[c] = struct{}{}

	h.dispatchInbound(c, []byte(`{"t":"conversation.open","id":"x","d":{"agentId":"ag"}}`))

	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeHello {
		t.Fatalf("want [hello] roster reply, got %v", types(ds))
	}
	agents, _ := ds[0].d["agents"].([]any)
	if len(agents) != 1 {
		t.Fatalf("roster agents = %v", ds[0].d["agents"])
	}
	convs, _ := agents[0].(map[string]any)["conversations"].([]any)
	if len(convs) != 1 {
		t.Fatalf("agent conversations = %v", agents[0])
	}
	conv := convs[0].(map[string]any)
	if conv["id"] == "" || conv["sessionKey"] == "" {
		t.Errorf("conversation info incomplete: %v", conv)
	}
	if len(h.convs) != 1 {
		t.Errorf("expected 1 durable conversation, got %d", len(h.convs))
	}
}

func TestConversationOpen_AdoptsNamedSession(t *testing.T) {
	h := newTestHub()
	registerBareAgent(h, "ag")
	c := fakeClient()
	c.hub = h
	sk, err := session.NamedIndependentSessionKey("ag", "work")
	if err != nil {
		t.Fatal(err)
	}

	h.dispatchInbound(c, []byte(`{"t":"conversation.open","id":"x","d":{"agentId":"ag","sessionKey":"`+sk+`"}}`))

	var b *convBinding
	for _, bb := range h.convs {
		b = bb
	}
	if b == nil || b.key() != sk {
		t.Fatalf("adopted sessionKey = %v, want %q", b, sk)
	}
	if h.bySession[sk] != b {
		t.Errorf("bySession not repointed to the named key")
	}
}

func TestConversationOpen_ReusesExistingNamedSession(t *testing.T) {
	h := newTestHub()
	registerBareAgent(h, "ag")
	c := fakeClient()
	c.hub = h
	sk, err := session.NamedIndependentSessionKey("ag", "work")
	if err != nil {
		t.Fatal(err)
	}

	open := []byte(`{"t":"conversation.open","id":"x","d":{"agentId":"ag","sessionKey":"` + sk + `"}}`)
	h.dispatchInbound(c, open)
	if len(h.convs) != 1 {
		t.Fatalf("first open: convs = %d, want 1", len(h.convs))
	}
	var firstConvID string
	for id := range h.convs {
		firstConvID = id
	}

	// Reopening the SAME named session must reuse the conversation, not mint a
	// duplicate that races the existing binding in bySession.
	h.dispatchInbound(c, open)
	if len(h.convs) != 1 {
		t.Errorf("reopen minted a duplicate conversation: convs = %d, want 1", len(h.convs))
	}
	if _, ok := h.convs[firstConvID]; !ok {
		t.Errorf("original conversation %q was replaced", firstConvID)
	}
}

func TestServePushRegister_UpdatesToken(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev1", "")
	req := httptest.NewRequest(http.MethodPost, "/app/push/register", strings.NewReader(`{"pushToken":"fresh-tok"}`))
	req.Header.Set("Authorization", "Bearer "+d.Token) // device authenticates as itself
	w := httptest.NewRecorder()
	h.ServePushRegister(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("push register code = %d, want 204", w.Code)
	}
	if got := h.tokens.targetsExcluding(nil); len(got) != 1 || got["dev1"] != "fresh-tok" {
		t.Errorf("token not registered: %v", got)
	}
}

func TestServeHistory_ReportsSeqHighWater(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev", "")
	b := withIdent(&convBinding{convID: "c1", seq: 42, seen: map[string]struct{}{}}, "ag", "ag/c1")
	h.convs["c1"] = b

	req := httptest.NewRequest(http.MethodGet, "/app/history?conversationId=c1", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	w := httptest.NewRecorder()
	h.ServeHistory(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("history code = %d", w.Code)
	}
	var res struct {
		LastSeq int64 `json:"lastSeq"`
		Present bool  `json:"present"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if !res.Present || res.LastSeq != 42 {
		t.Errorf("history = %+v, want present lastSeq 42", res)
	}

	// An unknown conversation reports present=false, lastSeq 0 (server restarted
	// / never seen) rather than erroring.
	req = httptest.NewRequest(http.MethodGet, "/app/history?conversationId=ghost", nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	w = httptest.NewRecorder()
	h.ServeHistory(w, req)
	_ = json.Unmarshal(w.Body.Bytes(), &res)
	if res.Present || res.LastSeq != 0 {
		t.Errorf("unknown conv = %+v, want absent lastSeq 0", res)
	}
}

func TestSink_EmitsStatusChips(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.statusFn = func() string { return "5m" }
	s.emitMeta(turnevent.TurnComplete{Model: "claude"})

	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMeta {
		t.Fatalf("frames = %v, want [meta]", types(got))
	}
	if got[0].d["gap"] != "5m" {
		t.Errorf("meta status chips = %v", got[0].d)
	}
}

// A wired compactionLimitFn (agentRef.CompactionLimitTokens, via NewTurnSink)
// surfaces as meta.compactionLimitTokens — the top of the app's live
// context-usage bar (#1386).
func TestSink_EmitsCompactionLimitTokens(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.compactionLimitFn = func() int64 { return 170000 }
	s.emitMeta(turnevent.TurnComplete{Model: "claude"})

	got := drain(t, c)
	if len(got) != 1 || got[0].t != fap.TypeMeta {
		t.Fatalf("frames = %v, want [meta]", types(got))
	}
	if got[0].d["compactionLimitTokens"] != float64(170000) {
		t.Errorf("meta.compactionLimitTokens = %v, want 170000", got[0].d["compactionLimitTokens"])
	}
}

// compactionLimitFn returning 0 (no Compactor / unknown limit) must NOT force
// a meta frame to be sent when there's otherwise nothing to report — 0 is
// indistinguishable from "omitted" on the wire (omitempty).
func TestSink_ZeroCompactionLimitDoesNotForceMeta(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	s.compactionLimitFn = func() int64 { return 0 }
	s.emitMeta(turnevent.TurnComplete{})

	got := drain(t, c)
	if len(got) != 0 {
		t.Fatalf("frames = %v, want none (nothing to report)", types(got))
	}
}

func TestSendTextWithButtons_SetsExpiresAt(t *testing.T) {
	_, c, _, conn := boundConn(t)
	_, err := conn.SendTextWithButtons("Allow?",
		[]platform.ButtonChoice{{Label: "Y", Data: "r:0"}}, "im:")
	if err != nil {
		t.Fatal(err)
	}
	ds := drain(t, c)
	if len(ds) != 1 || ds[0].d["expiresAt"] == nil || ds[0].d["expiresAt"] == "" {
		t.Errorf("interactive must carry expiresAt, got %v", ds[0].d["expiresAt"])
	}
}

func TestAdoptSession_RejectsForeignAgentKey(t *testing.T) {
	h := newTestHub()
	b := withIdent(&convBinding{convID: "c1", seen: map[string]struct{}{}}, "ag", "ag/c1")
	h.convs["c1"] = b
	h.bySession["ag/c1"] = b
	h.adoptSession(b, "other/iwork") // belongs to a different agent
	if b.key() != "ag/c1" {
		t.Errorf("foreign-agent key must be rejected, sessionKey = %q", b.key())
	}
}

func TestRouteCommand_NoCommandsErrors(t *testing.T) {
	h := newTestHub()
	registerBareAgent(h, "ag") // bare appConn → commands registry nil
	c := fakeClient()
	c.hub = h

	h.routeCommand(c, fap.Command{ConversationID: "c1", AgentID: "ag", Name: "help"}, "")

	ds := drain(t, c)
	if len(ds) != 1 || ds[0].t != fap.TypeError || ds[0].d["code"] != "no_commands" {
		t.Fatalf("want no_commands error, got %v / %v", types(ds), ds)
	}
}

// --- slice 8: voice (inbound STT) ---

type fakeSTT struct {
	text string
	err  error
}

func (f fakeSTT) Transcribe(_ context.Context, _ []byte, _ string) (string, error) {
	return f.text, f.err
}

func TestTranscribeVoice_MergesAndDropsVoiceAttachment(t *testing.T) {
	h := newTestHub()
	conn := &appConn{hub: h, agentID: "ag", stt: fakeSTT{text: "hello world"}}
	atts := []platform.Attachment{
		{Type: "voice", Data: []byte("audio"), MimeType: "audio/ogg"},
		{Type: "document", Data: []byte("doc"), MimeType: "text/plain"},
	}
	text, kept, transcribed := h.transcribeVoice(conn, "", atts)
	if text != "hello world" {
		t.Errorf("text = %q, want transcript", text)
	}
	if len(kept) != 1 || kept[0].Type != "document" {
		t.Errorf("voice attachment should be dropped, kept = %v", kept)
	}
	if !transcribed {
		t.Error("transcribed = false, want true (a voice attachment was transcribed)")
	}
}

func TestTranscribeVoice_AppendsToTypedText(t *testing.T) {
	h := newTestHub()
	conn := &appConn{hub: h, stt: fakeSTT{text: "spoken"}}
	text, _, transcribed := h.transcribeVoice(conn, "typed", []platform.Attachment{{Type: "voice", Data: []byte("a"), MimeType: "audio/ogg"}})
	if text != "typed\nspoken" {
		t.Errorf("text = %q, want typed+spoken", text)
	}
	if !transcribed {
		t.Error("transcribed = false, want true (mixed typed+voice still counts as transcribed)")
	}
}

func TestTranscribeVoice_NoSTTUnchanged(t *testing.T) {
	h := newTestHub()
	conn := &appConn{hub: h} // no transcriber
	atts := []platform.Attachment{{Type: "voice", Data: []byte("a"), MimeType: "audio/ogg"}}
	text, kept, transcribed := h.transcribeVoice(conn, "x", atts)
	if text != "x" || len(kept) != 1 {
		t.Errorf("without STT must pass through: %q %v", text, kept)
	}
	if transcribed {
		t.Error("transcribed = true, want false (no STT provider, nothing was transcribed)")
	}
}

func TestTranscribeVoice_ErrorKeepsAttachment(t *testing.T) {
	h := newTestHub()
	conn := &appConn{hub: h, stt: fakeSTT{err: errors.New("boom")}}
	atts := []platform.Attachment{{Type: "voice", Data: []byte("a"), MimeType: "audio/ogg"}}
	text, kept, transcribed := h.transcribeVoice(conn, "", atts)
	if text != "" || len(kept) != 1 {
		t.Errorf("transcription error must keep the audio: %q %v", text, kept)
	}
	if transcribed {
		t.Error("transcribed = true, want false (transcription errored, nothing was transcribed)")
	}
}

func TestVoiceFilename(t *testing.T) {
	cases := map[string]string{
		"audio/ogg":                "voice.ogg",
		"audio/mp4":                "voice.m4a",
		"audio/mpeg":               "voice.mp3",
		"audio/wav":                "voice.wav",
		"application/octet-stream": "voice.ogg",
	}
	for mime, want := range cases {
		if got := voiceFilename(platform.Attachment{MimeType: mime}); got != want {
			t.Errorf("voiceFilename(%q) = %q, want %q", mime, got, want)
		}
	}
}

// --- slice 7: auth hardening (pairing / per-device tokens) ---

func TestDeviceStore_PairValidateRevoke(t *testing.T) {
	s := newDeviceStore("")
	d := s.pair("dev1", "Phone")
	if d.Token == "" {
		t.Fatal("no token minted")
	}
	if got, ok := s.validToken(d.Token); !ok || got.DeviceID != "dev1" {
		t.Fatal("validToken failed for minted token")
	}
	if _, ok := s.validToken("bogus"); ok {
		t.Error("bogus token accepted")
	}
	// Re-pairing replaces the token.
	d2 := s.pair("dev1", "Phone")
	if _, ok := s.validToken(d.Token); ok {
		t.Error("old token still valid after re-pair")
	}
	if _, ok := s.validToken(d2.Token); !ok {
		t.Error("new token invalid after re-pair")
	}
	// Revoke invalidates.
	if _, ok := s.revoke("dev1"); !ok {
		t.Error("revoke failed")
	}
	if _, ok := s.validToken(d2.Token); ok {
		t.Error("token valid after revoke")
	}
}

func TestDeviceStore_Persistence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "devices.json")
	d := newDeviceStore(path).pair("dev1", "Phone")
	if _, ok := newDeviceStore(path).validToken(d.Token); !ok {
		t.Error("token did not survive store reload")
	}
}

// authToken validates per-device tokens only; there is no shared master key
// (#862). A valid device token authenticates; anything else is rejected.
func TestAuthToken_DeviceTokenOnly(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev1", "")
	if dev, ok := h.authToken(d.Token); !ok || dev.DeviceID != "dev1" {
		t.Error("device token rejected")
	}
	if _, ok := h.authToken("nope"); ok {
		t.Error("bad token accepted")
	}
	if _, ok := h.authToken(""); ok {
		t.Error("empty token accepted")
	}
}

func TestPairHTTP_PairKeyMintsDeviceToken(t *testing.T) {
	h := newTestHub()
	pk, _ := h.pairKeys.mint(time.Minute)
	req := httptest.NewRequest(http.MethodPost, "/app/pair", strings.NewReader(`{"deviceId":"dev1","label":"Phone","pushToken":"ptok"}`))
	req.Header.Set("Authorization", "Bearer "+pk)
	w := httptest.NewRecorder()
	h.ServePair(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("pair code = %d", w.Code)
	}
	var res struct {
		DeviceToken string `json:"deviceToken"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &res); err != nil || res.DeviceToken == "" {
		t.Fatalf("pair result = %s", w.Body.String())
	}
	if _, ok := h.authToken(res.DeviceToken); !ok {
		t.Error("minted token does not authenticate")
	}
	if len(h.tokens.targetsExcluding(nil)) != 1 {
		t.Error("push token not registered during pairing")
	}
}

func TestPairHTTP_DeviceTokenCannotPair(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev1", "")
	req := httptest.NewRequest(http.MethodPost, "/app/pair", strings.NewReader(`{"deviceId":"dev2"}`))
	req.Header.Set("Authorization", "Bearer "+d.Token) // a device token, not a pairing key
	w := httptest.NewRecorder()
	h.ServePair(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("device-token pair code = %d, want 403", w.Code)
	}
}

func TestServePair_AllowlistRejectsUnknownDevice(t *testing.T) {
	h := newTestHub()
	h.allowedDevices = map[string]bool{"dev-ok": true}

	// A device NOT on the allowlist is rejected (with a valid, fresh pairing key).
	pk, _ := h.pairKeys.mint(time.Minute)
	req := httptest.NewRequest(http.MethodPost, "/app/pair", strings.NewReader(`{"deviceId":"dev-bad"}`))
	req.Header.Set("Authorization", "Bearer "+pk)
	w := httptest.NewRecorder()
	h.ServePair(w, req)
	if w.Code != http.StatusForbidden {
		t.Fatalf("disallowed device pair code = %d, want 403", w.Code)
	}

	// A device ON the allowlist pairs normally (fresh key — pairing keys are single-use).
	pk, _ = h.pairKeys.mint(time.Minute)
	req = httptest.NewRequest(http.MethodPost, "/app/pair", strings.NewReader(`{"deviceId":"dev-ok"}`))
	req.Header.Set("Authorization", "Bearer "+pk)
	w = httptest.NewRecorder()
	h.ServePair(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("allowed device pair code = %d, want 200", w.Code)
	}
}

func TestNewHub_AppliesPlatformConfig(t *testing.T) {
	maxMB := 7
	depth := 42
	pushOff := false
	cfg := &config.Config{
		Platforms: []config.PlatformConfig{{
			ID: "app",
			App: &config.AppSpecific{
				Host:           "app.example.com",
				Push:           &pushOff,
				ReplayBuffer:   &depth,
				ReplayTTL:      "1h",
				MaxBlobMB:      &maxMB,
				BlobTTL:        "2h",
				PushCoalesce:   "5s",
				DevicesPath:    "custom-devices.json",
				AllowedDevices: []string{"d1", "d2"},
			},
		}},
	}
	h := newHub(platform.ProviderDeps{Config: cfg}) // Ctx nil → no reaper/pusher goroutine

	if h.host != "app.example.com" {
		t.Errorf("host = %q, want app.example.com", h.host)
	}
	if h.replayDepth != 42 {
		t.Errorf("replayDepth = %d, want 42", h.replayDepth)
	}
	if h.replayTTL != time.Hour {
		t.Errorf("replayTTL = %v, want 1h", h.replayTTL)
	}
	if h.blobs.maxBytes != int64(7)<<20 {
		t.Errorf("blob cap = %d, want %d", h.blobs.maxBytes, int64(7)<<20)
	}
	if h.blobs.ttl != 2*time.Hour {
		t.Errorf("blob ttl = %v, want 2h", h.blobs.ttl)
	}
	if !h.allowedDevices["d1"] || !h.allowedDevices["d2"] || h.allowedDevices["d3"] {
		t.Errorf("allowedDevices = %v, want {d1,d2}", h.allowedDevices)
	}
	// host should propagate into advertised caps.
	if h.caps().Host != "app.example.com" {
		t.Errorf("caps.host = %q, want app.example.com", h.caps().Host)
	}
	// A new binding inherits the configured replay depth.
	b := h.ensureBinding(fakeClientForHub(h), "ag", "conv-x")
	if b.replayDepth != 42 || b.replayTTL != time.Hour {
		t.Errorf("binding inherited depth=%d ttl=%v, want 42/1h", b.replayDepth, b.replayTTL)
	}
}

// fakeClientForHub is a fakeClient bound to h (needed because ensureBinding's
// attach registers the conversation on the socket).
func fakeClientForHub(h *Hub) *wsClient {
	c := fakeClient()
	c.hub = h
	return c
}

func TestBlobAuth_AcceptsDeviceToken(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev1", "")
	meta, _ := h.blobs.putBytes([]byte("x"), "document", "f", "text/plain")
	req := httptest.NewRequest(http.MethodGet, "/app/blob/"+meta.id, nil)
	req.Header.Set("Authorization", "Bearer "+d.Token)
	w := httptest.NewRecorder()
	h.ServeBlobGet(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("device-token blob GET code = %d", w.Code)
	}
}

func TestRevokeHTTP_InvalidatesToken(t *testing.T) {
	h := newTestHub()
	d := h.devices.pair("dev1", "")
	admin := h.devices.pair("admin", "") // any paired device can revoke (#862)
	req := httptest.NewRequest(http.MethodPost, "/app/pair/revoke", strings.NewReader(`{"deviceId":"dev1"}`))
	req.Header.Set("Authorization", "Bearer "+admin.Token)
	w := httptest.NewRecorder()
	h.ServeRevoke(w, req)
	if w.Code != http.StatusNoContent {
		t.Fatalf("revoke code = %d", w.Code)
	}
	if _, ok := h.authToken(d.Token); ok {
		t.Error("token still valid after revoke")
	}
}

func TestAuthLimiter_Lockout(t *testing.T) {
	l := newAuthLimiter(3, time.Minute)
	for i := 0; i < 3; i++ {
		if l.blocked("1.2.3.4") {
			t.Fatalf("blocked after %d fails, too early", i)
		}
		l.fail("1.2.3.4")
	}
	if !l.blocked("1.2.3.4") {
		t.Error("should be locked out after 3 failures")
	}
	l.reset("1.2.3.4")
	if l.blocked("1.2.3.4") {
		t.Error("reset should clear the lockout")
	}
}

func equal(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// TestConvBinding_AgentStartedMs pins the start time behind the stop dialog's
// "since" on the agent's own entry (#2913): a new tool call restarts it, even
// with the same label, repeated deltas of one phase do not, retry attempts keep
// the first attempt's time, and idle carries none. The frame and the roster
// snapshot agree.
func TestConvBinding_AgentStartedMs(t *testing.T) {
	c := fakeClient()
	b := &convBinding{convID: "c1", clients: map[*wsClient]struct{}{c: {}}}
	s := newAppSink(b)
	ctx := context.Background()
	const old = int64(1000)
	bash := turnevent.ToolCall{Name: "Bash", Args: []byte(`{"command":"make test"}`)}

	before := time.Now().UnixMilli()
	s.Emit(ctx, bash)
	if got := b.info().ActivityAgentStartedMs; got < before {
		t.Fatalf("first tool call startedMs = %d, want >= %d", got, before)
	}
	drain(t, c)

	b.mu.Lock()
	b.turnStartedMs = old
	b.mu.Unlock()
	time.Sleep(2 * time.Millisecond) // the second call's time must differ from the sent frame's
	s.Emit(ctx, bash)
	if got := b.info().ActivityAgentStartedMs; got < before {
		t.Fatalf("identical second tool call kept startedMs %d", got)
	}
	var frames []map[string]any
	for _, d := range drain(t, c) {
		if d.t == fap.TypeActivity {
			frames = append(frames, d.d)
		}
	}
	if len(frames) != 1 || frames[0]["agentStartedMs"] != float64(b.info().ActivityAgentStartedMs) {
		t.Fatalf("frames for the second call = %v", frames)
	}

	b.setTurnActivity(fap.ActivityKindThinking)
	b.mu.Lock()
	b.turnStartedMs = old
	b.mu.Unlock()
	b.setTurnActivity(fap.ActivityKindThinking)
	if got := b.info().ActivityAgentStartedMs; got != old {
		t.Fatalf("a repeated delta moved startedMs to %d", got)
	}

	b.setRetrying("retry 1")
	b.mu.Lock()
	b.retryStartedMs = old + 1
	b.mu.Unlock()
	b.setRetrying("retry 2")
	if got := b.info().ActivityAgentStartedMs; got != old+1 {
		t.Fatalf("a later retry attempt moved startedMs to %d", got)
	}

	b.setWaitingDetail("peer")
	if got := b.info().ActivityAgentStartedMs; got < before {
		t.Fatalf("waiting startedMs = %d, want >= %d", got, before)
	}
	b.setWaitingDetail("")

	b.setTurnActivity(fap.ActivityKindIdle)
	if got := b.info().ActivityAgentStartedMs; got != 0 {
		t.Fatalf("idle startedMs = %d, want 0", got)
	}
}
