package jitmemory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/log"
	"foci/internal/memory"
	"foci/internal/memsearch"
)

func TestParseQueries_StripsPreambleAndMarkers(t *testing.T) {
	// The shape Llama 3.1 8B returned in the #3175 evidence.
	answer := "Here are three potential keyword search queries:\n\n1. \"Anna archive link\"\n2) Anna document repository\n- Sharepoint link Anna archive\n- a fourth query"
	got := ParseQueries(answer)
	want := []string{"Anna archive link", "Anna document repository", "Sharepoint link Anna archive"}
	if strings.Join(got, "|") != strings.Join(want, "|") {
		t.Fatalf("ParseQueries = %q, want %q", got, want)
	}
}

func TestParseQueries_DropsLongAndLabelLines(t *testing.T) {
	got := ParseQueries("Queries:\nthis line is far too long to be a keyword query at all really\ncodex steer")
	if len(got) != 1 || got[0] != "codex steer" {
		t.Fatalf("ParseQueries = %q", got)
	}
}

// TestParseVerdict (#3304): only "none" or a bare comma-separated list is a
// verdict; the picks keep the judge's order; prose is not a verdict, even
// when it holds numbers.
func TestParseVerdict(t *testing.T) {
	cases := []struct {
		answer string
		n      int
		want   []int
		ok     bool
	}{
		{"none", 3, nil, true},
		{"None.", 3, nil, true},
		{" NONE \n", 3, nil, true},
		{"2, 3", 3, []int{1, 2}, true},
		{"3, 1", 3, []int{2, 0}, true},
		{"3,1,3", 3, []int{2, 0}, true},
		{"1, 7", 3, []int{0}, true},
		{"5", 3, nil, true},
		{"2, 5.", 5, []int{1, 4}, true},
		{"[6]", 6, []int{5}, true},
		{"[3, 7]", 7, []int{2, 6}, true},
		{"[7], [6]", 7, []int{6, 5}, true},
		{"[2].", 3, []int{1}, true},
		{"[]", 3, nil, true},
		{"[none]", 3, nil, true},
		{"[1] and 7", 3, nil, false},
		{"[Note 2]", 3, nil, false},
		{"Relevant: 1", 2, nil, false},
		{"Note 4 has a directly relevant gotcha. Note 5 is about apt upgrades. Note 8 is unrelated.", 9, nil, false},
		{"none of them", 3, nil, false},
		{"1 2", 3, nil, false},
		{"", 3, nil, false},
	}
	for _, c := range cases {
		got, ok := ParseVerdict(c.answer, c.n)
		if ok != c.ok || fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("ParseVerdict(%q) = %v, %v; want %v, %v", c.answer, got, ok, c.want, c.ok)
		}
	}
}

// TestParseJSONVerdict (#3459): the JSON form's verdict is one {"notes": [..]}
// object; prose, a cut-off object and the text form's answers are not one.
func TestParseJSONVerdict(t *testing.T) {
	cases := []struct {
		answer string
		n      int
		want   []int
		ok     bool
	}{
		{`{"notes": [2, 1]}`, 3, []int{1, 0}, true},
		{"{\n  \"notes\": [\n    3\n  ]\n}\n", 3, []int{2}, true},
		{`{"notes":[]}`, 3, nil, true},
		{`{"notes":[3,0,9,3,1,-1]}`, 3, []int{2, 0}, true},
		{`{"notes": [2, 1`, 3, nil, false},
		{`{"notes": null}`, 3, nil, false},
		{`{}`, 3, nil, false},
		{`{"notes": "2"}`, 3, nil, false},
		{`{"notes": [2]} because note 2 fits`, 3, nil, false},
		{`Looking at the message: {"notes": [2]}`, 3, nil, false},
		{"[2]", 3, nil, false},
		{"2, 3", 3, nil, false},
		{"none", 3, nil, false},
		{"", 3, nil, false},
	}
	for _, c := range cases {
		got, ok := ParseJSONVerdict(c.answer, c.n)
		if ok != c.ok || fmt.Sprint(got) != fmt.Sprint(c.want) {
			t.Errorf("ParseJSONVerdict(%q) = %v, %v; want %v, %v", c.answer, got, ok, c.want, c.ok)
		}
	}
}

