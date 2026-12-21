package main

// Todo checks (#3505; first built as foci_check, #3504): the gateway half
// of internal/checks. A check is an attribute of a todo, set through
// foci_todo. The engine is built per delegated agent once its shell-job rules exist
// (configureDelegated): a check's commands are judged and run exactly as a
// shell job's (Agent.ShellJobs), their output goes through the shell tool's
// output rules (Agent.GuardCommandOutput), approval requests are chat prompts
// from the owning session (postApprovalPrompt), and a red or failed check's
// report opens a new named session with an app chat on every device, as
// `foci send -s <new name>` does (#3097).

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/agent"
	"foci/internal/app"
	"foci/internal/checks"
	"foci/internal/log"
	"foci/internal/memory"
	"foci/internal/platform"
	"foci/internal/timeutil"
	"foci/internal/tools"
	"foci/internal/usercmd"
	"foci/shared/prompts"
)

// checkPromptID is the interactive-message id of the approval request of
// agentID's todo id's check (todo ids are per agent).
func checkPromptID(agentID string, id int64) string {
	return fmt.Sprintf("todo-check-%s-%d", agentID, id)
}

// checkApproveData are the request's two choices.
const (
	checkApproveData = "approve"
	checkDenyData    = "deny"
)

// checkPrompter is checks.Prompter on chat prompts. A prompt is exempt from
// the expiry sweep (platform.KeepInteractive): the engine moves it.
type checkPrompter struct {
	d backendPromptDeps
}

func (p checkPrompter) buttons() []platform.ButtonChoice {
	return []platform.ButtonChoice{{Label: "Approve", Data: checkApproveData}, {Label: "Deny", Data: checkDenyData}}
}

func (p checkPrompter) onClick(item memory.TodoItem, answer func(bool)) platform.ButtonCallback {
	summary := checkPromptSummary(item)
	return func(choice platform.ButtonChoice) string {
		if choice.Data == checkApproveData {
			answer(true)
			return "✅ Approved: " + summary
		}
		answer(false)
		return "❌ Denied: " + summary
	}
}

func checkPromptSummary(item memory.TodoItem) string {
	title, _ := tools.SplitTodoTitle(item.Text)
	return fmt.Sprintf("Check on todo #%d %s", item.ID, title)
}

// Ask implements checks.Prompter.
func (p checkPrompter) Ask(item memory.TodoItem, target string, answer func(bool)) (string, string, error) {
	logger := log.NewComponentLogger("agent:" + p.d.agentID)
	id := checkPromptID(p.d.agentID, item.ID)
	shownIn, msgID, refused, err := postApprovalPrompt(p.d, logger, target, id, checkPromptSummary(item),
		checkPromptText(item), p.buttons(), p.onClick(item, answer), nil)
	if refused {
		return "", "", errors.New("the chat's platform cannot show approval prompts")
	}
	if err != nil {
		return "", "", err
	}
	platform.KeepInteractive(id)
	return shownIn, msgID, nil
}

// Restore implements checks.Prompter.
func (p checkPrompter) Restore(item memory.TodoItem, answer func(bool)) {
	c := item.Check
	id := checkPromptID(p.d.agentID, item.ID)
	platform.RestoreInteractiveCallback(id, c.ApprovalMsgID,
		connResolver(p.d.connMgr, c.ApprovalTarget, chatAgentID(c.ApprovalTarget, p.d.agentID)),
		p.buttons(), p.onClick(item, answer), nil, c.ApprovalAskedAt)
	platform.KeepInteractive(id)
}

// Withdraw implements checks.Prompter.
func (p checkPrompter) Withdraw(id int64, text string) {
	if err := platform.CancelInteractiveMessage(checkPromptID(p.d.agentID, id), text); err != nil {
		log.NewComponentLogger("agent:"+p.d.agentID).Warnf("check on todo #%d: withdraw its approval request: %v", id, err)
	}
}

// checkPromptWhyMax caps the todo text quoted in an approval request.
const checkPromptWhyMax = 600

