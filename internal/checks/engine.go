// Package checks runs scheduled checks (#3504, foci_check): a list of shell
// commands run at a set time with no model. Exit 0 from every command is
// green: the check closes, one log line records it, and nothing reaches the
// user. A non-zero exit (red), or a command that could not run to its end
// (failed: an error, a timeout, a refusal), opens a new chat for the check
// whose first message is the brief: the check, why it exists, its commands
// and their output.
//
// Dick's rulings (2026-12-21): a new kind of scheduled item beside wakes,
// stored and restart-surviving like them (memory.CheckStore, in the
// reminders database), run like a shell job (the agent's shell-job runner,
// under its own permission rules); commands only, never a model judgment;
// one check per issue, every command run and reported; the output follows
// the shell tool's output rules (whole, or a summary and the saved file when
// long); a command outside the agent's permission rules needs the user's
// approval, asked at creation in the owning session's chat and never lost
// (no timeout; after 24 h unanswered it moves to the agent's default chat,
// and again every 24 h). A script's content is pinned by hash at creation.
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

	"foci/internal/delegator/sessionenv"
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

// Prompter shows and withdraws approval requests (the gateway's chat
// prompts). A prompt never expires on its own: the engine moves it.
type Prompter interface {
	// Ask shows c's approval request in target's chat, or the next chat up
	// when target's cannot show it. answer is called at most once, with the
	// user's choice. It returns the session whose chat shows the request
	// and the platform message id of the prompt ("" when unknown).
	Ask(c memory.Check, target string, answer func(approved bool)) (shownIn, msgID string, err error)
	// Restore re-registers the buttons of c's request shown before a
	// restart (c.ApprovalTarget, c.ApprovalMsgID), so it can still be
	// answered.
	Restore(c memory.Check, answer func(approved bool))
	// Withdraw takes c's request down, leaving text in its place.
	Withdraw(id int64, text string)
}

// Deps is what the engine needs from the gateway.
type Deps struct {
	AgentID string
	Store   *memory.CheckStore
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
	Report func(c memory.Check, session, brief string, done func(ran bool))
	// Notify tells session something the agent must know (a check the user
	// denied). nil = log only.
	Notify func(session, text string)
	// TodoExists and CloseTodo read and close the agent's todos. nil = a
	// check cannot name a todo.
	TodoExists func(id int64) error
	CloseTodo  func(id int64, reason string) error
	// DefaultSession is the agent's default session, where an unanswered
	// approval request moves.
	DefaultSession func() string
	// WorkDir resolves a relative script path.
	WorkDir string
	// ReparentAfter overrides DefaultReparentAfter (tests).
	ReparentAfter time.Duration
}

// Engine schedules and runs one agent's checks.
type Engine struct {
	d   Deps
	ctx context.Context

	mu sync.Mutex
	// due holds the timer of every armed check: the entry is the check's
	// claim, removed under mu by whichever of fire and cancel gets it first.
	due map[int64]*time.Timer
	// moves holds the timer that moves an unanswered approval request.
	moves map[int64]*time.Timer
	// running marks a check whose commands run now.
	running map[int64]bool
}

// New builds an agent's engine. ctx ends with the agent: a timer that fires
// after it runs nothing, and a check cut short is left to run again at the
// next start.
func New(ctx context.Context, d Deps) *Engine {
	if d.ReparentAfter <= 0 {
		d.ReparentAfter = DefaultReparentAfter
	}
	return &Engine{d: d, ctx: ctx, due: map[int64]*time.Timer{}, moves: map[int64]*time.Timer{}, running: map[int64]bool{}}
}

// Spec is a new check as the tool gives it.
type Spec struct {
	Title, Why string
	Due        time.Time
	Commands   []string
	Script     string
	TodoID     int64
	Timeout    time.Duration
}

// AllCommands is the command list check c runs: its commands, then its
// script when it has one.
func AllCommands(c memory.Check) []string {
	all := append([]string(nil), c.Commands...)
	if c.Script != "" {
		all = append(all, sessionenv.ShellQuote(c.Script))
	}
	return all
}

