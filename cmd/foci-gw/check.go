package main

// Scheduled checks (#3504, foci_check): the gateway half of internal/checks.
// The engine is built per delegated agent once its shell-job rules exist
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

// checkPromptID is the interactive-message id of check id's approval
// request.
func checkPromptID(id int64) string { return fmt.Sprintf("check-%d", id) }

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

func (p checkPrompter) onClick(c memory.Check, answer func(bool)) platform.ButtonCallback {
	summary := checkPromptSummary(c)
	return func(choice platform.ButtonChoice) string {
		if choice.Data == checkApproveData {
			answer(true)
			return "✅ Approved: " + summary
		}
		answer(false)
		return "❌ Denied: " + summary
	}
}

func checkPromptSummary(c memory.Check) string {
	return fmt.Sprintf("Check #%d %s", c.ID, c.Title)
}

// Ask implements checks.Prompter.
func (p checkPrompter) Ask(c memory.Check, target string, answer func(bool)) (string, string, error) {
	logger := log.NewComponentLogger("agent:" + p.d.agentID)
	id := checkPromptID(c.ID)
	shownIn, msgID, refused, err := postApprovalPrompt(p.d, logger, target, id, checkPromptSummary(c),
		checkPromptText(c), p.buttons(), p.onClick(c, answer), nil)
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
func (p checkPrompter) Restore(c memory.Check, answer func(bool)) {
	id := checkPromptID(c.ID)
	platform.RestoreInteractiveCallback(id, c.ApprovalMsgID,
		connResolver(p.d.connMgr, c.ApprovalTarget, chatAgentID(c.ApprovalTarget, p.d.agentID)),
		p.buttons(), p.onClick(c, answer), nil, c.ApprovalAskedAt)
	platform.KeepInteractive(id)
}

// Withdraw implements checks.Prompter.
func (p checkPrompter) Withdraw(id int64, text string) {
	if err := platform.CancelInteractiveMessage(checkPromptID(id), text); err != nil {
		log.NewComponentLogger("agent:"+p.d.agentID).Warnf("check #%d: withdraw its approval request: %v", id, err)
	}
}

// checkPromptText is the body of a check's approval request.
func checkPromptText(c memory.Check) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🩺 **Scheduled check #%d %q wants to run commands** with no model, at %s, each for up to %s:\n\n```\n%s\n```\n",
		c.ID, c.Title, timeutil.Format(c.DueAt), c.Timeout, strings.Join(checks.AllCommands(c), "\n"))
	if c.Script != "" {
		fmt.Fprintf(&b, "\nThe script is pinned to its content now (sha256 %s): if it changes, it is not run.\n", c.ScriptHash)
	}
	fmt.Fprintf(&b, "\nWhy the check exists: %s\n\nYou are asked because no rule of the agent allows:\n%s\n\n"+
		"Approve covers exactly these commands. The request does not expire: unanswered for 24 h, it moves to the agent's default chat.",
		c.Why, c.ApprovalWhy)
	return b.String()
}

// newCheckEngine builds a delegated agent's check engine, or nil when it has
// no reminder store (where checks are stored) or no shell-job runner.
func newCheckEngine(ag *agent.Agent, p setupParams, promptDeps backendPromptDeps) *checks.Engine {
	if p.reminderStore == nil || ag.ShellJobs == nil || ag.ShellJobs.Check == nil || ag.ShellJobs.Run == nil {
		return nil
	}
	store, err := memory.NewCheckStore(p.reminderStore)
	if err != nil {
		log.NewComponentLogger("agent:"+p.acfg.ID).Errorf("scheduled checks unavailable: %v", err)
		return nil
	}
	agentID, connMgr, jobs := p.acfg.ID, p.connMgr, ag.ShellJobs
	d := checks.Deps{
		AgentID: agentID,
		Store:   store,
		Judge:   jobs.Check,
		Run: func(ctx context.Context, sessionKey, command string, timeout time.Duration) usercmd.Result {
			res := jobs.Run(ctx, command, timeout)
			return ag.GuardCommandOutput(ctx, sessionKey, res)
		},
		Prompts:        checkPrompter{d: promptDeps},
		DefaultSession: promptDeps.defaultSession,
		WorkDir:        p.acfg.Workspace,
		Report: func(c memory.Check, sessionKey, brief string, done func(bool)) {
			if created, err := app.OpenSessionConversation(agentID, sessionKey); err != nil {
				log.NewComponentLogger("agent:"+agentID).Warnf("check #%d: no app chat for %s (%v) — its report runs in the background session", c.ID, sessionKey, err)
			} else if created {
				log.NewComponentLogger("agent:"+agentID).Infof("check #%d: opened an app chat for %s", c.ID, sessionKey)
			}
			deliverToSessionChatThen(ag, p.ctx, agent.TriggerScheduledCheck, connMgr, agentID, sessionKey, brief, nil, "",
				func(err error) { done(!errors.Is(err, agent.ErrShuttingDown)) })
		},
		Notify: func(sessionKey, text string) {
			deliverToSessionChat(ag, p.ctx, agent.TriggerScheduledCheck, connMgr, agentID, sessionKey,
				prompts.FormatInjectedMessage("CHECK DENIED", time.Now(), text), nil, "")
		},
	}
	if ts := p.todoStore; ts != nil {
		d.TodoExists = func(id int64) error {
			_, err := ts.Get(agentID, id)
			return err
		}
		d.CloseTodo = func(id int64, reason string) error { return ts.Complete(agentID, id, reason) }
	}
	return checks.New(p.ctx, d)
}

// checkTool is the tool table's check row: the engine is read per call,
// because the exec registry is built before the agent's rules are.
func checkTool(d *toolDeps) *tools.Tool {
	return checks.NewTool(func() *checks.Engine {
		if d.agLazy == nil {
			return nil
		}
		if ag := d.agLazy(); ag != nil {
			return ag.Checks
		}
		return nil
	})
}
