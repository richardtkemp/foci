package app

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/session"
)

// syncKinds are the per-conversation connect syncs and their snapshot frames
// (#3408).
var syncKinds = []struct{ single, snapshot string }{
	{fap.TypeReadSync, fap.TypeReadSnapshot},
	{fap.TypeDraftSync, fap.TypeDraftSnapshot},
	{fap.TypeScrollSync, fap.TypeScrollSnapshot},
	{fap.TypePinSync, fap.TypePinSnapshot},
	{fap.TypeConvPinSync, fap.TypeConvPinSnapshot},
}

// syncHub builds a hub with n conversations of agent "ag", every one with a
// stored read line, draft, scroll position, pin set and conversation pin; the
// last `archived` of them are archived. Conversation i is "c<i>", chat 100+i.
func syncHub(t *testing.T, n, archived int) (*Hub, *session.SessionIndex) {
	t.Helper()
	idx := newTestIndex(t)
	h := newTestHub()
	h.deps = platform.ProviderDeps{SessionIndex: idx}
	registerBareAgent(h, "ag")
	for i := 0; i < n; i++ {
		id, chat := fmt.Sprintf("c%d", i), int64(100+i)
		h.convs[id] = withIdent(&convBinding{convID: id, chatID: chat, clients: map[*wsClient]struct{}{}, seen: map[string]struct{}{}}, "ag", "ag/"+id)
		for k, v := range map[string]string{
			"last_read":        "m" + id,
			"draft":            "draft " + id,
			chatMetaScroll:     `{"messageId":"s` + id + `","following":false}`,
			chatMetaPins:       `["p` + id + `"]`,
			chatMetaConvPinned: "0",
		} {
			if err := idx.SetChatMetadata("ag", "app", chat, k, v); err != nil {
				t.Fatal(err)
			}
		}
		if i >= n-archived {
			if err := idx.SetArchivedChat("ag", "app", chat, true); err != nil {
				t.Fatal(err)
			}
		}
	}
	return h, idx
}

// syncHelloClient sends a hello with features through the real dispatch and
// returns the socket and every frame its hello queued.
func syncHelloClient(t *testing.T, h *Hub, features ...string) (*wsClient, []decoded) {
	t.Helper()
	c := fakeClientFor(h)
	c.send = make(chan []byte, 4096)
	c.deviceID = "dev-" + strings.Join(features, "-")
	h.mu.Lock()
	h.clients[c] = struct{}{}
	h.mu.Unlock()
	feat, _ := json.Marshal(features)
	hello := `{"v":1,"t":"` + fap.TypeHello + `","id":"h1","seq":1,"d":{"client":{"deviceId":"` + c.deviceID + `"},"features":` + string(feat) + `}}`
	h.dispatchInbound(c, []byte(hello))
	return c, drain(t, c)
}

func countTypes(frames []decoded) map[string]int {
	out := map[string]int{}
	for _, f := range frames {
		out[f.t]++
	}
	return out
}

// convIDsIn lists every conversation id a frame names: its own, its items',
// and (for a roster) its conversations'.
func convIDsIn(f decoded) []string {
	var ids []string
	if id, ok := f.d["conversationId"].(string); ok {
		ids = append(ids, id)
	}
	if items, ok := f.d["items"].([]any); ok {
		for _, it := range items {
			if m, ok := it.(map[string]any); ok {
				if id, ok := m["conversationId"].(string); ok {
					ids = append(ids, id)
				}
			}
		}
	}
	if agents, ok := f.d["agents"].([]any); ok {
		for _, a := range agents {
			convs, _ := a.(map[string]any)["conversations"].([]any)
			for _, c := range convs {
				ids = append(ids, c.(map[string]any)["id"].(string))
			}
		}
	}
	return ids
}

func isArchivedID(id string, n, archived int) bool {
	var i int
	if _, err := fmt.Sscanf(id, "c%d", &i); err != nil {
		return false
	}
	return i >= n-archived
}