// TestJudgeCall_JSONForm (#3459): the judge's JSON form is its text form with
// only the answer-format sentences changed, the wiki clause kept.
func TestJudgeCall_JSONForm(t *testing.T) {
	for _, wiki := range []bool{false, true} {
		c := judgeCall(Settings{}, "MESSAGE AND NOTES", wiki)
		system := strings.Replace(c.System,
			"Reply with the numbers of the useful notes, most useful first, comma-separated (for example: 2, 5), or the word none. Nothing else.",
			`Reply with a JSON object {"notes": [...]} listing the numbers of the useful notes, most useful first (for example: {"notes": [2, 5]}), or {"notes": []} when no note is useful, which is the usual answer.`, 1)
		if system == c.System || c.JSON.System != system {
			t.Errorf("wiki %v: JSON system prompt = %q, want %q", wiki, c.JSON.System, system)
		}
		user := strings.TrimSuffix(c.User, judgeUserClosing) +
			"\nYour answer: {\"notes\": [...]} with the numbers of the useful notes, most useful first, or {\"notes\": []} when none is useful."
		if c.JSON.User != user {
			t.Errorf("wiki %v: JSON user turn = %q, want %q", wiki, c.JSON.User, user)
		}
		if !json.Valid([]byte(c.JSON.Schema)) {
			t.Errorf("schema is not JSON: %s", c.JSON.Schema)
		}
	}
}

const sampleNote = `# 2026-11-11

intro line

## Anna's Archive working domain

Working domain from the NUC: annas-archive.pk (14:50).
The .org one is dead.

### Detail

sub detail about the domain

## Other topic

unrelated text here
`

