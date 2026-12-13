package agent

import (
	"context"
	"testing"
	"time"

	"foci/internal/turnevent"
)

// #3355: a turn whose model call failed on an API outage reports so on the
// TurnOutcome its caller put on the context, while HandleMessage still
// returns nil (the turn ended; it did not fail in foci). Runs a real
// claude-code backend over a stub binary that streams the frames CC 2.1.325
// streamed with the API unreachable (probe 2026-12-13).

const stubOutageTurn = stubInit +
	"while read -r line; do case \"$line\" in *'\"type\":\"user\"'*)\n" +
	`echo '{"type":"system","subtype":"session_state_changed","state":"running"}'` + "\n" +
	`echo '{"type":"system","subtype":"api_retry","attempt":1,"max_retries":1,"retry_delay_ms":512,"error_status":null,"error":"unknown"}'` + "\n" +
	`echo '{"type":"assistant","message":{"id":"11bfc721","model":"<synthetic>","role":"assistant","type":"message","content":[{"type":"text","text":"API Error: Connection refused (ECONNREFUSED)"}]},"parent_tool_use_id":null,"error":"server_error","is_api_error_message":true,"api_error":"connection_failed"}'` + "\n" +
	`echo '{"type":"result","subtype":"success","is_error":true,"result":"API Error: Connection refused (ECONNREFUSED)","usage":{"input_tokens":0,"output_tokens":0},"modelUsage":{},"terminal_reason":"api_error","api_error":"connection_failed","api_error_status":null,"num_turns":1}'` + "\n" +
	`echo '{"type":"system","subtype":"session_state_changed","state":"idle"}'` + "\n" +
	";; esac; done\n"

const stubGoodTurn = stubInit +
	"while read -r line; do case \"$line\" in *'\"type\":\"user\"'*)\n" +
	`echo '{"type":"system","subtype":"session_state_changed","state":"running"}'` + "\n" +
	`echo '{"type":"assistant","message":{"id":"msg_1","model":"stub-model","role":"assistant","type":"message","content":[{"type":"text","text":"hi"}],"usage":{"input_tokens":5,"output_tokens":1}},"parent_tool_use_id":null}'` + "\n" +
	`echo '{"type":"result","subtype":"success","is_error":false,"result":"hi","usage":{"input_tokens":5,"output_tokens":1},"modelUsage":{},"terminal_reason":"completed","num_turns":1}'` + "\n" +
	`echo '{"type":"system","subtype":"session_state_changed","state":"idle"}'` + "\n" +
	";; esac; done\n"

func runOutcomeTurn(t *testing.T, body string) (*TurnOutcome, error) {
	t.Helper()
	a, _ := interruptedTurnAgent(t, body)
	o := &TurnOutcome{}
	ctx := WithTurnOutcome(turnevent.WithSink(context.Background(), turnevent.NewBufferSink()), o)
	done := make(chan error, 1)
	go func() { done <- a.HandleMessage(ctx, "test/s", []string{"hello"}, nil) }()
	select {
	case err := <-done:
		return o, err
	case <-time.After(30 * time.Second):
		t.Fatal("the turn never ended")
		return nil, nil
	}
}

func TestTurnOutcome_APIOutageTurnIsAPIUnavailable(t *testing.T) {
	o, err := runOutcomeTurn(t, stubOutageTurn)
	if err != nil {
		t.Fatalf("HandleMessage error = %v, want nil", err)
	}
	if !o.APIUnavailable() {
		t.Fatal("TurnOutcome.APIUnavailable = false after a turn that only failed on an API outage, want true")
	}
}

func TestTurnOutcome_GoodTurnIsNotAPIUnavailable(t *testing.T) {
	o, err := runOutcomeTurn(t, stubGoodTurn)
	if err != nil {
		t.Fatalf("HandleMessage error = %v, want nil", err)
	}
	if o.APIUnavailable() {
		t.Fatal("TurnOutcome.APIUnavailable = true after a turn with a real reply, want false")
	}
}
