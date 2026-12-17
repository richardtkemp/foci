package tools

import "foci/internal/session"

// AgentOrigin identifies the sending side of an agent-to-agent message
// (send_to_session): the calling session's key, the agent id parsed from that
// key, and the caller's raw message text — before prompts.FormatInjectedMessage
// wraps it in the "[SYSTEM INJECTION …]" note the receiving agent sees.
//
// It rides the delivery request through the notifier seam (InjectAgentMessage)
// and SessionNotifyFn, and is what the receiving chat's chit is built from.
// The injection's trigger name cannot tell an agent message from the async
// tool results, tmux watches and plan commands that share the plumbing, so a
// non-nil origin IS the discriminator: every non-agent injection path delivers
// with a nil origin and stays chit-free (#1286).
type AgentOrigin struct {
	// SessionKey is the CALLING session's key. Empty for an exec-bridge call
	// with no session in context — the chit then carries no sender fields.
	SessionKey string
	// AgentID is the calling session's agent id, parsed from SessionKey;
	// empty when the key does not parse.
	AgentID string
	// Text is the caller's raw message parameter.
	Text string
	// ChildName is the sending child's name, set by send_to_spawner (the
	// spawn's name, #2836): the chit then reads "from <ChildName>". Empty
	// otherwise; app.DeliverAgentMessage then asks ChildName whether the
	// sender is a named child of the receiving session.
	ChildName string
	// NotifyCaller is set by send_to_session when the calling session can take
	// a later notice: it is told when the target cannot process the message
	// (#2892). Off for a oneshot caller, whose only channel is the tool result,
	// and for every other sender.
	NotifyCaller bool
	// CallerTold is set when the tool result already told the caller that the
	// target is unavailable, so the same condition is not told twice.
	CallerTold bool
	// SteerText is the message as it goes when it folds into a turn that is
	// already running (#3114): the delivered message without its "reply
	// [[NO_RESPONSE]] if nothing is needed" instruction, which in a running
	// turn could silence that turn's answer to the human. Empty: the folded
	// message is the delivered one unchanged.
	SteerText string
	// Broadcast is set by the broadcast tool (#3486): the message goes to
	// every open session and arrives at once, steered into a running turn
	// across agents too (Dick 2026-12-17: "arrives instantly"), so it skips
	// the injection holds wherever it goes (cmd/foci-gw skipHoldsWithin).
	Broadcast bool
}

// NewAgentOrigin builds an AgentOrigin, deriving the agent id from sessionKey.
func NewAgentOrigin(sessionKey, text string) AgentOrigin {
	return AgentOrigin{SessionKey: sessionKey, AgentID: agentIDOf(sessionKey), Text: text}
}

// agentIDOf parses the agent id out of a session key, or "" when the key does
// not parse.
func agentIDOf(sessionKey string) string {
	if sk, err := session.ParseSessionKey(sessionKey); err == nil {
		return sk.AgentID
	}
	return ""
}
