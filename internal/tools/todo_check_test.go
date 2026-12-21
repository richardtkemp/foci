package tools

// Tests for #3505: a todo's scheduled check, set through foci_todo.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/memory"
)

// fakeTodoChecks records the calls foci_todo makes to the check engine and
// stores what Set is given, as the engine would.
type fakeTodoChecks struct {
	mu      sync.Mutex
	store   *memory.TodoStore
	sets    []fakeSet
	cancels []int64
	setErr  error
}

type fakeSet struct {
	session string
	id      int64
	spec    TodoCheckSpec
}

func (f *fakeTodoChecks) Set(session string, id int64, spec TodoCheckSpec) (memory.TodoCheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.sets = append(f.sets, fakeSet{session, id, spec})
	if f.setErr != nil {
		return memory.TodoCheck{}, f.setErr
	}
	c := memory.TodoCheck{State: memory.CheckStateScheduled, DueAt: spec.Due, Commands: spec.Commands, Timeout: 10 * time.Minute, Session: session}
	return c, f.store.SetCheck("a", id, c)
}

func (f *fakeTodoChecks) Cancel(id int64) (memory.TodoCheck, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.cancels = append(f.cancels, id)
	return memory.TodoCheck{}, f.store.ClearCheck("a", id)
}

func checkToolHarness(t *testing.T) (*Tool, *memory.TodoStore, *fakeTodoChecks, context.Context) {
	t.Helper()
	store := newTestTodoStore(t)
	f := &fakeTodoChecks{store: store}
	tool := NewTodoTool(store, "a", func() TodoChecks { return f })
	return tool, store, f, WithSessionKey(context.Background(), "a/c1")
}

func callTodo(t *testing.T, tool *Tool, ctx context.Context, params string) (string, error) {
	t.Helper()
	res, err := tool.Call(ctx, json.RawMessage(params))
	return res.Text, err
}

// TestTodoAddWithCheck: add with check fields stores the todo, hands the
// engine the commands (one per line), the due time and the caller's session,
// and the result says the todo is hidden until the check runs.
func TestTodoAddWithCheck(t *testing.T) {
	tool, store, f, ctx := checkToolHarness(t)
	before := time.Now()
	out, err := callTodo(t, tool, ctx, `{"action":"add","title":"deploy live","text":"PR #12","check":"curl -sf a\n\n  curl -sf b  ","check_due":"2h"}`)
	if err != nil {
		t.Fatal(err)
	}
	if len(f.sets) != 1 {
		t.Fatalf("Set calls: %+v", f.sets)
	}
	s := f.sets[0]
	if s.session != "a/c1" || s.id != 1 || !s.spec.CommandsSet || strings.Join(s.spec.Commands, "|") != "curl -sf a|curl -sf b" {
		t.Fatalf("Set got %+v", s)
	}
	if d := s.spec.Due.Sub(before); d < 2*time.Hour-time.Minute || d > 2*time.Hour+time.Minute {
		t.Fatalf("due %s is not ~2h from now", s.spec.Due)
	}
	for _, want := range []string{"Added #1", "Check on #1 armed", "hidden from your open list", "list --status checking"} {
		if !strings.Contains(out, want) {
			t.Errorf("result lacks %q:\n%s", want, out)
		}
	}
	item, _ := store.Get("a", 1)
	if !strings.Contains(item.Text, "deploy live") || !strings.Contains(item.Text, "PR #12") {
		t.Fatalf("todo text %q", item.Text)
	}
}

// TestTodoAddCheckRefusedRemovesTodo: a check the engine refuses leaves no
// todo behind, and the error says nothing was added.
func TestTodoAddCheckRefusedRemovesTodo(t *testing.T) {
	tool, store, f, ctx := checkToolHarness(t)
	f.setErr = errors.New("check NOT set: a rule refuses the command")
	_, err := callTodo(t, tool, ctx, `{"action":"add","title":"x","check":"rm -rf /","check_due":"1h"}`)
	if err == nil || !strings.Contains(err.Error(), "NOT added") {
		t.Fatalf("err = %v", err)
	}
	if items, _ := store.List("a", "", nil, "", "", false, 0); len(items) != 0 {
		t.Fatalf("a refused check left %d todo(s)", len(items))
	}
}

// TestTodoAddCheckNeedsDueAndCommands: a new check without a due time or
// without commands is refused before anything is stored.
func TestTodoAddCheckNeedsDueAndCommands(t *testing.T) {
	tool, store, f, ctx := checkToolHarness(t)
	for _, params := range []string{
		`{"action":"add","title":"x","check":"true"}`,
		`{"action":"add","title":"x","check_due":"1h"}`,
		`{"action":"add","title":"x","check":"true","check_due":"1h","check_cancel":true}`,
		`{"action":"add","title":"x","check":"true","check_due":"yesterday-ish"}`,
	} {
		if _, err := callTodo(t, tool, ctx, params); err == nil {
			t.Errorf("%s: accepted", params)
		}
	}
	if len(f.sets) != 0 {
		t.Fatalf("Set called: %+v", f.sets)
	}
	if items, _ := store.List("a", "", nil, "", "", false, 0); len(items) != 0 {
		t.Fatalf("refused adds left %d todo(s)", len(items))
	}
}

