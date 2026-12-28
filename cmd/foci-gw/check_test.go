package main

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/checks"
	"foci/internal/config"
	"foci/internal/memory"
	"foci/internal/platform"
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
	got := checkPromptText(item, false)
	for _, want := range []string{"todo #4", "deploy live", "curl -sf https://x/health", "/w/check.sh", "deadbeef", "PR #77", "no auto-approve rule", "does not expire", "24 h"} {
		if !strings.Contains(got, want) {
			t.Errorf("prompt lacks %q:\n%s", want, got)
		}
	}
	item.Check.Session = "a/c1"
	dialog := checkPromptText(item, true)
	if !strings.Contains(dialog, "Session: a/c1") || !strings.Contains(dialog, "does not expire") || strings.Contains(dialog, "24 h") {
		t.Errorf("dialog text must name the session and no repeat:\n%s", dialog)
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

// TestCheckPrompterAsk: a check's approval request is the app-wide dialog and
// posts to no chat; with no app device it is posted to the chat.
func TestCheckPrompterAsk(t *testing.T) {
	item := memory.TodoItem{ID: 7, Text: "*x*", Check: &memory.TodoCheck{Commands: []string{"true"}, Session: "a/c1"}}
	var choose func(string)
	conn := &promptConn{}
	p := checkPrompter{ctx: t.Context(), d: backendPromptDeps{agentID: "a", connMgr: oneConnMgr{conn: conn}},
		appPresent: func(_, _, _, _, _ string, noWait bool, _ []platform.ButtonChoice, onChoice func(string)) bool {
			if !noWait {
				t.Error("a check keeps the 3 s wait")
			}
			choose = onChoice
			return true
		}}
	answers := make(chan bool, 1)
	shownIn, _, err := p.Ask(item, "a/c1", func(ok bool) { answers <- ok })
	if err != nil || shownIn != checks.InAppDialog || len(conn.texts) != 0 {
		t.Fatalf("shown in %q, err %v, chat messages %d; want the dialog only", shownIn, err, len(conn.texts))
	}
	for _, c := range []struct {
		data string
		want bool
	}{{checkApproveData, true}, {checkDenyData, false}} {
		choose(c.data)
		if got := <-answers; got != c.want {
			t.Errorf("choice %q answered %t", c.data, got)
		}
	}
	p.appPresent = noAppDevice
	shownIn, msgID, err := p.Ask(item, "a/c1", func(bool) {})
	if err != nil || shownIn != "a/c1" || msgID == "" || len(conn.texts) != 1 {
		t.Fatalf("fallback: shown in %q, msg %q, err %v, chat messages %d", shownIn, msgID, err, len(conn.texts))
	}
	p.Withdraw(item.ID, "gone")
}
