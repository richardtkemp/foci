// Package jitmemory is just-in-time memory search (#3175).
//
// Dick 2026-11-19: when the user sends the agent a message, or the agent
// sends the user one, foci searches the agent's memory for it, a fast model
// judges which hits are useful context for the agent, and foci gives the
// agent those. For a user message they are attached to the message; for an
// agent message they are sent to the agent as information it need not answer.
// The feature is off by default and invisible to the user.
//
// One run (Engine.Run) is:
//
//  1. skip a message shorter than Settings.SkipChars;
//  2. for a message shorter than Settings.ContextChars, take the previous
//     Settings.ContextMessages messages of the chat (both sides) as context;
//  3. make the queries (Settings.QueryStrategy): the raw message, 1-3
//     keyword queries the fast model writes, or both;
//  4. search with each query through the agent's shared memory search
//     (internal/memsearch, the one foci_memory_search uses, #3185), top
//     Settings.TopN kept hits per query. The shared search drops the asking
//     session family's own recent material (its conversation rows and the
//     notes it wrote or read, within Settings.DedupeCompactions
//     compactions) and, for JIT, conversation rows that never reached a
//     chat. JIT then drops hits in files of the agent's system prompt and
//     hits already sent to the judge in this session less than
//     Settings.DedupeCompactions compactions ago;
//  5. give the message, its context and, for each hit, the section of the
//     file around it or the conversation around the row (speaker, time) to
//     the judge (the fast model), which names the relevant ones (possibly
//     none);
//  6. format the relevant sections, within Settings.InjectMaxChars.
//
// An agent with a wiki source (Deps.WikiSources, #3335) searches a narrower
// scope: the wiki whole, the dated memory files (YYYY-MM-DD*.md) of the
// last Settings.RecentDatedDays days, and conversation history; its other
// memory files offer no candidates (foci_memory_search still searches them).
// A wiki note is labelled with its page path, heading and frontmatter
// updated: date, its footnotes stripped; the judge is told wiki notes are
// current facts, and the injection tells the agent to fix a wrong one.
//
// Every run is logged to the Store, for the evaluation Dick asked for. A
// failing step is not retried: it is logged once as a warning and the run
// injects nothing.
package jitmemory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"foci/internal/log"
	"foci/internal/memory"
	"foci/internal/memsearch"
)

var jitLog = log.NewComponentLogger("jit-memory")

// Role is which side of the chat wrote a message.
type Role string

const (
	RoleUser  Role = "user"
	RoleAgent Role = "agent"
)

// Query strategies (Settings.QueryStrategy).
const (
	QueryRaw   = "raw"   // the message itself is the one query
	QueryModel = "model" // the fast model writes 1-3 keyword queries
	QueryBoth  = "both"  // both, hits merged
)

// Settings are the live knobs of the feature ([jit_memory], per agent).
type Settings struct {
	Enabled           bool
	SkipChars         int           // a message shorter than this (runes) is not searched
	ContextChars      int           // a message shorter than this gets the previous messages as context
	ContextMessages   int           // how many previous messages that is
	TopN              int           // hits per query given to the judge
	Wait              time.Duration // how long a user message waits for the result
	RunTimeout        time.Duration // the caller bounds the run's ctx with it (#3348); Run does not read it
	DedupeCompactions int           // compactions before a hit may be judged again in a session
	InjectMaxChars    int           // the most characters one injection carries
	SectionMaxChars   int           // the most characters of one hit's section
	QueryStrategy     string        // raw | model | both
	QueryModel        string        // "" = the fast summary model
	JudgeModel        string        // "" = the [groups] fast model
	// The judge call's settings (#3304); zero values = the fast summary
	// call's own (JudgeMaxTokens 0 = judgeDefaultMaxTokens).
	JudgeReasoningEffort string // "" = the fast summary default
	JudgeMaxTokens       int
	JudgeProvider        string // "" = the model's own provider order
	JudgeNoFallbacks     bool   // pin the call to JudgeProvider
	// RecentDatedDays is how many days of dated memory files (today
	// counted) an agent with a wiki offers to the judge (#3335); < 1 = 1.
	RecentDatedDays int
	// CheapJudgeFirst (#3402): with a fork judge (Request.ForkJudge), the
	// external judge runs first and the fork judges only the notes it picks
	// (its none = no fork). The caller resolves [jit_memory]
	// cheap_judge_first (true/false/auto) into it.
	CheapJudgeFirst bool
}

// CallReport describes one model call.
type CallReport struct {
	Model        string
	InputTokens  int
	OutputTokens int
	// Cache tokens: a fork judge's turn reports them (#3402), so a fork that
	// missed its parent's cache shows; the fast-model calls leave them 0.
	CacheReadTokens  int
	CacheWriteTokens int
	Duration         time.Duration
	CostUSD          float64
	// JSON: the call was sent in its JSON form (ModelCall.JSON), so the
	// answer is the JSON object that form asks for.
	JSON bool
}

// ForkJudgeFunc runs the fork judge (#3402): it gives prompt to an ephemeral
// fork of the session the run is for, which judges the notes against its own
// conversation, and returns the fork's answer. It returns an error wrapping
// ErrForkUnavailable when no fork judges this run (the session cannot be
// forked now, or the fork scope leaves this result to the external judge);
// the run then takes the external judge's verdict.
type ForkJudgeFunc func(ctx context.Context, prompt string) (string, CallReport, error)

// ErrForkUnavailable is a ForkJudgeFunc's "no fork judges this run".
var ErrForkUnavailable = errors.New("no fork judge for this run")

// Judge modes as runs.judge_mode records them (#3402): who decided the
// injection.
const (
	JudgeModeExternal = "external" // the fast-model judge alone
	JudgeModeFork     = "fork"     // the session's fork (after the cheap judge, with CheapJudgeFirst)
	// JudgeModeForkFallback: fork mode, but no fork judged (ErrForkUnavailable);
	// the external judge's verdict stands. runs.fork_answer says why.
	JudgeModeForkFallback = "external_fallback"
)

// ModelCall is one fast-model call. Model "" means the [groups] fast model;
// Reasoning, Provider and NoFallbacks zero = the fast summary call's own
// (app.FastAsk).
type ModelCall struct {
	What        string // names the call
	Model       string
	System      string
	User        string
	MaxTokens   int
	Reasoning   string
	Provider    string
	NoFallbacks bool
	// WholeInput: User must reach the model uncut, whatever its length.
	WholeInput bool
	// JSON, when set, is the call's structured-output form (#3459). It
	// replaces System and User on a local endpoint; the ModelFunc, which
	// knows the endpoint, picks the form and reports it (CallReport.JSON).
	JSON JSONForm
}

