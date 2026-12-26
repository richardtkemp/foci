package jitmemory

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/sqlite"
)

// fakeFork is a fork judge that records its prompts and answers answer.
type fakeFork struct {
	answer  string
	err     error
	prompts []string
}

func (f *fakeFork) judge(_ context.Context, prompt string) (string, CallReport, error) {
	f.prompts = append(f.prompts, prompt)
	if f.err != nil {
		return "", CallReport{}, f.err
	}
	return f.answer, CallReport{Model: "opus", CostUSD: 0.05, Duration: 1500 * time.Millisecond, CacheReadTokens: 90000}, nil
}

// runFork runs one message over the three-note fixture in fork mode.
func runFork(t *testing.T, f *fixture, fork *fakeFork, cheapFirst bool) Outcome {
	t.Helper()
	s := settings()
	s.QueryStrategy = QueryRaw
	s.CheapJudgeFirst = cheapFirst
	return f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleAgent,
		Text: "Anna's archive mirror please", Settings: s, ForkJudge: fork.judge})
}

type runRow struct {
	mode, forkAnswer, judgeAnswer, hits, calls string
	forkCost                                   float64
	forkMS                                     int64
}

func readRun(t *testing.T, f *fixture, id int64) runRow {
	t.Helper()
	var r runRow
	if err := f.store.db.QueryRow(`SELECT judge_mode, fork_answer, judge_answer, hits, calls, fork_cost_usd, fork_ms FROM runs WHERE id = ?`, id).
		Scan(&r.mode, &r.forkAnswer, &r.judgeAnswer, &r.hits, &r.calls, &r.forkCost, &r.forkMS); err != nil {
		t.Fatal(err)
	}
	return r
}

// TestRun_ForkJudgesAllWithoutCheapFirst (#3402 req 1, 7): the fork gets
// every candidate; its pick is injected; the external judge is never
// called; jit_memory.db records the mode, the fork's answer, cost and ms.
func TestRun_ForkJudgesAllWithoutCheapFirst(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	fork := &fakeFork{answer: "2"}
	o := runFork(t, f, fork, false)
	if o.Err != nil || !strings.Contains(o.Injection, "--- b.md") || strings.Contains(o.Injection, "a.md") {
		t.Fatalf("outcome = %+v", o)
	}
	if len(f.model.judged) != 0 {
		t.Fatalf("the external judge ran %d times in fork mode without cheap-first", len(f.model.judged))
	}
	if len(fork.prompts) != 1 || !strings.Contains(fork.prompts[0], "[3] c.md") || !strings.HasPrefix(fork.prompts[0], "[foci JIT memory judge") {
		t.Fatalf("fork prompt:\n%v", fork.prompts)
	}
	r := readRun(t, f, o.RunID)
	if r.mode != JudgeModeFork || r.forkAnswer != "2" || r.forkCost != 0.05 || r.forkMS != 1500 ||
		!strings.Contains(r.calls, `"kind":"fork_judge"`) || !strings.Contains(r.calls, `"cache_read":90000`) {
		t.Fatalf("logged run: %+v", r)
	}
}

// TestRun_ForkNoneDeliversNothing (#3402 req 1): a fork that answers none
// gives no injection, so nothing is delivered and no main turn starts.
func TestRun_ForkNoneDeliversNothing(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	o := runFork(t, f, &fakeFork{answer: "none"}, false)
	if o.Injection != "" || o.Err != nil || o.Skipped != "none relevant" {
		t.Fatalf("outcome = %+v", o)
	}
}

// TestRun_CheapFirstFiltersForTheFork (#3402 req 5): the external judge
// runs first; the fork sees only its picks, numbered afresh; the fork's
// number maps back to the right note.
func TestRun_CheapFirstFiltersForTheFork(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = `{"notes": [3, 2]}` // c.md, b.md
	fork := &fakeFork{answer: "2"}
	o := runFork(t, f, fork, true)
	if o.Err != nil {
		t.Fatalf("outcome = %+v", o)
	}
	p := fork.prompts[0]
	if !strings.Contains(p, "[1] c.md") || !strings.Contains(p, "[2] b.md") || strings.Contains(p, "a.md") || strings.Contains(p, "[3]") {
		t.Fatalf("the fork should see c.md then b.md only:\n%s", p)
	}
	if !strings.Contains(o.Injection, "--- b.md") || strings.Contains(o.Injection, "c.md") {
		t.Fatalf("the fork's 2 is b.md; injection:\n%s", o.Injection)
	}
	r := readRun(t, f, o.RunID)
	if r.judgeAnswer != `{"notes": [3, 2]}` || r.forkAnswer != "2" || !strings.Contains(r.hits, `"detail":"cheap judge"`) {
		t.Fatalf("logged run: %+v", r)
	}
}

