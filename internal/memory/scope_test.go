package memory

import (
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"
)

// scopeFixture writes a wiki source and a notes source with dated and
// undated files, all mentioning "platypus", and returns the sources.
func scopeFixture(t *testing.T) (string, map[string]SourceConfig) {
	t.Helper()
	dir := t.TempDir()
	wiki := filepath.Join(dir, "wiki")
	notes := filepath.Join(dir, "notes")
	for _, d := range []string{filepath.Join(wiki, "animals"), notes} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		filepath.Join(wiki, "animals", "platypus.md"): "The platypus is a monotreme",
		filepath.Join(notes, "2026-12-02.md"):         "Saw a platypus today",
		filepath.Join(notes, "2026-12-01-1003.md"):    "Platypus research yesterday",
		filepath.Join(notes, "2026-11-20.md"):         "Old platypus note",
		filepath.Join(notes, "research-platypus.md"):  "Platypus research file",
	}
	for p, c := range files {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, map[string]SourceConfig{
		"wiki":  {Dir: wiki, Weight: 1, Kind: SourceKindWiki},
		"notes": {Dir: notes, Weight: 1},
	}
}

var testScope = &SearchScope{Whole: []string{"wiki"}, PathPrefixes: []string{"2026-12-02", "2026-12-01"}}

// wantScoped is what testScope keeps: the wiki page, the two recent dated
// files and the conversation row.
var wantScoped = []string{"2026-12-01-1003.md", "2026-12-02.md", "animals/platypus.md", "s/conv"}

func resultPaths(rs []Result) []string {
	out := make([]string, 0, len(rs))
	for _, r := range rs {
		out = append(out, r.Path)
	}
	sort.Strings(out)
	return out
}

