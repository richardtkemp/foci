package main

import (
	"errors"
	"fmt"
	"os"

	"foci/internal/app"
	"foci/internal/log"
	"foci/internal/platform"
)

// approval_prompt.go is the one presenter of the gateway's own approval
// prompts: askgw questions (sudo approvals, #2707) and agent requests that
// change the config (config changes, /agents new and /agents rename from an
// agent's shell). Such a prompt belongs to no conversation, so the foci app
// shows it app-wide, as a dialog over whatever is on screen. Only when no app
// device can show it does it go to the agent's default chat, so an approval
// is never invisible.

// appPromptFn shows a prompt app-wide (app.PresentAskgwPrompt); false means it
// was not shown. host is the host the ask came from (#2800).
type appPromptFn func(id, header, text, host, source string, noWait bool, buttons []platform.ButtonChoice, onChoice func(data string)) bool

// approvalPrompt is one prompt for showApprovalPrompt.
type approvalPrompt struct {
	id, header, text string
	// host and source (#2800, #3156) are used only by the app dialog.
	host, source string
	// noWait drops the dialog's 3 s wait before it takes a choice
	// (fap.AskgwPrompt.NoWait).
	noWait  bool
	buttons []platform.ButtonChoice
	// agentID and sessionKey name the chat the prompt falls back to.
	agentID, sessionKey string
	// onApp receives the choice made in the app dialog, on the device's
	// socket goroutine. The dialog closes on the answer: there is no message
	// to edit.
	onApp func(data string)
	// onChat receives the button pressed in the chat and returns the text the
	// message is edited to; onExpire runs if the chat prompt expires unanswered.
	onChat   platform.ButtonCallback
	onExpire func()
}

// errApprovalRefused: the chat's platform cannot show approval prompts
// (platform.ApprovalRefuser); the request was denied and the chat told.
var errApprovalRefused = errors.New("the chat's platform cannot show approval prompts")

// showApprovalPrompt shows p app-wide, else in p's chat. msgID is the chat
// message's platform id, empty for an app-wide prompt. On an error nothing is
// shown and nothing is pending.
func showApprovalPrompt(appPresent appPromptFn, connMgr platform.ConnectionManager, logger *log.ComponentLogger, p approvalPrompt) (msgID string, err error) {
	if appPresent(p.id, p.header, p.text, p.host, p.source, p.noWait, p.buttons, p.onApp) {
		return "", nil
	}
	resolve := connResolver(connMgr, p.sessionKey, p.agentID)
	conn := resolve()
	if conn == nil {
		return "", fmt.Errorf("no chat connection for %s", p.sessionKey)
	}
	if refuseApproval(logger, conn, p.sessionKey, p.id, p.header) {
		return "", errApprovalRefused
	}
	return platform.SendInteractiveMessageWithID(resolve, p.id, p.header, p.text, p.buttons, p.onChat, p.onExpire)
}

// closeApprovalPrompt withdraws a prompt showApprovalPrompt showed: the app
// dialog closes on every device, a chat message is edited to finalText.
func closeApprovalPrompt(id, finalText string) error {
	if app.CloseAskgwPrompt(id) {
		return nil
	}
	return platform.CancelInteractiveMessage(id, finalText)
}

// agentRequest is an agent's request for the user to approve or deny.
type agentRequest struct {
	agentID          string // the requesting agent
	id, header, text string
	noWait           bool // see approvalPrompt
	// onAnswer acts on the answer, off the caller's goroutine when it came
	// from the app. It returns the text a chat prompt is edited to.
	onAnswer func(approve bool) string
	onExpire func()
}

// showAgentRequest shows r with Approve and Deny buttons. The fallback chat is
// the requesting agent's default one.
func showAgentRequest(appPresent appPromptFn, agents *agentRegistry, connMgr platform.ConnectionManager, logger *log.ComponentLogger, r agentRequest) error {
	inst, _ := agents.Get(r.agentID)
	if inst == nil {
		return fmt.Errorf("unknown agent %q", r.agentID)
	}
	const approve = "approve"
	host, _ := os.Hostname()
	_, err := showApprovalPrompt(appPresent, connMgr, logger, approvalPrompt{
		id: r.id, header: r.header, text: r.text, host: host, noWait: r.noWait,
		buttons:    []platform.ButtonChoice{{Label: "Approve", Data: approve}, {Label: "Deny", Data: "deny"}},
		agentID:    r.agentID,
		sessionKey: defaultSessionKeyFor(inst.ag, r.agentID),
		// Approving can write files or start an agent: not on the socket goroutine.
		onApp:    func(data string) { go r.onAnswer(data == approve) },
		onChat:   func(c platform.ButtonChoice) string { return r.onAnswer(c.Data == approve) },
		onExpire: r.onExpire,
	})
	return err
}
