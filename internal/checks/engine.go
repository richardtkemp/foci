// Package checks runs the scheduled checks of todos (#3505). A check is an
// attribute of a todo (memory.TodoCheck, in the todo's row): a list of shell
// commands foci runs at a set time with no model. While it waits the todo is
// hidden from the open listings. Exit 0 from every command is green: the
// todo closes with the output as its reason, one log line records it, and
// nothing reaches the user. A non-zero exit (red), or a command that could
// not run to its end (failed: an error, a timeout, a refusal), puts the todo
// back in the open listings and opens a new chat whose first message is the
// brief: the todo, its commands and their output.
//
// Dick's rulings for #3504 (2026-12-21) still hold: stored and
// restart-surviving like wakes (a check due while foci was down runs at the
// next start); run like a shell job (the agent's shell-job runner, under its
// own permission rules); commands only, never a model judgment; one check
// per issue, every command run and reported; the output follows the shell
// tool's output rules (whole, or a summary and the saved file when long); a
// command outside the agent's permission rules needs the user's approval,
// asked at creation and never lost (no timeout). The request is an app-wide
// dialog, like a sudo approval (Dick 2026-12-28), which stays until it is
// answered; when no app device can show it, it goes to the owning session's
// chat, and after 24 h unanswered it is asked again, then in the agent's
// default chat, and so on every 24 h. A script's content is pinned by hash. #3505 (2026-12-21):
// checks are part of the todo system, not a tool of their own; editing the
// check's commands or script needs approval again, editing the todo's text
// does not.
//
// The engine holds no model and no platform: the gateway hands it the
// runner, the rules, the approval prompts and the report delivery (Deps).
package checks

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"time"

	"foci/internal/log"
	"foci/internal/memory"
	"foci/internal/session"
	"foci/internal/timeutil"
	"foci/internal/tools"
	"foci/internal/usercmd"
	"foci/shared/prompts"
)

var checkLog = log.NewComponentLogger("check")

const (
	// DefaultTimeout and MaxTimeout bound one command of a check.
	DefaultTimeout = 10 * time.Minute
	MaxTimeout     = time.Hour
	// DefaultReparentAfter is how long an approval request waits unanswered
	// before it moves to the agent's default chat, and then between moves
	// (Dick 2026-12-21: "every 24 h until it is answered").
	DefaultReparentAfter = 24 * time.Hour
)

// InAppDialog is the shownIn of a request shown in the app-wide dialog: no
// session's chat holds it. It has nowhere to move, and it does not survive a
// restart, so Restore asks it again.
const InAppDialog = "the app-wide dialog"

// Prompter shows and withdraws approval requests (the gateway's chat
// prompts). A prompt never expires on its own: the engine moves it.
type Prompter interface {
	// Ask shows the approval request of item's check in the app-wide dialog,
	// else in target's chat, or the next chat up when target's cannot show
	// it. answer is called at most once, with the user's choice. It returns
	// InAppDialog or the session whose chat shows the request, and the
	// platform message id of a chat prompt ("" when unknown).
	Ask(item memory.TodoItem, target string, answer func(approved bool)) (shownIn, msgID string, err error)
	// Restore re-registers the buttons of a request shown before a restart
	// (item.Check.ApprovalTarget, ApprovalMsgID), so it can still be
	// answered.
	Restore(item memory.TodoItem, answer func(approved bool))
	// Withdraw takes todo id's request down, leaving text in its place.
	Withdraw(id int64, text string)
}

// Deps is what the engine needs from the gateway.
type Deps struct {
	AgentID string
	// Todos is the agent's todo store, where the checks live.
	Todos *memory.TodoStore
	// Judge applies the agent's permission rules to one command, as a shell
	// job's command is judged (tools.ShellJobEnv.Check).
	Judge func(sessionKey, command string) tools.ShellJobCheck
	// Run runs one command as the agent, under timeout, and returns its
	// result with ForAgent set by the shell tool's output rules (the whole
	// output, or a summary and the saved file when long).
	Run func(ctx context.Context, sessionKey, command string, timeout time.Duration) usercmd.Result
	// Prompts shows the approval requests.
	Prompts Prompter
	// Report opens the chat of session (a new named session) and runs a
	// turn there with brief as its message. done is called once that turn
	// has run (ran=true) or will not run now (ran=false: foci is stopping,
	// so the report is kept for the next start).
	Report func(item memory.TodoItem, session, brief string, done func(ran bool))
	// Notify tells session something the agent must know (a check the user
	// denied). nil = log only.
	Notify func(session, text string)
	// DefaultSession is the agent's default session, where an unanswered
	// approval request moves.
	DefaultSession func() string
	// WorkDir resolves a relative script path.
	WorkDir string
	// ReparentAfter overrides DefaultReparentAfter (tests).
	ReparentAfter time.Duration
}