// TestRun_ForkPicksAreExemptFromLimits (#3422, Dick 2026-12-08: "Those are
// injected to main session with no count ceiling", "Fork picks exempt from
// limits"): the fork names three notes; all three are injected whole, even
// with an inject_max_chars budget that fits only part of one, and none is
// logged as capped.
func TestRun_ForkPicksAreExemptFromLimits(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	s := settings()
	s.QueryStrategy = QueryRaw
	s.InjectMaxChars = 200
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleAgent,
		Text: "Anna's archive mirror please", Settings: s, ForkJudge: (&fakeFork{answer: "3, 1, 2"}).judge})
	if o.Err != nil {
		t.Fatalf("outcome = %+v", o)
	}
	for _, want := range []string{"--- a.md", "--- b.md", "bravo note about the archive mirror", "--- c.md", "charlie note about the archive mirror"} {
		if !strings.Contains(o.Injection, want) {
			t.Fatalf("injection lacks %q:\n%s", want, o.Injection)
		}
	}
	if strings.Contains(o.Injection, " …") {
		t.Fatalf("a fork pick was cut to the size budget:\n%s", o.Injection)
	}
	r := readRun(t, f, o.RunID)
	if strings.Count(r.hits, `"verdict":"judged_relevant"`) != 3 || strings.Contains(r.hits, "judged_relevant_capped") {
		t.Fatalf("logged verdicts: %s", r.hits)
	}
}

// TestRun_ForkFallbackKeepsTheCap (#3422 R1): when no fork can run, the
// external judge decides, and its 2-note cap (#3304 Q6) still applies.
func TestRun_ForkFallbackKeepsTheCap(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = `{"notes": [3, 1, 2]}`
	o := runFork(t, f, &fakeFork{err: ErrForkUnavailable}, false)
	if o.Err != nil || strings.Contains(o.Injection, "b.md") || !strings.Contains(o.Injection, "--- c.md") || !strings.Contains(o.Injection, "--- a.md") {
		t.Fatalf("outcome = %+v", o)
	}
	if r := readRun(t, f, o.RunID); strings.Count(r.hits, "judged_relevant_capped") != 1 {
		t.Fatalf("logged verdicts: %s", r.hits)
	}
}

// TestForkPrompt_TellsTheForkItsJob (#3422 R2, R3; Dick 2026-12-08: "Tell
// the fork what it's doing"): the prompt says it is a fork choosing notes
// for the main session, asks for no ranking, and says none is fine.
func TestForkPrompt_TellsTheForkItsJob(t *testing.T) {
	p := forkPrompt("msg", nil, false)
	for _, want := range []string{"temporary fork of this conversation", "main session", "if you were the one continuing the work",
		"do not rank them", "Answering none is completely acceptable"} {
		if !strings.Contains(p, want) {
			t.Fatalf("fork prompt lacks %q:\n%s", want, p)
		}
	}
	if strings.Contains(p, "most useful first") {
		t.Fatalf("fork prompt still asks for a ranking:\n%s", p)
	}
}

// TestRun_CheapNoneMeansNoFork (#3402 req 5): "its none = no fork".
func TestRun_CheapNoneMeansNoFork(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = `{"notes": []}`
	fork := &fakeFork{answer: "1"}
	o := runFork(t, f, fork, true)
	if len(fork.prompts) != 0 {
		t.Fatalf("the fork ran after the cheap judge said none")
	}
	if o.Injection != "" {
		t.Fatalf("outcome = %+v", o)
	}
}