// Add validates spec, judges its commands by the agent's rules and stores
// the check: armed when every command is inside the rules, else waiting for
// the user's approval, asked now in sessionKey's chat. A command a rule
// refuses refuses the whole check. It returns the stored check.
func (e *Engine) Add(sessionKey string, spec Spec) (memory.Check, error) {
	c := memory.Check{
		AgentID: e.d.AgentID, SessionKey: sessionKey,
		Title: strings.TrimSpace(spec.Title), Why: strings.TrimSpace(spec.Why),
		Commands: spec.Commands, TodoID: spec.TodoID, Timeout: spec.Timeout, DueAt: spec.Due,
	}
	if c.Title == "" {
		return c, errors.New("a check needs a title")
	}
	if c.Why == "" {
		return c, errors.New("a check needs --why: the PR, ruling or reason it confirms")
	}
	if len(c.Commands) == 0 && spec.Script == "" {
		return c, errors.New("a check needs at least one command, or a script")
	}
	if c.Timeout == 0 {
		c.Timeout = DefaultTimeout
	}
	if c.Timeout < 0 || c.Timeout > MaxTimeout {
		return c, fmt.Errorf("timeout %s is outside (0, %s]", c.Timeout, MaxTimeout)
	}
	if spec.Script != "" {
		path, hash, err := e.pinScript(spec.Script)
		if err != nil {
			return c, err
		}
		c.Script, c.ScriptHash = path, hash
	}
	if c.TodoID != 0 {
		if e.d.TodoExists == nil || e.d.CloseTodo == nil {
			return c, errors.New("this agent has no todo store, so a check cannot close a todo")
		}
		if err := e.d.TodoExists(c.TodoID); err != nil {
			return c, fmt.Errorf("todo #%d: %w", c.TodoID, err)
		}
	}
	var asks []string
	for _, cmd := range AllCommands(c) {
		v := e.d.Judge(sessionKey, cmd)
		switch v.Verdict {
		case tools.ShellJobDeny:
			return c, fmt.Errorf("NOT stored: a rule refuses the command %q: %s", cmd, v.Reason)
		case tools.ShellJobAsk:
			asks = append(asks, fmt.Sprintf("%s: %s", cmd, v.Reason))
		}
	}
	c.State = memory.CheckStateScheduled
	if len(asks) > 0 {
		c.State = memory.CheckStateApproval
		c.ApprovalWhy = strings.Join(asks, "\n")
	}
	id, err := e.d.Store.Add(c)
	if err != nil {
		return c, fmt.Errorf("store the check: %w", err)
	}
	c.ID = id
	checkLog.Infof("check #%d %q stored by %s, due %s, %d command(s), state %s", id, c.Title, sessionKey, timeutil.Format(c.DueAt), len(AllCommands(c)), c.State)
	if c.State == memory.CheckStateScheduled {
		e.arm(c)
	} else {
		e.ask(c, sessionKey)
	}
	return c, nil
}

// pinScript resolves a script path and hashes its content. The script must
// be a regular, executable file.
func (e *Engine) pinScript(path string) (abs, hash string, err error) {
	if !strings.HasPrefix(path, "/") {
		if e.d.WorkDir == "" {
			return "", "", fmt.Errorf("script %q: give an absolute path", path)
		}
		path = e.d.WorkDir + "/" + path
	}
	st, err := os.Stat(path)
	if err != nil {
		return "", "", fmt.Errorf("script: %w", err)
	}
	if !st.Mode().IsRegular() {
		return "", "", fmt.Errorf("script %s is not a regular file", path)
	}
	if st.Mode().Perm()&0o111 == 0 {
		return "", "", fmt.Errorf("script %s is not executable (chmod +x it, with a #! line)", path)
	}
	h, err := hashFile(path)
	if err != nil {
		return "", "", fmt.Errorf("script: %w", err)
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

// List returns the agent's checks, soonest due first.
func (e *Engine) List() ([]memory.Check, error) {
	return e.d.Store.List(e.d.AgentID)
}

// Cancel removes a check that has not run: its timer stops and an approval
// request still open is withdrawn.
func (e *Engine) Cancel(id int64) (memory.Check, error) {
	c, err := e.d.Store.Get(e.d.AgentID, id)
	if err != nil {
		return c, err
	}
	e.mu.Lock()
	if e.running[id] {
		e.mu.Unlock()
		return c, fmt.Errorf("check #%d is running now; it cannot be cancelled", id)
	}
	if c.State == memory.CheckStateReporting {
		e.mu.Unlock()
		return c, fmt.Errorf("check #%d has already run; its report is in the chat %q", id, c.ReportSession)
	}
	e.stopLocked(id)
	e.mu.Unlock()
	if c.State == memory.CheckStateApproval {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("Check #%d %q was cancelled.", id, c.Title))
	}
	if _, err := e.d.Store.Delete(id); err != nil {
		return c, fmt.Errorf("delete check #%d: %w", id, err)
	}
	checkLog.Infof("check #%d %q cancelled", id, c.Title)
	return c, nil
}

// stopLocked stops check id's timers. e.mu must be held.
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
	all, err := e.List()
	if err != nil {
		checkLog.Warnf("list checks for the approval gate: %v", err)
		return nil
	}
	var out []string
	for _, c := range all {
		if c.State == memory.CheckStateApproval && c.ApprovalTarget == sessionKey {
			out = append(out, fmt.Sprintf("check #%d %q", c.ID, c.Title))
		}
	}
	return out
}

