package ccstream

import (
	"bytes"
	"encoding/json"
	"testing"

	"foci/internal/delegator"
)

// #3355: a turn whose model call failed on an API outage, with no reply from a
// real model call, completes with TurnResult.APIUnavailable, so a wake can be
// re-fired instead of lost. The frames are the ones CC 2.1.325 streamed when
// the API was unreachable from the first call (probe 2026-12-13: HTTPS_PROXY
// at a closed port, CLAUDE_CODE_MAX_RETRIES=1), trimmed to the fields foci
// reads.

const probeOutageAssistant = `{"type":"assistant","message":{"id":"11bfc721-7eba-41f0-8568-2a798c262ea2","model":"<synthetic>","role":"assistant","stop_reason":"stop_sequence","type":"message","content":[{"type":"text","text":"API Error: Connection refused — a firewall or proxy may be blocking it (ECONNREFUSED)"}]},"parent_tool_use_id":null,"uuid":"e97dd050-b1f1-4bba-ae73-3b4e0cbefeaa","error":"server_error","is_api_error_message":true,"api_error":"connection_failed"}`

const probeOutageResult = `{"type":"result","subtype":"success","is_error":true,"result":"API Error: Connection refused — a firewall or proxy may be blocking it (ECONNREFUSED)","duration_api_ms":0,"total_cost_usd":0,"usage":{"input_tokens":0,"output_tokens":0},"modelUsage":{},"terminal_reason":"api_error","api_error":"connection_failed","api_error_status":null,"num_turns":1}`

// runOutageTurn opens a turn on a fresh backend, feeds it the given frames
// (assistant frames before the result) and returns the completed result.
func runOutageTurn(t *testing.T, assistants []string, result string) *delegator.TurnResult {
	t.Helper()
	var buf bytes.Buffer
	b := &Backend{writer: NewWriter(nopWriteCloser{&buf})}
	b.typingFunc = func(bool) {}
	var completed []*delegator.TurnResult
	applyHandler(b, &testHandler{
		OnTurnComplete: func(r *delegator.TurnResult) { completed = append(completed, r) },
	})
	stateEvent(b, "running")
	for _, raw := range assistants {
		var m AssistantMessage
		if err := json.Unmarshal([]byte(raw), &m); err != nil {
			t.Fatalf("unmarshal assistant: %v", err)
		}
		b.OnAssistant(&m)
	}
	var r ResultMessage
	if err := json.Unmarshal([]byte(result), &r); err != nil {
		t.Fatalf("unmarshal result: %v", err)
	}
	b.OnResult(&r)
	stateEvent(b, "idle")
	if len(completed) != 1 {
		t.Fatalf("OnTurnComplete fired %d times, want 1", len(completed))
	}
	return completed[0]
}

func TestAPIUnavailable_OutageTurnIsMarked(t *testing.T) {
	t.Parallel()
	got := runOutageTurn(t, []string{probeOutageAssistant}, probeOutageResult)
	if !got.APIUnavailable {
		t.Fatal("APIUnavailable = false for a turn that only failed on a connection error, want true")
	}
}

func TestAPIUnavailable_RealReplyFirstIsNotMarked(t *testing.T) {
	t.Parallel()
	real := `{"type":"assistant","message":{"id":"msg_1","model":"claude-haiku-4-5-20251001","role":"assistant","type":"message","content":[{"type":"text","text":"working on it"}],"usage":{"input_tokens":10,"output_tokens":3}},"parent_tool_use_id":null}`
	got := runOutageTurn(t, []string{real, probeOutageAssistant}, probeOutageResult)
	if got.APIUnavailable {
		t.Fatal("APIUnavailable = true for a turn that had a real model reply, want false")
	}
}

func TestAPIUnavailable_Classification(t *testing.T) {
	t.Parallel()
	status := func(n int) *int { return &n }
	for _, tc := range []struct {
		name string
		msg  ResultMessage
		want bool
	}{
		{"connection failed", ResultMessage{TerminalReason: "api_error", APIError: "connection_failed"}, true},
		{"stream idle timeout", ResultMessage{TerminalReason: "api_error", APIError: "stream_idle_timeout"}, true},
		{"computer slept", ResultMessage{TerminalReason: "api_error", APIError: "computer_slept"}, true},
		{"overloaded 529", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(529)}, true},
		{"server 500", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(500)}, true},
		{"timeout 408", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(408)}, true},
		{"bad request 400", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(400)}, false},
		{"auth 401", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(401)}, false},
		{"rate limit 429", ResultMessage{TerminalReason: "api_error", APIErrorStatus: status(429)}, false},
		{"api error with no kind", ResultMessage{TerminalReason: "api_error"}, false},
		{"connection kind, other end", ResultMessage{TerminalReason: "completed", APIError: "connection_failed"}, false},
		{"success", ResultMessage{Subtype: "success"}, false},
	} {
		if got := resultAPIOutage(&tc.msg); got != tc.want {
			t.Errorf("%s: resultAPIOutage = %v, want %v", tc.name, got, tc.want)
		}
	}
	if resultAPIOutage(nil) {
		t.Error("resultAPIOutage(nil) = true, want false")
	}
}
