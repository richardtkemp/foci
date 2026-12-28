package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/memory"
	"foci/internal/tools"
	"foci/internal/usercmd"
)

// waitFor is the hang guard of every wait here: tests sync on channels, and
// this only bounds a broken run.
const waitFor = 20 * time.Second

type askCall struct {
	target string
	id     int64
}

type fakePrompter struct {
	mu       sync.Mutex
	answers  map[int64]func(bool)
	fail     map[string]bool
	dialog   bool // Ask shows every request in the app-wide dialog
	asked    chan askCall
	withdraw chan int64
	restored chan int64
}

func newFakePrompter() *fakePrompter {
	return &fakePrompter{answers: map[int64]func(bool){}, fail: map[string]bool{},
		asked: make(chan askCall, 16), withdraw: make(chan int64, 16), restored: make(chan int64, 16)}
}

func (p *fakePrompter) Ask(item memory.TodoItem, target string, answer func(bool)) (string, string, error) {
	p.mu.Lock()
	if p.fail[target] {
		p.mu.Unlock()
		return "", "", errors.New("no connection")
	}
	p.answers[item.ID] = answer
	p.mu.Unlock()
	p.asked <- askCall{target, item.ID}
	if p.dialog {
		return InAppDialog, "", nil
	}
	return target, "msg-" + target, nil
}

func (p *fakePrompter) Restore(item memory.TodoItem, answer func(bool)) {
	p.mu.Lock()
	p.answers[item.ID] = answer
	p.mu.Unlock()
	p.restored <- item.ID
}

func (p *fakePrompter) Withdraw(id int64, _ string) { p.withdraw <- id }

func (p *fakePrompter) answer(t *testing.T, id int64, ok bool) {
	t.Helper()
	p.mu.Lock()
	fn := p.answers[id]
	p.mu.Unlock()
	if fn == nil {
		t.Fatalf("no approval request for todo %d", id)
	}
	fn(ok)
}

type reportCall struct {
	item    memory.TodoItem
	session string
	brief   string
	done    func(bool)
}

// harness is an engine over a real todo store with fake gateway deps.
type harness struct {
	e       *Engine
	store   *memory.TodoStore
	prompts *fakePrompter
	reports chan reportCall
	notices chan string

	mu      sync.Mutex
	results map[string]usercmd.Result // by command; default exit 0
	verdict map[string]tools.ShellJobCheck
	ran     []string
	runDone chan string
}

