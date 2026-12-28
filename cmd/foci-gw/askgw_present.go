package main

import (
	"errors"

	"foci/internal/askgw"
	"foci/internal/platform"
	"foci/internal/question"
)

// askgwPresentFn builds askgw's PresentFn over showApprovalPrompt: app-wide
// first (#2707), else the routed agent's chat. An app-wide prompt returns an
// empty platform msgID, so a later `notify` goes to notifyFallback: there is
// no chat message to edit.
//
// An ask whose chat's platform cannot show approval prompts
// (platform.ApprovalRefuser, Slack until #2459 part C) fails closed:
// PresentRefused makes the askgw server deny it at once (the requester
// receives the dismissal frame — no answer, nothing approved). PresentFailed
// resolves it unavailable. Neither leaves anything pending.
func askgwPresentFn(appPresent appPromptFn, connMgr platform.ConnectionManager) askgw.PresentFn {
	return func(agentID, sessionKey, msgID, text, summary, origin, source string, choices []question.Choice, onResponse func(data string)) (string, askgw.PresentOutcome) {
		platformMsgID, err := showApprovalPrompt(appPresent, connMgr, askgwLog, approvalPrompt{
			id: msgID, header: summary, text: text, host: origin, source: source,
			buttons:    askgwButtons(choices),
			agentID:    agentID,
			sessionKey: sessionKey,
			onApp:      onResponse,
			onChat: func(choice platform.ButtonChoice) string {
				onResponse(choice.Data)
				if choice.Data == question.CancelData {
					return "❌ Cancelled"
				}
				return "✅ " + choice.Label
			},
			onExpire: func() { onResponse(question.CancelData) },
		})
		switch {
		case errors.Is(err, errApprovalRefused):
			return "", askgw.PresentRefused
		case err != nil:
			return "", askgw.PresentFailed
		}
		return platformMsgID, askgw.Presented
	}
}

// askgwButtons maps askgw's question choices onto platform buttons.
func askgwButtons(choices []question.Choice) []platform.ButtonChoice {
	buttons := make([]platform.ButtonChoice, len(choices))
	for i, c := range choices {
		buttons[i] = platform.ButtonChoice{Label: c.Label, Data: c.Data}
	}
	return buttons
}
