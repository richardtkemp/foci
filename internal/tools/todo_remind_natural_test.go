// Tests for #3392 (polaris #27): foci_todo and foci_remind accept the
// invocations callers reach for first. Dick's rulings, 2026-12-16:
//   - 'done' is an alias of complete;
//   - edit/update --status X runs the existing verb for X
//     (complete/drop/reopen/start), never sets the field directly;
//   - foci_remind --at aliases --when, --message aliases --text;
//   - --when accepts YYYY-MM-DDTHH:MM and 'YYYY-MM-DD HH:MM' as local time.
package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"
	"time"

	"foci/internal/memory"
	"foci/internal/timeutil"
)

// shellParams runs one command against body and returns the params object of
// its single foci-call request.
func shellParams(t *testing.T, body, cmd string) map[string]any {
	t.Helper()
	req := todoShellSingleCall(t, body, cmd)
	var env struct {
		Params map[string]any `json:"params"`
	}
	if err := json.Unmarshal([]byte(req), &env); err != nil {
		t.Fatalf("%s: bad request %q: %v", cmd, req, err)
	}
	return env.Params
}

func TestTodoShellNaturalInvocations(t *testing.T) {
	t.Parallel()
	body := todoIDShellBody(t)
	for _, c := range []struct {
		cmd  string
		want map[string]any
	}{
		// 'done' was "unknown action 'done'".
		{`foci_todo done 15 --note shipped`, map[string]any{"action": "complete", "id": 15.0, "reason": "shipped"}},
		{`foci_todo done --ids 1,2 --reason r`, map[string]any{"action": "complete", "ids": []any{1.0, 2.0}, "reason": "r"}},
		// 'update --status' was "flag --status is not valid for 'foci_todo edit'".
		{`foci_todo update --id 53 --status done --reason r`, map[string]any{"action": "edit", "id": 53.0, "status": "done", "reason": "r"}},
		// With --status, --note is the close reason (as on complete), not body text.
		{`foci_todo edit 5 --status dropped --note stale`, map[string]any{"action": "edit", "id": 5.0, "status": "dropped", "reason": "stale"}},
		{`foci_todo edit 5 --status started`, map[string]any{"action": "edit", "id": 5.0, "status": "started"}},
		// Without --status, --note keeps appending to the body.
		{`foci_todo edit 5 --note more`, map[string]any{"action": "edit", "id": 5.0, "text": "more", "append": true}},
	} {
		if got := shellParams(t, body, c.cmd); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s:\n got %v\nwant %v", c.cmd, got, c.want)
		}
	}
}

func TestTodoShellEditReasonNeedsStatus(t *testing.T) {
	t.Parallel()
	body := todoIDShellBody(t)
	calls, rc, out := runCountingShellFunc(t, body, `foci_todo edit 5 --reason x`, 0)
	if rc != 1 || calls != 0 || !strings.Contains(out, "--reason is a close reason and needs --status") {
		t.Errorf("rc=%d calls=%d out=%s; want a refusal before any call", rc, calls, out)
	}
}

func TestTodoShellHelpListsDoneAndEditStatus(t *testing.T) {
	t.Parallel()
	body := todoIDShellBody(t)
	_, _, out := runCountingShellFunc(t, body, `foci_todo complete --help; foci_todo update --help`, 0)
	for _, want := range []string{"alias: done", "--status done|dropped|open|started"} {
		if !strings.Contains(out, want) {
			t.Errorf("help should contain %q\nout=%s", want, out)
		}
	}
}

