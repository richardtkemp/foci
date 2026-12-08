package app

import (
	"foci/internal/fap"
)

// The connect syncs: after a hello, the stored per-conversation state (read
// watermark, draft, scroll position, message pins, conversation pin) of every
// live conversation is replayed to the socket, so a device that was offline
// during a change catches up.
//
// Two shapes (#3408). A client that advertised featureSyncSnapshots gets each
// kind as ONE snapshot frame (fap.ReadSnapshot …), and archived conversations
// are left out of it. Any other client gets one .sync frame per conversation,
// archived included, as before. On the work Mac the per-conversation shape
// was 1,250 read + 1,446 draft + 1,277 scroll frames per connect, which
// filled the 256-frame send queue and stalled the socket (#3407's connect
// burst line).
//
// An archived conversation left out of the burst gets its state on that
// socket when it is unarchived (pushArchivedSyncAll) or the device views it
// (handleViewingPut → pushArchivedSyncTo). Live changes reach every socket
// either way: broadcastExcept never filters by archived state.

// readSyncFor is b's stored read watermark. An empty watermark carries
// nothing and is not replayed.
func (h *Hub) readSyncFor(b *convBinding) (fap.ReadSync, bool) {
	v, ok := h.chatMeta(b, "last_read")
	if !ok || v == "" {
		return fap.ReadSync{}, false
	}
	return fap.ReadSync{ConversationID: b.convID, MessageID: v}, true
}

// draftSyncFor is b's stored draft. An empty draft IS replayed: it is how a
// clear reaches a device that was offline during it.
func (h *Hub) draftSyncFor(b *convBinding) (fap.DraftSync, bool) {
	v, ok := h.chatMeta(b, "draft")
	if !ok {
		return fap.DraftSync{}, false
	}
	return fap.DraftSync{ConversationID: b.convID, Text: v}, true
}

// scrollSyncFor is b's stored scroll position. A chat that never had a
// position written has nothing to say, and replaying it as one would override
// every device's own local restore on the first hello; an unreadable one is
// skipped too (#2144).
func (h *Hub) scrollSyncFor(b *convBinding) (fap.ScrollSync, bool) {
	v, ok := h.chatMeta(b, chatMetaScroll)
	if !ok || v == "" {
		return fap.ScrollSync{}, false
	}
	s, ok := decodeScroll(v)
	if !ok {
		return fap.ScrollSync{}, false
	}
	return fap.ScrollSync{ConversationID: b.convID, MessageID: s.MessageID, Following: s.Following}, true
}

// convPinSyncFor is b's stored conversation pin (#2313).
//
// A never-written pin is NOT replayed, for the same reason as a never-written
// message pin set (pinSyncFor). An unpinned conversation stores "0", a
// NON-empty value, so an unpin still reaches a device that was offline for
// it. A truly empty value means no device has written this conversation's pin
// since the mirror shipped; the conversation pin was a per-device preference
// before it (#1882), so replaying that as "unpinned" would clear pins the
// server has never heard of. Skipping it lets the local pin stand until the
// next pin or unpin writes the key.
func (h *Hub) convPinSyncFor(b *convBinding) (fap.ConvPinSync, bool) {
	v, ok := h.chatMeta(b, chatMetaConvPinned)
	if !ok || v == "" {
		return fap.ConvPinSync{}, false
	}
	pinned, known := decodeConvPin(v)
	if !known {
		return fap.ConvPinSync{}, false
	}
	return fap.ConvPinSync{ConversationID: b.convID, Pinned: pinned}, true
}

// chatMeta reads one chat_metadata value of b's chat. false = no store, or
// the read failed.
func (h *Hub) chatMeta(b *convBinding, key string) (string, bool) {
	idx := h.deps.SessionIndex
	if idx == nil {
		return "", false
	}
	v, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, key)
	if err != nil {
		return "", false
	}
	return v, true
}

// syncBindings lists the conversations a connect sync covers for client:
// every live one, less the archived ones for a featureSyncSnapshots client.
func (h *Hub) syncBindings(client *wsClient) []*convBinding {
	h.mu.RLock()
	bindings := make([]*convBinding, 0, len(h.convs))
	for _, b := range h.convs {
		bindings = append(bindings, b)
	}
	h.mu.RUnlock()
	if !client.syncSnapshots() {
		return bindings
	}
	archived := h.archivedLookup()
	out := bindings[:0]
	for _, b := range bindings {
		if !archived(b) {
			out = append(out, b)
		}
	}
	return out
}

// archivedLookup returns a test for "this conversation is archived", reading
// each agent's archived set at most once (the buildRoster memo). Nothing is
// archived without a session index.
func (h *Hub) archivedLookup() func(*convBinding) bool {
	idx := h.deps.SessionIndex
	byAgent := make(map[string]map[int64]bool)
	return func(b *convBinding) bool {
		if idx == nil {
			return false
		}
		agentID := b.agent()
		set, ok := byAgent[agentID]
		if !ok {
			set = idx.ArchivedChatsForAgent(agentID, "app")
			byAgent[agentID] = set
		}
		return set[b.chatID]
	}
}