// Engine schedules and runs one agent's todo checks.
type Engine struct {
	d   Deps
	ctx context.Context

	mu sync.Mutex
	// due holds the timer of every armed check, by todo id: the entry is the
	// check's claim, removed under mu by whichever of fire and a change gets
	// it first.
	due map[int64]*time.Timer
	// moves holds the timer that moves an unanswered approval request.
	moves map[int64]*time.Timer
	// running marks a todo whose check runs now: from the claim of its timer
	// until its outcome is stored (run), not until its report is delivered.
	running map[int64]bool
}

var _ tools.TodoChecks = (*Engine)(nil)

// New builds an agent's engine and registers it with the todo store, so a
// todo closed or removed by any path (the tool, /todo, foci todo done) stops
// its check. ctx ends with the agent: a timer that fires after it runs
// nothing, and a check cut short is left to run again at the next start.
func New(ctx context.Context, d Deps) *Engine {
	if d.ReparentAfter <= 0 {
		d.ReparentAfter = DefaultReparentAfter
	}
	e := &Engine{d: d, ctx: ctx, due: map[int64]*time.Timer{}, moves: map[int64]*time.Timer{}, running: map[int64]bool{}}
	d.Todos.SetCheckObserver(func(agentID string, id int64, prev memory.TodoCheck) {
		if agentID == d.AgentID {
			e.ended(id, prev)
		}
	})
	return e
}

// todoTitle is a todo's headline.
func todoTitle(item memory.TodoItem) string {
	title, _ := tools.SplitTodoTitle(item.Text)
	return strings.TrimSpace(title)
}

// label names todo item's check in logs and labels.
func label(item memory.TodoItem) string {
	return fmt.Sprintf("todo #%d %q", item.ID, todoTitle(item))
}

// Set gives todo id the check spec describes, merged into the check it has:
// a field spec does not give keeps its value, so a due time alone re-times
// a pending check, or re-arms one that already ran. The commands are judged
// by the agent's rules for sessionKey (which becomes the owning session): a
// command a rule refuses refuses the change; one no rule allows needs the
// user's approval, asked now. An approval stays only
// while the commands and the script content are the ones approved.
func (e *Engine) Set(sessionKey string, id int64, spec tools.TodoCheckSpec) (memory.TodoCheck, error) {
	item, err := e.d.Todos.Get(e.d.AgentID, id)
	if err != nil {
		return memory.TodoCheck{}, err
	}
	if item.Status == "done" || item.Status == "dropped" {
		return memory.TodoCheck{}, fmt.Errorf("todo #%d is %s; reopen it first", id, item.Status)
	}
	prev := item.Check
	var c memory.TodoCheck
	if prev != nil {
		c = *prev
		c.Commands = append([]string(nil), prev.Commands...)
	}
	if spec.CommandsSet {
		c.Commands = spec.Commands
	}
	if spec.ScriptSet {
		c.Script, c.ScriptHash = "", ""
		if spec.Script != "" {
			if c.Script, c.ScriptHash, err = e.pinScript(spec.Script); err != nil {
				return c, err
			}
		}
	}
	switch {
	case !spec.Due.IsZero():
		c.DueAt = spec.Due
	case !prev.Pending():
		return c, fmt.Errorf("todo #%d: give check_due: when the check runs (2h, 3d, 2026-12-22 09:00)", id)
	}
	if spec.Timeout != 0 {
		c.Timeout = spec.Timeout
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.Timeout < 0 || c.Timeout > MaxTimeout {
		return c, fmt.Errorf("check_timeout %s is outside (0, %s]", c.Timeout, MaxTimeout)
	}
	if len(c.Commands) == 0 && c.Script == "" {
		return c, errors.New("a check needs at least one command (check, one per line), or a check_script")
	}
	c.Session = sessionKey
	c.Approved = prev != nil && prev.Approved && c.SameRun(prev)
	c.ApprovalTarget, c.ApprovalMsgID, c.ApprovalWhy, c.ApprovalAskedAt = "", "", "", time.Time{}
	c.Report, c.ReportSession, c.RanAt = "", "", time.Time{}
	c.State = memory.CheckStateScheduled
	if !c.Approved {
		var asks []string
		for _, cmd := range tools.TodoCheckCommands(c) {
			v := e.d.Judge(sessionKey, cmd)
			switch v.Verdict {
			case tools.ShellJobDeny:
				return c, fmt.Errorf("check NOT set: a rule refuses the command %q: %s", cmd, v.Reason)
			case tools.ShellJobAsk:
				asks = append(asks, fmt.Sprintf("%s: %s", cmd, v.Reason))
			}
		}
		if len(asks) > 0 {
			c.State = memory.CheckStateApproval
			c.ApprovalWhy = strings.Join(asks, "\n")
		}
	}

	e.mu.Lock()
	if e.running[id] {
		e.mu.Unlock()
		return c, fmt.Errorf("todo #%d's check is running now; change it after it has run", id)
	}
	e.stopLocked(id)
	e.mu.Unlock()
	if prev != nil && prev.State == memory.CheckStateApproval && prev.ApprovalTarget != "" {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("Check on %s was changed; this request no longer applies.", label(*item)))
	}
	if err := e.d.Todos.SetCheck(e.d.AgentID, id, c); err != nil {
		return c, fmt.Errorf("store the check: %w", err)
	}
	item.Check = &c
	checkLog.Infof("check on %s set by %s, due %s, %d command(s), state %s", label(*item), sessionKey, timeutil.Format(c.DueAt), len(tools.TodoCheckCommands(c)), c.State)
	if c.State == memory.CheckStateScheduled {
		e.arm(id, c.DueAt)
	} else {
		e.ask(*item, sessionKey)
	}
	return c, nil
}

