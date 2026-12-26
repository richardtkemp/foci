package jitmemory

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/memory"
	"foci/internal/memsearch"
)

const wikiPage = `---
title: NUC storage
updated: 2026-12-01
---

Intro.

## NUC bulk disks (as of 2026-12-01)

- /media/neo is on a replacement IronWolf (as of 2026-12-01).[^3]
- The NUC has two bulk disks.[^3][^4]
[^3]: clutch:memory/2026-12-01.md § disk swap
[^4]: clutch:memory/2026-11-02.md § disks

## Other

other text
`

// scopeBackend records each search's scope and answers with results.
type scopeBackend struct {
	scopes  []*memory.SearchScope
	results []memory.Result
}

func (b *scopeBackend) Search(_, _ string, opts *memory.SearchOptions) ([]memory.Result, error) {
	var sc *memory.SearchScope
	if opts != nil {
		sc = opts.Scope
	}
	b.scopes = append(b.scopes, sc)
	return b.results, nil
}

type wikiFixture struct {
	wikiDir, notesDir string
	be                *scopeBackend
	model             *fakeModel
	engine            *Engine
	store             *Store
}

// newWikiFixture builds an engine whose agent has the wiki source
// "agent/wiki" (wiki true) or none, at a fixed clock.
func newWikiFixture(t *testing.T, wiki bool) *wikiFixture {
	t.Helper()
	f := &wikiFixture{wikiDir: t.TempDir(), notesDir: t.TempDir(), be: &scopeBackend{}, model: &fakeModel{verdict: `{"notes": [1, 2]}`}}
	if err := os.MkdirAll(filepath.Join(f.wikiDir, "infrastructure"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeNote(t, filepath.Join(f.wikiDir, "infrastructure"), "nuc-storage.md", wikiPage)
	writeNote(t, f.notesDir, "2026-12-02.md", "# 2 Dec\n\n## Disk check\n\nChecked the NUC disks today.\n")
	store, err := OpenStore(filepath.Join(t.TempDir(), "jit.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	f.store = store
	ms := &memsearch.Searcher{
		Backends: map[string]memory.Searcher{"x": f.be},
		SourceDirs: func() map[string]string {
			return map[string]string{"agent/wiki": f.wikiDir, "agent/clutch": f.notesDir}
		},
	}
	deps := Deps{
		AgentID: "clutch",
		Search:  ms.Search,
		Model:   f.model.call,
		Store:   func() *Store { return store },
		Now:     func() time.Time { return time.Date(2026, 12, 2, 0, 30, 0, 0, time.UTC) },
	}
	if wiki {
		deps.WikiSources = func() []string { return []string{"agent/wiki"} }
	}
	f.engine = New(deps)
	f.be.results = []memory.Result{
		{Path: "infrastructure/nuc-storage.md", Source: "agent/wiki", Snippet: "is on a replacement >IronWolf<"},
		{Path: "2026-12-02.md", Source: "agent/clutch", Snippet: "Checked the >NUC< disks today."},
	}
	return f
}

func wikiSettings() Settings {
	s := settings()
	s.QueryStrategy = QueryRaw
	s.RecentDatedDays = 2
	return s
}

// #3335 requirement 1: with a wiki, the search is scoped to the wiki whole
// and the dated files of the last RecentDatedDays days.
func TestRun_WikiScopesSearch(t *testing.T) {
	f := newWikiFixture(t, true)
	f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "what disks does the NUC have?", Settings: wikiSettings()})
	if len(f.be.scopes) != 1 || f.be.scopes[0] == nil {
		t.Fatalf("scopes = %v, want one scoped search", f.be.scopes)
	}
	sc := f.be.scopes[0]
	if strings.Join(sc.Whole, ",") != "agent/wiki" || strings.Join(sc.PathPrefixes, ",") != "2026-12-02,2026-12-01" {
		t.Fatalf("scope = %+v", *sc)
	}
}

// Without a wiki the search is not scoped (behaviour before #3335).
func TestRun_NoWikiNoScope(t *testing.T) {
	f := newWikiFixture(t, false)
	out := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "what disks does the NUC have?", Settings: wikiSettings()})
	if len(f.be.scopes) != 1 || f.be.scopes[0] != nil {
		t.Fatalf("scopes = %v, want one unscoped search", f.be.scopes)
	}
	if strings.Contains(out.Injection, "wiki: ") || strings.Contains(out.Injection, WikiFixLine) {
		t.Fatalf("no-wiki injection has wiki labels: %q", out.Injection)
	}
	if strings.Contains(f.model.judge[0].System, judgeWikiClause) {
		t.Fatal("no-wiki judge prompt has the wiki clause")
	}
}

