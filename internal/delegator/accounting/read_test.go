package accounting

import (
	"fmt"
	"testing"
	"time"

	"foci/internal/modelinfo"
)

// TestSessionStats: one session's totals for /status and /context. Turns
// count the conversation's own turns — not a compaction, nor the system turn
// a summary is booked on; calls count calls (a legacy subagent share is part
// of its parent's); cost sums the priced calls and says how many were not;
// the context is the latest turn's fill, skipping a synthetic turn that left
// none.
func TestSessionStats(t *testing.T) {
	l, _ := openLedger(t)
	useLive(t, l)
	s := "gil/c1"
	book := func(turnID, source string, at time.Time, resp APIResponse) {
		t.Helper()
		resp.Session, resp.TurnID, resp.Start = s, turnID, at
		tt := Turn{TurnID: turnID, Session: s, Backend: BackendAPI, Source: source, StartedAt: at}
		if err := Record(tt, resp.Call()); err != nil {
			t.Fatal(err)
		}
	}
	tok := func(in, read int) modelinfo.Tokens {
		return modelinfo.Tokens{modelinfo.ClassInput: in, modelinfo.ClassCacheRead: read, modelinfo.ClassOutput: 5}
	}
	book("gil/c1@1", SourceUser, t0, APIResponse{ID: "m1", Kind: KindCall, Model: "claude-opus-5", Tokens: tok(100, 5000)})
	book("gil/c1@1", SourceUser, t0.Add(time.Second), APIResponse{ID: "m2", Kind: KindCall, Model: "claude-opus-5", Tokens: tok(50, 6000)})
	book("gil/c1@2", SourceUser, t0.Add(time.Minute), APIResponse{ID: "m3", Kind: KindCall, Model: "<synthetic>"})
	book("gil/c1@3:compaction", SourceCompaction, t0.Add(2*time.Minute),
		APIResponse{ID: "m4", Kind: KindCompaction, Model: "claude-opus-5", Tokens: tok(90000, 0)})
	book("gil/c1@4:summary", SourceSystem, t0.Add(3*time.Minute),
		APIResponse{ID: "m5", Kind: KindSummary, Model: "no-such-model-anywhere", Tokens: tok(10, 0)})

	st, err := l.SessionStats(s)
	if err != nil {
		t.Fatal(err)
	}
	if st.TurnCount != 2 {
		t.Errorf("turns = %d, want 2 (the compaction and the summary's system turn are not the session's turns)", st.TurnCount)
	}
	if st.TotalCalls != 5 || st.UnpricedCalls != 1 {
		t.Errorf("calls = %d (%d unpriced), want 5 (1)", st.TotalCalls, st.UnpricedCalls)
	}
	if st.ContextTokens != 50+6000 {
		t.Errorf("context = %d, want %d: the last call of the latest turn that had a fill", st.ContextTokens, 50+6000)
	}
	if !st.CreatedAt.Equal(t0) || !st.LastActivity.Equal(t0.Add(3*time.Minute)) {
		t.Errorf("span = %v .. %v", st.CreatedAt, st.LastActivity)
	}
	var want float64
	for _, tk := range []modelinfo.Tokens{tok(100, 5000), tok(50, 6000), tok(90000, 0)} {
		c, _ := modelinfo.CostAsOf("claude-opus-5", t0, tk)
		want += c
	}
	if !near(st.TotalCost, want) {
		t.Errorf("cost = $%.6f, want $%.6f (the unpriced call adds nothing)", st.TotalCost, want)
	}

	if id, err := l.LastTurnID(s); err != nil || id != "gil/c1@2" {
		t.Errorf("LastTurnID = %q (%v), want gil/c1@2 — the newest conversation turn", id, err)
	}
	if id, err := l.LastTurnID("nobody/c1"); err != nil || id != "" {
		t.Errorf("LastTurnID(unknown) = %q (%v)", id, err)
	}
	if st, err := l.SessionStats("nobody/c1"); err != nil || st.TotalCalls != 0 || !st.CreatedAt.IsZero() {
		t.Errorf("empty session stats = %+v (%v)", st, err)
	}
}

