package tools

// Todo checks (#3505): the foci_todo half. A check is an attribute of a
// todo, set on add or edit (--check, --check-script, --check-due,
// --check-timeout) and removed with edit --check-cancel. The engine that
// judges, schedules and runs it is internal/checks, reached through
// TodoChecks (it imports this package, so the interface lives here).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/delegator/sessionenv"
	"foci/internal/memory"
	"foci/internal/timeutil"
)

// TodoCheckSpec is a check change as foci_todo gives it. A field not given
// keeps the todo's current value (a new check has none).
type TodoCheckSpec struct {
	Commands    []string
	CommandsSet bool // Commands was given (an empty list clears them)
	Script      string
	ScriptSet   bool          // Script was given ("" removes the script)
	Due         time.Time     // zero = keep the current due time
	Timeout     time.Duration // 0 = keep (a new check gets the default)
}

// Given reports whether s changes anything.
func (s TodoCheckSpec) Given() bool {
	return s.CommandsSet || s.ScriptSet || !s.Due.IsZero() || s.Timeout != 0
}

// TodoChecks is the agent's check engine as foci_todo uses it.
type TodoChecks interface {
	// Set gives todo id the check spec describes (merged into the check it
	// has), judged by the agent's rules for sessionKey, and arms it or asks
	// the user's approval in sessionKey's chat.
	Set(sessionKey string, id int64, spec TodoCheckSpec) (memory.TodoCheck, error)
	// Cancel removes todo id's check.
	Cancel(id int64) (memory.TodoCheck, error)
}

// todoCheckParams are the check fields of foci_todo's add and edit.
type todoCheckParams struct {
	Check       *string `json:"check"`
	CheckScript *string `json:"check_script"`
	CheckDue    string  `json:"check_due"`
	CheckTO     string  `json:"check_timeout"`
	CheckCancel bool    `json:"check_cancel"`
}

// given reports whether any check field was passed.
func (p todoCheckParams) given() bool {
	return p.Check != nil || p.CheckScript != nil || strings.TrimSpace(p.CheckDue) != "" || strings.TrimSpace(p.CheckTO) != "" || p.CheckCancel
}

// spec reads p into a TodoCheckSpec.
func (p todoCheckParams) spec(now time.Time) (TodoCheckSpec, error) {
	var s TodoCheckSpec
	if p.Check != nil {
		s.Commands, s.CommandsSet = splitCheckCommands(*p.Check), true
	}
	if p.CheckScript != nil {
		s.Script, s.ScriptSet = strings.TrimSpace(*p.CheckScript), true
	}
	if d := strings.TrimSpace(p.CheckDue); d != "" {
		due, err := ParseCheckDue(d, now)
		if err != nil {
			return s, err
		}
		s.Due = due
	}
	if t := strings.TrimSpace(p.CheckTO); t != "" {
		d, err := time.ParseDuration(t)
		if err != nil {
			return s, fmt.Errorf("check_timeout %q is not a duration (90s, 5m)", t)
		}
		if d <= 0 {
			return s, fmt.Errorf("check_timeout %q must be positive", t)
		}
		s.Timeout = d
	}
	return s, nil
}

// splitCheckCommands reads one command per line, dropping blank lines.
func splitCheckCommands(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// ParseCheckDue reads a check's due time: a duration from now (30m, 3d,
// 1w), a local date and time, a date (midnight local) or an RFC 3339
// timestamp. A time in the past is refused.
func ParseCheckDue(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, errors.New("check_due is empty: give a duration (2h, 3d), a local date and time (2026-12-22 09:00) or an ISO timestamp")
	}
	var t time.Time
	if d, err := memory.ParseDuration(s); err == nil {
		if d < 0 {
			return time.Time{}, fmt.Errorf("check_due %q is in the past", s)
		}
		return now.Add(d), nil
	}
	if v, err := time.Parse(time.RFC3339, s); err == nil {
		t = v
	} else if v, ok := memory.ParseLocalDateTime(s); ok {
		t = v
	} else if v, err := time.ParseInLocation("2006-01-02", s, timeutil.Location()); err == nil {
		t = v
	} else {
		return time.Time{}, fmt.Errorf("cannot read check_due %q: use a duration (30m, 3d), a local date and time (2026-12-22 09:00), a date (2026-12-22) or an ISO timestamp", s)
	}
	if t.Before(now) {
		return time.Time{}, fmt.Errorf("check_due %q is in the past", s)
	}
	return t, nil
}

// SplitTodoTitle splits todo text into its headline (bold markers
// stripped) and the rest.
func SplitTodoTitle(text string) (title, body string) { return splitTodoTitle(text) }