// JSONForm is a call that asks for a JSON object: its own prompts, which
// state the JSON answer format, and the JSON schema the answer is held to.
// The zero value = the call has no JSON form.
type JSONForm struct {
	System string
	User   string
	Schema string
}

// ModelFunc makes one fast-model call. It must not retry.
type ModelFunc func(ctx context.Context, c ModelCall) (string, CallReport, error)

// Deps is what an Engine needs from its agent. Every func is called fresh per
// run, so a reindex or a reloaded system prompt is seen.
type Deps struct {
	AgentID string
	// Search runs one search through the agent's shared memory search
	// (memsearch.Searcher.Search, #3185): the one foci_memory_search uses,
	// with the same own-material rules.
	Search func(req memsearch.Request) (memsearch.Outcome, error)
	// SystemPromptFiles lists the absolute paths of the files in the
	// agent's system prompt: hits in them are never offered.
	SystemPromptFiles func() []string
	Model             ModelFunc
	// Store returns the run log and dedupe store; nil (or a nil func) =
	// runs are not recorded and the dedupe set lives in memory only.
	Store func() *Store
	// WikiSources names the agent's wiki sources as its search index names
	// them (#3335); nil or empty = no wiki: every source is searched.
	WikiSources func() []string
	// Now is the clock (nil = time.Now), for the dated-file window.
	Now func() time.Time
}

// Msg is one chat message, for context.
type Msg struct {
	Role Role
	Text string
}

// Request is one message to run on.
type Request struct {
	SessionKey string
	Role       Role
	Text       string
	Settings   Settings
	// ForkJudge, when set, makes the session's fork the judge (#3402:
	// [jit_memory] judge_mode fork); nil = the external judge.
	ForkJudge ForkJudgeFunc
	// FactsOnly makes the injection carry the notes alone under
	// FactsOnlyHeader, with no instruction to the reader (no "no response
	// necessary", no WikiFixLine): for a reader that must not act on the
	// notes, the voice agent of a live call (#3476 J1).
	FactsOnly bool
}

// Outcome is what one run produced.
type Outcome struct {
	RunID     int64  // the Store row (0 = not recorded)
	Injection string // the text to give the agent; "" = nothing relevant
	Skipped   string // why the run did nothing, when it did nothing by design
	Err       error  // the step that failed (already logged)
}

// recentCap bounds the per-session message ring.
const recentCap = 16

// sessionState is one session's dedupe set and recent messages.
type sessionState struct {
	loaded bool
	gen    int            // compactions seen
	seen   map[string]int // hit key -> the gen it was judged in
	recent []Msg
}

// Engine runs JIT memory searches for one agent.
type Engine struct {
	deps Deps

	mu       sync.Mutex
	sessions map[string]*sessionState
}

// New builds an Engine.
func New(deps Deps) *Engine {
	return &Engine{deps: deps, sessions: map[string]*sessionState{}}
}

// store returns the Store, or nil.
func (e *Engine) store() *Store {
	if e.deps.Store == nil {
		return nil
	}
	return e.deps.Store()
}

// SetDelivery records how run id's injection reached the agent (a no-op
// without a Store or a run id).
func (e *Engine) SetDelivery(id int64, mode string) {
	store := e.store()
	if store == nil || id == 0 {
		return
	}
	if err := store.SetDelivery(id, mode); err != nil {
		jitLog.Warnf("record delivery of run %d: %v", id, err)
	}
}

// stateLocked returns sk's state, loading its persisted dedupe set once.
func (e *Engine) stateLocked(sk string) *sessionState {
	st := e.sessions[sk]
	if st == nil {
		st = &sessionState{seen: map[string]int{}}
		e.sessions[sk] = st
	}
	if !st.loaded {
		st.loaded = true
		if store := e.store(); store != nil {
			gen, seen, err := store.LoadSession(sk)
			if err != nil {
				jitLog.Warnf("session=%s load dedupe set: %v", sk, err)
			} else {
				st.gen, st.seen = gen, seen
			}
		}
	}
	return st
}

// NoteCompaction records that sk's context was compacted: hits judged
// Settings.DedupeCompactions compactions ago may be judged again.
func (e *Engine) NoteCompaction(sk string) {
	e.mu.Lock()
	st := e.stateLocked(sk)
	st.gen++
	gen := st.gen
	e.mu.Unlock()
	if store := e.store(); store != nil {
		if err := store.SetGeneration(sk, gen); err != nil {
			jitLog.Warnf("session=%s record compaction: %v", sk, err)
		}
	}
}

// observe appends m to sk's recent messages and returns the ones before it.
func (e *Engine) observe(sk string, m Msg) []Msg {
	e.mu.Lock()
	defer e.mu.Unlock()
	st := e.stateLocked(sk)
	before := append([]Msg(nil), st.recent...)
	st.recent = append(st.recent, m)
	if len(st.recent) > recentCap {
		st.recent = st.recent[len(st.recent)-recentCap:]
	}
	return before
}

// Observe records a message the engine will not run on (the feature off for
// it), so later short messages still get their context.
func (e *Engine) Observe(sk string, role Role, text string) {
	if strings.TrimSpace(text) == "" {
		return
	}
	e.observe(sk, Msg{Role: role, Text: text})
}

// Hit is one candidate memory section.
type Hit struct {
	Key     string `json:"key"` // path#section (a file) or session#row (a conversation row), the dedupe identity
	Source  string `json:"source"`
	Path    string `json:"path"`          // relative to the source dir; the session key for a conversation row
	RowID   int64  `json:"row,omitempty"` // a conversation row's id
	Section string `json:"section"`       // the heading, or "L<line>"; a conversation row's time
	Query   int    `json:"query"`         // index of the first query that found it
	Rank    int    `json:"rank"`          // its position among that query's kept results (0 = dropped)
	ModTime int64  `json:"mtime"`         // the file's mtime, or the row's time (unix)
	// Verdict: judged_relevant (injected), judged_relevant_capped (named
	// past MaxInjectedNotes, #3304), judged_irrelevant, unjudged (the judge
	// call failed), unparsed (the judge answered prose, #3304), seen
	// (deduped), excluded (system prompt file), unreadable, or a memsearch
	// drop reason (own_conversation, own_note, non_delivered; #3185).
	Verdict string `json:"verdict"`
	// Detail says why a dropped hit was dropped (the window, the matches).
	Detail string `json:"detail,omitempty"`
	// Wiki marks a hit from a wiki source (#3335); Updated is its page's
	// frontmatter updated: date ("" = none).
	Wiki    bool   `json:"wiki,omitempty"`
	Updated string `json:"updated,omitempty"`
	text    string
}

