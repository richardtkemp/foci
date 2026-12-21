package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/memory"
	"foci/internal/tools"
)

// TestCheckPromptText: the approval request names the todo, every command
// the approval covers, the todo's text, why the user is asked and the
// pinned script hash, and says it does not expire.
func TestCheckPromptText(t *testing.T) {
	item := memory.TodoItem{ID: 4, Text: "*deploy live*\n\nPR #77 shipped the health route",
		Check: &memory.TodoCheck{State: memory.CheckStateApproval, Commands: []string{"curl -sf https://x/health"},
			Script: "/w/check.sh", ScriptHash: "deadbeef", Timeout: 5 * time.Minute,
			DueAt: time.Date(2030, 1, 1, 9, 0, 0, 0, time.UTC), ApprovalWhy: "/w/check.sh: no auto-approve rule"}}
	got := checkPromptText(item)
	for _, want := range []string{"todo #4", "deploy live", "curl -sf https://x/health", "/w/check.sh", "deadbeef", "PR #77", "no auto-approve rule", "does not expire", "default chat"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
}

// TestCheckPromptIDPerAgent: todo ids are per agent, so two agents' todo #1
// checks must not share an interactive-message id.
func TestCheckPromptIDPerAgent(t *testing.T) {
	if checkPromptID("a", 1) == checkPromptID("b", 1) {
		t.Fatalf("prompt ids collide across agents: %q", checkPromptID("a", 1))
	}
}

// TestTodoCheckWithoutEngine: on an agent with no check engine (no
// shell-job runner) a todo add with a check is refused with an error, never
// a result text (#2841), and no todo is left behind; a plain add still works.
func TestTodoCheckWithoutEngine(t *testing.T) {
	ts, err := memory.NewTodoStore(filepath.Join(t.TempDir(), "todo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
	tool := todoTool(&toolDeps{p: setupParams{todoStore: ts, acfg: config.AgentConfig{ID: "a"}}, agLazy: func() *agent.Agent { return &agent.Agent{} }})
	ctx := tools.WithSessionKey(context.Background(), "a/c1")
	_, err = tool.Call(ctx, json.RawMessage(`{"action":"add","title":"x","check":"true","check_due":"1h"}`))
	if err == nil || !strings.Contains(err.Error(), "cannot carry checks") {
		t.Fatalf("err = %v", err)
	}
	if items, _ := ts.List("a", "", nil, "", "", false, 0); len(items) != 0 {
		t.Fatalf("a refused check left %d todo(s)", len(items))
	}
	if _, err := tool.Call(ctx, json.RawMessage(`{"action":"add","title":"plain"}`)); err != nil {
		t.Fatalf("plain add: %v", err)
	}
}