// pushSync replays one sync kind to client after its hello: one snapshot
// frame (when there is anything to say) for a featureSyncSnapshots client,
// else one frame per conversation.
func pushSync[T fap.ServerFrame](h *Hub, client *wsClient, build func(*convBinding) (T, bool), snapshot func([]T) fap.ServerFrame) {
	var items []T
	for _, b := range h.syncBindings(client) {
		if f, ok := build(b); ok {
			items = append(items, f)
		}
	}
	if client.syncSnapshots() {
		if len(items) > 0 {
			client.sendRaw(snapshot(items))
		}
		return
	}
	for _, f := range items {
		client.sendRaw(f)
	}
}

// pushReads replays the stored read watermarks.
func (h *Hub) pushReads(client *wsClient) {
	pushSync(h, client, h.readSyncFor, func(items []fap.ReadSync) fap.ServerFrame {
		return fap.ReadSnapshot{Items: items}
	})
}

// pushDrafts replays the stored drafts.
func (h *Hub) pushDrafts(client *wsClient) {
	pushSync(h, client, h.draftSyncFor, func(items []fap.DraftSync) fap.ServerFrame {
		return fap.DraftSnapshot{Items: items}
	})
}

// pushScrolls replays the stored scroll positions (#2144).
func (h *Hub) pushScrolls(client *wsClient) {
	pushSync(h, client, h.scrollSyncFor, func(items []fap.ScrollSync) fap.ServerFrame {
		return fap.ScrollSnapshot{Items: items}
	})
}

// pushConvPins replays the stored conversation pins (#2313).
func (h *Hub) pushConvPins(client *wsClient) {
	pushSync(h, client, h.convPinSyncFor, func(items []fap.ConvPinSync) fap.ServerFrame {
		return fap.ConvPinSnapshot{Items: items}
	})
}

// pushPins replays the stored pinned-message sets, each with its labels
// (#2670). This replay, not the live fan-out, is what a device that was
// offline when a message was pinned needs (#1882).
//
// A never-written set is skipped (pinSyncFor), and unlike drafts that is not
// a weaker choice. A conversation pinned and then fully unpinned stores "[]",
// a NON-empty value, so the unpin still replays. A truly empty value means
// the chat's pin set was never written; message pins were a client-local
// bookmark long before this sync (#893), so replaying "nothing is pinned
// here" for every never-written chat would wipe pins the server has never
// heard of.
func (h *Hub) pushPins(client *wsClient) {
	pushSync(h, client, h.pinSyncFor, func(items []fap.PinSync) fap.ServerFrame {
		return fap.PinSnapshot{Items: items}
	})
}

// archivedSyncFrames is one conversation's stored sync state as the
// per-conversation .sync frames, in the burst's order.
func (h *Hub) archivedSyncFrames(b *convBinding) []fap.ServerFrame {
	var out []fap.ServerFrame
	if f, ok := h.readSyncFor(b); ok {
		out = append(out, f)
	}
	if f, ok := h.draftSyncFor(b); ok {
		out = append(out, f)
	}
	if f, ok := h.pinSyncFor(b); ok {
		out = append(out, f)
	}
	if f, ok := h.scrollSyncFor(b); ok {
		out = append(out, f)
	}
	if f, ok := h.convPinSyncFor(b); ok {
		out = append(out, f)
	}
	return out
}

// pushArchivedSyncTo sends client the sync state of b, an archived
// conversation its connect burst left out (#3408), once per socket. Only a
// featureSyncSnapshots socket was left without it.
func (h *Hub) pushArchivedSyncTo(client *wsClient, b *convBinding) {
	if !client.syncSnapshots() || !client.noteArchivedSynced(b.convID) {
		return
	}
	for _, f := range h.archivedSyncFrames(b) {
		client.sendRaw(f)
	}
}

// pushArchivedSyncAll sends every featureSyncSnapshots socket the sync state
// of conversations just unarchived (#3408): their connect bursts left it out,
// and the roster that now lists them carries none of it. A socket already
// sent a conversation's state (it viewed it while archived) is skipped; live
// changes since reached it through the fan-out.
func (h *Hub) pushArchivedSyncAll(bindings ...*convBinding) {
	for _, c := range h.snapshotClients() {
		for _, b := range bindings {
			h.pushArchivedSyncTo(c, b)
		}
	}
}

// withoutArchived returns agents with every archived conversation removed, as
// a copy: the input (shared by every socket of a broadcast) is not changed.
// For the roster of a socket that omitsArchivedRoster (#3408). The app's
// orphan sweep archives a local row the roster no longer lists, which is how a
// device that was offline for an archive learns it.
func withoutArchived(agents []fap.AgentInfo) []fap.AgentInfo {
	out := make([]fap.AgentInfo, len(agents))
	for i, a := range agents {
		var convs []fap.ConversationInfo
		for _, c := range a.Conversations {
			if !c.Archived {
				convs = append(convs, c)
			}
		}
		a.Conversations = convs
		out[i] = a
	}
	return out
}