// pinScript resolves a script path and hashes its content. The script must
// be a regular, executable file.
func (e *Engine) pinScript(path string) (abs, hash string, err error) {
	if !strings.HasPrefix(path, "/") {
		if e.d.WorkDir == "" {
			return "", "", fmt.Errorf("check_script %q: give an absolute path", path)
		}
		path = e.d.WorkDir + "/" + path
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", "", fmt.Errorf("check_script: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("check_script %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o111 == 0 {
		return "", "", fmt.Errorf("check_script %s is not executable (chmod +x it, with a #! line)", path)
	}
	h, err := hashFile(path)
	if err != nil {
		return "", "", fmt.Errorf("check_script: %w", err)
	}
	return path, h, nil
}

// hashFile is the hex SHA-256 of the file at path.
func hashFile(path string) (string, error) {
	f, err := os.Open(path) //nolint:gosec // G304: the agent's own script, named by it
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Cancel removes todo id's check: its timer stops and an approval request
// still open is withdrawn. The todo shows in the open listings again.
func (e *Engine) Cancel(id int64) (memory.TodoCheck, error) {
	item, err := e.d.Todos.Get(e.d.AgentID, id)
	if err != nil {
		return memory.TodoCheck{}, err
	}
	if item.Check == nil {
		return memory.TodoCheck{}, fmt.Errorf("todo #%d has no check", id)
	}
	c := *item.Check
	e.mu.Lock()
	if e.running[id] {
		e.mu.Unlock()
		return c, fmt.Errorf("todo #%d's check is running now; it cannot be removed until it has run", id)
	}
	e.stopLocked(id)
	e.mu.Unlock()
	if c.State == memory.CheckStateApproval && c.ApprovalTarget != "" {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("Check on %s was removed.", label(*item)))
	}
	if err := e.d.Todos.ClearCheck(e.d.AgentID, id); err != nil {
		return c, fmt.Errorf("remove the check of todo #%d: %w", id, err)
	}
	checkLog.Infof("check on %s removed", label(*item))
	return c, nil
}

// ended is the todo store's word that a todo close or remove cancelled
// todo id's pending check: its timers stop and its approval request goes.
// A run already under way finds the check cancelled and records nothing.
func (e *Engine) ended(id int64, prev memory.TodoCheck) {
	e.mu.Lock()
	e.stopLocked(id)
	e.mu.Unlock()
	if prev.State == memory.CheckStateApproval && prev.ApprovalTarget != "" {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("Todo #%d was closed, so its check will not run.", id))
	}
	checkLog.Infof("todo #%d closed or removed — its %s check is cancelled", id, prev.State)
}