// TestCallsSplitsCostByClass: each call's class costs are the views' own, so
// on the counts basis they add up to the call's cost; a recorded-basis call
// keeps its counts but no class costs, since its figure was never split.
func TestCallsSplitsCostByClass(t *testing.T) {
	l, _ := openLedger(t)
	tokens := modelinfo.Tokens{modelinfo.ClassInput: 10, modelinfo.ClassOutput: 20,
		modelinfo.ClassCacheRead: 300, modelinfo.ClassCacheWrite5m: 40, modelinfo.ClassWebSearch: 2}
	mustUpdate(t, l, func(tx *Tx) error {
		if err := tx.RecordTurn(turn("T")); err != nil {
			return err
		}
		_, err := tx.Book(call("k1", tokens))
		return err
	})
	calc := 3.5
	if err := l.BookLegacy(LegacyRow{At: t0, Session: "agent/c1", Model: "claude-opus-5", TurnID: "T2",
		Turn: &modelinfo.TokenCounts{Input: 7}, CalculatedCostUSD: &calc}); err != nil {
		t.Fatal(err)
	}
	rows, err := l.Calls(t0)
	if err != nil || len(rows) != 2 {
		t.Fatalf("calls = %d (%v)", len(rows), err)
	}
	var sum float64
	for class, cc := range rows[0].Classes {
		if cc.CostUSD == nil || cc.Count != tokens[class] {
			t.Errorf("class %s = %+v, want count %d priced", class, cc, tokens[class])
			continue
		}
		sum += *cc.CostUSD
	}
	if !near(sum, rows[0].Cost()) {
		t.Errorf("class costs sum to $%.9f, call costs $%.9f", sum, rows[0].Cost())
	}
	legacy := rows[1]
	if legacy.Cost() != 3.5 || legacy.CostBasis != CostBasisRecorded || legacy.Count(modelinfo.ClassInput) != 7 ||
		legacy.Classes[modelinfo.ClassInput].CostUSD != nil {
		t.Errorf("recorded call = %+v", legacy)
	}
	if later, err := l.Calls(t0.Add(time.Second)); err != nil || len(later) != 0 {
		t.Errorf("Calls(after) = %d (%v), want none", len(later), err)
	}
}

// TestCurrentContextFill (#2235): the fill a caller may ACT on. It is the
// latest real turn's fill, but a compaction booked after that fill makes it
// stale (the compaction turn leaves no fill of its own), so it reads as 0 —
// unknown — until the next real turn books a fresh one. SessionStats keeps
// its display behaviour (the last fill seen).
func TestCurrentContextFill(t *testing.T) {
	l, _ := openLedger(t)
	useLive(t, l)
	s := "gil/c9"
	book := func(turnID, source string, at time.Time, resp APIResponse) {
		t.Helper()
		resp.Session, resp.TurnID, resp.Start = s, turnID, at
		tt := Turn{TurnID: turnID, Session: s, Backend: BackendAPI, Source: source, StartedAt: at}
		if err := Record(tt, resp.Call()); err != nil {
			t.Fatal(err)
		}
	}
	tok := func(in, read int) modelinfo.Tokens {
		return modelinfo.Tokens{modelinfo.ClassInput: in, modelinfo.ClassCacheRead: read, modelinfo.ClassOutput: 5}
	}
	fill := func() int {
		t.Helper()
		f, err := l.CurrentContextFill(s)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}

	if f := fill(); f != 0 {
		t.Fatalf("empty session fill = %d, want 0", f)
	}
	book("gil/c9@1", SourceUser, t0, APIResponse{ID: "n1", Kind: KindCall, Model: "claude-opus-5", Tokens: tok(100, 120000)})
	if f := fill(); f != 100+120000 {
		t.Fatalf("fill after a user turn = %d, want %d", f, 100+120000)
	}
	book("gil/c9@2:compaction", SourceCompaction, t0.Add(time.Minute),
		APIResponse{ID: "n2", Kind: KindCompaction, Model: "claude-opus-5", Tokens: tok(120100, 0)})
	if f := fill(); f != 0 {
		t.Errorf("fill after a compaction = %d, want 0: the latest fill predates the compaction and is stale", f)
	}
	if st, err := l.SessionStats(s); err != nil || st.ContextTokens != 100+120000 {
		t.Errorf("SessionStats context = %+v (%v), want the last fill seen (%d) — display is unchanged", st, err, 100+120000)
	}
	book("gil/c9@3", SourceKeepalive, t0.Add(2*time.Minute), APIResponse{ID: "n3", Kind: KindCall, Model: "claude-opus-5", Tokens: tok(10, 20000)})
	if f := fill(); f != 10+20000 {
		t.Errorf("fill after a post-compaction turn = %d, want %d", f, 10+20000)
	}
}