func writeNote(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

// fakeModel answers the query and judge calls and records them.
type fakeModel struct {
	mu       sync.Mutex
	queries  string
	verdict  string
	queryErr error
	judgeErr error
	judged   []string // the judge prompts
	calls    []string
	judge    []ModelCall // the judge calls
	json     bool        // a local endpoint: judge calls go out in their JSON form
}

func (f *fakeModel) call(_ context.Context, c ModelCall) (string, CallReport, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls = append(f.calls, c.What+"|"+c.Model)
	if strings.Contains(c.What, "queries") {
		return f.queries, CallReport{Model: "m"}, f.queryErr
	}
	f.judged = append(f.judged, c.User)
	f.judge = append(f.judge, c)
	return f.verdict, CallReport{Model: "m", CostUSD: 0.001, JSON: f.json}, f.judgeErr
}

type fixture struct {
	dir     string
	model   *fakeModel
	engine  *Engine
	store   *Store
	own     *memsearch.Index
	results map[string][]memory.Result
	queries []string
}

// fakeBackend is a memory search backend answering from a func.
type fakeBackend func(q string) ([]memory.Result, error)

func (f fakeBackend) Search(q, _ string, _ *memory.SearchOptions) ([]memory.Result, error) {
	return f(q)
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := &fixture{dir: t.TempDir(), model: &fakeModel{verdict: "1"}, results: map[string][]memory.Result{}}
	writeNote(t, f.dir, "a.md", sampleNote)
	writeNote(t, f.dir, "MEMORY.md", "## Lessons\nAnna's Archive is in the system prompt\n")
	store, err := OpenStore(filepath.Join(t.TempDir(), "jit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	own, err := memsearch.OpenIndex(filepath.Join(t.TempDir(), "own.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = own.Close() })
	f.own = own
	ms := &memsearch.Searcher{
		Backends: map[string]memory.Searcher{"x": fakeBackend(func(q string) ([]memory.Result, error) {
			f.queries = append(f.queries, q)
			if r, ok := f.results[q]; ok {
				return r, nil
			}
			return f.results["*"], nil
		})},
		SourceDirs: func() map[string]string { return map[string]string{"clutch": f.dir} },
		Own:        own,
		Window:     func() int { return 3 },
	}
	f.engine = New(Deps{
		AgentID:           "clutch",
		Search:            ms.Search,
		SystemPromptFiles: func() []string { return []string{filepath.Join(f.dir, "MEMORY.md")} },
		Model:             f.model.call,
		Store:             func() *Store { return store },
	})
	return f
}

func settings() Settings {
	return Settings{Enabled: true, SkipChars: 10, ContextChars: 80, ContextMessages: 4, TopN: 5, Wait: time.Second,
		DedupeCompactions: 3, InjectMaxChars: 3000, SectionMaxChars: 1200, QueryStrategy: QueryBoth}
}

func annaHit() memory.Result {
	return memory.Result{Path: "a.md", Source: "clutch", Snippet: "Working domain from the >NUC<: annas-archive.pk"}
}

func TestRun_InjectsJudgedSectionAndLogs(t *testing.T) {
	f := newFixture(t)
	f.model.queries = "Here are the queries:\nAnna archive link"
	f.results["*"] = []memory.Result{
		annaHit(),
		// The asking session's own row and its branch's: dropped (#3185).
		{Path: "clutch/c1", Source: "conversation", Snippet: "own row", RowID: 7, Time: time.Now()},
		{Path: "clutch/c5/b1795000000", Source: "conversation", Snippet: "a branch row", RowID: 8, Time: time.Now()},
		{Path: "MEMORY.md", Source: "clutch", Snippet: ">Anna's< Archive is in the system prompt"},
	}
	out := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser,
		Text: "Recent working link to Anna's archive?", Settings: settings()})
	if out.Err != nil || out.Injection == "" {
		t.Fatalf("outcome = %+v", out)
	}
	if !strings.HasPrefix(out.Injection, InjectionHeader) || !strings.Contains(out.Injection, "annas-archive.pk") {
		t.Fatalf("injection = %q", out.Injection)
	}
	// both: the raw message and the model's query were searched.
	if len(f.queries) != 2 || f.queries[0] != "Recent working link to Anna's archive?" || f.queries[1] != "Anna archive link" {
		t.Fatalf("queries searched = %q", f.queries)
	}
	// Only the a.md section went to the judge: no conversation hit, no
	// system-prompt file.
	judged := f.model.judged[0]
	if strings.Contains(judged, "MEMORY.md") || strings.Contains(judged, "[2]") {
		t.Fatalf("judge saw an excluded hit:\n%s", judged)
	}
	var hits, verdicts string
	if err := f.store.db.QueryRow(`SELECT hits, judge_answer FROM runs WHERE id = ?`, out.RunID).Scan(&hits, &verdicts); err != nil {
		t.Fatal(err)
	}
	for _, v := range []string{"judged_relevant", "excluded", "own_conversation", "non_delivered"} {
		if !strings.Contains(hits, `"verdict":"`+v+`"`) {
			t.Fatalf("logged hits lack verdict %s: %s", v, hits)
		}
	}
	f.engine.SetDelivery(out.RunID, DeliveryAttached)
	var delivery string
	_ = f.store.db.QueryRow(`SELECT delivery FROM runs WHERE id = ?`, out.RunID).Scan(&delivery)
	if delivery != DeliveryAttached {
		t.Fatalf("delivery = %q", delivery)
	}
}

func TestRun_DedupeUntilNCompactions(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	s := settings()
	s.QueryStrategy = QueryRaw
	s.DedupeCompactions = 2
	run := func() Outcome {
		return f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	}
	if o := run(); o.Injection == "" {
		t.Fatalf("first run injected nothing: %+v", o)
	}
	if o := run(); o.Injection != "" || o.Skipped != "no new hits" {
		t.Fatalf("second run in the same session = %+v, want deduped", o)
	}
	f.engine.NoteCompaction("clutch/c1")
	if o := run(); o.Injection != "" {
		t.Fatalf("after 1 of 2 compactions = %+v, want deduped", o)
	}
	f.engine.NoteCompaction("clutch/c1")
	if o := run(); o.Injection == "" {
		t.Fatalf("after 2 compactions the hit should be judged again: %+v", o)
	}
	// Another session has its own set.
	if o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c2", Role: RoleUser, Text: "Anna's archive link please", Settings: s}); o.Injection == "" {
		t.Fatalf("other session deduped: %+v", o)
	}
	// The set survives a restart (a new engine on the same store).
	f2 := New(Deps{AgentID: "clutch", Search: f.engine.deps.Search,
		Model: f.model.call, Store: func() *Store { return f.store }})
	if o := f2.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: s}); o.Injection != "" {
		t.Fatalf("restarted engine re-offered a seen hit: %+v", o)
	}
}

