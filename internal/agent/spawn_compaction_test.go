package agent

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/compaction"
	"foci/internal/delegator/accounting"
	"foci/internal/modelinfo"
	"foci/internal/provider"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/workspace"
)

// The tests here use the live cost ledger (a package global), so they do not
// run in parallel.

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

// startSpawnTurn runs what a new turn on sk does before its prompt goes out.
func startSpawnTurn(ag *Agent, sk string) {
	ag.compactSpawnBeforeTurn(NewTurnState(context.Background(), sk, []string{"follow-up"}, nil))
}

var spawnBookSeq atomic.Int64

// bookFill books one main-thread call of fill in-context tokens on sk, as
// backend books it: what a finished turn leaves in the ledger.
func bookFill(t *testing.T, backend, sk string, fill int) {
	t.Helper()
	n := spawnBookSeq.Add(1)
	now := time.Now()
	turn := accounting.Turn{TurnID: fmt.Sprintf("%s@t%d", sk, n), Session: sk, AgentID: "test-agent",
		Backend: backend, Source: accounting.SourceUser, StartedAt: now}
	if _, err := accounting.Live().RecordCall(turn, accounting.Call{
		Key: fmt.Sprintf("k%d", n), Backend: backend, Provider: "anthropic", Model: "claude-haiku-4-5",
		Session: sk, AgentID: "test-agent", TurnID: turn.TurnID,
		Kind: accounting.KindCall, Finality: accounting.FinalityCompleted, ClassMethod: accounting.ClassMethodObserved,
		BilledAt: now, Tokens: modelinfo.Tokens{modelinfo.ClassInput: 100, modelinfo.ClassCacheRead: fill - 100, modelinfo.ClassOutput: 5},
	}, nil); err != nil {
		t.Fatalf("book fill: %v", err)
	}
}

// bookCompactionTurn books a compaction as codex does: a compaction turn with
// no call.
func bookCompactionTurn(t *testing.T, sk string) {
	t.Helper()
	now := time.Now()
	if err := accounting.RecordTurn(accounting.Turn{
		TurnID: accounting.MintTurnID(sk, accounting.KindCompaction, now), Session: sk, AgentID: "test-agent",
		Backend: accounting.BackendCodex, Source: accounting.SourceCompaction, StartedAt: now, EndedAt: now, ActivityClosedAt: now,
	}); err != nil {
		t.Fatalf("book compaction: %v", err)
	}
}

// TestSpawnCompaction_TurnStartOverThreshold (#3333, a + c): a background
// spawn whose ledger fill is over the spawn curve (300k > ~248k of 600k,
// below the chat curve's ~338k) compacts at its next turn's start, memory
// pass before /compact, with no chat notice. The Agent is freshly built and
// never ran a turn's end: only the ledger carries the size, as after a foci
// restart. Run for each delegated backend that books the fill.
//
// Fail-arm: with the pre-#3333 marker (runDueSpawnCompaction) a fresh Agent
// never compacts here.
func TestSpawnCompaction_TurnStartOverThreshold(t *testing.T) {
	for i, backend := range []string{accounting.BackendCCStream, accounting.BackendCodex, accounting.BackendOpencode} {
		t.Run(backend, func(t *testing.T) {
			openTestLedger(t)
			parent := fmt.Sprintf("test-agent/c3333a%d", i)
			sk := parent + "/b1"
			trackSpawnBranch(t, parent, sk, false)
			bookFill(t, backend, sk, 300_000)

			r := newSpawnCompactRig(t, sk) // a fresh Agent: no turn ended in this process
			startSpawnTurn(r.ag, sk)
			ev, notices := r.snapshot()
			if strings.Join(ev, ",") != "memory,/compact" {
				t.Fatalf("turn start ran %q, want the memory pass then /compact", ev)
			}
			if len(notices) != 0 {
				t.Errorf("a spawn's compaction posted chat notices %q: they go to the log only", notices)
			}

			// The backend books the compaction; the next turn start reads the
			// fill as unknown and does not compact again.
			bookCompactionTurn(t, sk)
			startSpawnTurn(r.ag, sk)
			if ev, _ := r.snapshot(); len(ev) != 2 {
				t.Errorf("a turn after the compaction compacted again (%q)", ev)
			}
			// A small post-compaction fill does not compact either.
			bookFill(t, backend, sk, 70_000)
			startSpawnTurn(r.ag, sk)
			if ev, _ := r.snapshot(); len(ev) != 2 {
				t.Errorf("a turn at 70k compacted (%q)", ev)
			}
		})
	}
}