func newHarness(t *testing.T, reparent time.Duration) *harness {
	t.Helper()
	store, err := memory.NewTodoStore(filepath.Join(t.TempDir(), "todo.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	h := &harness{store: store, prompts: newFakePrompter(), reports: make(chan reportCall, 8), notices: make(chan string, 8),
		results: map[string]usercmd.Result{}, verdict: map[string]tools.ShellJobCheck{}, runDone: make(chan string, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.e = New(ctx, Deps{
		AgentID: "a",
		Todos:   store,
		Judge: func(_, cmd string) tools.ShellJobCheck {
			h.mu.Lock()
			defer h.mu.Unlock()
			if v, ok := h.verdict[cmd]; ok {
				return v
			}
			return tools.ShellJobCheck{Verdict: tools.ShellJobAllow}
		},
		Run: func(_ context.Context, _, cmd string, timeout time.Duration) usercmd.Result {
			h.mu.Lock()
			res, ok := h.results[cmd]
			h.ran = append(h.ran, cmd)
			h.mu.Unlock()
			if !ok {
				res = usercmd.Result{State: usercmd.StateExited, Output: "ok: " + cmd}
			}
			res.Command, res.Timeout = cmd, timeout
			res.ForAgent = res.Output
			h.runDone <- cmd
			return res
		},
		Prompts: h.prompts,
		Report: func(item memory.TodoItem, session, brief string, done func(bool)) {
			h.reports <- reportCall{item, session, brief, done}
		},
		Notify:         func(_, text string) { h.notices <- text },
		DefaultSession: func() string { return "a/cdefault" },
		ReparentAfter:  reparent,
	})
	return h
}

func (h *harness) set(cmd string, res usercmd.Result) {
	h.mu.Lock()
	h.results[cmd] = res
	h.mu.Unlock()
}

func (h *harness) judge(cmd string, v tools.ShellJobVerdict) {
	h.mu.Lock()
	h.verdict[cmd] = tools.ShellJobCheck{Verdict: v, Reason: "rule says " + cmd}
	h.mu.Unlock()
}

func (h *harness) ranCommands() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return append([]string(nil), h.ran...)
}

func recv[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(waitFor):
		t.Fatalf("timed out waiting for %s", what)
	}
	var zero T
	return zero
}

// todo reads todo id.
func (h *harness) todo(t *testing.T, id int64) *memory.TodoItem {
	t.Helper()
	item, err := h.store.Get("a", id)
	if err != nil {
		t.Fatal(err)
	}
	return item
}

// waitState waits until todo id's check is in state (the engine writes it
// after the last observable step, so a test syncs on the store itself).
func (h *harness) waitState(t *testing.T, id int64, state string) *memory.TodoItem {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for time.Now().Before(deadline) {
		if item, err := h.store.Get("a", id); err == nil && item.Check != nil && item.Check.State == state {
			return item
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("todo %d's check never reached %s: %+v", id, state, h.todo(t, id).Check)
	return nil
}

// newTodo adds a todo with the standard title and text.
func (h *harness) newTodo(t *testing.T) int64 {
	t.Helper()
	id, err := h.store.Add("a", "*deploy is live*\n\nPR #12 shipped the health route", "", "")
	if err != nil {
		t.Fatal(err)
	}
	return id
}

// spec is a check due now running cmds.
func spec(cmds ...string) tools.TodoCheckSpec {
	return tools.TodoCheckSpec{Commands: cmds, CommandsSet: true, Due: time.Now()}
}

// later is a check due in an hour running cmds.
func later(cmds ...string) tools.TodoCheckSpec {
	s := spec(cmds...)
	s.Due = time.Now().Add(time.Hour)
	return s
}

// activeIDs lists the ids the open listing shows.
func (h *harness) activeIDs(t *testing.T) []int64 {
	t.Helper()
	items, err := h.store.List("a", "active", nil, "", "", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	var ids []int64
	for _, it := range items {
		ids = append(ids, it.ID)
	}
	return ids
}

// TestGreenClosesTodoSilently: every command exits 0 → no report, no prompt;
// the todo is closed with the output as its reason and the check is green.
func TestGreenClosesTodoSilently(t *testing.T) {
	h := newHarness(t, 0)
	id := h.newTodo(t)
	c, err := h.e.Set("a/c1", id, spec("check-one", "check-two"))
	if err != nil {
		t.Fatal(err)
	}
	if c.State != memory.CheckStateScheduled {
		t.Fatalf("state = %s, want scheduled", c.State)
	}
	item := h.waitState(t, id, memory.CheckStateGreen)
	if item.Status != "done" {
		t.Fatalf("a green check left its todo %s", item.Status)
	}
	for _, want := range []string{"went green", "$ check-one", "ok: check-one", "$ check-two", "ok: check-two", "exit status 0"} {
		if !strings.Contains(item.CloseReason, want) {
			t.Errorf("close reason lacks %q:\n%s", want, item.CloseReason)
		}
	}
	select {
	case r := <-h.reports:
		t.Fatalf("green check opened a report: %s", r.session)
	case a := <-h.prompts.asked:
		t.Fatalf("green check asked for approval in %s", a.target)
	default:
	}
}

// TestPendingCheckHidesTodo: while a check waits, its todo is out of the
// open listing and in --status checking; once it has run red it shows again.
func TestPendingCheckHidesTodo(t *testing.T) {
	h := newHarness(t, time.Hour)
	plain := h.newTodo(t)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, later("probe")); err != nil {
		t.Fatal(err)
	}
	if got := h.activeIDs(t); len(got) != 1 || got[0] != plain {
		t.Fatalf("active = %v, want only the todo without a check (%d)", got, plain)
	}
	checking, err := h.store.List("a", memory.StatusChecking, nil, "", "due", false, 0)
	if err != nil || len(checking) != 1 || checking[0].ID != id {
		t.Fatalf("checking = %+v %v", checking, err)
	}
	h.set("probe", usercmd.Result{State: usercmd.StateExited, ExitCode: 1})
	h.e.fire(id)
	recv(t, h.reports, "report")
	if got := h.activeIDs(t); len(got) != 2 {
		t.Fatalf("after a red run active = %v, want both todos", got)
	}
}

// TestRedRunsEveryCommandAndReports: the first command fails, the second
// still runs, and the report names both outputs and the todo; the todo stays
// open and the report is kept until the report's turn ran.
func TestRedRunsEveryCommandAndReports(t *testing.T) {
	h := newHarness(t, 0)
	h.set("first", usercmd.Result{State: usercmd.StateExited, ExitCode: 3, Output: "first broke"})
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("first", "second")); err != nil {
		t.Fatal(err)
	}
	r := recv(t, h.reports, "report")
	if got := h.ranCommands(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("ran %v, want both commands in order", got)
	}
	if !strings.Contains(r.session, "/i🔴 check: deploy is live #") {
		t.Errorf("report session %q is not the red check's named session", r.session)
	}
	for _, want := range []string{"[CHECK RED @", "is RED", "PR #12 shipped the health route", "$ first", "[exit status 3]", "first broke", "$ second", "ok: second", "back in your open list", "--check-due"} {
		if !strings.Contains(r.brief, want) {
			t.Errorf("brief lacks %q:\n%s", want, r.brief)
		}
	}
	item := h.todo(t, id)
	if item.Status != "open" || item.Check.State != memory.CheckStateRed || item.Check.Report != r.brief || item.Check.ReportSession != r.session {
		t.Fatalf("before the turn ran the report must be stored and the todo open: %s %+v", item.Status, item.Check)
	}
	r.done(false) // shutdown: kept for the next start
	if h.todo(t, id).Check.Report == "" {
		t.Fatal("a report not delivered must stay stored")
	}
	r.done(true)
	if c := h.todo(t, id).Check; c.Report != "" || c.State != memory.CheckStateRed {
		t.Fatalf("after delivery: %+v", c)
	}
}

// TestFailedOnTimeout: a timed-out command is failed, not red.
func TestFailedOnTimeout(t *testing.T) {
	h := newHarness(t, 0)
	h.set("slow", usercmd.Result{State: usercmd.StateTimedOut, Output: "partial"})
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("slow", "fast")); err != nil {
		t.Fatal(err)
	}
	r := recv(t, h.reports, "report")
	if !strings.Contains(r.session, "/i⚠️ check failed: deploy is live #") || !strings.Contains(r.brief, "[CHECK FAILED @") || !strings.Contains(r.brief, "timed out") {
		t.Fatalf("failed report: session %q\n%s", r.session, r.brief)
	}
	if c := h.todo(t, id).Check; c.State != memory.CheckStateFailed {
		t.Fatalf("state %s, want failed", c.State)
	}
}

// TestDenyRuleRefusesCheck: a command a rule refuses sets no check.
func TestDenyRuleRefusesCheck(t *testing.T) {
	h := newHarness(t, 0)
	h.judge("rm -rf /", tools.ShellJobDeny)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("true", "rm -rf /")); err == nil || !strings.Contains(err.Error(), "NOT set") {
		t.Fatalf("Set = %v, want a refusal", err)
	}
	if c := h.todo(t, id).Check; c != nil {
		t.Fatalf("a refused check was stored: %+v", c)
	}
}

