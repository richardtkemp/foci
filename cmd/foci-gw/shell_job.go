package main

// Shell jobs (#3286): the gateway half of tools.ShellJobTool. A depth leaf's
// shell job runs a command in foci, so its command is checked here against the
// agent's own rules (the outer foci_shell_job call is auto-approved like every
// foci_* function, so without this check the tool would be a new privilege
// path), and a command no rule allows is put to the user in the app (Dick
// 2026-11-26: "Ask me in the app").

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/delegator/autoapprove"
	"foci/internal/delegator/pretool"
	"foci/internal/log"
	"foci/internal/platform"
	"foci/internal/tools"
	"foci/internal/tools/shell"
	"foci/internal/usercmd"
)

// shellJobRules is what a shell job's command is judged by: the agent's own
// rules, as its backend judges a Bash call.
type shellJobRules struct {
	// runner refuses a blocked path or a {{secret:}} template (CheckJob).
	runner *shell.UserRunner
	// autoApprove are the agent's compiled auto-approve rules
	// (buildAutoApproveRules), matched under env: the environment the job's
	// command runs with, so a rule's variable expansion sees what the
	// command will see (autoapprove.MatchWithEnv).
	autoApprove []autoapprove.Rule
	env         map[string]string
	// preTool returns the agent's PreToolUse deny rules (nil: its backend
	// has none, CapPreToolRules); read at each check, so a config edit
	// applies at once.
	preTool func() []pretool.Rule
	// workDir is the command's cwd, for a rule's cwd patterns.
	workDir string
}

// check judges command: refused by a deny rule (a blocked path, a detaching
// command, a PreToolUse deny rule), allowed by an auto-approve rule, or else
// put to the user.
func (r shellJobRules) check(_, command string) tools.ShellJobCheck {
	if r.runner != nil {
		if err := r.runner.CheckJob(command); err != nil {
			return tools.ShellJobCheck{Verdict: tools.ShellJobDeny, Reason: err.Error()}
		}
	}
	input, err := json.Marshal(map[string]string{"command": command})
	if err != nil {
		return tools.ShellJobCheck{Verdict: tools.ShellJobDeny, Reason: "the command could not be encoded: " + err.Error()}
	}
	deny := shellJobDetachRules()
	if r.preTool != nil {
		deny = append(deny, r.preTool()...)
	}
	if m := pretool.Match(deny, pretool.Call{Tool: "Bash", Input: input, Cwd: r.workDir}); m.Rule != nil {
		return tools.ShellJobCheck{Verdict: tools.ShellJobDeny, Reason: fmt.Sprintf("rule %s refuses it: %s", m.Rule.Name, m.Rule.Reason)}
	}
	ok, veto := autoapprove.MatchWithEnv(r.autoApprove, "Bash", input, r.env)
	if ok {
		return tools.ShellJobCheck{Verdict: tools.ShellJobAllow}
	}
	why := "no auto-approve rule of this agent allows the command"
	if veto != "" {
		// veto says itself whether a rule matched: a substitutability veto
		// does, a hint (e.g. bash <script-file>, #3346) does not.
		why = veto
	}
	return tools.ShellJobCheck{Verdict: tools.ShellJobAsk, Reason: why}
}

// shellJobDetachRules are the deny rules a shell job's command is checked
// against on top of the agent's own: a job may not leave a process running
// after it ends, where nothing tracks, stops or reports it.
func shellJobDetachRules() []pretool.Rule {
	return pretool.DetachRules("shell_job_", func(what string) string {
		return "a shell job may not detach a process from itself (" + what + "): nothing would track, stop or report it once the job ends. Run the command in the job's foreground"
	})
}

// shellJobApprover puts a shell job to the user (#3286): an Allow / Deny
// prompt in the chat of the session that started it, or, when that chat
// cannot show it, the next chat up (promptTargets, as a backend's approval
// prompt goes).
type shellJobApprover struct {
	d backendPromptDeps
}

// shellJobApproveData are the prompt's two choices.
const (
	shellJobAllowData = "allow"
	shellJobDenyData  = "deny"
)