func checkScoped(t *testing.T, s Searcher) {
	t.Helper()
	all, err := s.Search("platypus", "", nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(all) != 6 {
		t.Fatalf("unscoped search = %v, want all 6 docs (a scope must not leak into a plain search)", resultPaths(all))
	}
	got, err := s.Search("platypus", "", &SearchOptions{Scope: testScope})
	if err != nil {
		t.Fatalf("scoped Search: %v", err)
	}
	gp := resultPaths(got)
	if len(gp) != len(wantScoped) {
		t.Fatalf("scoped search = %v, want %v", gp, wantScoped)
	}
	for i := range gp {
		if gp[i] != wantScoped[i] {
			t.Fatalf("scoped search = %v, want %v", gp, wantScoped)
		}
	}
}

func TestBleveSearchScope(t *testing.T) {
	dir, sources := scopeFixture(t)
	idx, err := NewBleveIndex(filepath.Join(dir, "x.bleve"), sources, 0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if err := idx.Reindex(); err != nil {
		t.Fatal(err)
	}
	idx.IndexConversation("a platypus in chat", "s/conv", 1)
	checkScoped(t, idx)
}

func TestFTS5SearchScope(t *testing.T) {
	dir, sources := scopeFixture(t)
	idx, err := NewIndex(filepath.Join(dir, "x.db"), sources, 0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if err := idx.Reindex(); err != nil {
		t.Fatal(err)
	}
	idx.IndexConversation("a platypus in chat", "s/conv", 1)
	checkScoped(t, idx)
}

// A wiki source's pages get no recency boost (#3335 requirement 7); a
// notes source's do.
func TestRerankByRecencyWikiUnboosted(t *testing.T) {
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	sources := map[string]SourceConfig{"wiki": {Kind: SourceKindWiki}, "notes": {}}
	results := []Result{
		{Path: "old.md", Source: "notes", Rank: 1.5, Time: now.Add(-300 * 24 * time.Hour)},
		{Path: "page.md", Source: "wiki", Rank: 1.0, Time: now},
		{Path: "new.md", Source: "notes", Rank: 1.0, Time: now},
	}
	got := rerankByRecency(results, now, 10, 1.0, nil, unboostedSources(sources), 0, true)
	for _, r := range got {
		switch r.Path {
		case "page.md":
			if r.Rank != 1.0 {
				t.Errorf("wiki page rank = %v, want 1.0 (unboosted)", r.Rank)
			}
		case "new.md":
			if r.Rank != 2.0 {
				t.Errorf("fresh note rank = %v, want 2.0 (boosted)", r.Rank)
			}
		}
	}
	if got[0].Path != "new.md" || got[1].Path != "old.md" || got[2].Path != "page.md" {
		t.Errorf("order = %v, want new.md, old.md, page.md", []string{got[0].Path, got[1].Path, got[2].Path})
	}
}

// wikiFixture is a wiki source with a content page, a _meta/ file and a
// root index.md, every one mentioning "zebrafish" only where noted.
func wikiFixture(t *testing.T) (string, map[string]SourceConfig) {
	t.Helper()
	dir := t.TempDir()
	wiki := filepath.Join(dir, "wiki")
	for _, d := range []string{filepath.Join(wiki, "animals"), filepath.Join(wiki, "_meta")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	files := map[string]string{
		// The section's only "zebrafish" is in a footnote definition.
		filepath.Join(wiki, "animals", "fish.md"):   "---\nupdated: 2026-12-01\n---\n\n## Pond\n\n- The pond holds koi.[^1]\n[^1]: clutch:memory/2026-11-01.md § zebrafish tank\n\n## Tank\n\n- The tank holds guppies and okapi.\n",
		filepath.Join(wiki, "_meta", "fold-log.md"): "folded okapi and zebrafish notes",
		filepath.Join(wiki, "index.md"):             "map: okapi, zebrafish",
	}
	for p, c := range files {
		if err := os.WriteFile(p, []byte(c), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, map[string]SourceConfig{"wiki": {Dir: wiki, Weight: 1, Kind: SourceKindWiki}}
}

// #3335: a footnote is not indexed (its only match is no hit), and a wiki's
// _meta/ tree and root index.md are not indexed at all.
func checkWikiIndexing(t *testing.T, s Searcher) {
	t.Helper()
	if got, err := s.Search("zebrafish", "", nil); err != nil || len(got) != 0 {
		t.Fatalf("zebrafish (footnote, _meta, index.md only) = %v, %v; want no hit", resultPaths(got), err)
	}
	got, err := s.Search("okapi", "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if gp := resultPaths(got); len(gp) != 1 || gp[0] != "animals/fish.md" {
		t.Fatalf("okapi = %v, want only animals/fish.md (no _meta/, no index.md)", gp)
	}
}

func TestBleveWikiIndexing(t *testing.T) {
	dir, sources := wikiFixture(t)
	idx, err := NewBleveIndex(filepath.Join(dir, "x.bleve"), sources, 0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if err := idx.Reindex(); err != nil {
		t.Fatal(err)
	}
	checkWikiIndexing(t, idx)
}

func TestFTS5WikiIndexing(t *testing.T) {
	dir, sources := wikiFixture(t)
	idx, err := NewIndex(filepath.Join(dir, "x.db"), sources, 0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if err := idx.Reindex(); err != nil {
		t.Fatal(err)
	}
	checkWikiIndexing(t, idx)
}

// A non-wiki source keeps its footnotes, _meta/ and index.md (the rule is
// the wiki kind's).
func TestNonWikiSourceIndexesEverything(t *testing.T) {
	dir, sources := wikiFixture(t)
	src := sources["wiki"]
	src.Kind = ""
	idx, err := NewIndex(filepath.Join(dir, "x.db"), map[string]SourceConfig{"notes": src}, 0, 0.1)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { idx.Close() })
	if err := idx.Reindex(); err != nil {
		t.Fatal(err)
	}
	if got, _ := idx.Search("zebrafish", "", nil); len(got) != 3 {
		t.Fatalf("non-wiki zebrafish = %v, want 3 hits", resultPaths(got))
	}
}

func TestStripFootnotes(t *testing.T) {
	in := "- a fact.[^1]\n- two facts.[^2][^note-3]\n\n[^1]: src one\n  [^2]: src two\n[^note-3]: src three\n"
	if got, want := StripFootnotes(in), "- a fact.\n- two facts."; got != want {
		t.Fatalf("StripFootnotes = %q, want %q", got, want)
	}
}

func TestWikiSkips(t *testing.T) {
	for p, want := range map[string]bool{"index.md": true, "_meta/FORMAT.md": true, "_meta/x/y.md": true,
		"people/index.md": false, "infrastructure/nuc.md": false, "_metaphor.md": false} {
		if got := WikiSkips(p); got != want {
			t.Errorf("WikiSkips(%q) = %v, want %v", p, got, want)
		}
	}
}
