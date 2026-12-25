package tools

// Depth side of spawn ownership (#2624, spawn_reparent.go): which node owns a
// spawn a leaf started, and when a reported leaf's spawns may hand over.
//
// Handover point (Dick 2026-10-28): a reported node's spawns pass to its
// parent only once the parent has RECEIVED the report, i.e. its turn has
// taken the [DEPTH RESULTS] fan-in (the turn began, #3447; before #3447 it
// was when that turn ended). Until then the spawn's messages are held. So
// nothing from a reparented spawn ever reaches a fanned parent mid-tree: it
// arrives after the fan-in, in or after the turn that carries it.

import (
	"encoding/json"
	"fmt"
	"slices"
	"time"
)

// depthMaxWalk bounds the walk up a tree (levels are far fewer; a corrupt
// record that loops must not hang a delivery).
const depthMaxWalk = 64

// SpawnRoute resolves the owner of the spawns session parent started: parent
// itself while it is open (or not a depth node at all); once it has reported
// (or is otherwise done) and its parent has received that through its fan-in,
// the parent, and so on up, node by node, to the root chat. A done node whose
// report has not reached its parent's fan-in yet holds them (Hold).
//
// While depth mode is off (#2628, Dick 2026-10-28) nothing is held: no fan-in
// can happen then, so a done node hands over at once and the result goes to
// the first open node up the tree, usually the root chat.
//
// Before the trees are restored (spawns restore first at startup, and depth
// mode may be off) the nodes are read from their persisted records.
func (m *DepthManager) SpawnRoute(parent string) SpawnRoute {
	off := !m.Enabled()
	m.mu.Lock()
	defer m.mu.Unlock()
	lookup := m.lookupLocked()

	r := SpawnRoute{Owner: parent}
	if start := lookup(parent); start != nil && start.LeafID != "" {
		r.Via = fmt.Sprintf("depth leaf %q (%s)", start.Title, parent)
	}
	for range depthMaxWalk {
		n := lookup(r.Owner)
		if n == nil || !n.done() || n.LeafID == "" {
			return r
		}
		up := n.Parent
		if up == "" {
			up = n.Tree
		}
		q := lookup(up)
		if q == nil {
			// The parent's record is gone (expired): the root chat takes it.
			if n.Tree == "" || n.Tree == n.Key {
				return r
			}
			r.Owner = n.Tree
			continue
		}
		if !off && !m.handedOverLocked(n, q) {
			r.Hold = true
			r.HeldFor, r.HeldNode = q.Key, n.Key
			return r
		}
		r.Owner = q.Key
	}
	depthLog.Warnf("spawn owner walk from %s did not end after %d nodes; using %s", parent, depthMaxWalk, r.Owner)
	return r
}

// lookupLocked returns a node lookup by session key: the live nodes, or,
// before the trees are restored, the persisted records (read once per
// lookup). Caller holds m.mu while using it.
func (m *DepthManager) lookupLocked() func(key string) *depthNode {
	var stored map[string]*depthNode
	return func(key string) *depthNode {
		if n := m.nodes[key]; n != nil || m.restored {
			return n
		}
		if stored == nil {
			stored = m.storedNodes()
		}
		return stored[key]
	}
}

// SessionLive reports whether a prompt shown in sessionKey's chat can reach
// the user (#2627): false only for a depth leaf that has reported, been
// dismissed, lost or dropped, whose conversation the user has left. Any
// other session is live, including an open or fanned node, the root, and a
// side thread (a done leaf the user reopened and is talking to).
func (m *DepthManager) SessionLive(sessionKey string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.lookupLocked()(sessionKey)
	if n == nil || n.LeafID == "" {
		return true
	}
	return !n.done() || n.State == depthSide
}

// OpenLeaves returns the session keys of the agent's open leaves, each with
// the time it was fanned out: the leaves that have not reported and are not
// dismissed, lost or dropped. Keepalive warms them (#3529). Empty while depth
// mode is off.
func (m *DepthManager) OpenLeaves() map[string]time.Time {
	if !m.Enabled() {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]time.Time{}
	for key, n := range m.nodes {
		if n.LeafID != "" && !n.done() {
			out[key] = n.Created
		}
	}
	return out
}

// handedOverLocked reports whether done node n's report has reached parent
// q: q's current fan-out no longer includes n (q fanned in and fanned out
// again, or a reset cleared it), or q's fan-in turn for it has taken the
// [DEPTH RESULTS] (it began, #3447) or run. Caller holds m.mu.
func (m *DepthManager) handedOverLocked(n, q *depthNode) bool {
	if !slices.Contains(q.Children, n.Key) {
		return true
	}
	return q.State != depthFanned && (q.Results == "" || q.ResultsTaken) && !m.fanning[q.Key]
}

// storedNodes reads every persisted node record of the agent. Caller holds
// m.mu (the store takes none of it).
func (m *DepthManager) storedNodes() map[string]*depthNode {
	out := map[string]*depthNode{}
	if m.deps.Store == nil {
		return out
	}
	rows, err := m.deps.Store.AgentMetadataByPrefix(m.deps.AgentID, depthMetaPrefix)
	if err != nil {
		depthLog.Warnf("read depth nodes for a spawn's owner: %v", err)
		return out
	}
	for _, v := range rows {
		var n depthNode
		if err := json.Unmarshal([]byte(v), &n); err != nil || n.Key == "" {
			continue
		}
		out[n.Key] = &n
	}
	return out
}

// handover tells the spawner a spawn's owner may have changed (a handover
// point passed, or a node's state did), so it re-reads the owners and
// delivers the held results whose owner may now take them (#2624, #3206),
// and wakes every waiter on HandoverSignal (#2647: a held wake re-resolves
// its owner).
func (m *DepthManager) handover() {
	m.handoverMu.Lock()
	if m.handoverCh != nil {
		close(m.handoverCh)
		m.handoverCh = nil
	}
	m.handoverMu.Unlock()
	if m.deps.OnHandover != nil {
		m.deps.OnHandover()
	}
}

// HandoverSignal returns a channel closed at the next handover point (see
// DepthDeps.OnHandover). Take it BEFORE reading a route, so a handover
// between the read and the wait is not missed.
func (m *DepthManager) HandoverSignal() <-chan struct{} {
	m.handoverMu.Lock()
	defer m.handoverMu.Unlock()
	if m.handoverCh == nil {
		m.handoverCh = make(chan struct{})
	}
	return m.handoverCh
}