// TestSpawnCompaction_TurnStartUnderThreshold (#3333, b): a spawn whose
// ledger fill is under its curve (240k < ~248k) does not compact at its
// turn's start. Fail-arm: compare with >= 0 instead of the threshold.
func TestSpawnCompaction_TurnStartUnderThreshold(t *testing.T) {
	openTestLedger(t)
	const parent, sk = "test-agent/c3333b", "test-agent/c3333b/b1"
	trackSpawnBranch(t, parent, sk, false)
	bookFill(t, accounting.BackendCCStream, sk, 240_000)
	r := newSpawnCompactRig(t, sk)

	startSpawnTurn(r.ag, sk)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Errorf("a spawn below its curve compacted at its turn's start (%q)", ev)
	}
}

// TestSpawnCompaction_TurnEndOverThresholdDoesNothing (#3333, d): a spawn's
// turn that ends over its threshold does not compact at its end; with no
// ledger fill over the threshold (the size the next turn would read is
// unknown), its next turn's start does not compact either — the end of a turn
// alone never decides.
func TestSpawnCompaction_TurnEndOverThresholdDoesNothing(t *testing.T) {
	openTestLedger(t)
	const parent, sk = "test-agent/c3333d", "test-agent/c3333d/b1"
	trackSpawnBranch(t, parent, sk, false)
	r := newSpawnCompactRig(t, sk)

	r.endTurn(t, sk, 300_000)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Fatalf("the spawn compacted at its turn's end (%q): it must wait for its next turn", ev)
	}
	bookFill(t, accounting.BackendCCStream, sk, 200_000)
	startSpawnTurn(r.ag, sk)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Errorf("the next turn compacted at a 200k fill (%q): the end of the last turn decided", ev)
	}
}

// TestSpawnCompaction_TurnStartAPITransport (#3333): the same turn-start
// decision on the direct API transport, end to end: the API spawn's ledger
// fill (300k of 600k) compacts its session (memory pass, summary call) before
// the turn; the compaction call the API books makes the fill unknown, so the
// next turn does not compact again.
func TestSpawnCompaction_TurnStartAPITransport(t *testing.T) {
	openTestLedger(t)
	const parent, sk = "test-agent/c3333e", "test-agent/c3333e/b1"
	trackSpawnBranch(t, parent, sk, false)

	var turnCount atomic.Int32
	store := session.NewStore(t.TempDir())
	seedSession(t, store, sk, 3)
	ag := &Agent{
		Client:    compactionTestClient(&turnCount, -1),
		Sessions:  store,
		Tools:     tools.NewRegistry(),
		Bootstrap: workspace.NewBootstrap(t.TempDir(), []string{}),
		Compactor: compaction.NewCompactor(store, 0.8).SetNonlinear(true),
		Model:     "claude-haiku-4-5",
	}
	ag.setMetaLocked(sk, func(sm *sessionMeta) { sm.contextLimit = 600_000 })
	var memory atomic.Int32
	ag.CompactionMemoryFunc.Add(func(context.Context, string) { memory.Add(1) })
	bookFill(t, accounting.BackendAPI, sk, 300_000)

	startSpawnTurn(ag, sk)
	if memory.Load() != 1 {
		t.Fatalf("memory pass ran %d times, want 1", memory.Load())
	}
	if msgs, _ := store.Load(sk); len(msgs) != 3 {
		t.Fatalf("after the turn start: %d messages, want 3 (the compacted history)", len(msgs))
	}

	startSpawnTurn(ag, sk)
	if memory.Load() != 1 {
		t.Errorf("the turn after the compaction compacted again (memory pass ran %d times)", memory.Load())
	}
}

// TestSpawnCompaction_OtherNoCompactBranchUnchanged: a no_compact session that
// is not a spawn (a reflection or memory branch) far over any threshold still
// never compacts, at its turn's end or before its next turn.
func TestSpawnCompaction_OtherNoCompactBranchUnchanged(t *testing.T) {
	openTestLedger(t)
	const sk = "test-agent/c3316c/b1"
	r := newSpawnCompactRig(t, sk)
	r.ag.SetSessionNoCompact(sk, true)
	bookFill(t, accounting.BackendCCStream, sk, 500_000)

	r.endTurn(t, sk, 500_000)
	startSpawnTurn(r.ag, sk)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Errorf("a non-spawn no_compact session compacted (%q)", ev)
	}
}

// TestSpawnCompaction_ChatUnchanged: a chat keeps the chat curve, compacts at
// its turn's end, and posts its notices; a chat's turn start never compacts.
// 300k (over the spawn curve, under the chat's ~338k) does not compact it;
// 400k does.
func TestSpawnCompaction_ChatUnchanged(t *testing.T) {
	openTestLedger(t)
	const sk = "test-agent/c3316d"
	r := newSpawnCompactRig(t, sk)
	bookFill(t, accounting.BackendCCStream, sk, 400_000)

	startSpawnTurn(r.ag, sk)
	if ev, _ := r.snapshot(); len(ev) != 0 {
		t.Fatalf("a chat compacted at its turn's start (%q)", ev)
	}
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
}
