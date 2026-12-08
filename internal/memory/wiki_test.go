package memory

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWikiContent_FrontmatterBecomesTitleHeading(t *testing.T) {
	cases := []struct{ name, in, want string }{
		{"title and aliases",
			"---\ntitle: krevati\naliases: [krevati, embed]\ntags: [project]\nupdated: 2026-07-05\n---\n\nIntro.[^1]\n\n[^1]: src\n\n## A\n\nx\n",
			"## krevati (aliases: krevati, embed)\n\nIntro.\n\n\n## A\n\nx"},
		{"no aliases", "---\ntitle: \"Dick's gym\"\naliases: []\nupdated: 2026-01-01\n---\nIntro\n", "## Dick's gym\nIntro"},
		{"aliases key absent", "---\ntitle: T\n---\nIntro\n", "## T\nIntro"},
		{"block-style aliases", "---\ntitle: T\naliases:\n  - a\n  - b\n---\nIntro\n", "## T (aliases: a, b)\nIntro"},
		{"one bare-string alias", "---\ntitle: T\naliases: solo\n---\nIntro\n", "## T (aliases: solo)\nIntro"},
		{"no title: block dropped", "---\nupdated: 2026-01-01\n---\n\nIntro\n", "\nIntro"},
		{"invalid YAML: block dropped", "---\ntitle: a: b: [\n---\nIntro\n", "Intro"},
		{"no frontmatter: unchanged", "Intro\n---\n## A\n", "Intro\n---\n## A"},
		{"unterminated: unchanged", "---\ntitle: T\nIntro\n", "---\ntitle: T\nIntro"},
		// #3426: a page that repeats its title as a '# Title' line after the
		// frontmatter. The H1 is folded into the title heading; kept, it would
		// end the title heading's section at once (an empty section).
		{"leading H1 repeats title", "---\ntitle: Render\naliases: [render, render.com]\n---\n\n# Render\n\nIntro.\n\n## A\nx\n",
			"## Render (aliases: render, render.com)\n\nIntro.\n\n## A\nx"},
		{"leading H1 repeats an alias, other case", "---\ntitle: Render\naliases: [render.com]\n---\n# RENDER.COM\nIntro\n",
			"## Render (aliases: render.com)\nIntro"},
		{"leading H1 differs: kept as an alias", "---\ntitle: Render\naliases: [render]\n---\n\n# Render web service\n\nIntro\n",
			"## Render (aliases: render, Render web service)\n\nIntro"},
		{"leading H1, no aliases key", "---\ntitle: T\n---\n# Other name\nIntro\n", "## T (aliases: Other name)\nIntro"},
		{"H1 after the intro: unchanged", "---\ntitle: T\n---\nIntro\n# T\nx\n", "## T\nIntro\n# T\nx"},
		{"leading H2: unchanged", "---\ntitle: T\n---\n## T\nIntro\n", "## T\n## T\nIntro"},
		{"no title: leading H1 kept", "---\nupdated: 2026-01-01\n---\n# T\nIntro\n", "# T\nIntro"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := WikiContent(c.in); got != c.want {
				t.Errorf("WikiContent =\n%q\nwant\n%q", got, c.want)
			}
		})
	}
}

// #3338: a page is still found by a query that matches only its aliases
// (the frontmatter is now a heading line, and is still indexed); its tags
// are not indexed.
func TestWikiAliasOnlyQueryFindsPage(t *testing.T) {
	dir := t.TempDir()
	wiki := filepath.Join(dir, "wiki", "projects")
	if err := os.MkdirAll(wiki, 0o755); err != nil {
		t.Fatal(err)
	}
	page := "---\ntitle: krevati\naliases: [krevati, embed, vault search, vault semantic search]\ntags: [quokkatag]\nupdated: 2026-07-05\n---\n\n" +
		"Krevati is Dick's Python tool over his notes.\n\n## What it does\n\n- A watcher runs.\n"
	if err := os.WriteFile(filepath.Join(wiki, "krevati.md"), []byte(page), 0o644); err != nil {
		t.Fatal(err)
	}
	sources := map[string]SourceConfig{"wiki": {Dir: filepath.Join(dir, "wiki"), Weight: 1, Kind: SourceKindWiki}}
	check := func(t *testing.T, s Searcher) {
		t.Helper()
		got, err := s.Search("vault semantic search", "", nil)
		if err != nil {
			t.Fatal(err)
		}
		if gp := resultPaths(got); len(gp) != 1 || gp[0] != "projects/krevati.md" {
			t.Fatalf("alias-only query = %v, want projects/krevati.md", gp)
		}
		if got, _ := s.Search("quokkatag", "", nil); len(got) != 0 {
			t.Errorf("tag still indexed: %v", resultPaths(got))
		}
	}
	t.Run("bleve", func(t *testing.T) {
		idx, err := NewBleveIndex(filepath.Join(dir, "x.bleve"), sources, 0, 0.1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { idx.Close() })
		if err := idx.Reindex(); err != nil {
			t.Fatal(err)
		}
		check(t, idx)
	})
	t.Run("fts5", func(t *testing.T) {
		idx, err := NewIndex(filepath.Join(dir, "x.db"), sources, 0, 0.1)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { idx.Close() })
		if err := idx.Reindex(); err != nil {
			t.Fatal(err)
		}
		check(t, idx)
	})
}