// Run runs one message. It is safe to call from many goroutines. ctx bounds
// the whole run.
func (e *Engine) Run(ctx context.Context, req Request) Outcome {
	s := req.Settings
	text := strings.TrimSpace(req.Text)
	before := e.observe(req.SessionKey, Msg{Role: req.Role, Text: text})
	rec := &RunRecord{
		Time: time.Now(), AgentID: e.deps.AgentID, SessionKey: req.SessionKey, Role: string(req.Role),
		TextChars: utf8.RuneCountInString(text), TextHead: headRunes(text, 200), Strategy: s.QueryStrategy,
	}
	start := time.Now()
	finish := func(o Outcome) Outcome {
		rec.TotalMS = time.Since(start).Milliseconds()
		if o.Err != nil {
			rec.Error = o.Err.Error()
		}
		rec.Skipped = o.Skipped
		rec.Injection = o.Injection
		if store := e.store(); store != nil {
			id, err := store.LogRun(rec)
			if err != nil {
				jitLog.Warnf("session=%s record run: %v", req.SessionKey, err)
			}
			o.RunID = id
		}
		return o
	}

	if rec.TextChars < s.SkipChars {
		return finish(Outcome{Skipped: "short"})
	}
	var ctxMsgs []Msg
	if rec.TextChars < s.ContextChars && s.ContextMessages > 0 {
		if n := len(before); n > s.ContextMessages {
			before = before[n-s.ContextMessages:]
		}
		ctxMsgs = before
	}
	rec.ContextMessages = len(ctxMsgs)
	prompt := messageBlock(req.Role, text, ctxMsgs)

	// Queries.
	var queries []string
	strategy := s.QueryStrategy
	if strategy != QueryRaw && strategy != QueryModel {
		strategy = QueryBoth
	}
	if strategy != QueryModel {
		queries = append(queries, headRunes(text, rawQueryMaxRunes))
	}
	if strategy != QueryRaw {
		answer, rep, err := e.deps.Model(ctx, ModelCall{What: "jit memory queries", Model: s.QueryModel,
			System: querySystemPrompt, User: prompt, MaxTokens: 80})
		rec.addCall("query", rep, err)
		if err != nil {
			jitLog.Warnf("session=%s query model failed (no retry): %v%s", req.SessionKey, err, runTimeoutHint(ctx))
			if strategy == QueryModel {
				return finish(Outcome{Err: fmt.Errorf("query model: %w", err)})
			}
		} else if SaysNone(answer) {
			// The query writer judged that the message needs no notes: no
			// search at all, the raw query included.
			return finish(Outcome{Skipped: "query model: none"})
		} else {
			queries = append(queries, ParseQueries(answer)...)
		}
	}
	queries = dedupeStrings(queries)
	rec.Queries = queries
	if len(queries) == 0 {
		return finish(Outcome{Skipped: "no queries"})
	}

	// Search, merge, filter, dedupe.
	wiki := e.wikiSources()
	searchStart := time.Now()
	hits, err := e.collect(req.SessionKey, queries, s, wiki)
	rec.SearchMS = time.Since(searchStart).Milliseconds()
	rec.Hits = hits
	if err != nil {
		jitLog.Warnf("session=%s memory search failed (no retry): %v", req.SessionKey, err)
		return finish(Outcome{Err: fmt.Errorf("search: %w", err)})
	}
	var cands []*Hit
	for i := range hits {
		if hits[i].Verdict == "" {
			cands = append(cands, &hits[i])
		}
	}
	if len(cands) == 0 {
		return finish(Outcome{Skipped: "no new hits"})
	}
	e.markSeen(req.SessionKey, cands)

	// Judge.
	if req.ForkJudge != nil {
		return finish(e.forkJudge(ctx, req, rec, prompt, cands, len(wiki) > 0))
	}
	rec.JudgeMode = JudgeModeExternal
	picked, out, ok := e.externalJudge(ctx, req.SessionKey, rec, s, prompt, cands, len(wiki) > 0)
	if !ok {
		return finish(out)
	}
	return finish(inject(cands, picked, s, MaxInjectedNotes, injectionHead(req, false)))
}

// externalJudge runs the fast-model judge over cands. ok false: the call
// failed or the answer did not parse; every candidate's verdict is set and
// out is the run's outcome. ok true: picked holds the named notes (0-based,
// judge order; possibly none) and no verdict is set yet.
func (e *Engine) externalJudge(ctx context.Context, sk string, rec *RunRecord, s Settings, prompt string, cands []*Hit, wiki bool) (picked []int, out Outcome, ok bool) {
	answer, rep, err := e.deps.Model(ctx, judgeCall(s, judgePrompt(prompt, cands), wiki))
	rec.addCall("judge", rep, err)
	if err != nil {
		jitLog.Warnf("session=%s judge model failed (no retry): %v%s", sk, err, runTimeoutHint(ctx))
		for _, c := range cands {
			c.Verdict = "unjudged"
		}
		return nil, Outcome{Err: fmt.Errorf("judge: %w", err)}, false
	}
	rec.JudgeAnswer = headRunes(answer, 300)
	parse := ParseVerdict
	if rep.JSON {
		parse = ParseJSONVerdict
	}
	picked, ok = parse(answer, len(cands))
	if !ok {
		// Prose: every number in it is not a verdict (#3304: Haiku named
		// notes it rejected). Nothing is injected.
		jitLog.Warnf("session=%s judge answer is not a number list or none; no notes injected: %q", sk, headRunes(answer, 200))
		for _, c := range cands {
			c.Verdict = "unparsed"
		}
		return nil, Outcome{Err: fmt.Errorf("judge: answer is not a number list or none")}, false
	}
	return picked, Outcome{}, true
}

