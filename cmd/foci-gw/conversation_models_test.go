package main

import (
	"path/filepath"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/delegator"
	"foci/internal/delegator/accounting"
	"foci/internal/modelinfo"
	"foci/internal/session"
)

// TestBackfillConversationModels (#3508 requirement 2) wires the real index,
// the real ledger and the real Claude Code Spec: a resumable chat of the agent
// gets the model of its last call, one the ledger has nothing for gets a
// record without a model, and a backend that keeps no records gets none. It
// uses the live ledger (a package global), so it does not run in parallel.
func TestBackfillConversationModels(t *testing.T) {
	idx, err := session.NewSessionIndex(filepath.Join(t.TempDir(), "state.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	for _, sk := range []string{"bob/c1", "bob/c2", "ann/c1"} {
		if err := idx.SetSessionMetadata(sk, session.MetaKeyCCResumeID, "r-"+sk); err != nil {
			t.Fatal(err)
		}
	}
	manager := func(agentID, backend string) *agent.DelegatedManager {
		spec, ok := delegator.SpecFor(backend)
		if !ok {
			t.Fatalf("no backend %q", backend)
		}
		return &agent.DelegatedManager{SessionIndex: idx, AgentID: agentID, Spec: spec}
	}
	record := func(sk string) string {
		t.Helper()
		v, err := idx.GetSessionMetadata(sk, session.MetaKeyConversationModel)
		if err != nil {
			t.Fatal(err)
		}
		return v
	}

	accounting.SetLive(nil)
	backfillConversationModels(manager("bob", "claude-code"))
	if got := record("bob/c1"); got != "" {
		t.Errorf("recorded %s with no ledger to read", got)
	}

	ledger, _, err := accounting.Open(filepath.Join(t.TempDir(), "api.db"), accounting.Options{})
	if err != nil {
		t.Fatal(err)
	}
	accounting.SetLive(ledger)
	t.Cleanup(func() { accounting.SetLive(nil); _ = ledger.Close() })
	now := time.Now()
	for _, agentID := range []string{"bob", "ann"} {
		sk := agentID + "/c1"
		if _, err := ledger.RecordCall(accounting.Turn{TurnID: sk + "@1", Session: sk, AgentID: agentID, Backend: accounting.BackendCCStream, Source: accounting.SourceUser, StartedAt: now},
			accounting.Call{Key: "k-" + agentID, Backend: accounting.BackendCCStream, Provider: "anthropic", Model: "claude-opus-5-5", Session: sk, AgentID: agentID, TurnID: sk + "@1",
				Kind: accounting.KindCall, Finality: accounting.FinalityCompleted, ClassMethod: accounting.ClassMethodObserved, BilledAt: now,
				Tokens: modelinfo.Tokens{modelinfo.ClassInput: 5}}, nil); err != nil {
			t.Fatal(err)
		}
	}
	backfillConversationModels(manager("bob", "claude-code"))
	backfillConversationModels(manager("ann", "codex"))
	for sk, want := range map[string]string{"bob/c1": `{"model":"claude-opus-5-5"}`, "bob/c2": `{}`, "ann/c1": ""} {
		if got := record(sk); got != want {
			t.Errorf("%s: recorded %q, want %q", sk, got, want)
		}
	}
}
