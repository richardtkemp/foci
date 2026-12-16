package app

// GET /app/call (#3465): the live voice call socket. These tests run the real
// handler and the real call (internal/livecall) against a fake realtime
// server built from Fish's documented protocol (livecall/realtimefake), and
// pin the wire contract in docs/LIVE-CALL.md.

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"foci/internal/config"
	"foci/internal/fap"
	"foci/internal/livecall"
	"foci/internal/livecall/realtimefake"
	"foci/internal/platform"
	"foci/internal/turnevent"
)

const (
	callKey   = "fish-test-key"
	callModel = "realtime-1-mini"
)

// callTestHub is a hub with one paired device and agent "clutch", whose live
// calls dial fake. available false = calls not configured.
func callTestHub(t *testing.T, fake *realtimefake.Server, available bool) (*Hub, string, chan livecall.Request) {
	t.Helper()
	h := newTestHub()
	h.deps = platform.ProviderDeps{Config: &config.Config{}, Ctx: context.Background()}
	reqs := make(chan livecall.Request, 4)
	host := &livecall.Host{
		Available: func() bool { return available },
		Prepare: func(req livecall.Request) (livecall.Setup, error) {
			reqs <- req
			return livecall.Setup{
				Dial: func(ctx context.Context, sess livecall.SessionConfig) (livecall.Realtime, error) {
					return livecall.Dialer{Endpoint: fake.URL(), Model: callModel, APIKey: callKey}.Dial(ctx, sess)
				},
				InputRate:      req.InputRate,
				OutputRate:     livecall.OutputRate,
				Transcript:     req.Transcript,
				SilenceTimeout: time.Hour,
				AnnounceRetry:  time.Second,
				TranscriptHold: time.Second,
			}, nil
		},
	}
	h.agents["clutch"] = &appConn{hub: h, agentID: "clutch", liveCall: host}
	h.agentOrder = append(h.agentOrder, "clutch")
	d := h.devices.pair("phone-1", "Phone")
	return h, d.Token, reqs
}

// dialCall dials /app/call as the app does.
func dialCall(t *testing.T, h *Hub, tok, query string) (*websocket.Conn, *http.Response, error) {
	t.Helper()
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })
	mux := http.NewServeMux()
	mux.HandleFunc("/app/call", LiveCallHandler())
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	hdr := http.Header{}
	hdr.Set("Authorization", "Bearer "+tok)
	return websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(srv.URL, "http")+"/app/call?"+query, hdr)
}

// nextControl reads app-bound messages until a control of type typ, skipping
// audio and other controls; it returns the audio frames it skipped too.
func nextControl(t *testing.T, ws *websocket.Conn, typ string) (livecall.Control, [][]byte) {
	t.Helper()
	var audio [][]byte
	_ = ws.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		mt, data, err := ws.ReadMessage()
		if err != nil {
			t.Fatalf("read (waiting for %s): %v", typ, err)
		}
		if mt == websocket.BinaryMessage {
			audio = append(audio, data)
			continue
		}
		var c livecall.Control
		if err := json.Unmarshal(data, &c); err != nil {
			t.Fatalf("decode %s: %v", data, err)
		}
		if c.Type == typ {
			return c, audio
		}
	}
}

// TestLiveCallRefusals proves the refusals come before the upgrade as plain
// statuses: no call support (404), a bad rate (400), a missing conversation
// (400).
func TestLiveCallRefusals(t *testing.T) {
	fake := realtimefake.New(callKey, callModel)
	defer fake.Close()
	h, tok, _ := callTestHub(t, fake, false)
	for _, c := range []struct {
		query string
		want  int
	}{
		{"agentId=clutch&conversationId=c1", http.StatusNotFound},
		{"agentId=nobody&conversationId=c1", http.StatusNotFound},
		{"agentId=clutch", http.StatusBadRequest},
	} {
		_, resp, err := dialCall(t, h, tok, c.query)
		if err == nil || resp == nil || resp.StatusCode != c.want {
			t.Errorf("%s: resp %v err %v, want HTTP %d", c.query, resp, err, c.want)
		}
	}
	h2, tok2, _ := callTestHub(t, fake, true)
	if _, resp, err := dialCall(t, h2, tok2, "agentId=clutch&conversationId=c1&rate=4000"); err == nil || resp.StatusCode != http.StatusBadRequest {
		t.Errorf("rate 4000: resp %v err %v, want 400", resp, err)
	}
	if hasFeature(h.caps().Features, featureLiveCall) {
		t.Error("hello offers liveCall with no agent able to take a call")
	}
	if !hasFeature(h2.caps().Features, featureLiveCall) {
		t.Error("hello does not offer liveCall")
	}
}

