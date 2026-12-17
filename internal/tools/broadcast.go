// broadcast.go — the broadcast tool (#3486): one session messages every other
// open session at once.
//
// Dick's rulings (2026-12-17, via Cam, all on #3486):
//   - like send_to_session, but the target is every open session, the sender
//     excluded;
//   - no replies: the broadcast names the sender, and a recipient that wants
//     to answer calls send_to_session to that key itself;
//   - no host-wide "quiet" state or lease: a plain broadcast only;
//   - it arrives instantly (steered into a running turn, across agents too,
//     not held to the turn's end), and spawns do not get it: open sessions
//     only, and a parent relays to its own spawns.
//
// "Open sessions" are the chats in the app's shared open set (the tabs the
// user has open, session.OpenChatSessionKeys) of agents running in this
// gateway, less the session types that are not conversations of their own
// (BroadcastRecipient).

package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"foci/internal/session"
	"foci/internal/telemetry"
	"foci/shared/prompts"
)

// BroadcastDeps wires the broadcast tool.
type BroadcastDeps struct {
	// OpenSessions returns the session keys of every open session, across all
	// agents (the app's shared open set). An error refuses the broadcast: an
	// unreadable set must not read as "nobody to tell".
	OpenSessions func() (map[string]bool, error)
	// SessionType resolves a key to its session type (SessionTypeUnknown when
	// the index has no row). nil treats every key as unknown.
	SessionType CallerSessionTypeFn
	// AgentLive reports whether the agent that owns a session runs in this
	// gateway; a key of an agent that does not is not a recipient (nothing
	// could deliver to it). nil treats every agent as live.
	AgentLive func(agentID string) bool
	// Deliver injects the message into one recipient's session, its reply
	// going to that session's own chat (send_to_session's reply_to=session
	// path). origin.Broadcast is set, so the delivery skips the injection
	// holds whatever agent the recipient runs as.
	Deliver SessionNotifyFn
	// Notifier gives each recipient's state at send time (CheckTarget). nil:
	// every recipient counts as available.
	Notifier *AsyncNotifier
}

// BroadcastRecipient reports whether an open session of type t receives a
// broadcast. A spawn, a depth-mode leaf and the system session types never
// do (Dick 2026-12-17: "spawns don't get it: parents responsible for their
// spawns"). Chats, facets, independent sessions and legacy 'unknown' rows do.
func BroadcastRecipient(t session.SessionType) bool {
	return t != session.SessionTypeDepth && !t.IsOneshot()
}

