package tools

import "testing"

// TestSameSessionTree pins the session tree (#3215, Dick 2026-12-01: "steer
// within a session tree, not outside one"): a root, its spawns and theirs,
// a spawn run as another agent and a direct delegated batch are one tree;
// another chat, another agent's chat and an empty key are not in it.
func TestSameSessionTree(t *testing.T) {
	tr := NewSpawnTracker()
	const (
		root      = "cam/c3635"
		ownSpawn  = "cam/c3635/i100"
		codex     = "codex/ixspawn/i200" // a spawn run as codex (#2662)
		grandkid  = "helen/ixspawn/i300" // codex's spawn's spawn, as helen
		direct    = "cam/c3635/b400"     // a direct delegated batch
		otherChat = "cam/c9999"
		codexChat = "codex/c2917"
	)
	tr.Add(root, RunningSpawn{ID: "s1", BranchKey: ownSpawn}, func() {})
	tr.Add(root, RunningSpawn{ID: "s2", BranchKey: codex, Agent: "codex"}, func() {})
	tr.Add(codex, RunningSpawn{ID: "s3", BranchKey: grandkid, Agent: "helen"}, func() {})
	directSpawnBatches.Store(direct, spawnLink{parent: root, id: "s4"})
	t.Cleanup(func() { directSpawnBatches.Delete(direct) })

	cases := []struct {
		a, b string
		want bool
	}{
		{root, ownSpawn, true},
		{root, codex, true},
		{codex, root, true},
		{ownSpawn, codex, true}, // siblings under one root
		{grandkid, root, true},  // two levels, across agents
		{grandkid, ownSpawn, true},
		{direct, codex, true},
		{root, root, true},
		{root, otherChat, false},
		{codex, otherChat, false},
		{root, codexChat, false}, // another agent's chat: outside the tree
		{codex, codexChat, false},
		{"", root, false},
		{root, "", false},
	}
	for _, c := range cases {
		if got := sameSpawnTreeIn(tr, c.a, c.b); got != c.want {
			t.Errorf("sameSpawnTreeIn(%q, %q) = %v, want %v", c.a, c.b, got, c.want)
		}
	}
}