// TodoCheckCommands is the command list check c runs: its commands, then its
// script when it has one.
func TodoCheckCommands(c memory.TodoCheck) []string {
	all := append([]string(nil), c.Commands...)
	if c.Script != "" {
		all = append(all, sessionenv.ShellQuote(c.Script))
	}
	return all
}

// todoCheckBadge is the one-line mark a listed todo with a check carries:
// what the check is doing, and when.
func todoCheckBadge(c *memory.TodoCheck) string {
	if c == nil {
		return ""
	}
	switch c.State {
	case memory.CheckStateScheduled:
		return "🩺 check due " + timeutil.Format(c.DueAt)
	case memory.CheckStateApproval:
		return "🩺 check awaiting the user's approval (due " + timeutil.Format(c.DueAt) + ")"
	case memory.CheckStateGreen:
		return "✅ check green " + timeutil.Format(c.RanAt)
	case memory.CheckStateRed:
		return "🔴 check red " + timeutil.Format(c.RanAt)
	case memory.CheckStateFailed:
		return "⚠️ check failed " + timeutil.Format(c.RanAt)
	case memory.CheckStateDenied:
		return "🚫 check denied by the user"
	case memory.CheckStateCancelled:
		return "check cancelled"
	}
	return "check " + c.State
}

// TodoCheckSummary is the full check, as get (and /todo get) show it under the item.
func TodoCheckSummary(c *memory.TodoCheck) string {
	if c == nil {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Check: %s\n", todoCheckBadge(c))
	fmt.Fprintf(&b, "  due: %s; each command up to %s; owning session: %s\n", timeutil.Format(c.DueAt), c.Timeout, c.Session)
	switch {
	case c.State == memory.CheckStateApproval && c.ApprovalTarget != "":
		fmt.Fprintf(&b, "  approval request shown in %s since %s; no rule allows:\n    %s\n", c.ApprovalTarget, timeutil.Format(c.ApprovalAskedAt),
			strings.ReplaceAll(c.ApprovalWhy, "\n", "\n    "))
	case c.Approved:
		b.WriteString("  approved by the user for exactly these commands\n")
	}
	if c.ReportSession != "" {
		fmt.Fprintf(&b, "  report chat: %s\n", c.ReportSession)
	}
	b.WriteString("  commands:\n")
	for _, cmd := range TodoCheckCommands(*c) {
		b.WriteString("    " + cmd + "\n")
	}
	if c.Script != "" {
		fmt.Fprintf(&b, "  script sha256: %s\n", c.ScriptHash)
	}
	return strings.TrimRight(b.String(), "\n")
}

// todoCheckJSON is a check in a JSONL record.
type todoCheckJSON struct {
	State         string   `json:"state"`
	DueAt         string   `json:"due_at,omitempty"`
	RanAt         string   `json:"ran_at,omitempty"`
	Commands      []string `json:"commands"`
	Session       string   `json:"session,omitempty"`
	Approved      bool     `json:"approved,omitempty"`
	ReportSession string   `json:"report_session,omitempty"`
}

func todoCheckJSONFor(c *memory.TodoCheck) *todoCheckJSON {
	if c == nil {
		return nil
	}
	j := &todoCheckJSON{State: c.State, Commands: TodoCheckCommands(*c), Session: c.Session, Approved: c.Approved, ReportSession: c.ReportSession}
	if j.Commands == nil {
		j.Commands = []string{}
	}
	if !c.DueAt.IsZero() {
		j.DueAt = c.DueAt.UTC().Format(time.RFC3339)
	}
	if !c.RanAt.IsZero() {
		j.RanAt = c.RanAt.UTC().Format(time.RFC3339)
	}
	return j
}

// todoCheckSetText is the result line of a check set by add or edit.
func todoCheckSetText(id int64, c memory.TodoCheck) string {
	var b strings.Builder
	if c.State == memory.CheckStateApproval {
		fmt.Fprintf(&b, "Check on #%d stored, but NOT armed yet: it is WAITING FOR THE USER'S APPROVAL in this chat, because no permission rule of yours allows:\n%s\n"+
			"It runs at its due time once approved (at once, if approved after it). If the user denies it, you are told and the todo shows in your list again. "+
			"An unanswered request moves to your default chat after 24 h.\n", id, c.ApprovalWhy)
	} else {
		fmt.Fprintf(&b, "Check on #%d armed.\n", id)
	}
	cmds := TodoCheckCommands(c)
	fmt.Fprintf(&b, "Due: %s. Commands (%d, %s each at most):\n%s\n", timeutil.Format(c.DueAt), len(cmds), c.Timeout, strings.Join(cmds, "\n"))
	if c.Script != "" {
		fmt.Fprintf(&b, "Script sha256: %s\n", c.ScriptHash)
	}
	fmt.Fprintf(&b, "Until it runs, #%d is hidden from your open list (list --status checking shows it). Green: #%d closes with the output as its reason, and nothing is shown. "+
		"Red or failed: #%d shows in your list again and a new chat opens with the results.", id, id, id)
	return b.String()
}

// errNoTodoChecks is the refusal on an agent whose todos cannot carry checks.
var errNoTodoChecks = errors.New("this agent's todos cannot carry checks: a check runs its commands with the agent's shell-job runner, which only a Claude Code, opencode or codex agent has")

// todoAddWithCheck serves add with check fields: the todo is stored, then
// its check set; a check the engine refuses (a rule denies a command, a
// script that cannot be pinned) removes the todo again, so nothing half-made
// is left.
func todoAddWithCheck(ctx context.Context, store *memory.TodoStore, eng TodoChecks, agentID, text, title, priority, tag string, cp todoCheckParams) (ToolResult, error) {
	if eng == nil {
		return ToolResult{}, errNoTodoChecks
	}
	if cp.CheckCancel {
		return ToolResult{}, errors.New("add: check_cancel is for edit; a new todo has no check to cancel")
	}
	session := SessionKeyFromContext(ctx)
	if session == "" {
		return ToolResult{}, errors.New("add: no session in context, so the check has no chat to ask in")
	}
	spec, err := cp.spec(time.Now())
	if err != nil {
		return ToolResult{}, err
	}
	if spec.Due.IsZero() {
		return ToolResult{}, errors.New("add: a check needs check_due: when it runs (2h, 3d, 2026-12-22 09:00)")
	}
	if len(spec.Commands) == 0 && spec.Script == "" {
		return ToolResult{}, errors.New("add: a check needs its commands (check, one per line) or a check_script")
	}
	id, pri, err := addTodoItem(store, agentID, text, title, priority, tag)
	if err != nil {
		return ToolResult{}, err
	}
	c, err := eng.Set(session, id, spec)
	if err != nil {
		if rerr := store.Remove(agentID, id); rerr != nil {
			return ToolResult{}, fmt.Errorf("the check was refused (%w), and removing the todo #%d added for it failed too: %v", err, id, rerr)
		}
		return ToolResult{}, fmt.Errorf("NOT added: %w", err)
	}
	return TextResult(fmt.Sprintf("Added #%d (%s)\n%s", id, pri, todoCheckSetText(id, c))), nil
}

// todoEditWithCheck serves edit with check fields, on one todo. Every check
// field is read before anything is written; the todo's other fields (edit,
// when otherFields) are applied first and never touch the check's approval.
func todoEditWithCheck(ctx context.Context, eng TodoChecks, id int64, ids []int64, cp todoCheckParams, otherFields bool, edit func() (ToolResult, error)) (ToolResult, error) {
	if len(ids) > 0 {
		return ToolResult{}, errors.New("edit: the check fields take one todo (id), not ids")
	}
	if id == 0 {
		return ToolResult{}, errors.New("edit: id is required")
	}
	if eng == nil {
		return ToolResult{}, errNoTodoChecks
	}
	session := SessionKeyFromContext(ctx)
	if session == "" {
		return ToolResult{}, errors.New("edit: no session in context, so the check has no chat to ask in")
	}
	var spec TodoCheckSpec
	if cp.CheckCancel {
		if cp.Check != nil || cp.CheckScript != nil || strings.TrimSpace(cp.CheckDue) != "" || strings.TrimSpace(cp.CheckTO) != "" {
			return ToolResult{}, errors.New("edit: check_cancel removes the check; it cannot be combined with the other check fields")
		}
	} else {
		var err error
		if spec, err = cp.spec(time.Now()); err != nil {
			return ToolResult{}, err
		}
	}
	var out []string
	if otherFields {
		res, err := edit()
		if err != nil {
			return ToolResult{}, err
		}
		out = append(out, res.Text)
	}
	var line string
	if cp.CheckCancel {
		if _, err := eng.Cancel(id); err != nil {
			return ToolResult{}, checkStepErr(out, err)
		}
		line = fmt.Sprintf("#%d: check removed; the todo shows in your open list again.", id)
	} else {
		c, err := eng.Set(session, id, spec)
		if err != nil {
			return ToolResult{}, checkStepErr(out, err)
		}
		line = todoCheckSetText(id, c)
	}
	out = append(out, line)
	return TextResult(strings.Join(out, "\n")), nil
}

// checkStepErr is the error of a check step, naming the todo edit that was
// applied before it.
func checkStepErr(applied []string, err error) error {
	if len(applied) == 0 {
		return err
	}
	return fmt.Errorf("%s\nThat edit was applied, but the check was NOT changed: %w", strings.Join(applied, "\n"), err)
}