// approve shows the request and waits for the answer, the prompt's expiry,
// or ctx's end: the job was stopped, or its timeout passed with no answer
// (ctx's deadline, #3418). Either way the prompt is withdrawn.
func (a shellJobApprover) approve(ctx context.Context, req tools.ShellJobApproval) (bool, string) {
	logger := log.NewComponentLogger("agent:" + a.d.agentID)
	reqID := "shelljob-" + req.ID
	type answer struct {
		ok  bool
		why string
	}
	answered := make(chan answer, 1)
	give := func(a answer) {
		select {
		case answered <- a:
		default:
		}
	}
	summary := "Shell job " + req.Name
	onClick := func(c platform.ButtonChoice) string {
		if c.Data == shellJobAllowData {
			give(answer{true, "approved"})
			return "✅ Allowed: " + summary
		}
		give(answer{false, "the user denied it"})
		return "❌ Denied: " + summary
	}
	onExpire := func() { give(answer{false, "the request expired before the user answered it"}) }
	buttons := []platform.ButtonChoice{{Label: "Allow", Data: shellJobAllowData}, {Label: "Deny", Data: shellJobDenyData}}
	body := shellJobPromptText(req)

	_, _, refused, err := postApprovalPrompt(a.d, logger, req.SessionKey, reqID, summary, body, buttons, onClick, onExpire)
	if refused {
		return false, "this chat's platform cannot show approval prompts"
	}
	if err != nil {
		logger.Warnf("shell job=%s session=%s: approval could not be shown in any chat (%v) — not run", req.ID, req.SessionKey, err)
		return false, "foci could not show the request to the user in any chat (" + err.Error() + ")"
	}
	logger.Infof("shell job=%s session=%s: approval asked", req.ID, req.SessionKey)
	select {
	case r := <-answered:
		return r.ok, r.why
	case <-ctx.Done():
		why := "the job was stopped"
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			why = fmt.Sprintf("nobody approved it within its timeout (%s)", req.Timeout)
		}
		if err := platform.CancelInteractiveMessage(reqID, "❌ "+summary+": withdrawn, "+why); err != nil {
			logger.Warnf("shell job=%s: withdraw prompt: %v", req.ID, err)
		}
		return false, why
	}
}

// postApprovalPrompt shows an Allow / Deny request from sessionKey: in its
// own chat, or, when that chat cannot show it, the next chat up
// (promptTargets, as a backend's approval prompt goes). It returns the
// session whose chat shows it and the prompt's platform message id. refused
// is true when the first chat that has a connection is on a platform that
// cannot show approval prompts (refuseApproval has told it so); err names
// every chat that failed when none could show it. Shell jobs (#3286) and
// scheduled checks (#3504) ask through it.
func postApprovalPrompt(d backendPromptDeps, logger *log.ComponentLogger, sessionKey, reqID, summary, body string,
	buttons []platform.ButtonChoice, onClick platform.ButtonCallback, onExpire func()) (shownIn, msgID string, refused bool, err error) {
	var failures []string
	for _, target := range promptTargets(d, sessionKey) {
		chatAgent := chatAgentID(target, d.agentID)
		resolve := connResolver(d.connMgr, target, chatAgent)
		conn := resolve()
		if conn == nil {
			failures = append(failures, target+": no connection")
			continue
		}
		if refuseApproval(logger, conn, sessionKey, reqID, summary) {
			return "", "", true, nil
		}
		text := prependRequestOrigin(d.sessionIdx, chatAgent, conn, sessionKey, body)
		if target != sessionKey {
			text = "From session " + sessionKey + " (its own chat cannot show this request).\n\n" + text
		}
		id, serr := platform.SendInteractiveMessageWithID(resolve, reqID, summary, text, buttons, onClick, onExpire)
		if serr != nil {
			failures = append(failures, fmt.Sprintf("%s: %v", target, serr))
			continue
		}
		logger.Infof("approval request %s from session %s shown in %s", reqID, sessionKey, target)
		return target, id, false, nil
	}
	if len(failures) == 0 {
		failures = append(failures, "no chat to show it in")
	}
	return "", "", false, errors.New(strings.Join(failures, "; "))
}

// shellJobPromptText is the body of a shell job's approval prompt.
func shellJobPromptText(req tools.ShellJobApproval) string {
	return fmt.Sprintf("🐚 **Shell job %q wants to run a command** in the background, with no model, for up to %s:\n\n```\n%s\n```\n\n%s. Allow it? Unanswered after %s, the request is withdrawn and the command is not run.",
		req.Name, req.Timeout, req.Command, upperFirst(req.Why), req.Timeout)
}

// upperFirst capitalises s's first byte (an ASCII reason).
func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}

// newShellJobEnv is a delegated agent's tools.ShellJobEnv: rules judge each
// command, approver asks the user, and runner runs it under the job's own
// timeout. nil without a runner.
func newShellJobEnv(runner *shell.UserRunner, rules shellJobRules, approver shellJobApprover) *tools.ShellJobEnv {
	if runner == nil {
		return nil
	}
	return &tools.ShellJobEnv{
		Check:   rules.check,
		Approve: approver.approve,
		Run: func(ctx context.Context, command string, timeout time.Duration) usercmd.Result {
			return runner.RunFor(ctx, command, timeout)
		},
	}
}
