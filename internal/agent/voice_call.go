package agent

import (
	"strings"

	"foci/internal/jitmemory"
)

// TriggerVoiceCall is the trigger of a turn a live voice call starts in its
// chat (#3465): a task the call's voice agent handed off, or the record of a
// call that ended. [meta] via= shows it as "voice-call".
const TriggerVoiceCall = "voice_call"

// CallJIT runs just-in-time memory on one line of a live voice call (#3465
// R8) in the call's chat session, and returns the notes for the call's voice
// model ("" when the feature is off for the agent, nothing is relevant, or the
// run fails). The external judge always judges: a fork of the chat's session
// would not hold the call, whose words reach the agent only in a handoff.
// The notes carry the facts alone (#3476 J1): the voice model must not act
// on a text-chat directive such as WikiFixLine.
func (a *Agent) CallJIT(sessionKey string, role jitmemory.Role, text string) string {
	s, on := a.jitSettings()
	if !on || strings.TrimSpace(text) == "" {
		return ""
	}
	ctx, cancel := jitRunCtx(s)
	defer cancel()
	out := a.JIT.Run(ctx, jitmemory.Request{SessionKey: sessionKey, Role: role, Text: text, Settings: s, FactsOnly: true})
	if out.Injection != "" {
		a.JIT.SetDelivery(out.RunID, jitmemory.DeliveryVoiceCall)
	}
	return out.Injection
}