// checkPromptText is the body of a check's approval request.
func checkPromptText(item memory.TodoItem) string {
	c := item.Check
	title, body := tools.SplitTodoTitle(item.Text)
	var b strings.Builder
	fmt.Fprintf(&b, "🩺 **The check on todo #%d %q wants to run commands** with no model, at %s, each for up to %s:\n\n```\n%s\n```\n",
		item.ID, title, timeutil.Format(c.DueAt), c.Timeout, strings.Join(tools.TodoCheckCommands(*c), "\n"))
	if c.Script != "" {
		fmt.Fprintf(&b, "\nThe script is pinned to its content now (sha256 %s): if it changes, it is not run.\n", c.ScriptHash)
	}
	if body = strings.TrimSpace(body); body != "" {
		if r := []rune(body); len(r) > checkPromptWhyMax {
			body = string(r[:checkPromptWhyMax]) + "…"
		}
		fmt.Fprintf(&b, "\nThe todo: %s\n", body)
	}
	fmt.Fprintf(&b, "\nYou are asked because no rule of the agent allows:\n%s\n\n"+
		"Approve covers exactly these commands. The request does not expire: unanswered for 24 h, it moves to the agent's default chat. "+
		"Deny: the check does not run, and the todo goes back in the agent's open list.",
		c.ApprovalWhy)
	return b.String()
}

// newCheckEngine builds a delegated agent's check engine, or nil when it has
// no todo store (where checks live) or no shell-job runner.
func newCheckEngine(ag *agent.Agent, p setupParams, promptDeps backendPromptDeps) *checks.Engine {
	if p.todoStore == nil || ag.ShellJobs == nil || ag.ShellJobs.Check == nil || ag.ShellJobs.Run == nil {
		return nil
	}
	agentID, connMgr, jobs := p.acfg.ID, p.connMgr, ag.ShellJobs
	d := checks.Deps{
		AgentID: agentID,
		Todos:   p.todoStore,
		Judge:   jobs.Check,
		Run: func(ctx context.Context, sessionKey, command string, timeout time.Duration) usercmd.Result {
			res := jobs.Run(ctx, command, timeout)
			return ag.GuardCommandOutput(ctx, sessionKey, res)
		},
		Prompts:        checkPrompter{d: promptDeps},
		DefaultSession: promptDeps.defaultSession,
		WorkDir:        p.acfg.Workspace,
		Report: func(item memory.TodoItem, sessionKey, brief string, done func(bool)) {
			if created, err := app.OpenSessionConversation(agentID, sessionKey); err != nil {
				log.NewComponentLogger("agent:"+agentID).Warnf("check on todo #%d: no app chat for %s (%v) — its report runs in the background session", item.ID, sessionKey, err)
			} else if created {
				log.NewComponentLogger("agent:"+agentID).Infof("check on todo #%d: opened an app chat for %s", item.ID, sessionKey)
			}
			deliverToSessionChatThen(ag, p.ctx, agent.TriggerScheduledCheck, connMgr, agentID, sessionKey, brief, nil, "",
				func(err error) { done(!errors.Is(err, agent.ErrShuttingDown)) })
		},
		Notify: func(sessionKey, text string) {
			deliverToSessionChat(ag, p.ctx, agent.TriggerScheduledCheck, connMgr, agentID, sessionKey,
				prompts.FormatInjectedMessage("CHECK DENIED", time.Now(), text), nil, "")
		},
	}
	return checks.New(p.ctx, d)
}

// todoTool is the tool table's todo row. Its check engine is read per call,
// because the exec registry is built before the agent's rules are (the
// engine is set in configureDelegated). A typed-nil engine must not reach
// the tool as a non-nil interface, so a missing one returns a plain nil.
func todoTool(d *toolDeps) *tools.Tool {
	return tools.NewTodoTool(d.p.todoStore, d.p.acfg.ID, func() tools.TodoChecks {
		if d.agLazy == nil {
			return nil
		}
		if ag := d.agLazy(); ag != nil && ag.Checks != nil {
			return ag.Checks
		}
		return nil
	})
}