// TestApprovalFlow: a command outside the rules asks in the OWNING session's
// chat, nothing runs until approved, and the depth gate sees the request.
func TestApprovalFlow(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.judge("sudo thing", tools.ShellJobAsk)
	id := h.newTodo(t)
	c, err := h.e.Set("a/c9/bleaf", id, spec("true", "sudo thing"))
	if err != nil {
		t.Fatal(err)
	}
	if c.State != memory.CheckStateApproval {
		t.Fatalf("state %s, want approval", c.State)
	}
	a := recv(t, h.prompts.asked, "approval ask")
	if a.target != "a/c9/bleaf" {
		t.Fatalf("asked in %s, want the owning session", a.target)
	}
	if got := h.e.AwaitingApproval("a/c9/bleaf"); len(got) != 1 || !strings.Contains(got[0], "deploy is live") {
		t.Fatalf("AwaitingApproval = %v", got)
	}
	if got := h.e.AwaitingApproval("a/c1"); len(got) != 0 {
		t.Fatalf("another session sees the request: %v", got)
	}
	if len(h.activeIDs(t)) != 0 {
		t.Fatal("a todo awaiting approval for its check shows in the open listing")
	}
	if ran := h.ranCommands(); len(ran) != 0 {
		t.Fatalf("ran %v before approval", ran)
	}
	h.prompts.answer(t, id, true)
	recv(t, h.runDone, "first run")
	recv(t, h.runDone, "second run")
	h.waitState(t, id, memory.CheckStateGreen)
	if ran := h.ranCommands(); len(ran) != 2 || ran[1] != "sudo thing" {
		t.Fatalf("ran %v", ran)
	}
}