// broadcastRecipients is the sorted recipient list: every open session that
// BroadcastRecipient accepts and whose agent is live, sender excluded.
func broadcastRecipients(open map[string]bool, sender string, typeOf CallerSessionTypeFn, agentLive func(string) bool) []string {
	out := make([]string, 0, len(open))
	for key := range open {
		if key == "" || key == sender {
			continue
		}
		t := session.SessionTypeUnknown
		if typeOf != nil {
			t = typeOf(key)
		}
		if !BroadcastRecipient(t) {
			continue
		}
		if agentLive != nil && !agentLive(session.AgentIDFromKey(key)) {
			continue
		}
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

// broadcastNote is the note a broadcast carries when it starts a turn of its
// own (the recipient was idle). %[1]s is the sender's session key.
const broadcastNote = "[SYSTEM INJECTION — a BROADCAST from another session (%[1]s) to every open session, NOT from your human. Your human has not seen it.\n\n" +
	"No reply goes back to the sender: what you write here goes to your own chat, as a normal reply does. If you need to answer the sender (for example, you are the one handling what it asks about), call `send_to_session` with session_key %[1]s yourself. " +
	"If it asks something of running work (for example, to keep the host quiet), it applies to your spawns too: relay it to them (`spawn_send`), as they do not receive broadcasts. " +
	"If it needs nothing from you or your human, respond with `[[NO_RESPONSE]]` and nothing else.]"

// broadcastNoteSteer is the note a broadcast carries when it folds into a turn
// already running: the same without the [[NO_RESPONSE]] instruction, which
// there could silence the running turn's answer to the human (#3114).
const broadcastNoteSteer = "[SYSTEM INJECTION — a BROADCAST from another session (%[1]s) to every open session, NOT from your human. Your human has not seen it. It arrived while you were working.\n\n" +
	"No reply goes back to the sender. If you need to answer it (for example, you are the one handling what it asks about), call `send_to_session` with session_key %[1]s. " +
	"If it asks something of running work (for example, to keep the host quiet), act on it now, and relay it to your spawns (`spawn_send`), as they do not receive broadcasts. " +
	"Otherwise carry on with your current work, and tell your human about it only if it matters to them.]"

// NewBroadcastTool creates the broadcast tool (#3486).
func NewBroadcastTool(d BroadcastDeps) *Tool {
	return &Tool{
		Name:        "broadcast",
		ExecExport:  true,
		StdinParam:  "message",
		Description: "Send one message to every other open session (the chats open in the app, of every agent), at once. It arrives immediately, folded into a recipient's running turn if it has one. Spawns do not receive it: relay to your own spawns with spawn_send. No reply comes back: the message names you, and a recipient that needs to answer uses send_to_session. Use it for news every session should act on, e.g. 'I need the host quiet for 10 min' / 'done, go ahead', or 'is anyone handling this CI error?'.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"message": {
					"type": "string",
					"description": "What to tell every other open session."
				}
			},
			"required": ["message"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				Message string `json:"message"`
			}](params)
			if err != nil {
				return ToolResult{}, err
			}
			if strings.TrimSpace(p.Message) == "" {
				return ToolResult{}, fmt.Errorf("message is required")
			}
			if err := refuseCrossAgentSpawnMessage(ctx, "broadcast"); err != nil {
				return ToolResult{}, err
			}
			sender := SessionKeyFromContext(ctx)
			// The #1409 bar, as send_to_session has it: a reflection pass or
			// a keepalive turn messages no other session.
			if sender != "" && d.SessionType != nil && d.SessionType(sender).IsBarredFromSessionSend() {
				return ToolResult{}, errors.New("broadcast is disabled in reflection/keepalive branches: you cannot message other sessions")
			}
			// An API character spawn sends from its own identity, as its
			// send_to_session does (#2676).
			if self, ok := spawnSelfFrom(ctx); ok {
				sender = self.key
			}
			if d.OpenSessions == nil || d.Deliver == nil {
				return ToolResult{}, errors.New("broadcast: this agent has no session delivery")
			}
			open, err := d.OpenSessions()
			if err != nil {
				return ToolResult{}, fmt.Errorf("broadcast: could not read the open sessions: %w", err)
			}
			recipients := broadcastRecipients(open, sender, d.SessionType, d.AgentLive)
			if len(recipients) == 0 {
				broadcastLog.Infof("from=%s: no other open session (open set %d)", sender, len(open))
				return TextResult("No other open session to broadcast to; nothing was sent."), nil
			}

			now := time.Now()
			tag := "BROADCAST FROM SESSION " + sender
			tagged := prompts.FormatInjectedMessage(tag, now, p.Message, fmt.Sprintf(broadcastNote, sender))
			steer := prompts.FormatInjectedMessage(tag, now, p.Message, fmt.Sprintf(broadcastNoteSteer, sender))

			var sent, held, skipped []string
			for _, key := range recipients {
				why, cerr := d.Notifier.CheckTarget(key)
				if cerr != nil {
					// An archived chat (#3024) or an agent gone since the
					// open set was read: nobody would see it.
					skipped = append(skipped, fmt.Sprintf("%s (%v)", key, cerr))
					continue
				}
				origin := NewAgentOrigin(sender, p.Message)
				origin.SteerText = steer
				origin.Broadcast = true
				telemetry.LinkPending(key, sender)
				d.Deliver(key, tagged, &origin)
				sent = append(sent, key)
				if why != "" {
					held = append(held, fmt.Sprintf("%s: %s", key, why))
				}
			}
			broadcastLog.Infof("from=%s to=%d sessions %v held=%d skipped=%d len=%d", sender, len(sent), sent, len(held), len(skipped), len(p.Message))

			var b strings.Builder
			if len(sent) == 0 {
				b.WriteString("Nothing was sent: no open session could take it.")
			} else {
				fmt.Fprintf(&b, "Broadcast to %d open session(s): %s. No reply comes back; a recipient that needs to answer will use send_to_session.", len(sent), strings.Join(sent, ", "))
			}
			if len(held) > 0 {
				b.WriteString("\n⚠️ These cannot run a turn now; they get it when they can: " + strings.Join(held, "; "))
			}
			if len(skipped) > 0 {
				b.WriteString("\nNot sent to: " + strings.Join(skipped, "; "))
			}
			return TextResult(b.String()), nil
		},
	}
}