func TestRun_SkipsShortMessageWithoutModelCall(t *testing.T) {
	f := newFixture(t)
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "yes", Settings: settings()})
	if o.Skipped != "short" || len(f.model.calls) != 0 || len(f.queries) != 0 {
		t.Fatalf("outcome %+v calls %v queries %v", o, f.model.calls, f.queries)
	}
}

func TestRun_ShortMessageGetsContext(t *testing.T) {
	f := newFixture(t)
	f.model.queries = "anna archive"
	f.engine.Observe("clutch/c1", RoleAgent, "The Anna's Archive mirror moved to a new domain.")
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "which one works now?", Settings: settings()})
	if len(f.model.calls) == 0 {
		t.Fatal("no model call")
	}
	// The query model saw the earlier agent message as context.
	f.results["*"] = []memory.Result{annaHit()}
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "and the old one?", Settings: settings()})
	j := f.model.judged[len(f.model.judged)-1]
	if !strings.Contains(j, "Earlier messages") || !strings.Contains(j, "mirror moved") || !strings.Contains(j, "which one works now?") {
		t.Fatalf("judge prompt lacks the context:\n%s", j)
	}
}

func TestRun_LongMessageGetsNoContext(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	f.engine.Observe("clutch/c1", RoleAgent, "earlier message")
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser,
		Text: strings.Repeat("a long message about anna's archive domains ", 3), Settings: settings()})
	if strings.Contains(f.model.judged[0], "Earlier messages") {
		t.Fatal("a long message got context")
	}
}

func TestRun_QueryModelFailure(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	f.model.queryErr = errors.New("boom")
	// both: the raw query still runs.
	if o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: settings()}); o.Injection == "" {
		t.Fatalf("both strategy should survive a query-model failure: %+v", o)
	}
	// model: nothing, error reported, no retry.
	s := settings()
	s.QueryStrategy = QueryModel
	n := len(f.model.calls)
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c9", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	if o.Err == nil || o.Injection != "" || len(f.model.calls) != n+1 {
		t.Fatalf("model strategy failure = %+v, calls %d -> %d", o, n, len(f.model.calls))
	}
}

func TestRun_JudgeFailureInjectsNothing(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	f.model.judgeErr = errors.New("timeout")
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: settings()})
	if o.Err == nil || o.Injection != "" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestRun_JudgeNoneInjectsNothing(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	f.model.verdict = "none"
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: settings()})
	if o.Injection != "" || o.Skipped != "none relevant" {
		t.Fatalf("outcome = %+v", o)
	}
}

func TestRun_ModelsArePassedThrough(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	s := settings()
	s.QueryModel, s.JudgeModel = "q-model", "j-model"
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	if strings.Join(f.model.calls, ",") != "jit memory queries|q-model,jit memory judge|j-model" {
		t.Fatalf("calls = %v", f.model.calls)
	}
}

// threeHits writes three notes and returns their search hits, in the order
// the judge sees them ([1] a.md, [2] b.md, [3] c.md).
func threeHits(t *testing.T, f *fixture) []memory.Result {
	t.Helper()
	writeNote(t, f.dir, "b.md", "## Bravo\n\nbravo note about the archive mirror\n")
	writeNote(t, f.dir, "c.md", "## Charlie\n\ncharlie note about the archive mirror\n")
	return []memory.Result{annaHit(),
		{Path: "b.md", Source: "clutch", Snippet: ">bravo< note"},
		{Path: "c.md", Source: "clutch", Snippet: ">charlie< note"}}
}