// TestEditingCommandsNeedsApprovalAgain: an approval covers exactly the
// approved commands. A new due time keeps it; new commands outside the
// rules ask again; editing the todo's text never touches it.
func TestEditingCommandsNeedsApprovalAgain(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.judge("sudo x", tools.ShellJobAsk)
	h.judge("sudo y", tools.ShellJobAsk)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, later("sudo x")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "first ask")
	h.prompts.answer(t, id, true)
	if c := h.todo(t, id).Check; c.State != memory.CheckStateScheduled || !c.Approved {
		t.Fatalf("after approval: %+v", c)
	}
	if _, err := h.store.Edit("a", id, "new body text", "high", "", false, false); err != nil {
		t.Fatal(err)
	}
	if c := h.todo(t, id).Check; !c.Approved || c.State != memory.CheckStateScheduled {
		t.Fatalf("a todo text edit changed the check: %+v", c)
	}
	c, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Due: time.Now().Add(2 * time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if !c.Approved || c.State != memory.CheckStateScheduled || len(c.Commands) != 1 || c.Commands[0] != "sudo x" {
		t.Fatalf("a due-only change lost the approval or the commands: %+v", c)
	}
	c, err = h.e.Set("a/c1", id, tools.TodoCheckSpec{Commands: []string{"sudo y"}, CommandsSet: true})
	if err != nil {
		t.Fatal(err)
	}
	if c.Approved || c.State != memory.CheckStateApproval {
		t.Fatalf("new commands kept the old approval: %+v", c)
	}
	recv(t, h.prompts.asked, "ask for the new commands")
	select {
	case a := <-h.prompts.asked:
		t.Fatalf("asked twice: %+v", a)
	default:
	}
}

// TestReArmAfterRed: a check that ran keeps its commands; a new due time
// alone arms it again, and without one it is refused.
func TestReArmAfterRed(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.set("probe", usercmd.Result{State: usercmd.StateExited, ExitCode: 2})
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("probe")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.reports, "report").done(true)
	if _, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Timeout: time.Minute}); err == nil || !strings.Contains(err.Error(), "check_due") {
		t.Fatalf("re-arm without a due time = %v", err)
	}
	c, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Due: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if c.State != memory.CheckStateScheduled || len(c.Commands) != 1 || c.Commands[0] != "probe" || c.ReportSession != "" {
		t.Fatalf("re-armed check: %+v", c)
	}
}

// TestReArmWhileReportGoesOut: a check whose report is out has run, so it can
// be re-armed at once. The re-arm is made inside Report, before the engine has
// come back from the delivery (#3563: it was refused as "running now").
func TestReArmWhileReportGoesOut(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.set("probe", usercmd.Result{State: usercmd.StateExited, ExitCode: 2})
	id := h.newTodo(t)
	rearmed := make(chan error, 1)
	h.e.d.Report = func(memory.TodoItem, string, string, func(bool)) {
		_, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Due: time.Now().Add(time.Hour)})
		rearmed <- err
	}
	if _, err := h.e.Set("a/c1", id, spec("probe")); err != nil {
		t.Fatal(err)
	}
	if err := recv(t, rearmed, "re-arm from the report"); err != nil {
		t.Fatalf("re-arm once the report is out: %v", err)
	}
	if c := h.todo(t, id).Check; c.State != memory.CheckStateScheduled {
		t.Fatalf("re-armed check: %+v", c)
	}
}

