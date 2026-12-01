package agent

import (
	"context"
	"strings"
	"sync"
	"testing"

	"foci/internal/compaction"
	"foci/internal/provider"
)

// spawnCompactRig is a delegated agent on sk with a 600k window (the chat
// curve compacts at ~338k there, the spawn curve at ~248k), recording what
// reaches the backend, the memory pass and the chat notices, in order.
type spawnCompactRig struct {
	ag      *Agent
	mu      sync.Mutex
	events  []string // "memory", "/compact"
	notices []string
}

func newSpawnCompactRig(t *testing.T, sk string) *spawnCompactRig {
	t.Helper()
	ag, be, _ := bgCompactAgent(t, sk)
	be.set(nil, false) // no background work
	r := &spawnCompactRig{ag: ag}
	be.sendCommandFn = func(_ context.Context, cmd string) error {
		if strings.HasPrefix(cmd, "/compact ") {
			r.add(&r.events, "/compact")
		}
		return nil
	}
	ag.Compactor = compaction.NewCompactor(nil, 0.8).SetNonlinear(true)
	ag.setMetaLocked(sk, func(sm *sessionMeta) { sm.contextLimit = 600_000 })
	ag.CompactionMemoryFunc.Add(func(context.Context, string) { r.add(&r.events, "memory") })
	ag.CompactionStartFunc.Add(func(_, msg string) { r.add(&r.notices, msg) })
	ag.CompactionNotifyFunc.Add(func(_, msg, _ string) { r.add(&r.notices, msg) })
	return r
}

func (r *spawnCompactRig) add(to *[]string, s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	*to = append(*to, s)
}

func (r *spawnCompactRig) snapshot() (events, notices []string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.events...), append([]string(nil), r.notices...)
}

// endTurn runs the post-turn compaction check of a turn on sk that ended at
// fill tokens.
func (r *spawnCompactRig) endTurn(t *testing.T, sk string, fill int) {
	t.Helper()
	ts := requestTurn(t, r.ag, sk)
	ts.FinalUsage = &provider.Usage{InputTokens: fill}
	(&DelegatedTransport{sharedTurnOps{agent: r.ag}}).RunCompaction(ts)
}

// startTurn runs what a new turn on sk does before its prompt goes out.
func (r *spawnCompactRig) startTurn(sk string) {
	r.ag.runDueSpawnCompaction(NewTurnState(context.Background(), sk, []string{"follow-up"}, nil))
}

// TestSpawnCompaction_LazyOnSpawnCurve (#3316): a background spawn over the
// spawn curve (300k > ~248k of 600k, below the chat curve's ~338k) does not
// compact when its turn ends; its next turn compacts first, memory pass
// before /compact, with no chat notice; the turn after does not compact again.
func TestSpawnCompaction_LazyOnSpawnCurve(t *testing.T) {
	t.Parallel()
	const parent, sk = "test-agent/c3316a", "test-agent/c3316a/b1"
	trackSpawnBranch(t, parent, sk, false)
	r := newSpawnCompactRig(t, sk)

	r.endTurn(t, sk, 300_000)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Fatalf("the spawn compacted at its turn's end (%q): it must wait for its next turn", ev)
	}
	if !r.ag.spawnCompactionDue(sk) {
		t.Fatal("a spawn over the spawn curve was not marked due")
	}

	r.startTurn(sk)
	ev, notices := r.snapshot()
	if strings.Join(ev, ",") != "memory,/compact" {
		t.Fatalf("next turn's start ran %q, want the memory pass then /compact", ev)
	}
	if len(notices) != 0 {
		t.Errorf("a spawn's compaction posted chat notices %q: they go to the log only", notices)
	}
	if r.ag.spawnCompactionDue(sk) {
		t.Error("still due after compacting")
	}

	r.startTurn(sk)
	if ev, _ := r.snapshot(); len(ev) != 2 {
		t.Errorf("a second turn compacted again (%q)", ev)
	}
}

// TestSpawnCompaction_BelowSpawnCurve: a spawn under its curve (240k < ~248k)
// is not marked, and its next turn does not compact.
func TestSpawnCompaction_BelowSpawnCurve(t *testing.T) {
	t.Parallel()
	const parent, sk = "test-agent/c3316b", "test-agent/c3316b/b1"
	trackSpawnBranch(t, parent, sk, false)
	r := newSpawnCompactRig(t, sk)

	r.endTurn(t, sk, 240_000)
	r.startTurn(sk)
	if ev, _ := r.snapshot(); len(ev) != 0 || r.ag.spawnCompactionDue(sk) {
		t.Errorf("a spawn below its curve compacted (%q) or was marked due", ev)
	}
}

// TestSpawnCompaction_OtherNoCompactBranchUnchanged: a no_compact session that
// is not a spawn (a reflection or memory branch) far over any threshold still
// never compacts, at its turn's end or before its next turn.
func TestSpawnCompaction_OtherNoCompactBranchUnchanged(t *testing.T) {
	t.Parallel()
	const sk = "test-agent/c3316c/b1"
	r := newSpawnCompactRig(t, sk)
	r.ag.SetSessionNoCompact(sk, true)

	r.endTurn(t, sk, 500_000)
	r.startTurn(sk)
	if ev, _ := r.snapshot(); len(ev) != 0 || r.ag.spawnCompactionDue(sk) {
		t.Errorf("a non-spawn no_compact session compacted (%q) or was marked due", ev)
	}
}

// TestSpawnCompaction_ChatUnchanged: a chat keeps the chat curve, compacts at
// its turn's end, and posts its notices. 300k (over the spawn curve, under the
// chat's ~338k) does not compact it; 400k does.
func TestSpawnCompaction_ChatUnchanged(t *testing.T) {
	t.Parallel()
	const sk = "test-agent/c3316d"
	r := newSpawnCompactRig(t, sk)

	r.endTurn(t, sk, 300_000)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Fatalf("a chat compacted at 300k of 600k (%q): it is on the chat curve", ev)
	}
	r.endTurn(t, sk, 400_000)
	ev, notices := r.snapshot()
	if strings.Join(ev, ",") != "memory,/compact" {
		t.Fatalf("a chat over its curve ran %q at its turn's end, want memory,/compact", ev)
	}
	if len(notices) == 0 {
		t.Error("a chat's compaction posted no notice")
	}
	if r.ag.spawnCompactionDue(sk) {
		t.Error("a chat was marked spawn-due")
	}
}