// TestRun_CapsAtTwoNotesInJudgeOrder (#3304, Dick Q6 "Cap at 2 notes
// (code)"): the judge names three; the first two it named are injected, in
// its order, and the third is logged as capped.
func TestRun_CapsAtTwoNotesInJudgeOrder(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = "3, 1, 2"
	s := settings()
	s.QueryStrategy = QueryRaw
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive mirror please", Settings: s})
	if o.Err != nil {
		t.Fatalf("outcome = %+v", o)
	}
	if !strings.Contains(f.model.judged[0], "[3] c.md") {
		t.Fatalf("judge did not see three notes:\n%s", f.model.judged[0])
	}
	ci, ai := strings.Index(o.Injection, "--- c.md"), strings.Index(o.Injection, "--- a.md")
	if ci < 0 || ai < 0 || ci > ai || strings.Contains(o.Injection, "b.md") {
		t.Fatalf("injection should carry c.md then a.md and not b.md:\n%s", o.Injection)
	}
	var hits string
	if err := f.store.db.QueryRow(`SELECT hits FROM runs WHERE id = ?`, o.RunID).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if strings.Count(hits, `"verdict":"judged_relevant"`) != 2 || !strings.Contains(hits, `"path":"b.md"`) ||
		strings.Count(hits, `"verdict":"judged_relevant_capped"`) != 1 {
		t.Fatalf("logged verdicts: %s", hits)
	}
}

// TestRun_ProseVerdictInjectsNothing (#3304): a judge answer in prose names
// notes it rejects as well as ones it picks; it injects nothing, logs one
// WARN and records the run's error.
func TestRun_ProseVerdictInjectsNothing(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	f := newFixture(t)
	f.results["*"] = threeHits(t, f)
	f.model.verdict = "Note 1 is about the archive domain. Note 2 is unrelated, and so is note 3."
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive mirror please", Settings: settings()})
	if o.Injection != "" || o.Err == nil {
		t.Fatalf("outcome = %+v, want no injection and an error", o)
	}
	if n := strings.Count(buf.String(), "judge answer is not a number list"); n != 1 || !strings.Contains(buf.String(), "WARN") {
		t.Fatalf("want one WARN line, log:\n%s", buf.String())
	}
	var hits, errText string
	if err := f.store.db.QueryRow(`SELECT hits, error FROM runs WHERE id = ?`, o.RunID).Scan(&hits, &errText); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(hits, "judged_relevant") || !strings.Contains(hits, `"verdict":"unparsed"`) || errText == "" {
		t.Fatalf("logged run: hits %s error %q", hits, errText)
	}
}

// TestRun_JSONVerdict (#3459): an answer to the judge's JSON form is read as
// JSON: its notes are injected, an empty list injects nothing without an
// error, and prose with numbers in it stays unparsed (#3304).
func TestRun_JSONVerdict(t *testing.T) {
	cases := []struct {
		name, answer, verdict string
		inject, fail          bool
	}{
		{"pick", `{"notes": [1]}`, "judged_relevant", true, false},
		{"none", `{"notes": []}`, "judged_irrelevant", false, false},
		{"prose", "Let me evaluate each note:\n\n[1] is about the mirror", "unparsed", false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			f := newFixture(t)
			f.model.json = true
			f.results["*"] = []memory.Result{annaHit()}
			f.model.verdict = c.answer
			o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: settings()})
			if (o.Injection != "") != c.inject || (o.Err != nil) != c.fail {
				t.Fatalf("outcome = %+v", o)
			}
			var hits string
			if err := f.store.db.QueryRow(`SELECT hits FROM runs WHERE id = ?`, o.RunID).Scan(&hits); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(hits, `"verdict":"`+c.verdict+`"`) {
				t.Fatalf("logged hits %s, want verdict %s", hits, c.verdict)
			}
		})
	}
}

