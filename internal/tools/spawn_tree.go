package tools

// Session trees (#3215, Dick 2026-12-01: "steer sends to spawns, not to other
// agents. i.e. steer within a session tree, not outside one").
//
// A session tree is a session no spawn started (its root) and every spawn
// below it: its spawns, their spawns, of any agent or backend. A spawn run as
// another agent (#2662) is in its caller's tree, though its session is that
// agent's (<target>/ixspawn/...). A message sent within one tree skips the
// injection holds as a message within one agent does (#3114,
// cmd/foci-gw skipHoldsWithin); one sent to a session outside the tree keeps
// them.
//
// A session's parent is found with the lookups the spawn depth uses
// (spawnDepthIn): a direct delegated batch's key in directSpawnBatches, a
// background spawn's branch key in the tracker (ForBranch). A session neither
// knows is a root.

// maxSpawnTreeWalk bounds the walk to a root: more levels than any depth limit
// allows, so a cycle in the records (which no spawn path makes) cannot spin.
const maxSpawnTreeWalk = 64

// spawnParentIn reports the session that started the spawn running on
// sessionKey, as tr and the direct-batch map know it.
func spawnParentIn(tr *SpawnTracker, sessionKey string) (string, bool) {
	if sessionKey == "" {
		return "", false
	}
	if v, ok := directSpawnBatches.Load(sessionKey); ok {
		if p := v.(spawnLink).parent; p != "" {
			return p, true
		}
	}
	if p, _, ok := tr.ForBranch(sessionKey); ok && p != "" {
		return p, true
	}
	return "", false
}

// spawnTreeRootIn is the root of sessionKey's session tree: the session reached
// by following spawn parents up until one has none.
func spawnTreeRootIn(tr *SpawnTracker, sessionKey string) string {
	cur := sessionKey
	for range maxSpawnTreeWalk {
		p, ok := spawnParentIn(tr, cur)
		if !ok || p == cur {
			return cur
		}
		cur = p
	}
	return cur
}

// sameSpawnTreeIn reports whether a and b are sessions of one session tree,
// as tr knows it.
func sameSpawnTreeIn(tr *SpawnTracker, a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	return spawnTreeRootIn(tr, a) == spawnTreeRootIn(tr, b)
}

// SameSessionTree reports whether the sessions a and b are in one session
// tree (#3215): one is a spawn below the other, or both are spawns below one
// root, whatever agent each runs as. Empty keys are in no tree.
func SameSessionTree(a, b string) bool {
	return sameSpawnTreeIn(Spawns, a, b)
}