// TestLiveCallEndToEnd proves one call through the socket: ready with the
// call id and rates; mic audio reaches the service; the agent's audio comes
// back as binary frames; a barge-in arrives as interrupt; a caller line is
// written into the conversation as a message frame carrying the call id; a
// second call in the same chat is refused while the first is live; and
// hangup ends the call and the service's conversation.
func TestLiveCallEndToEnd(t *testing.T) {
	fake := realtimefake.New(callKey, callModel)
	defer fake.Close()
	h, tok, reqs := callTestHub(t, fake, true)
	ws, _, err := dialCall(t, h, tok, "agentId=clutch&conversationId=conv-1&rate=16000")
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer func() { _ = ws.Close() }()
	srvConn := fake.Next(10 * time.Second)
	if srvConn == nil {
		t.Fatal("no realtime conversation")
	}
	ready, _ := nextControl(t, ws, livecall.CtlReady)
	req := <-reqs
	if ready.CallID == "" || ready.CallID != req.CallID || ready.InputRate != 16000 || ready.OutputRate != livecall.OutputRate {
		t.Fatalf("ready = %+v (request call id %q)", ready, req.CallID)
	}
	if req.SessionKey == "" {
		t.Error("the host was given no session key")
	}

	// A second call in the same chat is refused while this one is live.
	if _, resp, err := dialCall(t, h, tok, "agentId=clutch&conversationId=conv-1"); err == nil || resp.StatusCode != http.StatusConflict {
		t.Errorf("second call: resp %v err %v, want 409", resp, err)
	}

	if err := ws.WriteMessage(websocket.BinaryMessage, []byte{1, 2}); err != nil {
		t.Fatal(err)
	}
	if m := srvConn.Expect("input_audio_buffer.append", 10*time.Second); m == nil || m["audio"] != "AQI=" {
		t.Fatalf("mic audio at the service = %v", m)
	}
	_ = srvConn.Send(realtimefake.Event("response.created"))
	_ = srvConn.Send(realtimefake.Audio([]byte{7, 7, 7}))
	_ = srvConn.Send(realtimefake.Event("input_audio_buffer.speech_started"))
	_, audio := nextControl(t, ws, livecall.CtlInterrupt)
	if len(audio) != 1 || len(audio[0]) != 3 {
		t.Errorf("agent audio before the interrupt = %v", audio)
	}
	_ = srvConn.Send(realtimefake.Event("input_audio_buffer.speech_stopped"))
	_ = srvConn.Send(realtimefake.Event("conversation.item.input_audio_transcription.completed", "transcript", "hello there"))
	if c, _ := nextControl(t, ws, livecall.CtlCaption); c.Text != "hello there" || c.Role != livecall.RoleUser {
		t.Errorf("caption = %+v", c)
	}
	if !transcriptFrame(h, "conv-1", "user", "hello there", ready.CallID) {
		t.Error("the caller line is not in the conversation as a message with the call id")
	}
	// The voice agent's line is an agent message of the chat.
	_ = srvConn.Send(realtimefake.Event("response.output_audio_transcript.done", "transcript", "hi Dick"))
	if c, _ := nextControl(t, ws, livecall.CtlCaption); c.Text != "hi Dick" {
		t.Errorf("caption = %+v", c)
	}
	if !transcriptFrame(h, "conv-1", "agent", "hi Dick", ready.CallID) {
		t.Error("the agent line is not in the conversation as an agent message with the call id")
	}

	if err := ws.WriteMessage(websocket.TextMessage, []byte(`{"type":"hangup"}`)); err != nil {
		t.Fatal(err)
	}
	if c, _ := nextControl(t, ws, livecall.CtlClosed); c.Reason != livecall.EndHangup {
		t.Errorf("closed = %+v", c)
	}
	select {
	case <-srvConn.Closed():
	case <-time.After(10 * time.Second):
		t.Fatal("the realtime conversation stayed open after hangup: billing continues")
	}
	// The chat is free for the next call once the first has ended.
	deadline := time.Now().Add(10 * time.Second)
	for !h.liveCalls.claim("conv-1") {
		if time.Now().After(deadline) {
			t.Fatal("the chat stayed claimed after the call ended")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// transcriptFrame reports whether convID's binding has sent a message frame
// with role, text and callID.
func transcriptFrame(h *Hub, convID, role, text, callID string) bool {
	h.mu.RLock()
	b := h.convs[convID]
	h.mu.RUnlock()
	if b == nil {
		return false
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, f := range b.buffer {
		var env fap.Envelope
		if json.Unmarshal([]byte(f.wire), &env) != nil || env.T != fap.TypeMessage {
			continue
		}
		var m fap.ServerMessage
		if json.Unmarshal(env.D, &m) == nil && m.Role == role && m.Text == text && m.CallID == callID {
			return true
		}
	}
	return false
}

// TestLiveCallToolEvents (#3476 R3) proves a call's tool events become the
// chat's tool.call frames exactly as a turn's do, under the same gate: none
// with show_tool_calls off, a start and its paired completion with it on.
func TestLiveCallToolEvents(t *testing.T) {
	configured, override := "off", ""
	h, b, c, conn := toolTurnConn(t, capableClient, &configured, &override)
	if liveCallToolEvents(conn, b) != nil {
		t.Fatal("tool events shown with show_tool_calls off")
	}
	configured = "preview"
	reportDevice(h, testDevice, configured, "")
	emit := liveCallToolEvents(conn, b)
	if emit == nil {
		t.Fatal("no tool events with show_tool_calls preview")
	}
	emit(turnevent.ToolCall{ID: "w1", Name: livecall.ToolWebSearch, Args: json.RawMessage(`{"query":"weather"}`)})
	emit(turnevent.ToolResult{ID: "w1", Name: livecall.ToolWebSearch, Output: "sunny"})
	tc := toolCallFrames(drainRaw(t, c))
	if len(tc) != 2 {
		t.Fatalf("tool.call frames = %d, want 2", len(tc))
	}
	start, done := tc[0], tc[1]
	if start.d["state"] != fap.ToolCallRunning || start.d["name"] != livecall.ToolWebSearch || start.d["args"] != `{"query":"weather"}` || start.d["mode"] != "preview" {
		t.Errorf("start = %v", start.d)
	}
	if done.d["state"] != fap.ToolCallDone || done.d["result"] != "sunny" || done.d["toolCallId"] != start.d["toolCallId"] {
		t.Errorf("done = %v (start id %v)", done.d, start.d["toolCallId"])
	}
}