// TestBackendCosts: one backend's calls billed in (from, to], in billing
// order, each with its own cost; an unpriced call has none.
func TestBackendCosts(t *testing.T) {
	l, _ := openLedger(t)
	mustUpdate(t, l, func(tx *Tx) error { return tx.RecordTurn(turn("T")) })
	at := func(key, backend, model string, m int) Call {
		c := call(key, modelinfo.Tokens{modelinfo.ClassInput: 1000 * (m + 1)})
		c.Backend, c.Model, c.BilledAt = backend, model, t0.Add(time.Duration(m)*time.Minute)
		return c
	}
	book(t, l,
		at("d", BackendCodex, "no-such-model-anywhere", 3),
		at("a", BackendCodex, "claude-opus-5", 0),
		at("c", BackendCodex, "claude-opus-5", 2),
		at("b", BackendCodex, "claude-opus-5", 1),
		at("x", BackendCCStream, "claude-opus-5", 2),
		at("e", BackendCodex, "claude-opus-5", 4),
	)
	got, err := l.BackendCosts(BackendCodex, t0, t0.Add(3*time.Minute))
	if err != nil || len(got) != 3 {
		t.Fatalf("calls = %+v (%v), want the 3 after t0 up to t0+3m", got, err)
	}
	for i, c := range got {
		m := i + 1
		if !c.BilledAt.Equal(t0.Add(time.Duration(m) * time.Minute)) {
			t.Errorf("call %d billed at %v", i, c.BilledAt)
		}
		if m == 3 {
			if c.USD != nil {
				t.Errorf("the unpriced call cost $%v", *c.USD)
			}
			continue
		}
		want, _ := modelinfo.CostAsOf("claude-opus-5", c.BilledAt, modelinfo.Tokens{modelinfo.ClassInput: 1000 * (m + 1)})
		if c.USD == nil || !near(*c.USD, want) {
			t.Errorf("call %d cost %v, want $%v", i, c.USD, want)
		}
	}
}

// TestFolderCosts (#3291): the calls billed in (from, to] whose session file
// is in the folder, in billing order. A folder whose name starts with the
// other's is another folder, and a call with no session file is in none.
func TestFolderCosts(t *testing.T) {
	l, _ := openLedger(t)
	mustUpdate(t, l, func(tx *Tx) error { return tx.RecordTurn(turn("T")) })
	at := func(key, file string, m int) Call {
		c := call(key, modelinfo.Tokens{modelinfo.ClassInput: 1000 * (m + 1)})
		c.SessionFile, c.BilledAt = file, t0.Add(time.Duration(m)*time.Minute)
		return c
	}
	book(t, l,
		at("a", "/u/.claude/projects/p/s1.jsonl", 0),
		at("c", "/u/.claude/projects/p/s1/subagents/x.jsonl", 2),
		at("b", "/u/.claude/projects/p/s2.jsonl", 1),
		at("s", "/u/.claude-stuart/projects/p/s3.jsonl", 2),
		at("n", "", 2),
		at("e", "/u/.claude/projects/p/s1.jsonl", 4),
	)
	for _, dir := range []string{"/u/.claude", "/u/.claude/"} {
		got, err := l.FolderCosts(dir, t0, t0.Add(3*time.Minute))
		if err != nil || len(got) != 2 {
			t.Fatalf("%s: calls = %+v (%v), want the 2 in the folder after t0 up to t0+3m", dir, got, err)
		}
		for i, c := range got {
			m := i + 1
			want, _ := modelinfo.CostAsOf("claude-opus-5", c.BilledAt, modelinfo.Tokens{modelinfo.ClassInput: 1000 * (m + 1)})
			if !c.BilledAt.Equal(t0.Add(time.Duration(m)*time.Minute)) || c.USD == nil || !near(*c.USD, want) {
				t.Errorf("%s: call %d = %v $%v, want t0+%dm $%v", dir, i, c.BilledAt, c.USD, m, want)
			}
		}
	}
	if got, err := l.FolderCosts("/u/.claude-stuart", t0, t0.Add(3*time.Minute)); err != nil || len(got) != 1 {
		t.Errorf("the other folder's calls = %+v (%v), want 1", got, err)
	}
}