// stopLocked stops todo id's timers. e.mu must be held.
func (e *Engine) stopLocked(id int64) {
	if t, ok := e.due[id]; ok {
		t.Stop()
		delete(e.due, id)
	}
	if t, ok := e.moves[id]; ok {
		t.Stop()
		delete(e.moves, id)
	}
}

// AwaitingApproval returns labels of the checks whose approval request is in
// sessionKey's chat now: a depth leaf may not report while there are any
// (#3504 rule 9), as reporting closes the chat the request is in.
func (e *Engine) AwaitingApproval(sessionKey string) []string {
	all, err := e.d.Todos.ListChecks(e.d.AgentID)
	if err != nil {
		checkLog.Warnf("list checks for the approval gate: %v", err)
		return nil
	}
	var out []string
	for _, item := range all {
		if c := item.Check; c.State == memory.CheckStateApproval && c.ApprovalTarget == sessionKey {
			out = append(out, "check on "+label(item))
		}
	}
	return out
}

// Restore re-arms the checks the last process left: an armed check fires at
// its due time (at once when overdue), an open approval request is
// re-registered and its move re-timed (or asked again, if it was in the
// app-wide dialog or never reached a chat), and a report not yet delivered is delivered.
func (e *Engine) Restore() {
	all, err := e.d.Todos.ListChecks(e.d.AgentID)
	if err != nil {
		checkLog.Errorf("restore checks for %s: %v", e.d.AgentID, err)
		return
	}
	for _, item := range all {
		c := item.Check
		switch c.State {
		case memory.CheckStateScheduled:
			e.arm(item.ID, c.DueAt)
		case memory.CheckStateApproval:
			if c.ApprovalTarget == "" || c.ApprovalTarget == InAppDialog {
				e.ask(item, c.Session)
				continue
			}
			if c.ApprovalMsgID != "" {
				e.d.Prompts.Restore(item, e.answer(item.ID))
			}
			e.armMove(item.ID, time.Until(c.ApprovalAskedAt.Add(e.d.ReparentAfter)))
		case memory.CheckStateRed, memory.CheckStateFailed:
			e.deliver(item)
		}
	}
	if len(all) > 0 {
		checkLog.Infof("restored %d check(s) for agent %s", len(all), e.d.AgentID)
	}
}

// arm starts todo id's due timer.
func (e *Engine) arm(id int64, due time.Time) {
	delay := max(time.Until(due), 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if old, ok := e.due[id]; ok {
		old.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		e.mu.Lock()
		if e.due[id] != t {
			e.mu.Unlock()
			return // cancelled, or re-armed by a later call
		}
		delete(e.due, id)
		e.running[id] = true
		e.mu.Unlock()
		e.fire(id)
	})
	e.due[id] = t
}

// --- approval ---

// ask shows the approval request of item's check, in target's chat (the
// owner's first, the default chat on a move) when the app-wide dialog cannot,
// and times the move of one in a chat. A request
// no chat could show is tried again at the next move: it is never dropped.
func (e *Engine) ask(item memory.TodoItem, target string) {
	id := item.ID
	shownIn, msgID, err := e.d.Prompts.Ask(item, target, e.answer(id))
	now := time.Now()
	if err != nil {
		checkLog.Warnf("check on todo #%d: approval request could not be shown in %s: %v", id, target, err)
		if def := e.defaultSession(); def != "" && def != target {
			shownIn, msgID, err = e.d.Prompts.Ask(item, def, e.answer(id))
		}
	}
	if err != nil {
		checkLog.Errorf("check on todo #%d: approval request could not be shown in any chat (%v) — asking again in %s", id, err, e.d.ReparentAfter)
		e.armMove(id, e.d.ReparentAfter)
		return
	}
	if serr := e.d.Todos.SetCheckApprovalPrompt(e.d.AgentID, id, shownIn, now, msgID); serr != nil {
		checkLog.Errorf("check on todo #%d: record where its approval request is: %v", id, serr)
	}
	checkLog.Infof("check on todo #%d: approval asked in %s", id, shownIn)
	if shownIn == InAppDialog {
		return
	}
	e.armMove(id, e.d.ReparentAfter)
}

