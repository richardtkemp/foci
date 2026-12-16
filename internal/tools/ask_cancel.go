package tools

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Agent-side cancel of a posted ask (#3464).
//
// An agent withdraws an ask it posted with {"cancel": "<request_id>"} (shell:
// foci_ask --cancel <request_id>). Rulings (Dick 2026-12-16): the agent learns of
// the cancel from the tool result only, with no separate notice and so no
// extra turn; answers already given to a part-answered ask are NOT delivered.

// askEnd names how an ask ended. It is recorded per request id so that a later
// cancel of an ask that already ended reports how it ended, instead of an error
// that hides the state.
type askEnd string

const (
	endAnswered       askEnd = "answered"
	endCompletedEarly askEnd = "completed_early"    // /complete delivered the answered subset
	endUserCancelled  askEnd = "cancelled_by_user"  // the user's Cancel button
	endAgentCancelled askEnd = "cancelled_by_agent" // this tool's cancel
	endExpired        askEnd = "expired"
	endDropped        askEnd = "dropped"             // could not be shown to anyone
	endClosed         askEnd = "closed_with_session" // the session itself closed (#3000)
)

// endedAsk is the record of one resolved ask. SessionKey is kept so that only
// the asking session can learn how its ask ended.
type endedAsk struct {
	SessionKey string    `json:"session_key"`
	How        askEnd    `json:"how"`
	At         time.Time `json:"at"`
}

// askEndedMetaKey is the agent_metadata key the ended records persist under.
const askEndedMetaKey = "ask_ended"

// recordEndLocked records how requestID ended and prunes records older than
// pendingAskTTL (an ask cannot outlive that, so neither can a cancel of it).
// Caller holds a.mu; persistLocked writes the change.
func (a *askState) recordEndLocked(requestID, sessionKey string, how askEnd, at time.Time) {
	a.ended[requestID] = endedAsk{SessionKey: sessionKey, How: how, At: at}
	cutoff := at.Add(-pendingAskTTL)
	for id, e := range a.ended {
		if e.At.Before(cutoff) {
			delete(a.ended, id)
		}
	}
	a.endedDirty = true
}

// persistEndedLocked writes the ended records if they changed. Caller holds a.mu
// and has checked a.store. Best-effort like persistLocked.
func (a *askState) persistEndedLocked() {
	if !a.endedDirty {
		return
	}
	data, err := json.Marshal(a.ended) //nolint:gosec // G117: session_key is a session routing id, not a credential
	if err != nil {
		askLog.Warnf("marshal ended asks: %v", err)
		return
	}
	if err := a.store.SetAgentMetadata(a.agentID, askEndedMetaKey, string(data)); err != nil {
		askLog.Warnf("persist ended asks: %v", err)
		return
	}
	a.endedDirty = false
}

// restoreEnded loads the ended records persisted before a restart, dropping
// those older than pendingAskTTL.
func (a *askState) restoreEnded() {
	raw, err := a.store.GetAgentMetadata(a.agentID, askEndedMetaKey)
	if err != nil || raw == "" {
		return
	}
	var saved map[string]endedAsk
	if err := json.Unmarshal([]byte(raw), &saved); err != nil {
		askLog.Warnf("unmarshal ended asks: %v", err)
		return
	}
	cutoff := time.Now().Add(-pendingAskTTL)
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, e := range saved {
		if !e.At.Before(cutoff) {
			a.ended[id] = e
		}
	}
}

// errOtherSessionsAsk refuses a cancel of an ask that belongs to another
// session. It says nothing about that ask's state.
func errOtherSessionsAsk(requestID string) error {
	return fmt.Errorf("ask %s belongs to another session: you can cancel only the asks this session posted", requestID)
}

// cancelByAgent withdraws the ask requestID on behalf of the agent in
// sessionKey and returns the tool result.
//
// A live ask is removed from the registry, its prompt is removed from the app
// (WithRemove) and closed on a chat platform (closeMsg disables the buttons),
// and the session's next queued ask is presented. The tool result is the
// agent's only notice (no separate delivery, no extra turn). A queued ask was never shown, so only the registry changes.
// Answers already given are discarded (ruling: not delivered).
//
// An ask that already ended reports how ("already_ended"); a well-formed id of
// this agent with no record reports "not_pending". Another session's ask and an
// id that is not this agent's ask are errors.
func (a *askState) cancelByAgent(sessionKey, requestID string) (map[string]any, error) {
	if requestID == "" {
		return nil, fmt.Errorf("cancel: a request id is required (the request_id foci_ask returned)")
	}
	a.mu.Lock()
	p := a.byReqID[requestID]
	if p == nil {
		e, ok := a.ended[requestID]
		a.mu.Unlock()
		switch {
		case ok && e.SessionKey != sessionKey:
			return nil, errOtherSessionsAsk(requestID)
		case ok:
			return map[string]any{
				"status":     "already_ended",
				"request_id": requestID,
				"ended":      string(e.How),
				"ended_at":   e.At.UTC().Format(time.RFC3339),
				"note":       "Nothing to cancel: this ask had already ended (" + strings.ReplaceAll(string(e.How), "_", " ") + ").",
			}, nil
		case strings.HasPrefix(requestID, "ask-"+a.agentID+"-"):
			return map[string]any{
				"status":     "not_pending",
				"request_id": requestID,
				"note":       "Nothing to cancel: no ask with this id is pending. It ended more than 24 h ago or before records were kept, or was never posted.",
			}, nil
		default:
			return nil, fmt.Errorf("cancel: %q is not a request id of one of your asks (expected ask-%s-…)", requestID, a.agentID)
		}
	}
	if p.sessionKey != sessionKey {
		a.mu.Unlock()
		return nil, errOtherSessionsAsk(requestID)
	}
	answered, total, queued := p.acc.Index(), p.acc.Total(), p.queued
	msgID := ""
	if !queued {
		idx := answered
		if p.batched {
			idx = 0 // a batched form is addressed by question 0's id (tryPresentBatch)
		}
		msgID = questionMsgID(requestID, idx)
	}
	a.removeLocked(p, endAgentCancelled)
	a.persistLocked()
	a.mu.Unlock()

	askLog.Infof("session=%s req=%s ask cancelled by the agent (%d/%d answered, queued=%v)", sessionKey, requestID, answered, total, queued)
	if msgID != "" {
		// Remove first: on the app the prompt is deleted on every device. Then
		// close: a chat platform's buttons are edited away and the platform's
		// callback entry is dropped; on the app the prompt is already gone, so
		// the edit is a no-op.
		if a.remove != nil {
			a.remove(sessionKey, msgID)
		}
		if a.closeMsg != nil {
			a.closeMsg(msgID, "❌ Cancelled by the agent")
		}
	}
	a.promoteQueued(sessionKey)

	note := "Cancelled and removed from the user's screen."
	if queued {
		note = "Cancelled. It was queued and never shown to the user."
	}
	if answered > 0 {
		note += fmt.Sprintf(" The %d answer(s) already given are discarded.", answered)
	}
	return map[string]any{
		"status":     "cancelled",
		"request_id": requestID,
		"answered":   answered,
		"questions":  total,
		"was_queued": queued,
		"note":       note,
	}, nil
}