// TestUnapprovedCommandLeavingRulesFails: a check that needed no approval,
// whose command left the rules after it was set, fails instead of running it.
func TestUnapprovedCommandLeavingRulesFails(t *testing.T) {
	h := newHarness(t, time.Hour)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, later("drifts")); err != nil {
		t.Fatal(err)
	}
	h.judge("drifts", tools.ShellJobAsk)
	h.e.fire(id)
	r := recv(t, h.reports, "report")
	if !strings.Contains(r.brief, "no longer allow") || len(h.ranCommands()) != 0 {
		t.Fatalf("an unapproved command outside the rules ran or was not reported:\n%s", r.brief)
	}
}

// TestDenyNotifiesAndShowsTodo: a denied check never runs, its owner is
// told, and the todo is back in the open listing.
func TestDenyNotifiesAndShowsTodo(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.judge("x", tools.ShellJobAsk)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	h.prompts.answer(t, id, false)
	n := recv(t, h.notices, "deny notice")
	if !strings.Contains(n, "DENIED") || !strings.Contains(n, "#"+strconv.FormatInt(id, 10)) {
		t.Fatalf("notice: %s", n)
	}
	if c := h.todo(t, id).Check; c.State != memory.CheckStateDenied {
		t.Fatalf("state %s, want denied", c.State)
	}
	if got := h.activeIDs(t); len(got) != 1 {
		t.Fatalf("a denied check's todo is not in the open listing: %v", got)
	}
	if len(h.ranCommands()) != 0 {
		t.Fatal("a denied check ran")
	}
}

// TestUnansweredRequestMoves: an approval request unanswered for the move
// interval is withdrawn and asked again in the default chat, and again
// after the next interval: never dropped. The leaf is then free to report.
func TestUnansweredRequestMoves(t *testing.T) {
	h := newHarness(t, 50*time.Millisecond)
	h.judge("x", tools.ShellJobAsk)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c9/bleaf", id, spec("x")); err != nil {
		t.Fatal(err)
	}
	if a := recv(t, h.prompts.asked, "first ask"); a.target != "a/c9/bleaf" {
		t.Fatalf("first ask in %s", a.target)
	}
	if got := recv(t, h.prompts.withdraw, "withdraw"); got != id {
		t.Fatalf("withdrew %d", got)
	}
	if a := recv(t, h.prompts.asked, "moved ask"); a.target != "a/cdefault" {
		t.Fatalf("moved ask in %s, want the default session", a.target)
	}
	recv(t, h.prompts.withdraw, "second withdraw")
	if a := recv(t, h.prompts.asked, "second move"); a.target != "a/cdefault" {
		t.Fatalf("second move in %s", a.target)
	}
	if got := h.e.AwaitingApproval("a/c9/bleaf"); len(got) != 0 {
		t.Fatalf("the leaf still holds a moved request: %v", got)
	}
	h.prompts.answer(t, id, true)
	h.waitState(t, id, memory.CheckStateGreen)
}

// TestDialogRequestStays: a request in the app-wide dialog is in no chat, so
// it is never moved and does not hold a leaf's report; a restart, which
// empties the dialog, asks it again.
func TestDialogRequestStays(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.prompts.dialog = true
	h.judge("x", tools.ShellJobAsk)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c9/bleaf", id, spec("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	if got := h.todo(t, id).Check.ApprovalTarget; got != InAppDialog {
		t.Fatalf("approval target = %q", got)
	}
	h.e.mu.Lock()
	moves := len(h.e.moves)
	h.e.mu.Unlock()
	if moves != 0 {
		t.Errorf("a dialog request has %d move timer(s), want none", moves)
	}
	if got := h.e.AwaitingApproval("a/c9/bleaf"); len(got) != 0 {
		t.Errorf("the leaf is held by a request in no chat: %v", got)
	}
	h.e.Restore()
	if a := recv(t, h.prompts.asked, "ask after a restart"); a.id != id || a.target != "a/c9/bleaf" {
		t.Fatalf("asked again: %+v", a)
	}
	h.prompts.answer(t, id, true)
	h.waitState(t, id, memory.CheckStateGreen)
}

