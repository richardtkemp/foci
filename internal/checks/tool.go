package checks

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"foci/internal/memory"
	"foci/internal/timeutil"
	"foci/internal/tools"
)

// toolDescription is foci_check's text (= its --help). Its first sentence is
// the line a delegated agent's environment block lists, so it carries the
// when.
const toolDescription = "Schedule a model-free check: shell commands foci runs at a set time, for \"confirm this later\" work instead of a dated todo or a wake. " +
	"All commands exit 0 = green: the check closes silently (and closes --todo, with the output as evidence). " +
	"A non-zero exit (red) or a command that cannot run to its end (failed: error, timeout, refusal) opens a NEW chat for the check, on every app device, " +
	"whose first message is the check, why it exists, its commands and their output; you work on it there. " +
	"One check per issue: put every test of it in one check (several commands, all run and reported, or one script that reports every failure). " +
	"Commands go one per line in --commands (for several: --commands \"$(cat <<'EOF' ... EOF)\"). Use --script <path> only when the check is too complex for a few commands: its content is pinned at creation, and a changed script is refused at run time. " +
	"Commands run as you, in your workspace, under your permission rules: a command they do not allow is put to the user for approval now, in this chat, and the check runs only once approved. " +
	"Actions: add (the default when --title is given), list, cancel <id>."

var toolParams = json.RawMessage(`{
	"type": "object",
	"properties": {
		"action": {"type": "string", "enum": ["add", "list", "cancel"], "description": "add, list or cancel (default add when title is given, else list)."},
		"args": {"type": "array", "items": {"type": "string"}, "description": "For cancel: the check id."},
		"title": {"type": "string", "description": "A short title; the chat a red or failed check opens is named after it."},
		"due": {"type": "string", "description": "When to run: a duration (30m, 2h, 3d, 1w), a local date and time in foci's timezone (2026-12-22 09:00), a date (2026-12-22, midnight) or an ISO timestamp with a zone."},
		"why": {"type": "string", "description": "Why the check exists: the PR, ruling or reason it confirms. Shown in its report."},
		"commands": {"type": "string", "description": "The commands, one per line (bash), all run in order whatever each exits with."},
		"script": {"type": "string", "description": "An executable script run after the commands (absolute, or relative to your workspace). Its content is pinned by hash now."},
		"todo": {"type": "integer", "description": "A foci todo id to close when the check goes green, with the output as its close reason."},
		"timeout": {"type": "string", "description": "Time limit for each command: a duration (90s, 5m). Default 10m, at most 1h."},
		"id": {"type": "integer", "description": "For cancel: the check id."}
	}
}`)

// NewTool builds foci_check. engine is read at each call: the gateway sets
// it once the agent's rules are built. nil = not available.
func NewTool(engine func() *Engine) *tools.Tool {
	return &tools.Tool{
		Name:        "check",
		Description: toolDescription,
		ExecExport:  true,
		Positional:  []string{"action"},
		RestParam:   "args",
		Aliases:     map[string][]string{"due": {"at", "when"}, "commands": {"command"}},
		Parameters:  toolParams,
		Execute: func(ctx context.Context, params json.RawMessage) (tools.ToolResult, error) {
			p, err := tools.UnmarshalParams[struct {
				Action   string   `json:"action"`
				Args     []string `json:"args"`
				Title    string   `json:"title"`
				Due      string   `json:"due"`
				Why      string   `json:"why"`
				Commands string   `json:"commands"`
				Script   string   `json:"script"`
				Todo     int64    `json:"todo"`
				Timeout  string   `json:"timeout"`
				ID       int64    `json:"id"`
			}](params)
			if err != nil {
				return tools.ToolResult{}, err
			}
			e := engine()
			if e == nil {
				return tools.ToolResult{}, errors.New("foci_check is not available on this agent")
			}
			action := strings.TrimSpace(p.Action)
			if action == "" {
				action = "list"
				if p.Title != "" {
					action = "add"
				}
			}
			switch action {
			case "list":
				return listResult(e)
			case "cancel":
				id := p.ID
				if id == 0 && len(p.Args) > 0 {
					id, err = strconv.ParseInt(strings.TrimPrefix(p.Args[0], "#"), 10, 64)
					if err != nil {
						return tools.ToolResult{}, fmt.Errorf("cancel: %q is not a check id", p.Args[0])
					}
				}
				if id == 0 {
					return tools.ToolResult{}, errors.New("cancel needs a check id (foci_check cancel <id>)")
				}
				c, err := e.Cancel(id)
				if err != nil {
					return tools.ToolResult{}, err
				}
				return tools.TextResult(fmt.Sprintf("Cancelled check #%d %q (was due %s).", c.ID, c.Title, timeutil.Format(c.DueAt))), nil
			case "add":
				caller := tools.SessionKeyFromContext(ctx)
				if caller == "" {
					return tools.ToolResult{}, errors.New("check: no session in context")
				}
				due, err := ParseDue(p.Due, time.Now())
				if err != nil {
					return tools.ToolResult{}, err
				}
				var timeout time.Duration
				if t := strings.TrimSpace(p.Timeout); t != "" {
					if timeout, err = time.ParseDuration(t); err != nil {
						return tools.ToolResult{}, fmt.Errorf("timeout %q is not a duration (90s, 5m)", t)
					}
				}
				c, err := e.Add(caller, Spec{
					Title: p.Title, Why: p.Why, Due: due, Commands: splitCommands(p.Commands),
					Script: strings.TrimSpace(p.Script), TodoID: p.Todo, Timeout: timeout,
				})
				if err != nil {
					return tools.ToolResult{}, err
				}
				return tools.TextResult(addedText(c)), nil
			default:
				return tools.ToolResult{}, fmt.Errorf("unknown action %q: use add, list or cancel", action)
			}
		},
	}
}

