package memsearch

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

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

func TestReadSection_FindsHeadingAroundSnippet(t *testing.T) {
	p := writeNote(t, t.TempDir(), "n.md", sampleNote)
	sec, err := ReadSection(p, "…Working domain from the >NUC<: annas-archive.pk…", 0)
	if err != nil {
		t.Fatal(err)
	}
	if sec.Heading != "Anna's Archive working domain" {
		t.Fatalf("heading = %q", sec.Heading)
	}
	if !strings.Contains(sec.Text, "sub detail") {
		t.Errorf("a deeper sub-heading belongs to the section: %q", sec.Text)
	}
	if strings.Contains(sec.Text, "unrelated") {
		t.Errorf("section ran past the next same-level heading: %q", sec.Text)
	}
}

func TestReadSection_FallsBackToHighlightedTerm(t *testing.T) {
	p := writeNote(t, t.TempDir(), "n.md", sampleNote)
	sec, err := ReadSection(p, "snippet text not in file >unrelated< x", 0)
	if err != nil {
		t.Fatal(err)
	}
	if sec.Heading != "Other topic" {
		t.Fatalf("heading = %q", sec.Heading)
	}
}

func TestReadSection_CapsLongSectionAroundHit(t *testing.T) {
	body := "## Big\n" + strings.Repeat("filler words ", 400) + "NEEDLE here " + strings.Repeat("more words ", 400)
	p := writeNote(t, t.TempDir(), "n.md", body)
	sec, err := ReadSection(p, ">NEEDLE< here", 300)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(sec.Text, "NEEDLE") {
		t.Fatalf("window lost the hit: %q", sec.Text)
	}
	if n := len([]rune(sec.Text)); n > 310 {
		t.Fatalf("section %d runes, cap 300", n)
	}
}

// wikiSection is a wiki page whose one section carries long footnotes.
func wikiSection() string {
	var b strings.Builder
	b.WriteString("---\nupdated: 2026-12-01\n---\n\n## NUC disks\n\n- The NUC has two bulk disks.[^1]\n- /media/neo is an IronWolf.[^2]\n")
	for i := 1; i <= 2; i++ {
		b.WriteString("[^" + string(rune('0'+i)) + "]: clutch:memory/2026-11-0" + string(rune('0'+i)) + ".md § " + strings.Repeat("a long source description ", 20) + "\n")
	}
	return b.String()
}

// #3335: a wiki section is read with its footnotes stripped before the
// window is cut, so they cannot take the window; a plain read keeps them.
func TestReadWikiSection_FootnotesDoNotEatWindow(t *testing.T) {
	p := writeNote(t, t.TempDir(), "w.md", wikiSection())
	sec, err := ReadWikiSection(p, "The >NUC< has two bulk disks.", 200)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(sec.Text, "[^") || strings.Contains(sec.Text, "source description") {
		t.Fatalf("wiki section keeps footnotes: %q", sec.Text)
	}
	for _, want := range []string{"two bulk disks.", "/media/neo is an IronWolf."} {
		if !strings.Contains(sec.Text, want) {
			t.Fatalf("wiki section lost %q: %q", want, sec.Text)
		}
	}
	plain, err := ReadSection(p, "The >NUC< has two bulk disks.", 200)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(plain.Text, "[^") {
		t.Fatalf("plain read stripped footnotes: %q", plain.Text)
	}
}

// #3338: the openings of two real wiki pages (run 1747's foci-config.md, a
// navigation intro; projects/krevati.md, a factual intro with a footnote).
const (
	wikiFociConfig = "---\ntitle: foci configuration in force\naliases: [foci config, foci.toml settings]\ntags: [platform, foci]\nupdated: 2026-11-15\n---\n\n" +
		"How the household's `foci.toml` is set up. Dick's rulings on config: [[foci-config-rulings]]. Main page: [[foci]].\n\n" +
		"## Agents and foci.toml (as of 2026-11-01)\n\n- On the NUC, agents do not edit foci.toml by hand.[^54]\n\n[^54]: clutch:memory/2026-11-02.md § Night run\n"
	wikiKrevati = "---\ntitle: krevati\naliases: [krevati, embed, vault search, vault semantic search]\ntags: [project]\nupdated: 2026-07-05\n---\n\n" +
		"Krevati is Dick's Python tool for semantic search over his Obsidian vault.[^1]\n\n[^1]: scout:memory/2026-06-22.md § Krevati\n\n" +
		"## What krevati does (as of 2026-06-22)\n\n- A watcher runs in a daemon thread.[^2]\n\n[^2]: scout:memory/2026-06-22.md § Krevati\n"
)