// Restore re-arms the checks the last process left: an armed check fires at
// its due time (at once when overdue), an open approval request is
// re-registered (or asked, if it never reached a chat) and its move
// re-timed, and a report not yet delivered is delivered.
func (e *Engine) Restore() {
	all, err := e.List()
	if err != nil {
		checkLog.Errorf("restore checks for %s: %v", e.d.AgentID, err)
		return
	}
	for _, c := range all {
		switch c.State {
		case memory.CheckStateScheduled:
			e.arm(c)
		case memory.CheckStateApproval:
			if c.ApprovalTarget == "" {
				e.ask(c, c.SessionKey)
				continue
			}
			if c.ApprovalMsgID != "" {
				e.d.Prompts.Restore(c, e.answer(c.ID))
			}
			e.armMove(c.ID, time.Until(c.ApprovalAskedAt.Add(e.d.ReparentAfter)))
		case memory.CheckStateReporting:
			e.deliver(c)
		}
	}
	if len(all) > 0 {
		checkLog.Infof("restored %d check(s) for agent %s", len(all), e.d.AgentID)
	}
}

// arm starts c's due timer.
func (e *Engine) arm(c memory.Check) {
	delay := max(time.Until(c.DueAt), 0)
	e.mu.Lock()
	defer e.mu.Unlock()
	if old, ok := e.due[c.ID]; ok {
		old.Stop()
	}
	var t *time.Timer
	t = time.AfterFunc(delay, func() {
		e.mu.Lock()
		if e.due[c.ID] != t {
			e.mu.Unlock()
			return // cancelled, or re-armed by a later call
		}
		delete(e.due, c.ID)
		e.running[c.ID] = true
		e.mu.Unlock()
		defer func() {
			e.mu.Lock()
			delete(e.running, c.ID)
			e.mu.Unlock()
		}()
		e.fire(c.ID)
	})
	e.due[c.ID] = t
}

// --- approval ---

// ask posts c's approval request in target's chat (the owner's first, the
// default chat on a move) and times its move. A request no chat could show
// is tried again at the next move: it is never dropped.
func (e *Engine) ask(c memory.Check, target string) {
	shownIn, msgID, err := e.d.Prompts.Ask(c, target, e.answer(c.ID))
	now := time.Now()
	if err != nil {
		checkLog.Warnf("check #%d: approval request could not be shown in %s: %v", c.ID, target, err)
		if def := e.defaultSession(); def != "" && def != target {
			shownIn, msgID, err = e.d.Prompts.Ask(c, def, e.answer(c.ID))
		}
	}
	if err != nil {
		checkLog.Errorf("check #%d: approval request could not be shown in any chat (%v) — asking again in %s", c.ID, err, e.d.ReparentAfter)
		e.armMove(c.ID, e.d.ReparentAfter)
		return
	}
	if serr := e.d.Store.SetApprovalPrompt(c.ID, shownIn, now, msgID); serr != nil {
		checkLog.Errorf("check #%d: record where its approval request is: %v", c.ID, serr)
	}
	checkLog.Infof("check #%d: approval asked in %s", c.ID, shownIn)
	e.armMove(c.ID, e.d.ReparentAfter)
}

// armMove times the move of check id's approval request.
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
	c, err := e.d.Store.Get(e.d.AgentID, id)
	if err != nil || c.State != memory.CheckStateApproval {
		return
	}
	def := e.defaultSession()
	if def == "" {
		def = c.SessionKey
	}
	if c.ApprovalTarget != "" {
		e.d.Prompts.Withdraw(id, fmt.Sprintf("⏩ Check #%d %q: unanswered for %s, so the request was moved to session %s.", id, c.Title, e.d.ReparentAfter, def))
	}
	checkLog.Infof("check #%d: approval request unanswered in %s for %s — moving it to %s", id, c.ApprovalTarget, e.d.ReparentAfter, def)
	e.ask(c, def)
}

