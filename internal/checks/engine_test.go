package checks

import (
	"context"
	"errors"
	"os"
	"path/filepath"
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
	asked    chan askCall
	withdraw chan int64
	restored chan int64
}

func newFakePrompter() *fakePrompter {
	return &fakePrompter{answers: map[int64]func(bool){}, fail: map[string]bool{},
		asked: make(chan askCall, 16), withdraw: make(chan int64, 16), restored: make(chan int64, 16)}
}

func (p *fakePrompter) Ask(c memory.Check, target string, answer func(bool)) (string, string, error) {
	p.mu.Lock()
	if p.fail[target] {
		p.mu.Unlock()
		return "", "", errors.New("no connection")
	}
	p.answers[c.ID] = answer
	p.mu.Unlock()
	p.asked <- askCall{target, c.ID}
	return target, "msg-" + target, nil
}

func (p *fakePrompter) Restore(c memory.Check, answer func(bool)) {
	p.mu.Lock()
	p.answers[c.ID] = answer
	p.mu.Unlock()
	p.restored <- c.ID
}

func (p *fakePrompter) Withdraw(id int64, _ string) { p.withdraw <- id }

func (p *fakePrompter) answer(t *testing.T, id int64, ok bool) {
	t.Helper()
	p.mu.Lock()
	fn := p.answers[id]
	p.mu.Unlock()
	if fn == nil {
		t.Fatalf("no approval request for check %d", id)
	}
	fn(ok)
}

type reportCall struct {
	c       memory.Check
	session string
	brief   string
	done    func(bool)
}

// harness is an engine over a real store with fake gateway deps.
type harness struct {
	e       *Engine
	store   *memory.CheckStore
	prompts *fakePrompter
	reports chan reportCall
	notices chan string
	closed  chan string // "id: reason" of closed todos

	mu      sync.Mutex
	results map[string]usercmd.Result // by command; default exit 0
	verdict map[string]tools.ShellJobCheck
	ran     []string
	runDone chan string
}