// #3338: a hit before a wiki page's first heading (in its intro, or on a
// title or alias) is labelled with the page title, and its text carries no
// frontmatter block.
func TestReadWikiSection_PreHeadingHitNamesPageNoFrontmatter(t *testing.T) {
	cases := []struct {
		name, body, snippet, heading, intro, notIn string
	}{
		{"foci-config intro", wikiFociConfig, "How the household's `>foci.toml<` is set up.",
			"foci configuration in force (aliases: foci config, foci.toml settings)", "How the household's", "agents do not edit"},
		{"foci-config title line", wikiFociConfig, "…title: foci >configuration< in force…",
			"foci configuration in force (aliases: foci config, foci.toml settings)", "How the household's", "agents do not edit"},
		{"krevati intro", wikiKrevati, "Krevati is Dick's Python tool for >semantic< search",
			"krevati (aliases: krevati, embed, vault search, vault semantic search)", "Python tool for semantic search", "watcher"},
		{"krevati alias", wikiKrevati, "aliases: [krevati, embed, >vault< >semantic< >search<]",
			"krevati (aliases: krevati, embed, vault search, vault semantic search)", "Python tool for semantic search", "watcher"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeNote(t, t.TempDir(), "page.md", c.body)
			sec, err := ReadWikiSection(p, c.snippet, 1500)
			if err != nil {
				t.Fatal(err)
			}
			if sec.Heading != c.heading {
				t.Errorf("heading = %q, want %q", sec.Heading, c.heading)
			}
			for _, bad := range []string{"---", "tags:", "updated:", "title:", c.notIn} {
				if strings.Contains(sec.Text, bad) {
					t.Errorf("section carries %q: %q", bad, sec.Text)
				}
			}
			if !strings.Contains(sec.Text, c.intro) {
				t.Errorf("section lost the intro %q: %q", c.intro, sec.Text)
			}
		})
	}
}

// #3426: an OCN wiki page repeats its title as a '# Title' line after the
// frontmatter. A hit on the title or alias line returns the page intro, not
// an empty section ended at once by the H1.
func TestReadWikiSection_LeadingH1TitleHitReturnsIntro(t *testing.T) {
	const page = "---\ntitle: Render (OCN web service)\naliases: [render, render.com]\nupdated: 2026-12-08\n---\n\n" +
		"# Render (OCN web service)\n\nRender hosts the OCN web service and its workers.[^1]\n\n[^1]: cam:memory/2026-12-01.md\n\n" +
		"## Exit plan\n\n- Move to Hetzner.\n"
	cases := []struct{ name, snippet string }{
		{"alias", "(aliases: >render<, render.com)"},
		{"title", "## >Render< (OCN web service)"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			p := writeNote(t, t.TempDir(), "render.md", page)
			sec, err := ReadWikiSection(p, c.snippet, 1500)
			if err != nil {
				t.Fatal(err)
			}
			if want := "Render (OCN web service) (aliases: render, render.com)"; sec.Heading != want {
				t.Errorf("heading = %q, want %q", sec.Heading, want)
			}
			if !strings.Contains(sec.Text, "Render hosts the OCN web service") {
				t.Errorf("section lost the intro: %q", sec.Text)
			}
			if strings.Contains(sec.Text, "Move to Hetzner") {
				t.Errorf("section runs into the next section: %q", sec.Text)
			}
		})
	}
}