// armMove times the move of todo id's approval request.
func (e *Engine) armMove(id int64, after time.Duration) {
	after = max(after, 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if old, ok := e.moves[id]; ok {
		old.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(after, func() {
		e.mu.Lock()
		if e.moves[id] != t {
			e.mu.Unlock()
			return
		}
		delete(e.moves, id)
		e.mu.Unlock()
		if e.ctx.Err() != nil {
			return
		}
		e.move(id)
	})
	e.moves[id] = t
}

// move takes an unanswered approval request down and asks again in the
// agent's default chat (Dick 2026-12-21: "re-parent it into the agent's
// default session, and again every 24 h until it is answered").
func (e *Engine) move(id int64) {
	item, err := e.d.Todos.Get(e.d.AgentID, id)
	if err != nil || item.Check == nil || item.Check.State != memory.CheckStateApproval {
		return
	}
	c := item.Check
	def := e.defaultSession()
	if def == "" {
		def = c.Session
	}
	if c.ApprovalTarget != "" {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("⏩ Check on %s: unanswered for %s, so it is asked again.", label(*item), e.d.ReparentAfter))
	}
	checkLog.Infof("check on todo #%d: approval request unanswered in %s for %s — moving it to %s", id, c.ApprovalTarget, e.d.ReparentAfter, def)
	e.ask(*item, def)
}

// answer is the callback of todo id's approval request.
func (e *Engine) answer(id int64) func(approved bool) {
	var once sync.Once
	return func(approved bool) {
		once.Do(func() { e.answered(id, approved) })
	}
}

func (e *Engine) answered(id int64, approved bool) {
	e.mu.Lock()
	if t, ok := e.moves[id]; ok {
		t.Stop()
		delete(e.moves, id)
	}
	e.mu.Unlock()
	item, err := e.d.Todos.Get(e.d.AgentID, id)
	if err != nil || item.Check == nil || item.Check.State != memory.CheckStateApproval {
		return
	}
	c := item.Check
	if !approved {
		if err := e.d.Todos.DenyCheck(e.d.AgentID, id); err != nil {
			checkLog.Errorf("check on todo #%d: record the denial: %v", id, err)
			return
		}
		checkLog.Infof("check on %s denied by the user", label(*item))
		if e.d.Notify != nil {
			e.d.Notify(c.Session, fmt.Sprintf("The check on your todo #%d %q was DENIED by the user, so it will not run. The todo is back in your open list.\nCommands:\n%s",
				id, todoTitle(*item), strings.Join(tools.TodoCheckCommands(*c), "\n")))
		}
		return
	}
	if err := e.d.Todos.ApproveCheck(e.d.AgentID, id); err != nil {
		checkLog.Errorf("check on todo #%d: record the approval: %v", id, err)
		return
	}
	checkLog.Infof("check on %s approved by the user — armed for %s", label(*item), timeutil.Format(c.DueAt))
	e.arm(id, c.DueAt)
}

func (e *Engine) defaultSession() string {
	if e.d.DefaultSession == nil {
		return ""
	}
	return e.d.DefaultSession()
}

// --- running ---

// Outcome is a check's result.
type Outcome string

const (
	Green  Outcome = "green"
	Red    Outcome = "red"    // every command ran; one or more exited non-zero
	Failed Outcome = "failed" // a command could not run to its end, or was refused
)

// cmdResult is one command's result.
type cmdResult struct {
	Command string
	Res     usercmd.Result
	// Refused says why the command was not run ("" = it ran).
	Refused string
}

func (r cmdResult) ok() bool {
	return r.Refused == "" && r.Res.State == usercmd.StateExited && r.Res.ExitCode == 0
}

func (r cmdResult) failed() bool {
	return r.Refused != "" || r.Res.State != usercmd.StateExited
}

func (r cmdResult) status() string {
	if r.Refused != "" {
		return "not run: " + r.Refused
	}
	return r.Res.Status()
}

func (r cmdResult) output() string {
	out := r.Res.ForAgent
	if out == "" {
		out = r.Res.Output
	}
	return strings.TrimRight(out, "\n")
}

// fire runs todo id's check now and delivers the report of a red or failed
// one. The check is no longer marked running when the report goes out, so
// whoever reads the report can re-arm the check at once (#3563).
func (e *Engine) fire(id int64) {
	if item := e.run(id); item != nil {
		e.deliver(*item)
	}
}

// run runs todo id's check and stores its outcome, then clears its running
// mark. It returns the todo when there is a report to deliver, else nil.
func (e *Engine) run(id int64) *memory.TodoItem {
	defer func() {
		e.mu.Lock()
		delete(e.running, id)
		e.mu.Unlock()
	}()
	if e.ctx.Err() != nil {
		return nil
	}
	item, err := e.d.Todos.Get(e.d.AgentID, id)
	if err != nil {
		checkLog.Infof("check on todo #%d: not run: %v", id, err)
		return nil
	}
	c := item.Check
	if c == nil || c.State != memory.CheckStateScheduled || item.Status == "done" || item.Status == "dropped" {
		return nil
	}
	ran := time.Now()
	results := e.runAll(*c)
	if e.ctx.Err() != nil {
		// foci is stopping: the check stays armed and runs at the next start.
		checkLog.Infof("check on todo #%d cut short by shutdown — it runs again at the next start", id)
		return nil
	}
	outcome := outcomeOf(results)
	if outcome == Green {
		e.green(*item, ran, results)
		return nil
	}
	name := reportSessionName(*item, outcome)
	sk, err := session.NamedIndependentSessionKey(e.d.AgentID, name)
	if err != nil {
		checkLog.Errorf("check on todo #%d: report session name %q: %v", id, name, err)
		return nil
	}
	state := memory.CheckStateRed
	if outcome == Failed {
		state = memory.CheckStateFailed
	}
	report := brief(*item, ran, outcome, results)
	if err := e.d.Todos.CheckRan(e.d.AgentID, id, state, ran, sk, report); err != nil {
		// The todo was closed, or its check changed, while it ran: what it
		// was meant to confirm is no longer asked.
		checkLog.Infof("check on %s was %s, but the todo or its check changed while it ran — not reported: %v", label(*item), outcome, err)
		return nil
	}
	c.State, c.RanAt, c.ReportSession, c.Report = state, ran, sk, report
	checkLog.Infof("check on %s is %s — todo back in the open list, opening %s", label(*item), outcome, sk)
	return item
}

// runAll runs every command of c in order, whatever the others exit with,
// so the report names every failure (Dick: "every failed test, not only the
// first").
func (e *Engine) runAll(c memory.TodoCheck) []cmdResult {
	cmds := tools.TodoCheckCommands(c)
	out := make([]cmdResult, 0, len(cmds))
	ctx := tools.WithSessionKey(e.ctx, c.Session)
	for i, cmd := range cmds {
		r := cmdResult{Command: cmd}
		isScript := c.Script != "" && i == len(cmds)-1
		switch {
		case isScript && !scriptUnchanged(c, &r):
		case !c.Approved && !e.inRules(c, cmd, &r):
		default:
			r.Res = e.d.Run(ctx, c.Session, cmd, c.Timeout)
		}
		out = append(out, r)
		if e.ctx.Err() != nil {
			break
		}
	}
	return out
}

// scriptUnchanged reports whether c's script still has the content it was
// set with; when not, it records the refusal on r.
func scriptUnchanged(c memory.TodoCheck, r *cmdResult) bool {
	h, err := hashFile(c.Script)
	switch {
	case err != nil:
		r.Refused = "the script cannot be read: " + err.Error()
	case h != c.ScriptHash:
		r.Refused = fmt.Sprintf("the script changed after the check was set (sha256 %s, set as %s), so it was not run", h, c.ScriptHash)
	default:
		return true
	}
	return false
}

// inRules reports whether the agent's rules still allow cmd (a check the
// user never had to approve); when not, it records the refusal on r.
func (e *Engine) inRules(c memory.TodoCheck, cmd string, r *cmdResult) bool {
	v := e.d.Judge(c.Session, cmd)
	if v.Verdict == tools.ShellJobAllow {
		return true
	}
	r.Refused = "the agent's permission rules no longer allow it (" + v.Reason + ")"
	return false
}

func outcomeOf(results []cmdResult) Outcome {
	outcome := Green
	for _, r := range results {
		switch {
		case r.failed():
			return Failed
		case !r.ok():
			outcome = Red
		}
	}
	return outcome
}

// green closes the todo of a green check, with the output as its close
// reason, and logs one line. Nothing reaches the user.
func (e *Engine) green(item memory.TodoItem, ran time.Time, results []cmdResult) {
	var line strings.Builder
	for i, r := range results {
		if i > 0 {
			line.WriteString("; ")
		}
		fmt.Fprintf(&line, "[%s] %q → %q", r.status(), r.Command, r.output())
	}
	checkLog.Infof("check on %s GREEN at %s: %s", label(item), timeutil.Format(ran), line.String())
	reason := fmt.Sprintf("Its check went green at %s.\n%s", timeutil.Format(ran), evidence(results))
	if err := e.d.Todos.CheckGreen(e.d.AgentID, item.ID, ran, reason); err != nil {
		checkLog.Infof("check on %s: green, but the todo or its check changed while it ran — left as it is: %v", label(item), err)
	}
}

// deliver opens the report chat of item's red or failed check and runs its
// brief there; the report is dropped from the row once the turn has run.
func (e *Engine) deliver(item memory.TodoItem) {
	c := item.Check
	if e.d.Report == nil {
		checkLog.Errorf("check on todo #%d: no report delivery — its report waits in the store", item.ID)
		return
	}
	e.d.Report(item, c.ReportSession, c.Report, func(ran bool) {
		if !ran {
			checkLog.Infof("check on todo #%d: report not delivered now — kept for the next start", item.ID)
			return
		}
		if err := e.d.Todos.CheckReported(e.d.AgentID, item.ID); err != nil {
			checkLog.Errorf("check on todo #%d: record its report delivered: %v — the report goes again at the next start", item.ID, err)
		}
	})
}

// evidence is every command with its status and output, by the shell
// tool's output rules.
func evidence(results []cmdResult) string {
	var b strings.Builder
	for _, r := range results {
		fmt.Fprintf(&b, "\n$ %s\n[%s]\n", r.Command, r.status())
		if out := r.output(); out != "" {
			b.WriteString(out + "\n")
		}
	}
	return strings.TrimLeft(b.String(), "\n")
}

// reportSessionName is the name of a red or failed check's chat: the todo's
// title, marked with the outcome, unique by the todo's id.
func reportSessionName(item memory.TodoItem, o Outcome) string {
	mark := "🔴 check"
	if o == Failed {
		mark = "⚠️ check failed"
	}
	suffix := fmt.Sprintf(" #%d", item.ID)
	title := strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\':
			return '-'
		case r < 0x20 || r == 0x7f:
			return ' '
		}
		return r
	}, todoTitle(item))
	name := mark + ": " + title
	for len(name)+len(suffix) > session.MaxSessionNameBytes {
		rs := []rune(name)
		name = string(rs[:len(rs)-1])
	}
	return name + suffix
}