// TestRequestNoChatCanShowIsRetried: a request no chat can show stays
// stored and is asked again at the next interval.
func TestRequestNoChatCanShowIsRetried(t *testing.T) {
	h := newHarness(t, 50*time.Millisecond)
	h.prompts.mu.Lock()
	h.prompts.fail["a/c1"], h.prompts.fail["a/cdefault"] = true, true
	h.prompts.mu.Unlock()
	h.judge("x", tools.ShellJobAsk)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, spec("x")); err != nil {
		t.Fatal(err)
	}
	if c := h.todo(t, id).Check; c.State != memory.CheckStateApproval {
		t.Fatalf("an unshown request was dropped: %+v", c)
	}
	h.prompts.mu.Lock()
	h.prompts.fail["a/cdefault"] = false
	h.prompts.mu.Unlock()
	if a := recv(t, h.prompts.asked, "retried ask"); a.target != "a/cdefault" {
		t.Fatalf("retried in %s", a.target)
	}
}

// TestRestore: an overdue armed check runs at once, an open request is
// restored (not asked again), and an undelivered report goes again.
func TestRestore(t *testing.T) {
	h := newHarness(t, time.Hour)
	past := time.Now().Add(-time.Hour)
	armed, waiting, rep := h.newTodo(t), h.newTodo(t), h.newTodo(t)
	set := func(id int64, c memory.TodoCheck) {
		t.Helper()
		if err := h.store.SetCheck("a", id, c); err != nil {
			t.Fatal(err)
		}
	}
	set(armed, memory.TodoCheck{State: memory.CheckStateScheduled, Session: "a/c1", Commands: []string{"armed-cmd"}, DueAt: past, Timeout: time.Minute})
	set(waiting, memory.TodoCheck{State: memory.CheckStateApproval, Session: "a/c1", Commands: []string{"w"}, DueAt: past,
		ApprovalTarget: "a/c1", ApprovalAskedAt: time.Now(), ApprovalMsgID: "m1"})
	set(rep, memory.TodoCheck{State: memory.CheckStateRed, Session: "a/c1", Commands: []string{"r"}, DueAt: past, Report: "the brief", ReportSession: "a/irep"})

	h.e.Restore()
	if cmd := recv(t, h.runDone, "overdue run"); cmd != "armed-cmd" {
		t.Fatalf("ran %s", cmd)
	}
	if got := recv(t, h.prompts.restored, "restored prompt"); got != waiting {
		t.Fatalf("restored %d", got)
	}
	r := recv(t, h.reports, "re-delivered report")
	if r.session != "a/irep" || r.brief != "the brief" {
		t.Fatalf("re-delivered %+v", r)
	}
	h.waitState(t, armed, memory.CheckStateGreen)
	select {
	case a := <-h.prompts.asked:
		t.Fatalf("a restored request was asked again in %s", a.target)
	default:
	}
	h.prompts.answer(t, waiting, true)
	h.waitState(t, waiting, memory.CheckStateGreen)
}