// TestTodoEditCheck: edit with a due time alone hands the engine only the
// due time (the rest is kept); a text change in the same call is applied
// as a normal edit; check_cancel removes the check.
func TestTodoEditCheck(t *testing.T) {
	tool, _, f, ctx := checkToolHarness(t)
	if _, err := callTodo(t, tool, ctx, `{"action":"add","title":"x","check":"true","check_due":"1h"}`); err != nil {
		t.Fatal(err)
	}
	out, err := callTodo(t, tool, ctx, `{"action":"edit","id":1,"priority":"high","check_due":"3h"}`)
	if err != nil {
		t.Fatal(err)
	}
	s := f.sets[1]
	if s.spec.CommandsSet || s.spec.ScriptSet || s.spec.Due.IsZero() {
		t.Fatalf("a due-only edit sent %+v", s.spec)
	}
	if !strings.Contains(out, "priority: medium → high") || !strings.Contains(out, "Check on #1 armed") {
		t.Fatalf("edit result:\n%s", out)
	}
	if out, err = callTodo(t, tool, ctx, `{"action":"edit","id":1,"check_cancel":true}`); err != nil || !strings.Contains(out, "check removed") {
		t.Fatalf("cancel: %v\n%s", err, out)
	}
	if len(f.cancels) != 1 || f.cancels[0] != 1 {
		t.Fatalf("Cancel calls %v", f.cancels)
	}
	for _, params := range []string{
		`{"action":"edit","ids":[1,2],"check_due":"1h"}`,
		`{"action":"edit","id":1,"check_cancel":true,"check_due":"1h"}`,
		`{"action":"edit","id":1,"status":"done","reason":"x","check_due":"1h"}`,
		`{"action":"complete","id":1,"reason":"x","check_due":"1h"}`,
	} {
		if _, err := callTodo(t, tool, ctx, params); err == nil {
			t.Errorf("%s: accepted", params)
		}
	}
}

// TestTodoCheckListingAndBadges: a todo with a pending check is out of the
// default list, in --status checking, and get, list-all and JSONL show its
// check.
func TestTodoCheckListingAndBadges(t *testing.T) {
	tool, store, _, ctx := checkToolHarness(t)
	if _, err := callTodo(t, tool, ctx, `{"action":"add","title":"plain"}`); err != nil {
		t.Fatal(err)
	}
	if _, err := callTodo(t, tool, ctx, `{"action":"add","title":"checked","check":"probe-cmd","check_due":"1h"}`); err != nil {
		t.Fatal(err)
	}
	out, err := callTodo(t, tool, ctx, `{"action":"list"}`)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out, "plain") || strings.Contains(out, "checked") {
		t.Fatalf("default list must hide the checked todo:\n%s", out)
	}
	out, _ = callTodo(t, tool, ctx, `{"action":"list","status":"checking"}`)
	if !strings.Contains(out, "checked") || strings.Contains(out, "plain") || !strings.Contains(out, "🩺 check due") {
		t.Fatalf("checking list:\n%s", out)
	}
	out, _ = callTodo(t, tool, ctx, `{"action":"list","status":"all"}`)
	if !strings.Contains(out, "checked") || !strings.Contains(out, "🩺 check due") {
		t.Fatalf("all list must show the checked todo with its badge:\n%s", out)
	}
	out, _ = callTodo(t, tool, ctx, `{"action":"get","id":2}`)
	for _, want := range []string{"🩺 check due", "probe-cmd", "owning session: a/c1"} {
		if !strings.Contains(out, want) {
			t.Errorf("get lacks %q:\n%s", want, out)
		}
	}
	item, _ := store.Get("a", 2)
	rec := todoJSONRecordFor(*item, 0)
	if rec.Check == nil || rec.Check.State != memory.CheckStateScheduled || rec.Check.Commands[0] != "probe-cmd" || rec.Check.DueAt == "" {
		t.Fatalf("JSON check: %+v", rec.Check)
	}
	if n, _ := store.CountList("a", "active", nil, ""); n != 1 {
		t.Fatalf("active count %d, want 1", n)
	}
}

// TestTodoShellCheckPayloads pins what the foci_todo wrapper sends for the
// check flags: multi-line --check, an empty --check-script (remove it), and
// --check-cancel; the check flags are refused on actions that take none.
func TestTodoShellCheckPayloads(t *testing.T) {
	t.Parallel()
	body := todoIDShellBody(t)
	req := todoShellSingleCall(t, body, `foci_todo add "deploy live" --check "$(printf 'curl -sf a\ncurl -sf b')" --check-due 2h --check-timeout 90s`)
	for _, want := range []string{`"text":"deploy live"`, `"check":"curl -sf a\ncurl -sf b"`, `"check_due":"2h"`, `"check_timeout":"90s"`} {
		if !strings.Contains(req, want) {
			t.Errorf("add payload lacks %s: %s", want, req)
		}
	}
	req = todoShellSingleCall(t, body, `foci_todo edit 4 --check-script "" --check-due 1d`)
	for _, want := range []string{`"id":4`, `"check_script":""`, `"check_due":"1d"`} {
		if !strings.Contains(req, want) {
			t.Errorf("edit payload lacks %s: %s", want, req)
		}
	}
	if strings.Contains(req, `"check":`) {
		t.Errorf("an absent --check was sent: %s", req)
	}
	req = todoShellSingleCall(t, body, `foci_todo edit 4 --check-cancel`)
	if !strings.Contains(req, `"check_cancel":true`) {
		t.Errorf("cancel payload: %s", req)
	}
	req = todoShellSingleCall(t, body, `foci_todo list --status checking`)
	if !strings.Contains(req, `"status":"checking"`) {
		t.Errorf("list payload: %s", req)
	}
	calls, rc, out := runCountingShellFunc(t, body, `foci_todo complete 4 --check-due 1h`, 0)
	if rc == 0 || calls != 0 || !strings.Contains(out, "not valid for 'foci_todo complete'") {
		t.Errorf("complete --check-due: rc=%d calls=%d\n%s", rc, calls, out)
	}
}