// brief is the first message of a red or failed check's chat.
func brief(item memory.TodoItem, ran time.Time, o Outcome, results []cmdResult) string {
	c := item.Check
	var b strings.Builder
	switch o {
	case Red:
		fmt.Fprintf(&b, "The scheduled check on your todo #%d is RED: every command ran, and one or more exited non-zero.\n", item.ID)
	default:
		fmt.Fprintf(&b, "The scheduled check on your todo #%d FAILED: one or more commands could not run to their end (an error, a timeout or a refusal).\n", item.ID)
	}
	fmt.Fprintf(&b, "Todo #%d is back in your open list (foci_todo get %d). Its text, which says why the check exists:\n\n%s\n\n", item.ID, item.ID, item.Text)
	fmt.Fprintf(&b, "Check set by session %s; due %s; ran %s.\n", c.Session, timeutil.Format(c.DueAt), timeutil.Format(ran))
	b.WriteString("\nCommands and results:\n\n")
	b.WriteString(evidence(results))
	fmt.Fprintf(&b, "\nThis chat was opened for this check alone. Investigate with your normal tools; the user can talk to you here. "+
		"To run the check again later with the same commands: foci_todo edit %d --check-due <when>. Close the todo when the matter is settled.", item.ID)
	tag := "CHECK RED"
	if o == Failed {
		tag = "CHECK FAILED"
	}
	return prompts.FormatInjectedMessage(tag, ran, b.String(), reportNote)
}

// reportNote heads a check's report in place of the default injection note:
// the chat exists for this report, so the agent works on it there.
const reportNote = "[SYSTEM INJECTION — foci opened this chat for the scheduled check of one of your todos, which did not pass. " +
	"The user can see this chat, but has not read these results. Investigate, then tell the user here what you found and what you did.]"