// inject sets the verdicts from picked (0-based indexes into cands, the
// judge's order) and returns the run's outcome. The external judge names the
// most useful first; the first MaxInjectedNotes are injected in that order
// (Dick 2026-11-30 Q6: "Cap at 2 notes (code)"), the rest are logged as
// capped. limit <= 0 means no limits: the fork judge's picks are all
// injected whole, with no count ceiling and no InjectMaxChars budget (#3422).
// head is the injection's opening (injectionHead).
func inject(cands []*Hit, picked []int, s Settings, limit int, head injectionStyle) Outcome {
	for _, c := range cands {
		if c.Verdict == "" {
			c.Verdict = "judged_irrelevant"
		}
	}
	var relevant []*Hit
	for _, i := range picked {
		if limit <= 0 || len(relevant) < limit {
			cands[i].Verdict = "judged_relevant"
			relevant = append(relevant, cands[i])
		} else {
			cands[i].Verdict = "judged_relevant_capped"
		}
	}
	if len(relevant) == 0 {
		return Outcome{Skipped: "none relevant"}
	}
	maxChars := s.InjectMaxChars
	if limit <= 0 {
		// Fork picks are exempt from the size budget too (Dick
		// 2026-12-08: "Fork picks exempt from limits", #3422).
		maxChars = 0
	}
	return Outcome{Injection: FormatInjection(head.text(relevant), relevant, maxChars)}
}

// forkJudge is the judge step of fork mode (#3402). With CheapJudgeFirst
// the external judge runs first: its none ends the run with no fork, and
// the fork sees only the notes it picked (a candidate it dropped is
// judged_irrelevant, detail "cheap judge"). A cheap-judge failure leaves
// every candidate to the fork. The fork's answer is parsed as strictly as
// the external judge's and mapped back to the candidates. When no fork
// judges the run (ErrForkUnavailable), the external judge's verdict stands:
// the cheap judge's when it ran, else a call made now.
func (e *Engine) forkJudge(ctx context.Context, req Request, rec *RunRecord, prompt string, cands []*Hit, wiki bool) Outcome {
	s, sk := req.Settings, req.SessionKey
	rec.JudgeMode = JudgeModeFork
	forkCands := cands
	var cheap []int
	cheapRan := false
	if s.CheapJudgeFirst {
		picked, out, ok := e.externalJudge(ctx, sk, rec, s, prompt, cands, wiki)
		if ok {
			cheapRan = true
			cheap = picked
			if len(picked) == 0 {
				for _, c := range cands {
					c.Verdict, c.Detail = "judged_irrelevant", "cheap judge"
				}
				rec.ForkAnswer = "(no fork: the cheap judge picked none)"
				return Outcome{Skipped: "none relevant (cheap judge)"}
			}
			forkCands = make([]*Hit, 0, len(picked))
			chosen := map[int]bool{}
			for _, i := range picked {
				chosen[i] = true
				forkCands = append(forkCands, cands[i])
			}
			for i, c := range cands {
				if !chosen[i] {
					c.Verdict, c.Detail = "judged_irrelevant", "cheap judge"
				}
			}
		} else {
			// The cheap judge failed: the fork judges every candidate.
			jitLog.Warnf("session=%s cheap judge gave no verdict (%v); the fork judges all %d notes", sk, out.Err, len(cands))
			for _, c := range cands {
				c.Verdict = ""
			}
		}
	}

	answer, rep, err := req.ForkJudge(ctx, forkPrompt(prompt, forkCands, wiki))
	if errors.Is(err, ErrForkUnavailable) {
		rec.JudgeMode = JudgeModeForkFallback
		rec.ForkAnswer = "(no fork: " + err.Error() + ")"
		jitLog.Infof("session=%s no fork judge (%v); the external judge decides", sk, err)
		if cheapRan {
			return inject(cands, cheap, s, MaxInjectedNotes, injectionHead(req, false))
		}
		for _, c := range cands {
			c.Verdict, c.Detail = "", ""
		}
		picked, out, ok := e.externalJudge(ctx, sk, rec, s, prompt, cands, wiki)
		if !ok {
			return out
		}
		return inject(cands, picked, s, MaxInjectedNotes, injectionHead(req, false))
	}
	rec.addCall("fork_judge", rep, err)
	rec.ForkCostUSD, rec.ForkMS = rep.CostUSD, rep.Duration.Milliseconds()
	if err != nil {
		jitLog.Warnf("session=%s fork judge failed (no retry): %v%s", sk, err, runTimeoutHint(ctx))
		for _, c := range forkCands {
			c.Verdict = "unjudged"
		}
		return Outcome{Err: fmt.Errorf("fork judge: %w", err)}
	}
	rec.ForkAnswer = headRunes(answer, 300)
	picked, ok := ParseVerdict(answer, len(forkCands))
	if !ok {
		jitLog.Warnf("session=%s fork judge answer is not a number list or none; no notes injected: %q", sk, headRunes(answer, 200))
		for _, c := range forkCands {
			c.Verdict = "unparsed"
		}
		return Outcome{Err: fmt.Errorf("fork judge: answer is not a number list or none")}
	}
	// Map the fork's numbers (into forkCands) back to cands.
	index := make(map[*Hit]int, len(cands))
	for i, c := range cands {
		index[c] = i
	}
	mapped := make([]int, 0, len(picked))
	for _, i := range picked {
		mapped = append(mapped, index[forkCands[i]])
	}
	for _, c := range forkCands {
		c.Verdict, c.Detail = "", "fork judge"
	}
	// The fork knows what it needs: no count ceiling on its picks (#3422).
	return inject(cands, mapped, s, 0, injectionHead(req, true))
}

// label names a hit for the judge and the injection: its path, or for a
// conversation row session#row (a memory_search query reads more of it). A
// wiki page's path is relative to the vault, prefixed "wiki: " (#3335).
func (h *Hit) label() string {
	if h.RowID > 0 {
		return fmt.Sprintf("%s#%d", h.Path, h.RowID)
	}
	if h.Wiki {
		return "wiki: " + h.Path
	}
	return h.Path
}

// heading is the hit's section for the judge and the injection; a wiki
// note's carries its page's updated: date.
func (h *Hit) heading() string {
	if h.Wiki && h.Updated != "" {
		return fmt.Sprintf("%s (updated %s)", h.Section, h.Updated)
	}
	return h.Section
}

// wikiSources returns the agent's wiki source names (nil = none).
func (e *Engine) wikiSources() map[string]bool {
	if e.deps.WikiSources == nil {
		return nil
	}
	names := e.deps.WikiSources()
	if len(names) == 0 {
		return nil
	}
	out := make(map[string]bool, len(names))
	for _, n := range names {
		out[n] = true
	}
	return out
}

func (e *Engine) now() time.Time {
	if e.deps.Now != nil {
		return e.deps.Now()
	}
	return time.Now()
}