func TestTodoEditStatusRunsVerb(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "a", nil)
	id, _ := store.Add("a", "body", "low", "")

	// A close without a reason is refused like complete, and the edit
	// fields given with it are not half-applied.
	if _, err := executeTodoTool(tool, map[string]any{"action": "update", "id": id, "status": "done", "priority": "high"}); err == nil || !strings.Contains(err.Error(), "reason is required") {
		t.Fatalf("err = %v, want the close-reason refusal", err)
	}
	if it, _ := store.Get("a", id); it.Status != "open" || it.Priority != "low" {
		t.Fatalf("after refusal: status=%s priority=%s, want open/low", it.Status, it.Priority)
	}

	// Edit fields and the status both apply.
	if _, err := executeTodoTool(tool, map[string]any{"action": "edit", "id": id, "status": "done", "reason": "shipped", "priority": "high"}); err != nil {
		t.Fatal(err)
	}
	it, _ := store.Get("a", id)
	if it.Status != "done" || it.CloseReason != "shipped" || it.CompletedAt == nil || it.Priority != "high" {
		t.Fatalf("got status=%s reason=%q completed=%v priority=%s", it.Status, it.CloseReason, it.CompletedAt, it.Priority)
	}

	// open = reopen: clears the close fields; a reason is appended, not lost.
	if _, err := executeTodoTool(tool, map[string]any{"action": "edit", "id": id, "status": "open", "reason": "regressed"}); err != nil {
		t.Fatal(err)
	}
	it, _ = store.Get("a", id)
	if it.Status != "open" || it.CloseReason != "" || it.CompletedAt != nil || !strings.HasSuffix(it.Text, "regressed") {
		t.Fatalf("got status=%s reason=%q completed=%v text=%q", it.Status, it.CloseReason, it.CompletedAt, it.Text)
	}

	if _, err := executeTodoTool(tool, map[string]any{"action": "edit", "id": id, "status": "started"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = store.Get("a", id); it.Status != "started" {
		t.Fatalf("status=%s, want started", it.Status)
	}

	// A list-only filter value is not a status to move to.
	for _, bad := range []string{"active", "all", "closed"} {
		if _, err := executeTodoTool(tool, map[string]any{"action": "edit", "id": id, "status": bad, "reason": "x"}); err == nil {
			t.Errorf("status %q: want an error", bad)
		}
	}

	// The 'done' action alias reaches complete on the Go surface too.
	if _, err := executeTodoTool(tool, map[string]any{"action": "done", "id": id, "reason": "ok"}); err != nil {
		t.Fatal(err)
	}
	if it, _ = store.Get("a", id); it.Status != "done" {
		t.Fatalf("status=%s, want done", it.Status)
	}
}

func TestRemindShellAtMessageAliases(t *testing.T) {
	t.Parallel()
	requireBashJq(t)
	body := generateShellFunc(NewRemindTool(nil, "a", nil, nil))
	got := shellParams(t, body, `foci_remind --wake --at 2h --message hello`)
	want := map[string]any{"wake": true, "when": "2h", "text": "hello"}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got %v want %v", got, want)
	}
	_, _, out := runCountingShellFunc(t, body, `foci_remind --help`, 0)
	for _, w := range []string{"--when|--at", "--text|--message", "2026-02-26 09:00"} {
		if !strings.Contains(out, w) {
			t.Errorf("help should contain %q\nout=%s", w, out)
		}
	}
}

func TestRemindLocalDateTime(t *testing.T) {
	t.Parallel()
	due := timeutil.Now().Add(2 * time.Hour).Truncate(time.Minute)
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02 15:04", "2006-01-02T15:04:05"} {
		when := due.Format(layout)
		got, ok := memory.ParseLocalDateTime(when)
		if !ok || !got.Equal(due) {
			t.Errorf("ParseLocalDateTime(%q) = %v, %v; want %v", when, got, ok, due)
		}

		var gotDur time.Duration
		tool := testRemindToolWithWake(t, func(_ int64, d time.Duration, _, _ string) error { gotDur = d; return nil })
		params, _ := json.Marshal(map[string]any{"text": "x", "when": when, "wake": true})
		if _, err := tool.Execute(context.Background(), params); err != nil {
			t.Fatalf("wake %q: %v", when, err)
		}
		if d := time.Until(due); gotDur < d-time.Minute || gotDur > d+time.Minute {
			t.Errorf("wake %q: delay %v, want ~%v", when, gotDur, d)
		}

		// The passive path stores the same instant (the store's resolveWhen
		// used to file an unparsed when as due now).
		ptool, rs := testRemindToolWithCancel(t, nil)
		params, _ = json.Marshal(map[string]any{"text": "x", "when": when})
		if _, err := ptool.Execute(context.Background(), params); err != nil {
			t.Fatalf("passive %q: %v", when, err)
		}
		if d, _ := rs.Due("a"); len(d) != 0 {
			t.Errorf("passive %q: due now, want due in 2h", when)
		}
	}
	for _, bad := range []string{"2026-02-26 9am", "2026-02-26T09:00Z"} {
		if _, ok := memory.ParseLocalDateTime(bad); ok {
			t.Errorf("ParseLocalDateTime(%q) accepted, want refused", bad)
		}
	}
}
