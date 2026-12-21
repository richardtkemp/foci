package main

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/memory"
)

// TestCheckPromptText: the approval request names every command the
// approval covers, why the check exists, why the user is asked, and the
// pinned script hash, and says it does not expire.
func TestCheckPromptText(t *testing.T) {
	c := memory.Check{ID: 4, Title: "deploy live", Why: "PR #77", Commands: []string{"curl -sf https://x/health"},
		Script: "/w/check.sh", ScriptHash: "deadbeef", Timeout: 5 * time.Minute,
		DueAt: time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC), ApprovalWhy: "/w/check.sh: no auto-approve rule"}
	got := checkPromptText(c)
	for _, want := range []string{"#4", "deploy live", "curl -sf https://x/health", "/w/check.sh", "deadbeef", "PR #77", "no auto-approve rule", "does not expire", "default chat"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
}

// TestCheckToolWithoutEngine: an agent with no engine (no shell-job runner)
// refuses with an error, never a result text (#2841).
func TestCheckToolWithoutEngine(t *testing.T) {
	tool := checkTool(&toolDeps{agLazy: func() *agent.Agent { return &agent.Agent{} }})
	_, err := tool.Call(context.Background(), json.RawMessage(`{"action":"list"}`))
	if err == nil || !strings.Contains(err.Error(), "not available") {
		t.Fatalf("err = %v", err)
	}
}