// TestRun_JudgeCallSettings (#3304): the judge call carries the Settings'
// model, reasoning effort, token cap and provider routing; with none set it
// is the call it was before (40 tokens, no effort or provider override).
func TestRun_JudgeCallSettings(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: settings()})
	want := ModelCall{What: "jit memory judge", System: judgeSystemPrompt, User: f.model.judged[0], MaxTokens: 40, WholeInput: true}
	want.JSON = f.model.judge[0].JSON // TestJudgeCall_JSONForm
	if got := f.model.judge[0]; got != want {
		t.Fatalf("unset judge call = %+v, want %+v", got, want)
	}
	s := settings()
	s.JudgeModel, s.JudgeReasoningEffort, s.JudgeMaxTokens, s.JudgeProvider, s.JudgeNoFallbacks = "~openai/gpt-luna-latest", "low", 2000, "any", true
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c2", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	want = ModelCall{What: "jit memory judge", Model: "~openai/gpt-luna-latest", System: judgeSystemPrompt, User: f.model.judged[1],
		MaxTokens: 2000, Reasoning: "low", Provider: "any", NoFallbacks: true, WholeInput: true}
	want.JSON = f.model.judge[1].JSON
	if got := f.model.judge[1]; got != want {
		t.Fatalf("set judge call = %+v, want %+v", got, want)
	}
}

func TestFormatInjection_Cap(t *testing.T) {
	hits := []*Hit{{Path: "a.md", Section: "A", text: strings.Repeat("x", 500)}, {Path: "b.md", Section: "B", text: strings.Repeat("y", 500)}}
	got := FormatInjection(InjectionHeader, hits, len([]rune(InjectionHeader))+600)
	if !strings.Contains(got, "a.md") || strings.Contains(got, "b.md") {
		t.Fatalf("cap kept the wrong sections: %q", got)
	}
	one := FormatInjection(InjectionHeader, hits[:1], len([]rune(InjectionHeader))+100)
	if n := len([]rune(one)); n > len([]rune(InjectionHeader))+102 {
		t.Fatalf("first section not cut to the cap: %d runes", n)
	}
}

func TestSaysNone(t *testing.T) {
	for _, a := range []string{"NONE", "none", " None.\n", "\"NONE\""} {
		if !SaysNone(a) {
			t.Errorf("SaysNone(%q) = false", a)
		}
	}
	for _, a := range []string{"none of the above\nfoo", "android client install", "NONE\nandroid client", ""} {
		if SaysNone(a) {
			t.Errorf("SaysNone(%q) = true", a)
		}
	}
}

// The query writer may say "don't search" (Dick 2026-11-19): a NONE answer
// skips the whole run, the raw-message search and the judge included.
func TestRun_QueryModelNoneSkipsSearchAndJudge(t *testing.T) {
	f := newFixture(t)
	f.model.queries = "NONE"
	f.results["*"] = []memory.Result{annaHit()}
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser,
		Text: "Thanks, that looks good to me", Settings: settings()})
	if o.Skipped != "query model: none" || o.Injection != "" {
		t.Fatalf("outcome = %+v", o)
	}
	if len(f.queries) != 0 || len(f.model.judged) != 0 {
		t.Fatalf("searched %q, judged %d times; want neither", f.queries, len(f.model.judged))
	}
}

// Earlier messages are labelled as background, and the current message as
// CURRENT, so the models do not take an earlier topic for the subject.
func TestMessageBlock_LabelsContextAsBackground(t *testing.T) {
	b := messageBlock(RoleUser, "install the latest client", []Msg{{Role: RoleAgent, Text: "the obsidian vault skill"}})
	if !strings.Contains(b, "background only") || !strings.Contains(b, "CURRENT message (from the user):\ninstall the latest client") {
		t.Fatalf("block:\n%s", b)
	}
	for _, p := range []string{querySystemPrompt, judgeSystemPrompt} {
		if !strings.Contains(p, "CURRENT") {
			t.Errorf("prompt does not name the CURRENT message: %q", p)
		}
	}
}