// answer is the callback of check id's approval request.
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
	c, err := e.d.Store.Get(e.d.AgentID, id)
	if err != nil || c.State != memory.CheckStateApproval {
		return
	}
	if !approved {
		if _, err := e.d.Store.Delete(id); err != nil {
			checkLog.Errorf("check #%d: delete after the user denied it: %v", id, err)
		}
		checkLog.Infof("check #%d %q denied by the user — removed", id, c.Title)
		if e.d.Notify != nil {
			e.d.Notify(c.SessionKey, fmt.Sprintf("Your check #%d %q was DENIED by the user, so it was removed and will not run.\nCommands:\n%s",
				id, c.Title, strings.Join(AllCommands(c), "\n")))
		}
		return
	}
	if err := e.d.Store.Approve(id); err != nil {
		checkLog.Errorf("check #%d: record the approval: %v", id, err)
		return
	}
	c.State, c.Approved = memory.CheckStateScheduled, true
	checkLog.Infof("check #%d %q approved by the user — armed for %s", id, c.Title, timeutil.Format(c.DueAt))
	e.arm(c)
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

// fire runs check id now.
func (e *Engine) fire(id int64) {
	if e.ctx.Err() != nil {
		return
	}
	c, err := e.d.Store.Get(e.d.AgentID, id)
	if err != nil {
		if !errors.Is(err, memory.ErrCheckNotFound) {
			checkLog.Errorf("check #%d: load: %v", id, err)
		}
		return
	}
	if c.State != memory.CheckStateScheduled {
		return
	}
	ran := time.Now()
	results := e.runAll(c)
	if e.ctx.Err() != nil {
		// foci is stopping: the row stays armed and runs at the next start.
		checkLog.Infof("check #%d cut short by shutdown — it runs again at the next start", id)
		return
	}
	outcome := outcomeOf(results)
	if outcome == Green {
		e.green(c, ran, results)
		return
	}
	name := reportSessionName(c, outcome)
	sk, err := session.NamedIndependentSessionKey(e.d.AgentID, name)
	if err != nil {
		checkLog.Errorf("check #%d: report session name %q: %v", id, name, err)
		return
	}
	c.Report = brief(c, ran, outcome, results)
	c.ReportSession = sk
	c.State = memory.CheckStateReporting
	if err := e.d.Store.SetReporting(id, sk, c.Report); err != nil {
		checkLog.Errorf("check #%d: store its report: %v", id, err)
	}
	checkLog.Infof("check #%d %q is %s — opening %s", id, c.Title, outcome, sk)
	e.deliver(c)
}

// runAll runs every command of c in order, whatever the others exit with,
// so the report names every failure (Dick: "every failed test, not only the
// first").
func (e *Engine) runAll(c memory.Check) []cmdResult {
	cmds := AllCommands(c)
	out := make([]cmdResult, 0, len(cmds))
	ctx := tools.WithSessionKey(e.ctx, c.SessionKey)
	for i, cmd := range cmds {
		r := cmdResult{Command: cmd}
		isScript := c.Script != "" && i == len(cmds)-1
		switch {
		case isScript && !e.scriptUnchanged(c, &r):
		case !c.Approved && !e.inRules(c, cmd, &r):
		default:
			r.Res = e.d.Run(ctx, c.SessionKey, cmd, c.Timeout)
		}
		out = append(out, r)
		if e.ctx.Err() != nil {
			break
		}
	}
	return out
}

// scriptUnchanged reports whether c's script still has the content it was
// created with; when not, it records the refusal on r.
func (e *Engine) scriptUnchanged(c memory.Check, r *cmdResult) bool {
	h, err := hashFile(c.Script)
	switch {
	case err != nil:
		r.Refused = "the script cannot be read: " + err.Error()
	case h != c.ScriptHash:
		r.Refused = fmt.Sprintf("the script changed after the check was created (sha256 %s, created as %s), so it was not run", h, c.ScriptHash)
	default:
		return true
	}
	return false
}