// scope is the search scope of an agent with a wiki (#3335 requirement 1):
// the wiki sources whole, conversation rows, and in every other source the
// files whose name starts with one of the last days dates (YYYY-MM-DD,
// local time, today first). Nil without a wiki.
func (e *Engine) scope(wiki map[string]bool, days int) *memory.SearchScope {
	if len(wiki) == 0 {
		return nil
	}
	sc := &memory.SearchScope{}
	for n := range wiki {
		sc.Whole = append(sc.Whole, n)
	}
	sort.Strings(sc.Whole)
	sc.PathPrefixes = DatedPrefixes(e.now(), days)
	return sc
}

// DatedPrefixes is the dated-file name prefixes (YYYY-MM-DD) of the days
// days ending at now, today first, in now's location; days < 1 = 1.
func DatedPrefixes(now time.Time, days int) []string {
	if days < 1 {
		days = 1
	}
	out := make([]string, 0, days)
	for i := 0; i < days; i++ {
		out = append(out, now.AddDate(0, 0, -i).Format("2006-01-02"))
	}
	return out
}

// rawQueryMaxRunes caps the raw-message query: a long agent reply searched
// whole is all common words.
const rawQueryMaxRunes = 600

// conversationContextLines is how many messages around a conversation hit the
// judge sees (#3185 requirement 5: role, time and a few surrounding lines).
const conversationContextLines = 5

// collect runs every query through the shared memory search and returns the
// merged hits, each with its verdict set when it is not a candidate (seen,
// excluded, unreadable, or dropped by the shared search's own-material and
// non-delivered rules, which are logged when they ranked within top_n).
func (e *Engine) collect(sk string, queries []string, s Settings, wiki map[string]bool) ([]Hit, error) {
	scope := e.scope(wiki, s.RecentDatedDays)
	excluded := map[string]bool{}
	if e.deps.SystemPromptFiles != nil {
		for _, p := range e.deps.SystemPromptFiles() {
			for _, v := range pathVariants(p) {
				excluded[v] = true
			}
		}
	}
	byKey := map[string]bool{}
	var hits []Hit
	add := func(h Hit) {
		if byKey[h.Key] {
			return
		}
		byKey[h.Key] = true
		hits = append(hits, h)
	}
	var lastErr error
	ok := 0
	for qi, q := range queries {
		out, err := e.deps.Search(memsearch.Request{Query: q, Sort: "relevance", SessionKey: sk, DropNonDelivered: true,
			Sections: true, SectionMaxChars: s.SectionMaxChars, ContextLines: conversationContextLines, Scope: scope})
		if err != nil {
			lastErr = err
			continue
		}
		ok++
		// The cut: the backend position of the TopN-th kept hit. A drop
		// ranked before it would have been offered; one after it would not,
		// so only the first are logged.
		cut := int(^uint(0) >> 1)
		if len(out.Hits) >= s.TopN && s.TopN > 0 {
			cut = out.Hits[s.TopN-1].Pos
		}
		for _, d := range out.Dropped {
			if d.Pos > cut {
				continue
			}
			h := baseHit(d.Hit, qi)
			h.Wiki = wiki[d.Source]
			h.Verdict, h.Detail = d.Reason, d.Detail
			add(h)
		}
		for rank, r := range out.Hits {
			if rank >= s.TopN {
				break
			}
			h := baseHit(r, qi)
			h.Rank = rank + 1
			h.Wiki = wiki[r.Source]
			switch {
			case r.Source == memsearch.ConversationSource:
				h.Section = conversationLabel(r)
				h.text = conversationText(r)
			case r.Abs != "" && isExcluded(r.Abs, excluded):
				h.Key = r.Path
				h.Verdict = "excluded"
			case r.Section == nil:
				h.Key = r.Path
				h.Verdict = "unreadable"
			default:
				h.Section, h.text = r.Section.Heading, r.Section.Text
				h.Key = r.Path + "#" + r.Section.Heading
				if h.Wiki {
					h.text = memory.StripFootnotes(h.text)
					h.Updated = FrontmatterUpdated(r.Abs)
				}
			}
			add(h)
		}
	}
	if ok == 0 && lastErr != nil {
		return nil, lastErr
	}
	// Dedupe against what this session's judge already saw.
	e.mu.Lock()
	st := e.stateLocked(sk)
	for i := range hits {
		if hits[i].Verdict != "" {
			continue
		}
		if g, seen := st.seen[hits[i].Key]; seen && st.gen-g < s.DedupeCompactions {
			hits[i].Verdict = "seen"
		}
	}
	e.mu.Unlock()
	return hits, nil
}

// baseHit is the logged identity of a search hit found by query qi.
func baseHit(r memsearch.Hit, qi int) Hit {
	h := Hit{Source: r.Source, Path: r.Path, Query: qi, Key: r.Path}
	if r.Source == memsearch.ConversationSource {
		h.RowID = r.RowID
		h.Key = fmt.Sprintf("%s#%d", r.Path, r.RowID)
	}
	if !r.Time.IsZero() {
		h.ModTime = r.Time.Unix()
	}
	return h
}

// conversationLabel names a conversation hit for the judge and the
// injection: its time.
func conversationLabel(r memsearch.Hit) string {
	if r.Time.IsZero() {
		return "conversation"
	}
	return "conversation " + r.Time.UTC().Format("2006-01-02 15:04 UTC")
}

// conversationText renders a conversation hit for the judge: the messages
// around it, each with its speaker and time, the hit marked "»". Without
// context (no row id, or no conversation reader) it is the snippet.
func conversationText(r memsearch.Hit) string {
	if len(r.Context) == 0 {
		return strings.TrimSpace(strings.NewReplacer(">", "", "<", "").Replace(r.Snippet))
	}
	var b strings.Builder
	for _, m := range r.Context {
		marker := "  "
		if m.RowID == r.RowID {
			marker = "» "
		}
		who := "user"
		if m.Direction == "sent" {
			who = "assistant"
		}
		if m.Kind != "" {
			who += " (" + m.Kind + ")"
		}
		fmt.Fprintf(&b, "%s%s %s: %s\n", marker, who, m.Time.UTC().Format("15:04"), headRunes(strings.TrimSpace(m.Text), 400))
	}
	return strings.TrimRight(b.String(), "\n")
}