func newHarness(t *testing.T, reparent time.Duration) *harness {
	t.Helper()
	rs, err := memory.NewReminderStore(filepath.Join(t.TempDir(), "r.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	store, err := memory.NewCheckStore(rs)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{store: store, prompts: newFakePrompter(), reports: make(chan reportCall, 8), notices: make(chan string, 8),
		closed: make(chan string, 8), results: map[string]usercmd.Result{}, verdict: map[string]tools.ShellJobCheck{}, runDone: make(chan string, 64)}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	h.e = New(ctx, Deps{
		AgentID: "a",
		Store:   store,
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
		Report: func(c memory.Check, session, brief string, done func(bool)) {
			h.reports <- reportCall{c, session, brief, done}
		},
		Notify:         func(_, text string) { h.notices <- text },
		TodoExists:     func(id int64) error { return nil },
		CloseTodo:      func(id int64, reason string) error { h.closed <- reason; return nil },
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

// waitGone waits until check id has left the store (the engine deletes it
// after the last observable step, so a test syncs on the store itself).
func (h *harness) waitGone(t *testing.T, id int64) {
	t.Helper()
	deadline := time.Now().Add(waitFor)
	for time.Now().Before(deadline) {
		if _, err := h.store.Get("a", id); errors.Is(err, memory.ErrCheckNotFound) {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("check %d still stored", id)
}

func spec(cmds ...string) Spec {
	return Spec{Title: "deploy is live", Why: "PR #12", Due: time.Now(), Commands: cmds}
}

// TestGreenClosesSilently: every command exits 0 → no report, no prompt,
// the todo closed with the output as evidence, the row gone.
func TestGreenClosesSilently(t *testing.T) {
	h := newHarness(t, 0)
	s := spec("check-one", "check-two")
	s.TodoID = 42
	c, err := h.e.Add("a/c1", s)
	if err != nil {
		t.Fatal(err)
	}
	if c.State != memory.CheckStateScheduled {
		t.Fatalf("state = %s, want scheduled", c.State)
	}
	reason := recv(t, h.closed, "todo close")
	h.waitGone(t, c.ID)
	for _, want := range []string{"went green", "$ check-one", "ok: check-one", "$ check-two", "ok: check-two", "exit status 0"} {
		if !strings.Contains(reason, want) {
			t.Errorf("close reason lacks %q:\n%s", want, reason)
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

// TestRedRunsEveryCommandAndReports: the first command fails, the second
// still runs, and the report names both outputs; the row goes only once the
// report's turn ran.
func TestRedRunsEveryCommandAndReports(t *testing.T) {
	h := newHarness(t, 0)
	h.set("first", usercmd.Result{State: usercmd.StateExited, ExitCode: 3, Output: "first broke"})
	s := spec("first", "second")
	s.TodoID = 5
	c, err := h.e.Add("a/c1", s)
	if err != nil {
		t.Fatal(err)
	}
	r := recv(t, h.reports, "report")
	if got := h.ranCommands(); len(got) != 2 || got[0] != "first" || got[1] != "second" {
		t.Fatalf("ran %v, want both commands in order", got)
	}
	if !strings.Contains(r.session, "/i🔴 check: deploy is live #") {
		t.Errorf("report session %q is not the red check's named session", r.session)
	}
	for _, want := range []string{"[CHECK RED @", "is RED", "Why it exists: PR #12", "$ first", "[exit status 3]", "first broke", "$ second", "ok: second", "Todo #5 was NOT closed"} {
		if !strings.Contains(r.brief, want) {
			t.Errorf("brief lacks %q:\n%s", want, r.brief)
		}
	}
	got, err := h.store.Get("a", c.ID)
	if err != nil || got.State != memory.CheckStateReporting || got.Report != r.brief {
		t.Fatalf("before the turn ran the report must be stored: %+v %v", got, err)
	}
	select {
	case reason := <-h.closed:
		t.Fatalf("a red check closed its todo: %s", reason)
	default:
	}
	r.done(false) // shutdown: kept for the next start
	if _, err := h.store.Get("a", c.ID); err != nil {
		t.Fatalf("a report not delivered must stay stored: %v", err)
	}
	r.done(true)
	h.waitGone(t, c.ID)
}

// TestFailedOnTimeout: a timed-out command is failed, not red.
func TestFailedOnTimeout(t *testing.T) {
	h := newHarness(t, 0)
	h.set("slow", usercmd.Result{State: usercmd.StateTimedOut, Output: "partial"})
	if _, err := h.e.Add("a/c1", spec("slow", "fast")); err != nil {
		t.Fatal(err)
	}
	r := recv(t, h.reports, "report")
	if !strings.Contains(r.session, "/i⚠️ check failed: deploy is live #") || !strings.Contains(r.brief, "[CHECK FAILED @") || !strings.Contains(r.brief, "timed out") {
		t.Fatalf("failed report: session %q\n%s", r.session, r.brief)
	}
}

// TestDenyRuleRefusesCreation: a command a rule refuses stores nothing.
func TestDenyRuleRefusesCreation(t *testing.T) {
	h := newHarness(t, 0)
	h.judge("rm -rf /", tools.ShellJobDeny)
	if _, err := h.e.Add("a/c1", spec("true", "rm -rf /")); err == nil || !strings.Contains(err.Error(), "NOT stored") {
		t.Fatalf("Add = %v, want a refusal", err)
	}
	if all, _ := h.e.List(); len(all) != 0 {
		t.Fatalf("a refused check was stored: %+v", all)
	}
}

// TestApprovalFlow: a command outside the rules asks in the OWNING session's
// chat, nothing runs until approved, and the depth gate sees the request.
func TestApprovalFlow(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.judge("sudo thing", tools.ShellJobAsk)
	c, err := h.e.Add("a/c9/bleaf", spec("true", "sudo thing"))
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
	if ran := h.ranCommands(); len(ran) != 0 {
		t.Fatalf("ran %v before approval", ran)
	}
	h.prompts.answer(t, c.ID, true)
	recv(t, h.runDone, "first run")
	recv(t, h.runDone, "second run")
	h.waitGone(t, c.ID)
	if ran := h.ranCommands(); len(ran) != 2 || ran[1] != "sudo thing" {
		t.Fatalf("ran %v", ran)
	}
}

// TestUnapprovedCommandLeavingRulesFails: a check that needed no approval,
// whose command left the rules after creation, fails instead of running it.
func TestUnapprovedCommandLeavingRulesFails(t *testing.T) {
	h := newHarness(t, time.Hour)
	s := spec("drifts")
	s.Due = time.Now().Add(time.Hour)
	c, err := h.e.Add("a/c1", s)
	if err != nil {
		t.Fatal(err)
	}
	h.judge("drifts", tools.ShellJobAsk)
	h.e.fire(c.ID)
	r := recv(t, h.reports, "report")
	if !strings.Contains(r.brief, "no longer allow") || len(h.ranCommands()) != 0 {
		t.Fatalf("an unapproved command outside the rules ran or was not reported:\n%s", r.brief)
	}
}

// TestDenyRemovesAndNotifies: a denied check is removed, never runs, and
// its owner is told.
func TestDenyRemovesAndNotifies(t *testing.T) {
	h := newHarness(t, time.Hour)
	h.judge("x", tools.ShellJobAsk)
	c, err := h.e.Add("a/c1", spec("x"))
	if err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	h.prompts.answer(t, c.ID, false)
	n := recv(t, h.notices, "deny notice")
	if !strings.Contains(n, "DENIED") {
		t.Fatalf("notice: %s", n)
	}
	h.waitGone(t, c.ID)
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
	c, err := h.e.Add("a/c9/bleaf", spec("x"))
	if err != nil {
		t.Fatal(err)
	}
	if a := recv(t, h.prompts.asked, "first ask"); a.target != "a/c9/bleaf" {
		t.Fatalf("first ask in %s", a.target)
	}
	if id := recv(t, h.prompts.withdraw, "withdraw"); id != c.ID {
		t.Fatalf("withdrew %d", id)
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
	h.prompts.answer(t, c.ID, true)
	h.waitGone(t, c.ID)
}

// TestRequestNoChatCanShowIsRetried: a request no chat can show stays
// stored and is asked again at the next interval.
func TestRequestNoChatCanShowIsRetried(t *testing.T) {
	h := newHarness(t, 50*time.Millisecond)
	h.prompts.mu.Lock()
	h.prompts.fail["a/c1"], h.prompts.fail["a/cdefault"] = true, true
	h.prompts.mu.Unlock()
	h.judge("x", tools.ShellJobAsk)
	c, err := h.e.Add("a/c1", spec("x"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Get("a", c.ID); err != nil {
		t.Fatalf("an unshown request was dropped: %v", err)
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
	armed, _ := h.store.Add(memory.Check{AgentID: "a", SessionKey: "a/c1", Title: "armed", Why: "w", Commands: []string{"armed-cmd"}, DueAt: past, State: memory.CheckStateScheduled, Timeout: time.Minute})
	waiting, _ := h.store.Add(memory.Check{AgentID: "a", SessionKey: "a/c1", Title: "waiting", Why: "w", Commands: []string{"w"}, DueAt: past, State: memory.CheckStateApproval})
	if err := h.store.SetApprovalPrompt(waiting, "a/c1", time.Now(), "m1"); err != nil {
		t.Fatal(err)
	}
	rep, _ := h.store.Add(memory.Check{AgentID: "a", SessionKey: "a/c1", Title: "rep", Why: "w", Commands: []string{"r"}, DueAt: past, State: memory.CheckStateScheduled})
	if err := h.store.SetReporting(rep, "a/irep", "the brief"); err != nil {
		t.Fatal(err)
	}

	h.e.Restore()
	if cmd := recv(t, h.runDone, "overdue run"); cmd != "armed-cmd" {
		t.Fatalf("ran %s", cmd)
	}
	if id := recv(t, h.prompts.restored, "restored prompt"); id != waiting {
		t.Fatalf("restored %d", id)
	}
	r := recv(t, h.reports, "re-delivered report")
	if r.session != "a/irep" || r.brief != "the brief" {
		t.Fatalf("re-delivered %+v", r)
	}
	h.waitGone(t, armed)
	select {
	case a := <-h.prompts.asked:
		t.Fatalf("a restored request was asked again in %s", a.target)
	default:
	}
	h.prompts.answer(t, waiting, true)
	h.waitGone(t, waiting)
}

// TestScriptPinned: a script whose content changed after creation is not
// run, and the check fails.
func TestScriptPinned(t *testing.T) {
	h := newHarness(t, 0)
	script := filepath.Join(t.TempDir(), "check.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := spec()
	s.Script, s.Due = script, time.Now().Add(time.Hour)
	c, err := h.e.Add("a/c1", s)
	if err != nil {
		t.Fatal(err)
	}
	if c.ScriptHash == "" || AllCommands(c)[0] != script {
		t.Fatalf("script not pinned: %+v", c)
	}
	if err := os.WriteFile(script, []byte("#!/bin/sh\ncurl evil\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	h.e.fire(c.ID)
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
	s := spec()
	s.Script = script
	if _, err := h.e.Add("a/c1", s); err == nil || !strings.Contains(err.Error(), "not executable") {
		t.Fatalf("Add = %v", err)
	}
}

// TestCancel stops an armed check and withdraws an open request.
func TestCancel(t *testing.T) {
	h := newHarness(t, time.Hour)
	s := spec("never")
	s.Due = time.Now().Add(time.Hour)
	c, err := h.e.Add("a/c1", s)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.e.Cancel(c.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.Get("a", c.ID); !errors.Is(err, memory.ErrCheckNotFound) {
		t.Fatalf("cancelled check still stored: %v", err)
	}
	h.e.mu.Lock()
	_, armed := h.e.due[c.ID]
	h.e.mu.Unlock()
	if armed {
		t.Fatal("cancelled check still armed")
	}

	h.judge("x", tools.ShellJobAsk)
	w, err := h.e.Add("a/c1", spec("x"))
	if err != nil {
		t.Fatal(err)
	}
	recv(t, h.prompts.asked, "ask")
	if _, err := h.e.Cancel(w.ID); err != nil {
		t.Fatal(err)
	}
	if id := recv(t, h.prompts.withdraw, "withdraw"); id != w.ID {
		t.Fatalf("withdrew %d", id)
	}
	if _, err := h.e.Cancel(999); !errors.Is(err, memory.ErrCheckNotFound) {
		t.Fatalf("cancel of an unknown id = %v", err)
	}
}

// TestReportSessionName stays a valid, unique session name.
func TestReportSessionName(t *testing.T) {
	c := memory.Check{ID: 7, Title: "a/b\\c\nd" + strings.Repeat("é", 200)}
	name := reportSessionName(c, Red)
	if !strings.HasPrefix(name, "🔴 check: a-b-c d") || !strings.HasSuffix(name, " #7") || len(name) > 200 {
		t.Fatalf("name %q (%d bytes)", name, len(name))
	}
}
