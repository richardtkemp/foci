package agent

import (
	"context"
	"testing"
	"time"

	"foci/internal/delegator"
)

// TestDelegatedTransport_BackendNoticeReachesTurnState (#3352): the notice a
// delegated backend names on its result (Claude Code's synthesised "API
// Error" text) becomes the turn's FinalNotice, which TurnComplete carries as
// Notice; FinalText keeps the whole text for buffering callers.
func TestDelegatedTransport_BackendNoticeReachesTurnState(t *testing.T) {
	t.Parallel()
	const notice = "API Error: Can't reach the API server — check your internet or DNS (ENOTFOUND)"
	be := &mockBackendDT{
		sessionFile: "/tmp/test-session.jsonl",
		sendToPaneFn: func(_ context.Context, _ string, handler *mockHandler) (*delegator.TurnResult, error) {
			if handler != nil && handler.OnTurnComplete != nil {
				handler.OnTurnComplete(&delegator.TurnResult{Text: "Checking.\n\n" + notice, Notice: notice})
			}
			return nil, nil
		},
	}
	a := &Agent{Model: "test-model", DelegatedManager: newMockDelegatedManager(t, be)}
	tr := &DelegatedTransport{sharedTurnOps{agent: a}}
	ts := NewTurnState(context.Background(), "test/s", []string{"hello"}, nil)
	ts.Prompt = "hello"
	ts.StartedAt = time.Now()

	if err := tr.RunInference(ts); err != nil {
		t.Fatalf("RunInference: %v", err)
	}
	select {
	case <-ts.CompletionChan:
	case <-time.After(2 * time.Second):
		t.Fatal("CompletionChan was not closed")
	}
	if ts.FinalText != "Checking.\n\n"+notice || ts.FinalNotice != notice {
		t.Errorf("FinalText=%q FinalNotice=%q, want the whole text and the notice", ts.FinalText, ts.FinalNotice)
	}
}
