package app

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/turnevent"
)

// Per-device tool-call and thinking content (#3478, #2316): spec R10.

// contentClient is a socket for deviceID whose hello advertised both content
// features (tool.call and thinking).
func contentClient(h *Hub, deviceID string) *wsClient {
	c := fakeClientFor(h)
	c.deviceID = deviceID
	c.features = featureSet([]string{featureToolCalls, featureThinking})
	return c
}

// displayRig is one binding with a store-backed hub, an appConn whose
// per-chat overrides read tool/think, and any number of device sockets.
type displayRig struct {
	h     *Hub
	b     *convBinding
	conn  *appConn
	tool  string // per-chat show_tool_calls override ("" = none)
	think string // per-chat show_thinking override ("" = none)
}

func newDisplayRig(t *testing.T, store bool) *displayRig {
	t.Helper()
	h := newTestHub()
	if store {
		fs, err := newFrameStore(filepath.Join(t.TempDir(), "frames.db"), 24*time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(fs.Close)
		h.frames = fs
	}
	r := &displayRig{h: h}
	r.b = h.ensureBinding(nil, "ag", "conv-1")
	r.b.store = h.frames
	r.conn = &appConn{
		hub:     h,
		agentID: "ag",
		displayOverride: func(string) platform.DisplaySettings {
			// ShowToolCalls is the agent's resolved value, as live: the app
			// provider's code default "off" when the chat stores none. Only
			// ShowToolCallsOverride is the chat's own (#3484).
			stc := r.tool
			if stc == "" {
				stc = "off"
			}
			return platform.DisplaySettings{ShowToolCalls: stc, ShowToolCallsOverride: r.tool, ShowThinking: r.think}
		},
	}
	return r
}

// attach connects a content-capable socket for deviceID.
func (r *displayRig) attach(deviceID string) *wsClient {
	c := contentClient(r.h, deviceID)
	r.b.attach(c)
	return c
}

// put sends deviceID's display.put through the real inbound path.
func (r *displayRig) put(t *testing.T, c *wsClient, toolCalls, thinking string) {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"t": fap.TypeDisplayPut, "id": fap.NewULID(), "d": fap.DisplayPut{ToolCalls: toolCalls, Thinking: thinking}})
	if err != nil {
		t.Fatal(err)
	}
	r.h.dispatchInbound(c, raw)
}

// turn runs one turn: thinking, a tool call and its result, more thinking,
// then the reply text.
func (r *displayRig) turn(t *testing.T) {
	t.Helper()
	sink, cleanup := r.conn.NewTurnSink(agent.Envelope{SessionKey: r.b.key()})
	if sink == nil {
		t.Fatal("nil sink for a live binding")
	}
	defer cleanup()
	ctx := context.Background()
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "let me "})
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "look"})
	sink.Emit(ctx, turnevent.ToolCall{ID: "t1", Name: "exec", Args: json.RawMessage(`{"command":"ls"}`)})
	sink.Emit(ctx, turnevent.ToolResult{ID: "t1", Name: "exec", Output: "a"})
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "found it"})
	sink.Emit(ctx, turnevent.TextBlock{Text: "done", Phase: turnevent.PhaseIntermediate})
}

// waitStored waits until every frame sent so far is in the durable store.
func (r *displayRig) waitStored(t *testing.T) {
	t.Helper()
	stored := make(chan struct{})
	r.b.sendThen(fap.MessageConsumed{ConversationID: r.b.convID, MessageID: "barrier"}, func() { close(stored) })
	select {
	case <-stored:
	case <-time.After(10 * time.Second):
		t.Fatal("frame store did not record the turn")
	}
}

func contentFrames(fs []rawFrame) []rawFrame {
	var out []rawFrame
	for _, f := range fs {
		if f.t == fap.TypeToolCall || f.t == fap.TypeThinking {
			out = append(out, f)
		}
	}
	return out
}

func framesOfType(fs []rawFrame, typ string) []rawFrame {
	var out []rawFrame
	for _, f := range fs {
		if f.t == typ {
			out = append(out, f)
		}
	}
	return out
}

// assertContiguous fails unless the sequenced frames' seqs run without a hole.
func assertContiguous(t *testing.T, who string, fs []rawFrame) {
	t.Helper()
	var last int64
	for _, f := range fs {
		if f.seq == 0 {
			continue // transient (activity): no seq
		}
		if last != 0 && f.seq != last+1 {
			t.Fatalf("%s: seq gap %d -> %d", who, last, f.seq)
		}
		last = f.seq
	}
}