// TestFolderSessionHours (#3362): per session and clock hour, the calls
// billed in (from, to] whose session file is in the folder, with the hour's
// last call; FolderCosts' folder rule.
func TestFolderSessionHours(t *testing.T) {
	l, _ := openLedger(t)
	mustUpdate(t, l, func(tx *Tx) error { return tx.RecordTurn(turn("T")) })
	at := func(key, session, file string, m int) Call {
		c := call(key, modelinfo.Tokens{modelinfo.ClassInput: 1000})
		c.Session, c.SessionFile, c.BilledAt = session, file, t0.Add(time.Duration(m)*time.Minute)
		return c
	}
	book(t, l,
		at("a", "agent/c1", "/u/.claude/projects/p/s1.jsonl", 0), // at from: excluded
		at("b", "agent/c1", "/u/.claude/projects/p/s1.jsonl", 5),
		at("c", "agent/c1", "/u/.claude/projects/p/s1/subagents/x.jsonl", 20),
		at("d", "agent/c2", "/u/.claude/projects/p/s2.jsonl", 30),
		at("e", "agent/c1", "/u/.claude/projects/p/s1.jsonl", 70),
		at("s", "agent/c3", "/u/.claude-stuart/projects/p/s3.jsonl", 10),
		at("n", "agent/c4", "", 10),
		at("z", "agent/c1", "/u/.claude/projects/p/s1.jsonl", 200), // after to
	)
	got, err := l.FolderSessionHours("/u/.claude", t0, t0.Add(2*time.Hour))
	if err != nil {
		t.Fatal(err)
	}
	want := []SessionHour{
		{Session: "agent/c1", Hour: t0, Last: t0.Add(20 * time.Minute)},
		{Session: "agent/c2", Hour: t0, Last: t0.Add(30 * time.Minute)},
		{Session: "agent/c1", Hour: t0.Add(time.Hour), Last: t0.Add(70 * time.Minute)},
	}
	if len(got) != len(want) {
		t.Fatalf("session hours = %+v, want %+v", got, want)
	}
	for i := range want {
		if got[i].Session != want[i].Session || !got[i].Hour.Equal(want[i].Hour) || !got[i].Last.Equal(want[i].Last) {
			t.Errorf("row %d = %+v, want %+v", i, got[i], want[i])
		}
	}
}

// TestLatestCallFill (#3333):the fill of the session's newest main-thread
// call, by billed_at, as every backend books it. A compaction booked after
// that call makes it unknown (0): a compaction call (ccstream, the direct
// API) or a compaction turn with no call (codex). A call billed after the
// compaction is a fresh fill even when its turn started before the
// compaction (a spawn compacting before its prompt). Subagent calls and
// calls on compaction turns are not the session's fill.
func TestLatestCallFill(t *testing.T) {
	tok := func(in, read int) modelinfo.Tokens {
		return modelinfo.Tokens{modelinfo.ClassInput: in, modelinfo.ClassCacheRead: read, modelinfo.ClassOutput: 5}
	}
	for _, backend := range []string{BackendCCStream, BackendCodex, BackendOpencode, BackendAPI} {
		t.Run(backend, func(t *testing.T) {
			l, _ := openLedger(t)
			s := "gil/c9/b1"
			n := 0
			bookCall := func(turnID, source, kind, actor string, turnAt, at time.Time, tk modelinfo.Tokens) {
				t.Helper()
				n++
				mustUpdate(t, l, func(tx *Tx) error {
					if err := tx.RecordTurn(Turn{TurnID: turnID, Session: s, AgentID: "gil", Backend: backend, Source: source, StartedAt: turnAt}); err != nil {
						return err
					}
					_, err := tx.Book(Call{
						Key: fmt.Sprintf("k%d", n), Backend: backend, Provider: "anthropic", Model: "claude-opus-5",
						Session: s, AgentID: "gil", TurnID: turnID, Actor: actor,
						Kind: kind, Finality: FinalityCompleted, ClassMethod: ClassMethodObserved,
						BilledAt: at, Tokens: tk,
					})
					return err
				})
			}
			fill := func() int {
				t.Helper()
				f, err := l.LatestCallFill(s)
				if err != nil {
					t.Fatal(err)
				}
				return f
			}

			if f := fill(); f != 0 {
				t.Fatalf("empty session fill = %d, want 0", f)
			}
			bookCall("T1", SourceUser, KindCall, "", t0, t0, tok(100, 1000))
			bookCall("T1", SourceUser, KindCall, "", t0, t0.Add(time.Second), tok(100, 300_000))
			bookCall("T1", SourceUser, KindCall, "sub1", t0, t0.Add(2*time.Second), tok(5, 7))
			if f := fill(); f != 300_100 {
				t.Fatalf("fill = %d, want 300100: the newest main-thread call, not the subagent's", f)
			}

			// T2 starts, compacts before its prompt, then calls.
			t2 := t0.Add(time.Minute)
			cAt := t2.Add(time.Second)
			if backend == BackendCodex {
				mustUpdate(t, l, func(tx *Tx) error {
					return tx.RecordTurn(Turn{TurnID: "C", Session: s, AgentID: "gil", Backend: backend, Source: SourceCompaction, StartedAt: cAt, EndedAt: cAt, ActivityClosedAt: cAt})
				})
			} else {
				bookCall("T2", SourceUser, KindCompaction, "", t2, cAt, tok(300_100, 0))
			}
			if f := fill(); f != 0 {
				t.Errorf("fill after a compaction = %d, want 0 (unknown): the latest call predates it", f)
			}
			bookCall("T2", SourceUser, KindCall, "", t2, cAt.Add(time.Second), tok(50, 60_000))
			if f := fill(); f != 60_050 {
				t.Errorf("fill after a post-compaction call = %d, want 60050 (its turn started before the compaction)", f)
			}
		})
	}
}