// A note the asking session's family wrote through its tools (here: its
// reflection branch's heredoc) within the window is not offered to that
// session's judge; another session still gets it (#3185).
func TestRun_DropsOwnFamilyNote(t *testing.T) {
	f := newFixture(t)
	f.results["*"] = []memory.Result{annaHit()}
	s := settings()
	s.QueryStrategy = QueryRaw
	// A Claude Code Bash input, as OnToolStart carries it: JSON, the
	// heredoc body in the command string.
	f.own.Observe("clutch/c1/b1795000000", `{"command":"cat >> memory/a.md <<'EOF'\n## Anna's Archive working domain\n\nWorking domain from the NUC: annas-archive.pk (14:50).\nThe .org one is dead.\nEOF"}`)
	f.own.Flush()
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	if o.Injection != "" || o.Skipped != "no new hits" {
		t.Fatalf("own note offered: %+v", o)
	}
	var hits string
	if err := f.store.db.QueryRow(`SELECT hits FROM runs WHERE id = ?`, o.RunID).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(hits, `"verdict":"own_note"`) {
		t.Fatalf("drop not logged: %s", hits)
	}
	if o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c2", Role: RoleUser, Text: "Anna's archive link please", Settings: s}); o.Injection == "" {
		t.Fatalf("another session lost the note: %+v", o)
	}
}

// Another session's conversation row is a candidate: the judge sees it
// labelled with its session, row and time.
func TestRun_ConversationHitIsJudged(t *testing.T) {
	f := newFixture(t)
	at := time.Date(2026, 11, 19, 14, 2, 0, 0, time.UTC)
	f.results["*"] = []memory.Result{{Path: "clutch/c2", Source: "conversation", RowID: 45, Time: at,
		Snippet: "the >annas-archive< mirror is annas-archive.pk"}}
	s := settings()
	s.QueryStrategy = QueryRaw
	o := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "Anna's archive link please", Settings: s})
	if o.Injection == "" || !strings.Contains(o.Injection, "clutch/c2#45") {
		t.Fatalf("outcome = %+v", o)
	}
	if j := f.model.judged[0]; !strings.Contains(j, "[1] clutch/c2#45 — conversation 2026-11-19 14:02 UTC") || !strings.Contains(j, "annas-archive.pk") {
		t.Fatalf("judge prompt:\n%s", j)
	}
}

// The judge is told how a conversation hit is shown (speaker, time, the
// matching line marked »): conversation excerpts reach the judge as well as
// memory-file sections (Dick 2026-11-30 19:45, after #3304 dropped it).
func TestJudgePrompt_ExplainsConversationExcerpts(t *testing.T) {
	for _, want := range []string{"memory files", "excerpt of an earlier conversation", "»"} {
		if !strings.Contains(judgeSystemPrompt, want) {
			t.Errorf("judge prompt lacks %q: %q", want, judgeSystemPrompt)
		}
	}
}

// TestJudgeCall_FramesTheMessageAsData (Dick 2026-12-11 22:48: "Update cheap
// judge prompt please"): the cheap judge answered the chat message itself in
// prose ("I don't know which turn that was…") in every logged format
// failure. Its user turn now opens by saying it is not the assistant and the
// messages are data, and ends with the answer format. The fork judge's
// prompt keeps its own framing.
func TestJudgeCall_FramesTheMessageAsData(t *testing.T) {
	user := judgeCall(Settings{}, judgePrompt("CURRENT message (from the user):\nWhat turn finished at 2235?\n", nil), false).User
	if !strings.HasPrefix(user, judgeUserOpening) || !strings.Contains(user, "Do not answer or reply") {
		t.Fatalf("judge user turn lacks the data framing:\n%s", user)
	}
	if !strings.HasSuffix(user, judgeUserClosing) || !strings.Contains(judgeUserClosing, "or the word none. Nothing else.") {
		t.Fatalf("judge user turn does not end with the answer format:\n%s", user)
	}
	if fp := forkPrompt("msg", nil, false); strings.Contains(fp, judgeUserOpening) || strings.Contains(fp, judgeUserClosing) {
		t.Fatalf("fork prompt gained the cheap judge's framing:\n%s", fp)
	}
}