// inRules reports whether the agent's rules still allow cmd (a check the
// user never had to approve); when not, it records the refusal on r.
func (e *Engine) inRules(c memory.Check, cmd string, r *cmdResult) bool {
	v := e.d.Judge(c.SessionKey, cmd)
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

// green closes a green check: one log line, the todo closed, the row gone.
// Nothing reaches the user.
func (e *Engine) green(c memory.Check, ran time.Time, results []cmdResult) {
	var line strings.Builder
	for i, r := range results {
		if i > 0 {
			line.WriteString("; ")
		}
		fmt.Fprintf(&line, "[%s] %q → %q", r.status(), r.Command, r.output())
	}
	checkLog.Infof("check #%d %q GREEN at %s: %s", c.ID, c.Title, timeutil.Format(ran), line.String())
	if c.TodoID != 0 && e.d.CloseTodo != nil {
		reason := fmt.Sprintf("foci_check #%d %q went green at %s.\n%s", c.ID, c.Title, timeutil.Format(ran), evidence(results))
		if err := e.d.CloseTodo(c.TodoID, reason); err != nil {
			checkLog.Errorf("check #%d: close todo #%d: %v", c.ID, c.TodoID, err)
		}
	}
	if _, err := e.d.Store.Delete(c.ID); err != nil {
		checkLog.Errorf("check #%d: delete after green: %v — it runs again at the next start", c.ID, err)
	}
}

// deliver opens c's report chat and runs its brief there; the row goes once
// the turn has run.
func (e *Engine) deliver(c memory.Check) {
	if e.d.Report == nil {
		checkLog.Errorf("check #%d: no report delivery — its report waits in the store", c.ID)
		return
	}
	e.d.Report(c, c.ReportSession, c.Report, func(ran bool) {
		if !ran {
			checkLog.Infof("check #%d: report not delivered now — kept for the next start", c.ID)
			return
		}
		if _, err := e.d.Store.Delete(c.ID); err != nil {
			checkLog.Errorf("check #%d: delete after its report ran: %v — the report goes again at the next start", c.ID, err)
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

// reportSessionName is the name of a red or failed check's chat: its title,
// marked with the outcome, unique by the check's id.
func reportSessionName(c memory.Check, o Outcome) string {
	mark := "🔴 check"
	if o == Failed {
		mark = "⚠️ check failed"
	}
	suffix := fmt.Sprintf(" #%d", c.ID)
	title := strings.Map(func(r rune) rune {
		switch {
		case r == '/' || r == '\\':
			return '-'
		case r < 0x20 || r == 0x7f:
			return ' '
		}
		return r
	}, c.Title)
	name := mark + ": " + title
	for len(name)+len(suffix) > session.MaxSessionNameBytes {
		rs := []rune(name)
		name = string(rs[:len(rs)-1])
	}
	return name + suffix
}

// brief is the first message of a red or failed check's chat.
func brief(c memory.Check, ran time.Time, o Outcome, results []cmdResult) string {
	var b strings.Builder
	switch o {
	case Red:
		fmt.Fprintf(&b, "Your scheduled check #%d %q is RED: every command ran, and one or more exited non-zero.\n", c.ID, c.Title)
	default:
		fmt.Fprintf(&b, "Your scheduled check #%d %q FAILED: one or more commands could not run to their end (an error, a timeout or a refusal).\n", c.ID, c.Title)
	}
	fmt.Fprintf(&b, "Why it exists: %s\n", c.Why)
	fmt.Fprintf(&b, "Created by session %s at %s; due %s; ran %s.\n", c.SessionKey, timeutil.Format(c.Created), timeutil.Format(c.DueAt), timeutil.Format(ran))
	if c.TodoID != 0 {
		fmt.Fprintf(&b, "Todo #%d was NOT closed (the check closes it only when green).\n", c.TodoID)
	}
	b.WriteString("\nCommands and results:\n\n")
	b.WriteString(evidence(results))
	b.WriteString("\nThis chat was opened for this check alone. Investigate with your normal tools; the user can talk to you here.")
	tag := "CHECK RED"
	if o == Failed {
		tag = "CHECK FAILED"
	}
	return prompts.FormatInjectedMessage(tag, ran, b.String(), reportNote)
}

// reportNote heads a check's report in place of the default injection note:
// the chat exists for this report, so the agent works on it there.
const reportNote = "[SYSTEM INJECTION — foci opened this chat for one of your scheduled checks (foci_check) that did not pass. " +
	"The user can see this chat, but has not read these results. Investigate, then tell the user here what you found and what you did.]"