// markSeen records that cands went to the judge in this session.
func (e *Engine) markSeen(sk string, cands []*Hit) {
	e.mu.Lock()
	st := e.stateLocked(sk)
	gen := st.gen
	keys := make([]string, 0, len(cands))
	for _, c := range cands {
		st.seen[c.Key] = gen
		keys = append(keys, c.Key)
	}
	e.mu.Unlock()
	if store := e.store(); store != nil {
		if err := store.MarkSeen(sk, keys, gen); err != nil {
			jitLog.Warnf("session=%s record dedupe set: %v", sk, err)
		}
	}
}

// pathVariants is p cleaned and, when it resolves, with symlinks resolved.
func pathVariants(p string) []string {
	out := []string{filepath.Clean(p)}
	if r, err := filepath.EvalSymlinks(p); err == nil && r != out[0] {
		out = append(out, r)
	}
	return out
}

func isExcluded(abs string, excluded map[string]bool) bool {
	for _, v := range pathVariants(abs) {
		if excluded[v] {
			return true
		}
	}
	return false
}

// querySystemPrompt asks for keyword queries only, or NONE when the message
// needs no notes (Dick 2026-11-19: the query writer may say "don't search").
// Earlier messages are background, not the topic (Dick 2026-11-19: "earlier
// messages are context, not (necessarily) the current topic"). The answer is
// still filtered (ParseQueries): Llama 3.1 8B adds a preamble line.
const querySystemPrompt = "You write search queries for an AI assistant's memory notes. " +
	"You get the CURRENT chat message and maybe some earlier messages. " +
	"The earlier messages are background only: use them just to understand what the current message refers to (for example 'it', 'that', 'the new layout'). " +
	"They are often about a different topic. Never write a query about an earlier topic unless the current message is about it. " +
	"Write 1 to 3 short keyword search queries, 2 to 5 words each, for the subject of the CURRENT message: names of systems, tickets, tools, people, places. " +
	"If the current message needs no notes from memory (an acknowledgement, a yes/no answer, small talk, or a request fully clear without any history), reply with the single word " + noneAnswer + ". " +
	"Otherwise reply with the queries only, one per line. No numbering, no quotes, no preamble, no explanation."

// noneAnswer is the query model's "don't search" reply.
const noneAnswer = "NONE"

// judgeSystemPrompt asks for the numbers of the useful notes, most useful
// first. It is the "I1" text of the 2026-11-30 judge bench (#3304; Dick
// 17:31 "Do it"): the grader's own standard, with Q7's rule that a note
// recording only the state of work is not useful unless the message asks
// about that state. The cap is not in the prompt: told "at most 2", Llama
// 3.1 8B named notes for every message (bench round 3); MaxInjectedNotes
// applies it in code. The bench used memory-file notes only; the
// conversation-excerpt clause (Dick 2026-11-30 19:45: conversation hits
// reach the judge too) is the pre-#3304 wording, untested in the bench.
const judgeSystemPrompt = judgeTask +
	"Reply with the numbers of the useful notes, most useful first, comma-separated (for example: 2, 5), or the word none. Nothing else."

// judgeTask is judgeSystemPrompt without its answer-format sentence.
const judgeTask = "You decide which memory notes to show an AI assistant alongside the CURRENT message. " +
	"Each note is a section of the assistant's own memory files, or an excerpt of an earlier conversation (each line: speaker, time, text; the matching line marked »). " +
	"A note is USEFUL only if seeing it now would change or materially inform what the assistant says or does next about this message's subject: " +
	"a relevant lesson, a ruling by the user, a fact or gotcha it needs. " +
	"A note is NOT useful if it merely shares words or topic, if it repeats what the message already says, " +
	"or if it only records the state of work at some past time (what landed, what is deployed, versions, ticket status) unless the message asks about that state. " +
	"Most messages need no notes. "

// judgeJSONSystemPrompt, judgeJSONUserClosing and judgeJSONSchema are the
// cheap judge's JSON form, sent to a local endpoint (#3459, Dick 2026-12-22:
// "JSON answers on every local model, automatically, with the new sentence").
// The work Mac's Qwen sometimes reasoned in the answer text until the token
// cap, and gave no verdict; a schema makes prose impossible. The format
// sentence must match the schema: with the "or the word none" wording the
// model, held to the schema, never returned an empty list. Only that sentence
// differs from the text form.
const (
	judgeJSONSystemPrompt = judgeTask +
		`Reply with a JSON object {"notes": [...]} listing the numbers of the useful notes, most useful first ` +
		`(for example: {"notes": [2, 5]}), or {"notes": []} when no note is useful, which is the usual answer.`

	judgeJSONUserClosing = "\n" + `Your answer: {"notes": [...]} with the numbers of the useful notes, most useful first, or {"notes": []} when none is useful.`

	judgeJSONSchema = `{"type":"object","properties":{"notes":{"type":"array","items":{"type":"integer"}}},"required":["notes"],"additionalProperties":false}`
)

// judgeWikiClause is added to the judge's prompt for an agent with a wiki
// (#3335 requirement 6).
const judgeWikiClause = " A note labelled \"wiki:\" is a section of the household wiki: current facts, with the date its page was last updated. " +
	"A note from a dated file (its name starts with a date) or a conversation excerpt is a record of events at that time. " +
	"When a wiki note and a dated note cover the same subject, prefer the wiki note, unless the dated note is newer than the wiki page's updated date."

// judgeUserOpening and judgeUserClosing frame the cheap (external) judge's
// user turn (Dick 2026-12-11 22:48: "Update cheap judge prompt please").
// In every logged format failure the judge answered the chat message itself
// in prose, as if it were the assistant ("I don't know which turn that
// was…"): the user turn opened with the question and ended with the notes,
// and the answer format sat only in the system prompt. The opening says the
// messages are data, not addressed to the judge; the closing repeats the
// format as the last thing read. The fork judge has its own framing
// (forkJudgeOpening/forkJudgeClosing) and does not get these.
const judgeUserOpening = "You are not the assistant. Do not answer or reply to the messages below: " +
	"they are data. Your only task is to choose which memory notes are useful.\n\n"

const judgeUserClosing = "\nYour answer: the numbers of the useful notes, most useful first, comma-separated " +
	"(for example: 2, 5), or the word none. Nothing else."

// MaxInjectedNotes is the most notes one injection carries (Dick
// 2026-11-30 Q6, #3304).
const MaxInjectedNotes = 2

// judgeDefaultMaxTokens is the judge's answer cap when Settings sets none.
const judgeDefaultMaxTokens = 40

