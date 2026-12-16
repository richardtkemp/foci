package livecall

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"foci/internal/livecall/realtimefake"
	"foci/internal/turnevent"
)

// TestAgentHangUpAfterGoodbye (#3476 H1) proves the voice model's hang_up
// ends the call only once the response that called it is complete: the
// goodbye audio that follows the call still reaches the app, then the app
// gets closed with reason agent, and the run ends with that reason.
func TestAgentHangUpAfterGoodbye(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	h := start(t, srv, baseSetup(srv))
	h.send(t, realtimefake.Event("response.created"))
	h.send(t, realtimefake.Audio([]byte{1, 1}))
	h.send(t, realtimefake.FunctionCall("bye", ToolHangUp, `{}`))
	h.send(t, realtimefake.Audio([]byte{2, 2, 2})) // the rest of the goodbye
	select {
	case r := <-h.ended:
		t.Fatalf("the call ended (%q) before its goodbye response was done", r)
	case <-time.After(200 * time.Millisecond):
	}
	h.send(t, realtimefake.ResponseDone("completed", 1, 1))
	if c := h.caller.expect(t, CtlClosed); c.Reason != EndAgent {
		t.Fatalf("closed reason = %q, want %q", c.Reason, EndAgent)
	}
	select {
	case r := <-h.ended:
		if r != EndAgent {
			t.Fatalf("end = %q", r)
		}
	case <-time.After(wait):
		t.Fatal("the call did not end after the goodbye")
	}
	h.caller.mu.Lock()
	got := h.caller.audio
	h.caller.mu.Unlock()
	if len(got) != 2 || len(got[1]) != 3 {
		t.Fatalf("app audio = %v, want both goodbye frames", got)
	}
	if s := <-h.finished; s.Reason != EndAgent {
		t.Fatalf("summary reason = %q", s.Reason)
	}
}

// TestAgentHangUpCancelledByCaller (#3476 H1) proves the caller speaking
// before the goodbye is done keeps the call: the hang_up is answered "Not
// hung up" and the end of that response does not end the call.
func TestAgentHangUpCancelledByCaller(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	h := start(t, srv, baseSetup(srv))
	h.send(t, realtimefake.Event("response.created"))
	h.send(t, realtimefake.FunctionCall("bye", ToolHangUp, `{}`))
	h.send(t, realtimefake.Event("input_audio_buffer.speech_started"))
	out := item(h.expectClient(t, "conversation.item.create"))
	if out["call_id"] != "bye" || !strings.HasPrefix(out["output"].(string), "Not hung up") {
		t.Fatalf("hang_up answer = %v", out)
	}
	h.send(t, realtimefake.ResponseDone("completed", 1, 1))
	select {
	case r := <-h.ended:
		t.Fatalf("the call ended (%q) although the caller spoke", r)
	case <-time.After(300 * time.Millisecond):
	}
	h.call.Hangup()
	if r := <-h.ended; r != EndHangup {
		t.Fatalf("end = %q", r)
	}
}

// TestAgentHangUpWhenIdle (#3476 H1) proves a hang_up outside a response
// (nothing left to play) ends the call at once.
func TestAgentHangUpWhenIdle(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	h := start(t, srv, baseSetup(srv))
	h.send(t, realtimefake.FunctionCall("bye", ToolHangUp, `{}`))
	select {
	case r := <-h.ended:
		if r != EndAgent {
			t.Fatalf("end = %q", r)
		}
	case <-time.After(wait):
		t.Fatal("an idle hang_up did not end the call")
	}
}

// TestToolEvents (#3476 R3) proves every tool call the voice model makes is
// reported as a turnevent.ToolCall followed by its ToolResult with the same
// id: a host tool's output, a refusal as an error, and the hang_up that ends
// the call.
func TestToolEvents(t *testing.T) {
	srv := realtimefake.New(testKey, testModel)
	defer srv.Close()
	setup := baseSetup(srv)
	setup.Tools = map[string]ToolFunc{ToolWebSearch: func(context.Context, json.RawMessage) (string, error) { return "results", nil }}
	events := make(chan turnevent.Event, 16)
	setup.ToolEvent = func(ev turnevent.Event) { events <- ev }
	h := start(t, srv, setup)
	next := func() turnevent.Event {
		t.Helper()
		select {
		case ev := <-events:
			return ev
		case <-time.After(wait):
			t.Fatal("no tool event")
			return nil
		}
	}
	h.send(t, realtimefake.FunctionCall("w1", ToolWebSearch, `{"query":"weather"}`))
	if c, ok := next().(turnevent.ToolCall); !ok || c.ID != "w1" || c.Name != ToolWebSearch || string(c.Args) != `{"query":"weather"}` {
		t.Fatalf("first event = %#v", c)
	}
	if r, ok := next().(turnevent.ToolResult); !ok || r.ID != "w1" || r.Output != "results" || r.IsError {
		t.Fatalf("second event = %#v", r)
	}
	h.send(t, realtimefake.FunctionCall("x1", "nope", `{}`))
	if c, ok := next().(turnevent.ToolCall); !ok || c.ID != "x1" {
		t.Fatalf("refused call event = %#v", c)
	}
	if r, ok := next().(turnevent.ToolResult); !ok || r.ID != "x1" || !r.IsError || !strings.HasPrefix(r.Output, "Refused:") {
		t.Fatalf("refusal result = %#v", r)
	}
	h.send(t, realtimefake.FunctionCall("bye", ToolHangUp, `{}`))
	if c, ok := next().(turnevent.ToolCall); !ok || c.Name != ToolHangUp {
		t.Fatalf("hang_up call event = %#v", c)
	}
	if r, ok := next().(turnevent.ToolResult); !ok || r.ID != "bye" || r.IsError {
		t.Fatalf("hang_up result = %#v", r)
	}
	if r := <-h.ended; r != EndAgent {
		t.Fatalf("end = %q", r)
	}
}