// #3335 requirements 3-6 and 8: the wiki note's label, no footnotes, the
// fix-now line, the judge clause, the logged source.
func TestRun_WikiNoteFormat(t *testing.T) {
	f := newWikiFixture(t, true)
	out := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "what disks does the NUC have?", Settings: wikiSettings()})
	if out.Err != nil || out.Injection == "" {
		t.Fatalf("outcome = %+v", out)
	}
	inj := out.Injection
	for _, want := range []string{
		InjectionHeader + "\n" + WikiFixLine,
		"--- wiki: infrastructure/nuc-storage.md § NUC bulk disks (as of 2026-12-01) (updated 2026-12-01)\n## NUC bulk disks (as of 2026-12-01)\n\n- /media/neo is on a replacement IronWolf (as of 2026-12-01).\n- The NUC has two bulk disks.",
		"--- 2026-12-02.md § Disk check\n",
	} {
		if !strings.Contains(inj, want) {
			t.Fatalf("injection lacks %q:\n%s", want, inj)
		}
	}
	if strings.Contains(inj, "[^") {
		t.Fatalf("injection keeps footnotes:\n%s", inj)
	}
	judge := f.model.judge[0]
	if !strings.HasSuffix(judge.System, judgeWikiClause) {
		t.Fatalf("judge system prompt lacks the wiki clause: %q", judge.System)
	}
	if !strings.Contains(judge.User, "wiki: infrastructure/nuc-storage.md — NUC bulk disks (as of 2026-12-01) (updated 2026-12-01)") || strings.Contains(judge.User, "[^") {
		t.Fatalf("judge prompt:\n%s", judge.User)
	}
	var hits string
	if err := f.store.db.QueryRow(`SELECT hits FROM runs WHERE id = ?`, out.RunID).Scan(&hits); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"source":"agent/wiki"`, `"wiki":true`, `"updated":"2026-12-01"`, `"source":"agent/clutch"`} {
		if !strings.Contains(hits, want) {
			t.Fatalf("logged hits lack %s: %s", want, hits)
		}
	}
}

func TestFrontmatterUpdated(t *testing.T) {
	dir := t.TempDir()
	cases := map[string]string{
		"---\ntitle: x\nupdated: 2026-12-01\n---\nbody\n": "2026-12-01",
		"---\nupdated: \"2026-11-30\"\n---\n":             "2026-11-30",
		"---\ntitle: x\n---\nupdated: 2026-01-01\n":       "",
		"no frontmatter\nupdated: 2026-01-01\n":           "",
		"---\ntitle: never closed\n":                      "",
	}
	i := 0
	for body, want := range cases {
		i++
		p := writeNote(t, dir, "p"+string(rune('a'+i))+".md", body)
		if got := FrontmatterUpdated(p); got != want {
			t.Errorf("FrontmatterUpdated(%q) = %q, want %q", body, got, want)
		}
	}
	if got := FrontmatterUpdated(filepath.Join(dir, "missing.md")); got != "" {
		t.Errorf("missing file = %q", got)
	}
}

func TestDatedPrefixes(t *testing.T) {
	now := time.Date(2026, 3, 1, 9, 0, 0, 0, time.UTC)
	if got := strings.Join(DatedPrefixes(now, 3), ","); got != "2026-03-01,2026-02-28,2026-02-27" {
		t.Fatalf("DatedPrefixes = %s", got)
	}
	if got := strings.Join(DatedPrefixes(now, 0), ","); got != "2026-03-01" {
		t.Fatalf("DatedPrefixes(0) = %s", got)
	}
}

// TestRun_FactsOnlyInjection (#3476 J1): a facts-only run (a live call's
// voice agent) gets the same notes under FactsOnlyHeader alone: none of the
// text-chat injection's instruction lines (the "no response necessary"
// header, WikiFixLine) although a wiki note is among them.
func TestRun_FactsOnlyInjection(t *testing.T) {
	f := newWikiFixture(t, true)
	out := f.engine.Run(context.Background(), Request{SessionKey: "clutch/c1", Role: RoleUser, Text: "what disks does the NUC have?", Settings: wikiSettings(), FactsOnly: true})
	if out.Err != nil || out.Injection == "" {
		t.Fatalf("outcome = %+v", out)
	}
	inj := out.Injection
	if !strings.HasPrefix(inj, FactsOnlyHeader+"\n\n--- ") {
		t.Fatalf("facts-only injection does not open with the bare header and a note:\n%s", inj)
	}
	for _, banned := range []string{WikiFixLine, "no response necessary", "Auto-injected", "household-wiki"} {
		if strings.Contains(inj, banned) {
			t.Fatalf("facts-only injection carries the instruction %q:\n%s", banned, inj)
		}
	}
	if !strings.Contains(inj, "- The NUC has two bulk disks.") {
		t.Fatalf("facts-only injection lost the wiki fact:\n%s", inj)
	}
}
