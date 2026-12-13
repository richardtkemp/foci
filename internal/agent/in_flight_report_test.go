package agent

import (
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/tools"
)

// TestInFlightWork_ListsEveryKind proves the in-flight report (#3331) lists
// a registered turn with its trigger, a session counted in flight with no
// turn detail (an adopted autonomous run), a live backend's turn the agent
// does not count, its subagents and background commands, and the spawns a
// session of the agent owns — and nothing of another agent's spawns.
func TestInFlightWork_ListsEveryKind(t *testing.T) {
	t.Parallel()
	ago := func(d time.Duration) time.Time { return time.Now().Add(-d) }
	a := runningAgent("a/main",
		[]delegator.RunningSubagent{
			{ID: "t1", Description: "review the parser", Kind: delegator.SubagentKindAgent, Started: ago(3 * time.Minute)},
			{ID: "t2", Command: "make test", Kind: delegator.SubagentKindCommand, Started: ago(time.Minute)},
		},
		tools.RunningSpawn{ID: "spawn-1", Name: "bug-hunt", Mode: "character", Started: ago(2 * time.Minute)},
	)
	a.AgentID = "a"
	// Another agent's spawn in the same (global-style) tracker is not ours.
	a.Spawns.Add("b/main", tools.RunningSpawn{ID: "spawn-2", Name: "theirs"}, func() {})
	// A backend turn on a second live session that the agent does not count.
	a.DelegatedManager.backends["a/c2"] = &managedBackend{
		be: &mockBackendDM{running: true, turnInFlight: true}, sessionKey: "a/c2",
	}

	id := a.registerTurn(&TurnDetail{SessionKey: "a/main", Trigger: "user", ToolName: "Bash", StartTime: ago(time.Minute)})
	defer a.unregisterTurn(id)
	a.SetTurnInFlightForTest("a/main", true)
	a.SetTurnInFlightForTest("a/b9", true) // adopted autonomous run: no TurnDetail

	got := map[string]InFlightItem{}
	for _, it := range a.InFlightWork() {
		if it.Agent != "a" {
			t.Errorf("item %+v: agent = %q, want a", it, it.Agent)
		}
		key := it.Session + "|" + it.Kind
		if _, dup := got[key]; dup {
			t.Errorf("duplicate item %s", key)
		}
		got[key] = it
	}
	want := map[string]string{
		"a/main|turn":       "user tool=Bash",
		"a/b9|turn":         "autonomous",
		"a/c2|turn":         "backend",
		"a/main|subagent":   "review the parser",
		"a/main|bg_command": "make test",
		"a/main|spawn":      "bug-hunt (character)",
	}
	for k, detail := range want {
		it, ok := got[k]
		if !ok {
			t.Errorf("missing %s; got %v", k, got)
			continue
		}
		if it.Detail != detail {
			t.Errorf("%s detail = %q, want %q", k, it.Detail, detail)
		}
	}
	if tr := got["a/main|turn"].Trigger; tr != "user" {
		t.Errorf("a/main turn trigger = %q, want user (the CLI keys the keepalive rule on it)", tr)
	}
	if tr := got["a/b9|turn"].Trigger; tr != "" {
		t.Errorf("autonomous run trigger = %q, want empty", tr)
	}
	if len(got) != len(want) {
		t.Errorf("got %d items %v, want %d", len(got), got, len(want))
	}
}

// TestInFlightWork_IdleIsEmpty proves an agent with nothing running reports
// nothing — the deploy gate's "go" — including a live backend that is idle.
func TestInFlightWork_IdleIsEmpty(t *testing.T) {
	t.Parallel()
	a := runningAgent("a/main", nil)
	a.AgentID = "a"
	if got := a.InFlightWork(); len(got) != 0 {
		t.Fatalf("InFlightWork() = %+v, want none", got)
	}
	var nilAgent *Agent
	if got := nilAgent.InFlightWork(); got != nil {
		t.Fatalf("nil agent InFlightWork() = %+v, want nil", got)
	}
}