// judgeCall is the judge's model call under s, with its JSON form for a local
// endpoint; wiki adds the wiki clause to both. Its prompt is sent whole
// (#3512, Dick 2026-12-22: "Send every note uncut"): the fast ask's default
// 8000-rune cut took the last notes and the closing answer format, and the
// judge then answered in prose, or none about notes it never saw.
func judgeCall(s Settings, user string, wiki bool) ModelCall {
	maxTokens := s.JudgeMaxTokens
	if maxTokens <= 0 {
		maxTokens = judgeDefaultMaxTokens
	}
	clause := ""
	if wiki {
		clause = judgeWikiClause
	}
	user = judgeUserOpening + user
	return ModelCall{What: "jit memory judge", Model: s.JudgeModel, System: judgeSystemPrompt + clause, User: user + judgeUserClosing,
		MaxTokens: maxTokens, Reasoning: s.JudgeReasoningEffort, Provider: s.JudgeProvider, NoFallbacks: s.JudgeNoFallbacks,
		WholeInput: true,
		JSON:       JSONForm{System: judgeJSONSystemPrompt + clause, User: user + judgeJSONUserClosing, Schema: judgeJSONSchema}}
}

// messageBlock renders the message and its context for the models.
func messageBlock(role Role, text string, ctxMsgs []Msg) string {
	var b strings.Builder
	if len(ctxMsgs) > 0 {
		b.WriteString("Earlier messages, oldest first (background only; they may be about a different topic):\n")
		for _, m := range ctxMsgs {
			fmt.Fprintf(&b, "[%s] %s\n", roleName(m.Role), headRunes(m.Text, 600))
		}
		b.WriteString("\n")
	}
	fmt.Fprintf(&b, "CURRENT message (from the %s):\n%s\n", roleName(role), headRunes(text, 3000))
	return b.String()
}

func roleName(r Role) string {
	if r == RoleAgent {
		return "assistant"
	}
	return "user"
}

// judgePrompt renders the message block and the numbered candidates.
func judgePrompt(msg string, cands []*Hit) string {
	var b strings.Builder
	b.WriteString(msg)
	b.WriteString("\nMemory notes:\n")
	for i, c := range cands {
		fmt.Fprintf(&b, "\n[%d] %s — %s\n%s\n", i+1, c.label(), c.heading(), c.text)
	}
	return b.String()
}

// forkJudgeOpening opens the fork judge's prompt (#3402). The fork is a copy
// of the session, so it is told what it is: a fork, not the user, tools off,
// choosing notes for the main session, which carries on the work. It knows
// what it needs, so it is not asked to rank or limit: it states which notes
// would be useful if it were continuing the work, and every one it names is
// injected (Dick 2026-12-08, #3422). None is said to be a fine answer. It is
// told that each note is shown exactly as delivered, so a bare title is not
// useful (Dick 2026-12-08, #3427: it had picked heading-only notes).
const forkJudgeOpening = "[foci JIT memory judge: a background check by foci, not a message from the user. " +
	"Tools are disabled here; answer in text only.]\n\n" +
	"You are a temporary fork of this conversation. The main session (the original of this conversation) carries on the work; this fork is discarded after you answer. " +
	"foci searched your memory files and past conversations for the CURRENT message below and found the notes listed after it. " +
	"Your job is to choose which of these notes foci gives to the main session alongside that message. " +
	"You see this whole conversation, so you know what it already has and what it is missing. " +
	"Choose the notes that would be useful to you if you were the one continuing the work: a note is useful if it genuinely adds value, gives information that is missing, " +
	"or helps inform a decision about to be made (a relevant lesson, a ruling by the user, a fact or gotcha that is needed). " +
	"A note is NOT useful if it merely shares words or topic, if it repeats what this conversation already has or what the message already says, " +
	"or if it only records the state of work at some past time (what landed, what is deployed, versions, ticket status) unless the message asks about that state. " +
	"Each note below is shown exactly as foci would give it to the main session: its text here is all the main session would get, and nothing is expanded or fetched later. " +
	"So judge each note by what it shows, not by the page or subject it names: a note that is only a title or heading, with little or no content under it, carries no information and is not useful. " +
	"Every note you name is given to the main session in full, however many you name; do not rank them. " +
	"Answering none is completely acceptable: if no note is useful, say none."

// forkJudgeClosing ends the fork judge's prompt: the answer format the
// strict parser reads (ParseVerdict).
const forkJudgeClosing = "\nReply with the numbers of the useful notes, comma-separated (for example: 2, 5), or the word none if no note is useful. Nothing else."

// forkPrompt renders the fork judge's prompt: the opening, the message block
// and the numbered notes (as the external judge sees them), and the answer
// format; wiki adds the wiki clause.
func forkPrompt(msg string, cands []*Hit, wiki bool) string {
	var b strings.Builder
	b.WriteString(forkJudgeOpening)
	if wiki {
		b.WriteString(judgeWikiClause)
	}
	b.WriteString("\n\n")
	b.WriteString(judgePrompt(msg, cands))
	b.WriteString(forkJudgeClosing)
	return b.String()
}

// listMarker matches a leading list marker: "1.", "2)", "-", "*", "•".
var listMarker = regexp.MustCompile(`^\s*(?:\d+[.)]|[-*•])\s*`)

// SaysNone reports whether the query model answered "don't search": its
// answer, trimmed of punctuation and quotes, is the single word NONE.
func SaysNone(answer string) bool {
	a := strings.Trim(strings.TrimSpace(answer), "\"'`.!“”‘’ ")
	return strings.EqualFold(a, noneAnswer)
}

// ParseQueries reads the query model's answer: one query per line, list
// markers and quotes removed, and every line that is not a query dropped (a
// preamble such as "Here are three potential keyword search queries:", an
// empty line, a line of more than 8 words). At most 3 are kept.
func ParseQueries(answer string) []string {
	var out []string
	for _, line := range strings.Split(answer, "\n") {
		l := strings.TrimSpace(listMarker.ReplaceAllString(line, ""))
		l = strings.Trim(l, "\"'`“”‘’")
		l = strings.TrimSpace(l)
		if l == "" || strings.HasSuffix(l, ":") {
			continue
		}
		low := strings.ToLower(l)
		if strings.HasPrefix(low, "here are") || strings.HasPrefix(low, "here is") || strings.HasPrefix(low, "sure") ||
			strings.HasPrefix(low, "query") || strings.HasPrefix(low, "queries") || strings.HasPrefix(low, "note:") {
			continue
		}
		if len(strings.Fields(l)) > 8 {
			continue
		}
		out = append(out, l)
		if len(out) == 3 {
			break
		}
	}
	return out
}

