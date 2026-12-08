package app

import (
	"foci/internal/fap"
)

// chatMetaConvPinned is the chat_metadata key holding a conversation's roster
// pin (#2313), alongside "draft", "last_read", "pins" and "scroll". The value
// is "1" for pinned, "0" for explicitly unpinned; an empty string means never
// written. This is the CONVERSATION pin (the roster's sort-to-top flag); the
// pinned MESSAGE set is chatMetaPins (pins.go).
const chatMetaConvPinned = "conv_pinned"

// encodeConvPin renders a pin state for storage. The inverse of decodeConvPin.
func encodeConvPin(pinned bool) string {
	if pinned {
		return "1"
	}
	return "0"
}

// decodeConvPin parses a stored pin state. known is false for an empty or
// unrecognised value: no writer of ours can produce one, so treating it as
// "the server cannot say" rather than "unpinned" can never wipe a device's
// local-only pin off a hand-corrupted row.
func decodeConvPin(v string) (pinned, known bool) {
	switch v {
	case "1":
		return true, true
	case "0":
		return false, true
	}
	return false, false
}

// conversationPinned reports this conversation's roster pin and whether the
// server knows at all: known=false means the key was never written (or there
// is no session index to ask), which a caller must treat as "cannot say",
// never as "explicitly unpinned". err means the stored value could not be
// read — a third state, distinct from both, so a decision never has to guess
// through a storage hiccup. Consumers: the auto-close sweep (#1243), which
// exempts pinned chats and keeps a chat whose pin it could not read; the
// server-side auto-archive sweep (#1159) will need the same exemption.
func (h *Hub) conversationPinned(b *convBinding) (pinned, known bool, err error) {
	idx := h.deps.SessionIndex
	if idx == nil {
		return false, false, nil
	}
	v, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, chatMetaConvPinned)
	if err != nil {
		return false, false, err
	}
	pinned, known = decodeConvPin(v)
	return pinned, known, nil
}

// handleConvPin persists the roster's CONVERSATION pin and mirrors it to the
// user's other devices — the scroll mirror's shape exactly (#2313): a scalar
// last-write-wins store plus a fan-out that skips the sender. Not a
// read-modify-write, so there is no lock (contrast handlePin, whose pinsMu
// exists only because pin sets fold). Fire-and-forget: ConvPinPut is not
// conversation-reliability-scoped (see inboundConvID), so there is no ack.
func (h *Hub) handleConvPin(client *wsClient, f fap.ConvPinPut) {
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		return
	}
	if idx := h.deps.SessionIndex; idx != nil {
		if err := idx.SetChatMetadata(b.agent(), "app", b.chatID, chatMetaConvPinned, encodeConvPin(f.Pinned)); err != nil {
			appLog.Warnf("convpin %s: persist: %v", f.ConversationID, err)
		}
	}
	h.broadcastExcept(client, fap.ConvPinSync{ConversationID: f.ConversationID, Pinned: f.Pinned})
}