// splitCommands reads one command per line, dropping blank lines.
func splitCommands(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if line = strings.TrimSpace(line); line != "" {
			out = append(out, line)
		}
	}
	return out
}

// ParseDue reads a check's due time: a duration from now (30m, 3d, 1w), a
// local date and time, a date (midnight local) or an RFC 3339 timestamp. A
// time in the past is refused.
func ParseDue(s string, now time.Time) (time.Time, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return time.Time{}, errors.New("a check needs --due: a duration (2h, 3d), a local date and time (2026-12-22 09:00) or an ISO timestamp")
	}
	var t time.Time
	if d, err := memory.ParseDuration(s); err == nil {
		if d < 0 {
			return time.Time{}, fmt.Errorf("due %q is in the past", s)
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
		return time.Time{}, fmt.Errorf("cannot read due %q: use a duration (30m, 3d), a local date and time (2026-12-22 09:00), a date (2026-12-22) or an ISO timestamp", s)
	}
	if t.Before(now) {
		return time.Time{}, fmt.Errorf("due %q is in the past", s)
	}
	return t, nil
}

// addedText is the add result.
func addedText(c memory.Check) string {
	var b strings.Builder
	if c.State == memory.CheckStateApproval {
		fmt.Fprintf(&b, "Check #%d %q stored, but NOT armed yet: it is WAITING FOR THE USER'S APPROVAL in this chat, because a command is outside your permission rules:\n%s\n"+
			"It runs at its due time once approved (at once, if approved after it). If the user denies it, it is removed and you are told. "+
			"An unanswered request moves to your default chat after 24 h.\n", c.ID, c.Title, c.ApprovalWhy)
	} else {
		fmt.Fprintf(&b, "Check #%d %q armed.\n", c.ID, c.Title)
	}
	fmt.Fprintf(&b, "Due: %s\nCommands (%d, %s each at most):\n%s", timeutil.Format(c.DueAt), len(AllCommands(c)), c.Timeout, strings.Join(AllCommands(c), "\n"))
	if c.Script != "" {
		fmt.Fprintf(&b, "\nScript sha256: %s", c.ScriptHash)
	}
	if c.TodoID != 0 {
		fmt.Fprintf(&b, "\nCloses todo #%d when green.", c.TodoID)
	}
	b.WriteString("\nGreen: nothing is shown. Red or failed: a new chat opens with the results. foci_check list shows it; foci_check cancel ")
	fmt.Fprintf(&b, "%d removes it.", c.ID)
	return b.String()
}

// listResult renders the agent's checks.
func listResult(e *Engine) (tools.ToolResult, error) {
	all, err := e.List()
	if err != nil {
		return tools.ToolResult{}, fmt.Errorf("list checks: %w", err)
	}
	if len(all) == 0 {
		return tools.TextResult("No pending checks."), nil
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d check(s):\n", len(all))
	now := time.Now()
	for _, c := range all {
		state := ""
		switch c.State {
		case memory.CheckStateApproval:
			state = "waiting for the user's approval in " + c.ApprovalTarget
		case memory.CheckStateReporting:
			state = "ran, report going to " + c.ReportSession
		default:
			until := c.DueAt.Sub(now).Round(time.Minute)
			state = "armed, in " + until.String()
			if until <= 0 {
				state = "armed, due now"
			}
		}
		fmt.Fprintf(&b, "  #%d  due %s  %q  (%s; %d command(s)", c.ID, timeutil.Format(c.DueAt), c.Title, state, len(AllCommands(c)))
		if c.TodoID != 0 {
			fmt.Fprintf(&b, "; closes todo #%d", c.TodoID)
		}
		b.WriteString(")\n")
	}
	return tools.TextResult(strings.TrimRight(b.String(), "\n")), nil
}