// TestRun_ForkUnavailableFallsBackToExternal: no fork (ErrForkUnavailable)
// leaves the run to the external judge, recorded as external_fallback.
func TestRun_ForkUnavailableFallsBackToExternal(t *testing.T) {
	for _, cheap := range []bool{false, true} {
		t.Run(fmt.Sprint("cheap=", cheap), func(t *testing.T) {
			f := newFixture(t)
			f.results["*"] = threeHits(t, f)
			f.model.verdict = `{"notes": [1]}`
			o := runFork(t, f, &fakeFork{err: fmt.Errorf("%w: no conversation", ErrForkUnavailable)}, cheap)
			if !strings.Contains(o.Injection, "--- a.md") {
				t.Fatalf("outcome = %+v", o)
			}
			if len(f.model.judged) != 1 {
				t.Fatalf("external judge calls = %d, want 1", len(f.model.judged))
			}
			r := readRun(t, f, o.RunID)
			if r.mode != JudgeModeForkFallback || !strings.Contains(r.forkAnswer, "no conversation") {
				t.Fatalf("logged run: %+v", r)
			}
		})
	}
}

// TestRun_ForkErrorInjectsNothing: a failed fork (not "unavailable") is one
// WARN, no retry, no injection, like a failed external judge.
func TestRun_ForkErrorInjectsNothing(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	o := runFork(t, f, &fakeFork{err: errors.New("the fork called a tool; it was stopped")}, false)
	if o.Injection != "" || o.Err == nil || len(f.model.judged) != 0 {
		t.Fatalf("outcome = %+v, external calls %d", o, len(f.model.judged))
	}
}

// TestRun_ExternalModeRecordsMode: the external path records judge_mode.
func TestRun_ExternalModeRecordsMode(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	s := settings()
	s.QueryStrategy = QueryRaw
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive mirror please", Settings: s})
	if r := readRun(t, f, o.RunID); r.mode != JudgeModeExternal || r.forkAnswer != "" {
		t.Fatalf("logged run: %+v", r)
	}
}

// TestOpenStore_AddsForkColumnsToOldDB: a jit_memory.db made before #3402
// gains the new runs columns at open, and a run logs into it.
func TestOpenStore_AddsForkColumnsToOldDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "old.db")
	old := strings.Replace(storeSchema[0], `,
		judge_mode TEXT NOT NULL DEFAULT '',
		fork_answer TEXT NOT NULL DEFAULT '',
		fork_cost_usd REAL NOT NULL DEFAULT 0,
		fork_ms INTEGER NOT NULL DEFAULT 0`, "", 1)
	if old == storeSchema[0] {
		t.Fatal("test cannot build the pre-#3402 schema")
	}
	db, err := sqlite.OpenInit(path, old)
	if err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id, err := s.LogRun(&RunRecord{Time: time.Now(), AgentID: "a", SessionKey: "a/c1", Role: "user", JudgeMode: JudgeModeFork, ForkAnswer: "none"})
	if err != nil {
		t.Fatal(err)
	}
	var mode string
	if err := s.db.QueryRow(`SELECT judge_mode FROM runs WHERE id = ?`, id).Scan(&mode); err != nil || mode != JudgeModeFork {
		t.Fatalf("judge_mode = %q, %v", mode, err)
	}
}

// TestForkPrompt_SaysNotesAreShownExactly (#3427; Dick 2026-12-08: "Must
// clarify that what you have been shown is *exactly* what will be given to
// the main session"): the fork picked notes that were only a heading,
// assuming foci would expand them. The prompt says each note is shown
// exactly as delivered, nothing is fetched later, and a bare title carries
// no information.
func TestForkPrompt_SaysNotesAreShownExactly(t *testing.T) {
	p := forkPrompt("msg", nil, false)
	for _, want := range []string{"exactly as foci would give it to the main session",
		"nothing is expanded or fetched later", "only a title or heading", "by what it shows"} {
		if !strings.Contains(p, want) {
			t.Fatalf("fork prompt lacks %q:\n%s", want, p)
		}
	}
}

// TestRun_InjectionHeaderNamesTheJudge (#3427): the injection header says
// who judged the notes: the fork, or the fast model (external mode, and the
// fork-mode fallback when no fork judged).
func TestRun_InjectionHeaderNamesTheJudge(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	o := runFork(t, f, &fakeFork{answer: "2"}, false)
	if !strings.HasPrefix(o.Injection, InjectionHeaderFork) || strings.Contains(o.Injection, "fast model") {
		t.Fatalf("fork injection header:\n%s", o.Injection)
	}

	f = newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = `{"notes": [1]}`
	o = runFork(t, f, &fakeFork{err: fmt.Errorf("%w: no conversation", ErrForkUnavailable)}, false)
	if !strings.HasPrefix(o.Injection, InjectionHeader) {
		t.Fatalf("fallback injection header:\n%s", o.Injection)
	}
}