// assertNoAudience fails if a frame a device received carries the
// server-internal audience.
func assertNoAudience(t *testing.T, who string, fs []rawFrame) {
	t.Helper()
	for _, f := range fs {
		if _, ok := f.d["audience"]; ok {
			t.Fatalf("%s: frame %s seq %d leaks the audience: %v", who, f.t, f.seq, f.d)
		}
	}
}

// A device that never reported a setting gets no tool-call and no thinking
// content: only the activity frames and the reply, as before #999.
func TestDeviceDisplay_NeverReportedGetsNothing(t *testing.T) {
	r := newDisplayRig(t, false)
	c := r.attach("phone")
	r.turn(t)
	got := drainRaw(t, c)
	if n := len(contentFrames(got)); n != 0 {
		t.Fatalf("never-reported device got %d content frames: %v", n, rawTypes(got))
	}
	if n := len(framesOfType(got, fap.TypeConversationAck)); n != 0 {
		t.Fatalf("with nobody to receive it the turn must send no content at all (got %d acks)", n)
	}
}

// Two devices of the user in one chat, one off and one full, on one turn:
// each gets its own result, and the off device sees every seq (an ack where
// the other got content), so no gap and no resync.
func TestDeviceDisplay_TwoDevicesOffAndFull(t *testing.T) {
	r := newDisplayRig(t, false)
	off, full := r.attach("phone"), r.attach("desk")
	r.put(t, off, "off", "off")
	r.put(t, full, "full", "full")
	r.turn(t)

	offF, fullF := drainRaw(t, off), drainRaw(t, full)
	fullContent := contentFrames(fullF)
	if len(framesOfType(fullF, fap.TypeToolCall)) != 2 || len(framesOfType(fullF, fap.TypeThinking)) != 2 {
		t.Fatalf("full device frames = %v, want 2 tool.call and 2 thinking", rawTypes(fullF))
	}
	for _, f := range fullContent {
		if f.d["mode"] != "full" {
			t.Errorf("full device: %s mode = %v", f.t, f.d["mode"])
		}
	}
	if n := len(contentFrames(offF)); n != 0 {
		t.Fatalf("off device got %d content frames", n)
	}
	if len(offF) != len(fullF) {
		t.Fatalf("frame counts differ: off %d, full %d", len(offF), len(fullF))
	}
	for i := range offF {
		if offF[i].seq != fullF[i].seq || offF[i].id != fullF[i].id {
			t.Fatalf("frame %d: off seq %d id %s vs full seq %d id %s", i, offF[i].seq, offF[i].id, fullF[i].seq, fullF[i].id)
		}
		if fullF[i].t == fap.TypeToolCall || fullF[i].t == fap.TypeThinking {
			if offF[i].t != fap.TypeConversationAck || offF[i].d["conversationId"] != r.b.convID {
				t.Errorf("frame %d: off device got %s %v, want conversation.ack", i, offF[i].t, offF[i].d)
			}
		}
	}
	assertContiguous(t, "off", offF)
	assertContiguous(t, "full", fullF)
	assertNoAudience(t, "full", fullF)
}

// Preview and full are labelled per device: the same frame reaches each
// device in its own mode, for tool calls and thinking separately.
func TestDeviceDisplay_PreviewVsFullPerDevice(t *testing.T) {
	r := newDisplayRig(t, false)
	a, b := r.attach("phone"), r.attach("desk")
	r.put(t, a, "preview", "full")
	r.put(t, b, "full", "preview")
	r.turn(t)
	want := map[*wsClient]map[string]string{
		a: {fap.TypeToolCall: "preview", fap.TypeThinking: "full"},
		b: {fap.TypeToolCall: "full", fap.TypeThinking: "preview"},
	}
	for c, modes := range want {
		fs := contentFrames(drainRaw(t, c))
		if len(fs) != 4 {
			t.Fatalf("device %s: %d content frames, want 4", c.deviceID, len(fs))
		}
		for _, f := range fs {
			if f.d["mode"] != modes[f.t] {
				t.Errorf("device %s: %s mode = %v, want %s", c.deviceID, f.t, f.d["mode"], modes[f.t])
			}
		}
	}
}