// TestLastModel (#3508): the model a session's own thread last ran on, for a
// conversation foci kept no record of. Calls of subagents, CC's overhead and
// the <synthetic> sentinel say nothing about it; a compaction after the last
// call leaves none; a model CC fell back to after a refusal is not the
// session's, whenever the refused attempt was booked.
func TestLastModel(t *testing.T) {
	type row struct {
		model, kind, actor, source, fallback string
	}
	call := func(model string) row { return row{model: model, kind: KindCall} }
	for _, tc := range []struct {
		name string
		rows []row
		want string
	}{
		{"never ran", nil, ""},
		{"last call", []row{call("claude-opus-5"), call("claude-opus-5-5")}, "claude-opus-5-5"},
		{"not the subagent's, the overhead's or the sentinel's", []row{call("claude-opus-5-5"),
			{model: "claude-haiku-5-5", kind: KindCall, actor: "sub1"}, {model: "claude-haiku-5-5", kind: KindOverhead}, call("<synthetic>")}, "claude-opus-5-5"},
		{"compacted since", []row{call("claude-opus-5-5"), {model: "claude-opus-5-5", kind: KindCompaction}}, ""},
		{"compacted since, on a compaction turn", []row{call("claude-opus-5-5"), {model: "claude-opus-5-5", kind: KindCall, source: SourceCompaction}}, ""},
		{"ran after the compaction", []row{{model: "claude-opus-5", kind: KindCompaction}, call("claude-opus-5-5")}, "claude-opus-5-5"},
		{"refusal fallback", []row{call("claude-opus-5-5"), call("claude-opus-4-8"),
			{model: "claude-opus-5-5", kind: KindCall, fallback: "claude-opus-4-8"}}, "claude-opus-5-5"},
		{"back from a fallback", []row{call("claude-opus-5-5"), call("claude-opus-4-8"),
			{model: "claude-opus-5-5", kind: KindCall, fallback: "claude-opus-4-8"}, call("claude-sonnet-5-5")}, "claude-sonnet-5-5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l, _ := openLedger(t)
			for i, r := range tc.rows {
				at := t0.Add(time.Duration(i) * time.Minute)
				turnID, source := fmt.Sprintf("T%d", i), r.source
				if source == "" {
					source = SourceUser
				}
				c := Call{Key: fmt.Sprintf("k%d", i), Backend: BackendCCStream, Provider: "anthropic", Model: r.model,
					Session: "gil/c9", AgentID: "gil", TurnID: turnID, Actor: r.actor, Kind: r.kind,
					Finality: FinalityCompleted, ClassMethod: ClassMethodObserved, BilledAt: at,
					Tokens: modelinfo.Tokens{modelinfo.ClassInput: 5}}
				if r.kind == KindOverhead {
					c.TurnID = ""
				}
				if r.fallback != "" {
					c.Detail = map[string]any{"fallback_model": r.fallback}
				}
				mustUpdate(t, l, func(tx *Tx) error {
					if err := tx.RecordTurn(Turn{TurnID: turnID, Session: "gil/c9", AgentID: "gil", Backend: BackendCCStream, Source: source, StartedAt: at}); err != nil {
						return err
					}
					_, err := tx.Book(c)
					return err
				})
			}
			got, err := l.LastModel(BackendCCStream, "gil/c9")
			if err != nil || got != tc.want {
				t.Errorf("LastModel = %q, %v; want %q", got, err, tc.want)
			}
			if other, err := l.LastModel(BackendCodex, "gil/c9"); err != nil || other != "" {
				t.Errorf("LastModel of another backend = %q, %v; want none", other, err)
			}
		})
	}
}