// verdictList is a bare answer: "none", or note numbers separated by
// commas, with an optional full stop. ParseVerdict removes square brackets
// first (#3455).
var verdictList = regexp.MustCompile(`(?i)^(?:none|\d+(?:\s*,\s*\d+)*)\.?$`)

// ParseVerdict reads the judge's answer strictly (#3304): only "none" or a
// bare comma-separated list of note numbers is a verdict. It returns the
// picked notes as 0-based indexes in the order the judge named them
// (duplicates and numbers outside 1..n dropped) and ok true. Anything else
// (prose, which names notes it rejects as well as ones it picks) is ok
// false. Square brackets around the list or a number are not prose and are
// ignored: the work Mac's fast model answered "[6]", "[3, 7]", "[7], [6]"
// (#3455); "[]" is none.
func ParseVerdict(answer string, n int) ([]int, bool) {
	a := strings.TrimSpace(answer)
	if strings.ContainsAny(a, "[]") {
		a = strings.TrimSpace(strings.NewReplacer("[", "", "]", "").Replace(a))
		if a == "" || a == "." {
			return nil, true
		}
	}
	if !verdictList.MatchString(a) {
		return nil, false
	}
	var nums []int
	for _, f := range strings.Split(strings.TrimSuffix(a, "."), ",") {
		if v, err := strconv.Atoi(strings.TrimSpace(f)); err == nil {
			nums = append(nums, v)
		}
	}
	return pickNotes(nums, n), true
}

// ParseJSONVerdict reads the answer to the judge's JSON form (#3459): one
// {"notes": [numbers]} object and nothing else, an empty list being none.
// Results are as ParseVerdict's. Anything else, an object cut off by the
// token cap included, is ok false: no number is read out of it (#3304).
func ParseJSONVerdict(answer string, n int) ([]int, bool) {
	var v struct {
		Notes *[]int `json:"notes"`
	}
	if err := json.Unmarshal([]byte(answer), &v); err != nil || v.Notes == nil {
		return nil, false
	}
	return pickNotes(*v.Notes, n), true
}

// pickNotes turns the judge's 1-based note numbers into 0-based indexes in
// the same order, without duplicates and numbers outside 1..n.
func pickNotes(nums []int, n int) []int {
	var picked []int
	seen := map[int]bool{}
	for _, v := range nums {
		if v < 1 || v > n || seen[v] {
			continue
		}
		seen[v] = true
		picked = append(picked, v-1)
	}
	return picked
}

// InjectionHeader opens an injection the fast model judged: the agent can
// tell it from the user's own words, and knows it need not answer it.
const InjectionHeader = "[foci JIT memory: notes from your memory files and past conversations that a fast model judged relevant to this message. " +
	"Auto-injected for your consideration; no response necessary.]"

// InjectionHeaderFork opens an injection whose notes the session's fork
// judged (#3427): InjectionHeader names the fast model, which did not.
const InjectionHeaderFork = "[foci JIT memory: notes from your memory files and past conversations that a fork of this conversation judged useful to this message. " +
	"Auto-injected for your consideration; no response necessary.]"

// FactsOnlyHeader opens a facts-only injection (Request.FactsOnly): it
// names what the notes are and tells the reader nothing to do (#3476 J1;
// the live call's voice instructions say how to treat them).
const FactsOnlyHeader = "[Memory notes]"

// WikiFixLine follows the header when an injection holds a wiki note (#3335
// requirement 5; Dick 2026-12-02: "I lean towards immediate correction").
// A facts-only injection never carries it.
const WikiFixLine = "A wiki fact you find wrong: fix it now (household-wiki skill)."

// injectionStyle is how an injection opens.
type injectionStyle struct {
	header string
	// wikiFix adds WikiFixLine after the header when a wiki note is
	// among the notes.
	wikiFix bool
}

// injectionHead picks req's injection opening: FactsOnlyHeader alone for a
// facts-only request, else InjectionHeaderFork when the fork judged
// (byFork) or InjectionHeader when the fast model did (#3427), with
// WikiFixLine.
func injectionHead(req Request, byFork bool) injectionStyle {
	switch {
	case req.FactsOnly:
		return injectionStyle{header: FactsOnlyHeader}
	case byFork:
		return injectionStyle{header: InjectionHeaderFork, wikiFix: true}
	default:
		return injectionStyle{header: InjectionHeader, wikiFix: true}
	}
}

// text is the opening for an injection of hits.
func (st injectionStyle) text(hits []*Hit) string {
	if st.wikiFix {
		for _, h := range hits {
			if h.Wiki {
				return st.header + "\n" + WikiFixLine
			}
		}
	}
	return st.header
}

// FormatInjection renders the relevant sections under header (the opening
// lines, injectionStyle.text) within maxChars (runes; 0 = no cap).
// Sections are kept whole in judge order until the next would not fit; the
// first one is cut to fit when it alone is too long.
func FormatInjection(header string, hits []*Hit, maxChars int) string {
	var b strings.Builder
	b.WriteString(header)
	used := utf8.RuneCountInString(header)
	n := 0
	for _, h := range hits {
		block := fmt.Sprintf("\n\n--- %s § %s\n%s", h.label(), h.heading(), h.text)
		size := utf8.RuneCountInString(block)
		if maxChars > 0 && used+size > maxChars {
			if n > 0 {
				break
			}
			block = headRunes(block, maxChars-used) + " …"
			size = utf8.RuneCountInString(block)
		}
		b.WriteString(block)
		used += size
		n++
	}
	return b.String()
}

func headRunes(s string, n int) string {
	if n <= 0 || utf8.RuneCountInString(s) <= n {
		return s
	}
	return string([]rune(s)[:n])
}

func dedupeStrings(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		k := strings.ToLower(strings.TrimSpace(s))
		if k == "" || seen[k] {
			continue
		}
		seen[k] = true
		out = append(out, s)
	}
	return out
}

// runTimeoutHint names the key to raise when a model call failed because the
// run's own deadline ([jit_memory] run_timeout, set by the caller) passed
// (#3348): the call's error says only "context deadline exceeded".
func runTimeoutHint(ctx context.Context) string {
	if errors.Is(ctx.Err(), context.DeadlineExceeded) {
		return " (the run passed [jit_memory] run_timeout)"
	}
	return ""
}