// A change during a turn applies from the next turn: the audience is fixed
// when the turn starts.
func TestDeviceDisplay_ChangeMidTurnAppliesNextTurn(t *testing.T) {
	r := newDisplayRig(t, false)
	c := r.attach("phone")
	r.put(t, c, "off", "off")

	sink, cleanup := r.conn.NewTurnSink(agent.Envelope{SessionKey: r.b.key()})
	r.put(t, c, "full", "full") // mid-turn
	ctx := context.Background()
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "hm"})
	sink.Emit(ctx, turnevent.ToolCall{ID: "t1", Name: "exec", Args: json.RawMessage(`{}`)})
	sink.Emit(ctx, turnevent.ToolResult{ID: "t1", Name: "exec", Output: "x"})
	cleanup()
	if n := len(contentFrames(drainRaw(t, c))); n != 0 {
		t.Fatalf("a mid-turn change reached the running turn: %d content frames", n)
	}
	r.turn(t)
	if n := len(contentFrames(drainRaw(t, c))); n != 4 {
		t.Fatalf("next turn: %d content frames, want 4", n)
	}
}

// A device offline during the turn gets the turn's content on reconnect, by
// the setting it had when the turn started — over the WS resume (from memory
// and from the store) and over GET /app/replay — and a later change of
// setting neither adds nor removes it. A device on off replays acks, with no
// gap.
func TestDeviceDisplay_OfflineDeviceReplaysByTurnStartSetting(t *testing.T) {
	r := newDisplayRig(t, true)
	live := r.attach("desk")
	phone := r.attach("phone")
	watch := r.attach("watch")
	r.put(t, live, "full", "full")
	r.put(t, phone, "preview", "preview")
	r.put(t, watch, "off", "off")
	r.b.detachIf(phone)
	r.b.detachIf(watch)
	drainRaw(t, phone)
	drainRaw(t, watch)

	r.turn(t)
	liveF := drainRaw(t, live)
	r.waitStored(t)
	drainRaw(t, live)
	// The phone turns everything off and the watch turns everything on,
	// AFTER the turn: neither changes what that turn gives them.
	r.put(t, phone, "off", "off")
	r.put(t, watch, "full", "full")

	check := func(how string, phoneF, watchF []rawFrame) {
		t.Helper()
		pc := contentFrames(phoneF)
		if len(pc) != len(contentFrames(liveF)) {
			t.Fatalf("%s: phone replayed %d content frames, want %d", how, len(pc), len(contentFrames(liveF)))
		}
		for _, f := range pc {
			if f.d["mode"] != "preview" {
				t.Errorf("%s: phone %s mode = %v, want preview (its setting at turn start)", how, f.t, f.d["mode"])
			}
		}
		if n := len(contentFrames(watchF)); n != 0 {
			t.Fatalf("%s: watch (off at turn start) replayed %d content frames", how, n)
		}
		assertContiguous(t, how+" phone", phoneF)
		assertContiguous(t, how+" watch", watchF)
		assertNoAudience(t, how+" phone", phoneF)
		if len(phoneF) != len(watchF) {
			t.Fatalf("%s: phone %d frames, watch %d: every device must see every seq", how, len(phoneF), len(watchF))
		}
	}

	for _, fromMemory := range []bool{true, false} {
		if !fromMemory {
			r.b.mu.Lock()
			r.b.buffer = nil // as after a restart
			r.b.mu.Unlock()
		}
		p, w := contentClient(r.h, "phone"), contentClient(r.h, "watch")
		r.b.attach(p)
		r.b.attach(w)
		r.b.replayTo(p, 0)
		r.b.replayTo(w, 0)
		check(map[bool]string{true: "resume(memory)", false: "resume(store)"}[fromMemory], drainRaw(t, p), drainRaw(t, w))
		r.b.detachIf(p)
		r.b.detachIf(w)
	}

	// GET /app/replay, authenticated as each device.
	httpFrames := func(deviceID string) []rawFrame {
		d := r.h.devices.pair(deviceID, "")
		req := httptest.NewRequest(http.MethodGet, "/app/replay?conversationId="+r.b.convID+"&fromSeq=0", nil)
		req.Header.Set("Authorization", "Bearer "+d.Token)
		w := httptest.NewRecorder()
		r.h.ServeReplay(w, req)
		if w.Code != http.StatusOK {
			t.Fatalf("replay GET (%s) = %d", deviceID, w.Code)
		}
		var resp struct {
			Frames []struct {
				Wire string `json:"wire"`
			} `json:"frames"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &resp); err != nil {
			t.Fatal(err)
		}
		var out []rawFrame
		for _, f := range resp.Frames {
			var env fap.Envelope
			if err := json.Unmarshal([]byte(f.Wire), &env); err != nil {
				t.Fatal(err)
			}
			d := map[string]any{}
			_ = json.Unmarshal(env.D, &d)
			out = append(out, rawFrame{t: env.T, id: env.ID, seq: env.Seq, d: d})
		}
		return out
	}
	check("GET /app/replay", httpFrames("phone"), httpFrames("watch"))
}

// The setting outlives the socket and a restart of the hub (a new hub over the
// same frame store).
func TestDeviceDisplay_SurvivesDisconnectAndRestart(t *testing.T) {
	r := newDisplayRig(t, true)
	c := r.attach("phone")
	r.put(t, c, "preview", "full")
	r.b.detachIf(c)

	h2 := newTestHub()
	h2.frames = r.h.frames
	got, ok := h2.display.get(h2.frames, "phone")
	if !ok || got.ToolCalls != "preview" || got.Thinking != "full" {
		t.Fatalf("after restart: %+v (reported %v), want preview/full", got, ok)
	}
	tool, think := h2.display.audiences(h2.frames)
	if tool.ModeFor("phone") != "preview" || think.ModeFor("phone") != "full" {
		t.Fatalf("after restart the next turn's audience = %+v / %+v", tool, think)
	}
}

// The app ignores display.show_tool_calls and display.show_thinking at every
// config layer (global, global-platform, agent, agent-platform; ruling Q5):
// set to full everywhere, a device that never reported still gets nothing.
// The conn is wired by the production setupAgent, which is where the config
// reached the app before #3478.
func TestDeviceDisplay_ConfigKeyFullEverywhereChangesNothing(t *testing.T) {
	full := config.ToolCallFull
	thinkOn := config.ShowThinkingTrue
	disp := config.DisplayConfig{ShowToolCalls: &full, ShowThinking: &thinkOn}
	cfg := &config.Config{Display: disp, Platforms: []config.PlatformConfig{{ID: "app", Display: disp}}}
	ac := config.AgentConfig{ID: "ag", Display: disp, Platforms: []config.PlatformConfig{{ID: "app", Display: disp}}}
	resolved := config.Resolve(cfg, ac)
	if resolved.PlatformDisplay("app").ShowToolCalls != "full" {
		t.Fatalf("test config does not resolve to full for the app: %q", resolved.PlatformDisplay("app").ShowToolCalls)
	}

	h := newTestHub()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.deps.Ctx = ctx
	conn := h.setupAgent(platform.AgentConnectionParams{
		AgentID:      "ag",
		Handler:      &agent.Agent{},
		AgentConfig:  ac,
		Resolved:     resolved,
		ResolvedLive: config.NewLiveValue(resolved),
	})
	if conn == nil {
		t.Fatal("setupAgent returned nil")
	}
	conn.agentRef = nil // a bare agent has no session state for the sink's meta closures
	b := h.ensureBinding(nil, "ag", "conv-1")
	c := contentClient(h, "phone")
	b.attach(c)
	r := &displayRig{h: h, b: b, conn: conn}
	r.turn(t)
	if got := drainRaw(t, c); len(contentFrames(got)) != 0 {
		t.Fatalf("config full reached the app: %v", rawTypes(got))
	}
}

// A per-chat override beats every device's setting, for both kinds; a
// show_thinking of compact or true means full; an override of off silences
// a device on full; clearing it returns the chat to the device settings.
func TestDeviceDisplay_PerChatOverrideWins(t *testing.T) {
	r := newDisplayRig(t, false)
	never := r.attach("never") // never reported
	off := r.attach("off")
	on := r.attach("on")
	r.put(t, off, "off", "off")
	r.put(t, on, "full", "full")

	for _, tc := range []struct {
		tool, think       string
		wantTool, wantThk string // mode every device gets ("" = none)
	}{
		{"preview", "compact", "preview", "full"},
		{"full", "true", "full", "full"},
	} {
		r.tool, r.think = tc.tool, tc.think
		r.turn(t)
		for _, c := range []*wsClient{never, off, on} {
			fs := drainRaw(t, c)
			if len(framesOfType(fs, fap.TypeToolCall)) != 2 || len(framesOfType(fs, fap.TypeThinking)) != 2 {
				t.Fatalf("override %s/%s: device %s frames = %v", tc.tool, tc.think, c.deviceID, rawTypes(fs))
			}
			for _, f := range contentFrames(fs) {
				want := tc.wantTool
				if f.t == fap.TypeThinking {
					want = tc.wantThk
				}
				if f.d["mode"] != want {
					t.Errorf("override %s/%s: device %s %s mode = %v, want %s", tc.tool, tc.think, c.deviceID, f.t, f.d["mode"], want)
				}
			}
		}
	}

	r.tool, r.think = "off", "off"
	r.turn(t)
	if n := len(contentFrames(drainRaw(t, on))); n != 0 {
		t.Fatalf("override off: the full device got %d content frames", n)
	}

	r.tool, r.think = "", ""
	r.turn(t)
	if n := len(contentFrames(drainRaw(t, on))); n != 4 {
		t.Fatalf("override cleared: the full device got %d content frames, want 4", n)
	}
	if n := len(contentFrames(drainRaw(t, off))); n != 0 {
		t.Fatalf("override cleared: the off device got %d content frames", n)
	}
}

// Thinking: one block per run of thinking, in order between the tool calls
// and the text; streamed deltas win over the repeated whole blocks; whole
// blocks alone (a non-streaming backend) are used.
func TestThinking_OrderAndBlocks(t *testing.T) {
	r := newDisplayRig(t, false)
	c := r.attach("phone")
	r.put(t, c, "full", "full")

	r.turn(t)
	fs := drainRaw(t, c)
	var order []string
	for _, f := range fs {
		switch f.t {
		case fap.TypeThinking:
			order = append(order, "thinking:"+str(f.d["text"]))
		case fap.TypeToolCall:
			order = append(order, "tool:"+str(f.d["state"]))
		case fap.TypeTextDelta, fap.TypeTextEnd, fap.TypeMessage:
			if len(order) == 0 || order[len(order)-1] != "text" {
				order = append(order, "text")
			}
		}
	}
	want := []string{"thinking:let me look", "tool:running", "tool:done", "thinking:found it", "text"}
	if strings.Join(order, ",") != strings.Join(want, ",") {
		t.Fatalf("order = %v, want %v", order, want)
	}
	ths := framesOfType(fs, fap.TypeThinking)
	if ths[0].d["thinkingId"] == "" || ths[0].d["thinkingId"] == ths[1].d["thinkingId"] {
		t.Errorf("thinking ids must be set and distinct: %v %v", ths[0].d["thinkingId"], ths[1].d["thinkingId"])
	}

	// Streamed deltas, then the same text again as a whole block after the
	// reply (the direct-API streaming path): one block, not two.
	sink, cleanup := r.conn.NewTurnSink(agent.Envelope{SessionKey: r.b.key()})
	ctx := context.Background()
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "abc"})
	sink.Emit(ctx, turnevent.TextDelta{Delta: "hi"})
	sink.Emit(ctx, turnevent.ThinkingBlock{Text: "abc"})
	cleanup()
	if got := framesOfType(drainRaw(t, c), fap.TypeThinking); len(got) != 1 || got[0].d["text"] != "abc" {
		t.Fatalf("streamed turn thinking = %v, want one block \"abc\"", got)
	}

	// Whole blocks only: consecutive ones are one block; the turn's end
	// sends the last.
	sink, cleanup = r.conn.NewTurnSink(agent.Envelope{SessionKey: r.b.key()})
	sink.Emit(ctx, turnevent.ThinkingBlock{Text: "one"})
	sink.Emit(ctx, turnevent.ThinkingBlock{Text: "two"})
	sink.Emit(ctx, turnevent.ToolCall{ID: "x", Name: "exec", Args: json.RawMessage(`{}`)})
	sink.Emit(ctx, turnevent.ThinkingBlock{Text: "three"})
	cleanup()
	got := framesOfType(drainRaw(t, c), fap.TypeThinking)
	if len(got) != 2 || got[0].d["text"] != "one\n\ntwo" || got[1].d["text"] != "three" {
		t.Fatalf("block-only thinking = %v, want [\"one\\n\\ntwo\" \"three\"]", got)
	}
}

// Thinking text is redacted like tool-call args (the agent's secrets and the
// generic credential patterns) and bounded on a rune boundary, with the cut
// and the uncut size reported.
func TestThinking_RedactedAndBounded(t *testing.T) {
	r := newDisplayRig(t, false)
	c := r.attach("phone")
	r.put(t, c, "off", "full")
	r.conn.redact = func(s string) string { return strings.ReplaceAll(s, "hunter2hunter2", "[REDACTED]") }
	gh := "ghp_" + strings.Repeat("A", 36)

	sink, cleanup := r.conn.NewTurnSink(agent.Envelope{SessionKey: r.b.key()})
	ctx := context.Background()
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: "the key is hunter2hunter2 and " + gh})
	sink.Emit(ctx, turnevent.TextDelta{Delta: "ok"})
	// "€" (3 bytes) straddles the bound.
	long := strings.Repeat("a", thinkingTextMax-1) + strings.Repeat("€", 4)
	sink.Emit(ctx, turnevent.ThinkingDelta{Delta: long})
	cleanup()

	got := framesOfType(drainRaw(t, c), fap.TypeThinking)
	if len(got) != 2 {
		t.Fatalf("thinking frames = %d, want 2", len(got))
	}
	text := str(got[0].d["text"])
	if strings.Contains(text, "hunter2hunter2") || strings.Contains(text, gh) || !strings.Contains(text, "[REDACTED]") {
		t.Errorf("not redacted: %q", text)
	}
	cut := str(got[1].d["text"])
	if len(cut) > thinkingTextMax || !utf8.ValidString(cut) || cut != strings.Repeat("a", thinkingTextMax-1) {
		t.Errorf("cut text: %d bytes, valid %v", len(cut), utf8.ValidString(cut))
	}
	if got[1].d["textTruncated"] != true || got[1].d["textBytes"] != float64(len(long)) {
		t.Errorf("truncation fields = %v / %v, want true / %d", got[1].d["textTruncated"], got[1].d["textBytes"], len(long))
	}
	if _, ok := got[0].d["textTruncated"]; ok {
		t.Errorf("uncut block marked truncated: %v", got[0].d)
	}
}

// A live call's tool calls follow the device settings at the call's start,
// and a per-chat override.
func TestDeviceDisplay_LiveCallByDeviceSetting(t *testing.T) {
	r := newDisplayRig(t, false)
	off, full := r.attach("phone"), r.attach("desk")
	if liveCallToolEvents(r.conn, r.b) != nil {
		t.Fatal("live call shows tool events with no device on")
	}
	r.put(t, off, "off", "off")
	r.put(t, full, "preview", "off")
	emit := liveCallToolEvents(r.conn, r.b)
	if emit == nil {
		t.Fatal("no live-call tool events with a device on preview")
	}
	r.put(t, off, "full", "full") // after the call started: not this call
	emit(turnevent.ToolCall{ID: "w1", Name: "web_search", Args: json.RawMessage(`{"q":"x"}`)})
	emit(turnevent.ToolResult{ID: "w1", Name: "web_search", Output: "y"})
	fullF, offF := drainRaw(t, full), drainRaw(t, off)
	tc := framesOfType(fullF, fap.TypeToolCall)
	if len(tc) != 2 || tc[0].d["mode"] != "preview" {
		t.Fatalf("desk live-call frames = %v", fullF)
	}
	if n := len(contentFrames(offF)); n != 0 || len(framesOfType(offF, fap.TypeConversationAck)) != 2 {
		t.Fatalf("phone (off at call start) frames = %v", rawTypes(offF))
	}
}

// A client built before #3478 sends no display.put and has no "thinking"
// feature: it is off for both unless a per-chat override applies, and even
// then a thinking frame reaches it as a same-seq conversation.ack, a type it
// already drops.
func TestDeviceDisplay_OldClient(t *testing.T) {
	r := newDisplayRig(t, false)
	old := fakeClientFor(r.h)
	old.deviceID = "old"
	old.features = featureSet([]string{featureToolCalls}) // a #999-era build at most
	r.b.attach(old)
	r.turn(t)
	if fs := drainRaw(t, old); len(contentFrames(fs)) != 0 {
		t.Fatalf("old client, no override: %v", rawTypes(fs))
	}
	r.tool, r.think = "full", "true"
	r.turn(t)
	fs := drainRaw(t, old)
	if n := len(framesOfType(fs, fap.TypeThinking)); n != 0 {
		t.Fatalf("old client got %d thinking frames", n)
	}
	if n := len(framesOfType(fs, fap.TypeToolCall)); n != 2 {
		t.Fatalf("old client with toolCalls under an override: %d tool.call frames, want 2", n)
	}
	assertContiguous(t, "old", fs)
}

func TestHubCaps_AdvertisesDeviceDisplay(t *testing.T) {
	h := newTestHub()
	for _, f := range h.caps().Features {
		if f == featureDeviceDisplay {
			return
		}
	}
	t.Fatalf("caps.features = %v, want %q", h.caps().Features, featureDeviceDisplay)
}