// TestConnectSync_SnapshotClientOneFramePerKind guards #3408: a
// syncSnapshots hello with N conversations gets each sync kind as ONE frame,
// no per-conversation sync frame, and no frame of its burst names an archived
// conversation (sync state, roster row, or transient catch-up). The burst's
// size does not grow with N.
func TestConnectSync_SnapshotClientOneFramePerKind(t *testing.T) {
	const n, archived = 30, 10
	h, _ := syncHub(t, n, archived)
	_, frames := syncHelloClient(t, h, featureSyncSnapshots, featurePaletteRefs)

	got := countTypes(frames)
	for _, k := range syncKinds {
		if got[k.snapshot] != 1 {
			t.Errorf("%s frames = %d, want 1", k.snapshot, got[k.snapshot])
		}
		if got[k.single] != 0 {
			t.Errorf("%s frames = %d, want 0 (one snapshot instead)", k.single, got[k.single])
		}
	}
	for _, f := range frames {
		if items, ok := f.d["items"].([]any); ok && len(items) != n-archived {
			t.Errorf("%s carries %d items, want %d (the live, unarchived conversations)", f.t, len(items), n-archived)
		}
		for _, id := range convIDsIn(f) {
			if isArchivedID(id, n, archived) {
				t.Errorf("%s names archived conversation %s", f.t, id)
			}
		}
	}
	if len(frames) > 15 {
		t.Errorf("burst = %d frames for %d conversations, want a handful: %v", len(frames), n, got)
	}

	// The same hub with twice the conversations sends the same frame count.
	h2, _ := syncHub(t, 2*n, 2*archived)
	_, frames2 := syncHelloClient(t, h2, featureSyncSnapshots, featurePaletteRefs)
	if len(frames2) != len(frames) {
		t.Errorf("burst grew with conversations: %d frames at n=%d, %d at n=%d", len(frames), n, len(frames2), 2*n)
	}
}

// TestConnectSync_SnapshotItemsMatchSyncFrames: each snapshot item carries
// the same body the per-conversation frame would.
func TestConnectSync_SnapshotItemsMatchSyncFrames(t *testing.T) {
	h, _ := syncHub(t, 1, 0)
	_, frames := syncHelloClient(t, h, featureSyncSnapshots)
	want := map[string]map[string]any{
		fap.TypeReadSnapshot:    {"conversationId": "c0", "messageId": "mc0"},
		fap.TypeDraftSnapshot:   {"conversationId": "c0", "text": "draft c0"},
		fap.TypeScrollSnapshot:  {"conversationId": "c0", "messageId": "sc0", "following": false},
		fap.TypeConvPinSnapshot: {"conversationId": "c0", "pinned": false},
	}
	for _, f := range frames {
		w, ok := want[f.t]
		if !ok {
			continue
		}
		delete(want, f.t)
		item := f.d["items"].([]any)[0].(map[string]any)
		for k, v := range w {
			if item[k] != v {
				t.Errorf("%s item %s = %v, want %v", f.t, k, item[k], v)
			}
		}
	}
	for typ := range want {
		t.Errorf("no %s frame", typ)
	}
}

// TestConnectSync_OldClientUnchanged: a hello without syncSnapshots keeps the
// per-conversation replay of every conversation, archived ones included, and
// a roster listing them.
func TestConnectSync_OldClientUnchanged(t *testing.T) {
	const n, archived = 30, 10
	h, _ := syncHub(t, n, archived)
	_, frames := syncHelloClient(t, h, featurePaletteRefs)

	got := countTypes(frames)
	for _, k := range syncKinds {
		if got[k.single] != n {
			t.Errorf("%s frames = %d, want %d (one per conversation)", k.single, got[k.single], n)
		}
		if got[k.snapshot] != 0 {
			t.Errorf("%s sent to a client that did not ask for it", k.snapshot)
		}
	}
	var rows int
	for _, f := range frames {
		if f.t == fap.TypeHello {
			rows = len(convIDsIn(f))
		}
	}
	if rows != n {
		t.Errorf("roster rows = %d, want %d (archived included)", rows, n)
	}
}

// TestConnectSync_RosterArchivedKeepsRowsNotState: a fresh client's
// rosterArchived brings archived roster rows back, but not their sync state.
func TestConnectSync_RosterArchivedKeepsRowsNotState(t *testing.T) {
	const n, archived = 6, 2
	h, _ := syncHub(t, n, archived)
	_, frames := syncHelloClient(t, h, featureSyncSnapshots, featureRosterArchived)
	for _, f := range frames {
		if f.t == fap.TypeHello {
			if rows := len(convIDsIn(f)); rows != n {
				t.Errorf("roster rows = %d, want %d", rows, n)
			}
			continue
		}
		for _, id := range convIDsIn(f) {
			if isArchivedID(id, n, archived) {
				t.Errorf("%s names archived conversation %s", f.t, id)
			}
		}
	}
}