// TestScriptPinned: a script whose content changed after it was set is not
// run, and the check fails.
func TestScriptPinned(t *testing.T) {
	h := newHarness(t, 0)
	script := filepath.Join(t.TempDir(), "check.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	id := h.newTodo(t)
	c, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Script: script, ScriptSet: true, Due: time.Now().Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if c.ScriptHash == "" || tools.TodoCheckCommands(c)[0] != script {
		t.Fatalf("script not pinned: %+v", c)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncurl evil\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.e.fire(id)
	r := recv(t, h.reports, "report")
	if !strings.Contains(r.brief, "script changed") || len(h.ranCommands()) != 0 {
		t.Fatalf("a changed script ran or was not refused:\n%s", r.brief)
	}
}

// TestScriptMustBeExecutable refuses a script without an exec bit.
func TestScriptMustBeExecutable(t *testing.T) {
	h := newHarness(t, 0)
	script := filepath.Join(t.TempDir(), "check.sh")
	if err := os.WriteFile(script, []byte("exit 0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, tools.TodoCheckSpec{Script: script, ScriptSet: true, Due: time.Now()}); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("Set = %v", err)
	}
}

// TestCancel stops an armed check and withdraws an open request; the todo
// shows in the open listing again.
func TestCancel(t *testing.T) {
	h := newHarness(t, time.Hour)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, later("never")); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Cancel(id); err != nil {
		t.Fatal(err)
	}
	if c := h.todo(t, id).Check; c != nil {
		t.Fatalf("cancelled check still stored: %+v", c)
	}
	h.e.mu.Lock()
	_, armed := h.e.due[id]
	h.e.mu.Unlock()
	if armed {
		t.Fatal("cancelled check still armed")
	}
	if got := h.activeIDs(t); len(got) != 1 {
		t.Fatalf("active = %v after cancel", got)
	}

	h.judge("x", tools.ShellJobAsk)
	w := h.newTodo(t)
	if _, err := h.e.Set("a/c1", w, spec("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	if _, err := h.e.Cancel(w); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, h.prompts.withdraw, "withdraw"); got != w {
		t.Fatalf("withdrew %d", got)
	}
	if _, err := h.e.Cancel(id); err == nil {
		t.Fatal("cancel of a todo with no check succeeded")
	}
}

// TestClosingTodoCancelsCheck: a todo closed by any path (here the store's
// Transition, as /todo and foci todo done use) stops its armed check and
// withdraws an open approval request; nothing runs.
func TestClosingTodoCancelsCheck(t *testing.T) {
	h := newHarness(t, time.Hour)
	id := h.newTodo(t)
	if _, err := h.e.Set("a/c1", id, later("never")); err != nil {
		t.Fatal(err)
	}
	if err := h.store.Transition("a", id, "done", "fixed by hand"); err != nil {
		t.Fatal(err)
	}
	h.e.mu.Lock()
	_, armed := h.e.due[id]
	h.e.mu.Unlock()
	if armed {
		t.Fatal("a closed todo's check is still armed")
	}
	if c := h.todo(t, id).Check; c.State != memory.CheckStateCancelled {
		t.Fatalf("state %s, want cancelled", c.State)
	}

	h.judge("x", tools.ShellJobAsk)
	w := h.newTodo(t)
	if _, err := h.e.Set("a/c1", w, spec("x")); err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	if err := h.store.Remove("a", w); err != nil {
		t.Fatal(err)
	}
	if got := recv(t, h.prompts.withdraw, "withdraw"); got != w {
		t.Fatalf("withdrew %d", got)
	}
	h.prompts.answer(t, w, true) // a late answer to a removed todo does nothing
	h.e.fire(id)
	if ran := h.ranCommands(); len(ran) != 0 {
		t.Fatalf("ran %v", ran)
	}
}

// TestSetOnClosedTodoRefused: a check is set only on an open todo.
func TestSetOnClosedTodoRefused(t *testing.T) {
	h := newHarness(t, time.Hour)
	id := h.newTodo(t)
	if err := h.store.Transition("a", id, "done", "x"); err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Set("a/c1", id, later("x")); err == nil || !strings.Contains(err.Error(), "reopen") {
		t.Fatalf("Set on a closed todo = %v", err)
	}
}

// TestReportSessionName stays a valid, unique session name.
func TestReportSessionName(t *testing.T) {
	item := memory.TodoItem{ID: 7, Text: "*a/b\\c d" + strings.Repeat("é", 200) + "*\n\nbody"}
	name := reportSessionName(item, Red)
	if !strings.HasPrefix(name, "🔴 check: a-b-c d") || !strings.HasSuffix(name, " #7") || len(name) > 200 {
		t.Fatalf("name %q (%d bytes)", name, len(name))
	}
}