// TestConnectSync_LiveUpdateStillFansOut: after a snapshot connect, a scroll,
// draft or read put on another device still reaches the socket as the
// single-conversation frame, archived conversations included.
func TestConnectSync_LiveUpdateStillFansOut(t *testing.T) {
	const n, archived = 4, 1
	h, _ := syncHub(t, n, archived)
	c, _ := syncHelloClient(t, h, featureSyncSnapshots)
	other := fakeClientFor(h)
	h.clients[other] = struct{}{}

	h.handleScroll(other, fap.ScrollPut{ConversationID: "c0", MessageID: "x"})
	h.handleDraft(other, fap.DraftPut{ConversationID: "c3", Text: "on an archived chat"})
	h.handleRead(other, fap.Read{ConversationID: "c1", MessageID: "zz"})

	got := countTypes(drain(t, c))
	for _, typ := range []string{fap.TypeScrollSync, fap.TypeDraftSync, fap.TypeReadSync} {
		if got[typ] != 1 {
			t.Errorf("%s frames = %d, want 1 (live fan-out): %v", typ, got[typ], got)
		}
	}
}

// TestConnectSync_ViewingArchivedSendsStateOnce: viewing an archived
// conversation sends that socket its sync state, once; viewing a live one
// sends none (the burst had it).
func TestConnectSync_ViewingArchivedSendsStateOnce(t *testing.T) {
	const n, archived = 4, 1
	h, _ := syncHub(t, n, archived)
	c, _ := syncHelloClient(t, h, featureSyncSnapshots)

	h.handleViewingPut(c, fap.ViewingPut{ConversationID: "c0"})
	for _, f := range drain(t, c) {
		if f.t != fap.TypeViewingSync {
			t.Errorf("viewing a live conversation sent %s", f.t)
		}
	}

	h.handleViewingPut(c, fap.ViewingPut{ConversationID: "c3"})
	got := countTypes(drain(t, c))
	for _, k := range syncKinds {
		if got[k.single] != 1 {
			t.Errorf("viewing archived c3: %s frames = %d, want 1: %v", k.single, got[k.single], got)
		}
	}

	h.handleViewingPut(c, fap.ViewingPut{ConversationID: "c0"})
	h.handleViewingPut(c, fap.ViewingPut{ConversationID: "c3"})
	for _, f := range drain(t, c) {
		if f.t != fap.TypeViewingSync {
			t.Errorf("a second view of c3 on the same socket sent %s", f.t)
		}
	}
}

// TestConnectSync_UnarchiveSendsState: unarchiving sends every snapshot
// socket the conversation's sync state; an old client (which had it all
// along) gets no extra sync frames.
func TestConnectSync_UnarchiveSendsState(t *testing.T) {
	const n, archived = 4, 1
	h, _ := syncHub(t, n, archived)
	snap, _ := syncHelloClient(t, h, featureSyncSnapshots)
	old, _ := syncHelloClient(t, h)

	h.handleConversationArchive(snap, fap.ConversationArchive{ConversationID: "c3", Archived: false})

	got := countTypes(drain(t, snap))
	for _, k := range syncKinds {
		if got[k.single] != 1 {
			t.Errorf("snapshot client after unarchive: %s frames = %d, want 1: %v", k.single, got[k.single], got)
		}
	}
	if got[fap.TypeHello] != 1 {
		t.Errorf("snapshot client got %d rosters after unarchive, want 1", got[fap.TypeHello])
	}
	gotOld := countTypes(drain(t, old))
	for _, k := range syncKinds {
		if gotOld[k.single] != 0 {
			t.Errorf("old client after unarchive: %s frames = %d, want 0", k.single, gotOld[k.single])
		}
	}
}

// TestConnectSync_RosterBroadcastPerSocket: a mid-session roster broadcast
// leaves archived rows out for a snapshot socket and keeps them for an old
// one.
func TestConnectSync_RosterBroadcastPerSocket(t *testing.T) {
	const n, archived = 5, 2
	h, _ := syncHub(t, n, archived)
	snap, _ := syncHelloClient(t, h, featureSyncSnapshots)
	old, _ := syncHelloClient(t, h)

	h.pushHelloAll()

	for _, tc := range []struct {
		c    *wsClient
		name string
		want int
	}{{snap, "snapshot", n - archived}, {old, "old", n}} {
		var rows = -1
		for _, f := range drain(t, tc.c) {
			if f.t == fap.TypeHello {
				rows = len(convIDsIn(f))
			}
		}
		if rows != tc.want {
			t.Errorf("%s client roster rows = %d, want %d", tc.name, rows, tc.want)
		}
	}
}
