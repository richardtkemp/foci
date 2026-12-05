package memory

import (
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"
)

// Wiki sources (#3335). A wiki's pages are its content; two kinds of file
// in it are not: the `_meta/` tree (the wiki's own process files: format
// rules, fold logs, prompts) and the root `index.md` (a map of the pages).
// Neither is indexed. Footnotes (`[^n]` markers and their one-line
// `[^n]: source` definitions) are sources, not facts: they are stripped
// before indexing and before a section is read, so a footnote can neither
// match a query nor take up a hit's section window.
//
// The YAML frontmatter block that opens each page is replaced the same way
// (#3338): by one level-2 heading line built from it, `## <title>` or
// `## <title> (aliases: a, b)`. Tags and `updated` are dropped (the JIT
// note header carries `updated`). So a hit before the page's first heading
// is labelled with the page title, not "L<n>", and its section holds the
// intro without the block; a title or alias query still matches the
// heading line. Level 2, not 1: a section ends at the next heading of the
// same or a higher level, so a `#` line would swallow the whole page.

// WikiSkips reports whether relPath (relative to the wiki's dir) is not
// wiki content: under `_meta/`, or the root `index.md`.
func WikiSkips(relPath string) bool {
	p := filepath.ToSlash(relPath)
	return p == "index.md" || p == "_meta" || strings.HasPrefix(p, "_meta/")
}

// footnoteDef matches a footnote definition line.
var footnoteDef = regexp.MustCompile(`^\s*\[\^[^\]\s]+\]:`)

// footnoteRef matches an inline footnote marker.
var footnoteRef = regexp.MustCompile(`\[\^[^\]\s]+\]`)

// StripFootnotes removes footnote definition lines and inline footnote
// markers, and the trailing blank space the removal leaves.
func StripFootnotes(text string) string {
	lines := strings.Split(text, "\n")
	out := lines[:0]
	for _, l := range lines {
		if footnoteDef.MatchString(l) {
			continue
		}
		out = append(out, StripFootnoteMarkers(l))
	}
	return strings.TrimRight(strings.Join(out, "\n"), " \t\n")
}

// StripFootnoteMarkers removes the inline footnote markers of one line.
func StripFootnoteMarkers(line string) string {
	return footnoteRef.ReplaceAllString(line, "")
}

// WikiContent is a wiki page's text as it is indexed and as its sections
// are read: frontmatter replaced by a title heading, footnotes stripped.
func WikiContent(text string) string {
	return StripFootnotes(frontmatterToHeading(text))
}

// frontmatterToHeading replaces the YAML frontmatter block at the top of
// text (a `---` first line up to the next `---` line) with a title heading
// line. A block with no title, or not valid YAML, is dropped with no
// heading; text with no complete block is returned unchanged.
func frontmatterToHeading(text string) string {
	first, rest, ok := strings.Cut(text, "\n")
	if !ok || strings.TrimRight(first, " \t\r") != "---" {
		return text
	}
	var block []string
	for {
		var l string
		l, rest, ok = strings.Cut(rest, "\n")
		if strings.TrimRight(l, " \t\r") == "---" {
			break
		}
		if !ok {
			return text
		}
		block = append(block, l)
	}
	var fm struct {
		Title   string `yaml:"title"`
		Aliases any    `yaml:"aliases"` // a list, or one bare string
	}
	if yaml.Unmarshal([]byte(strings.Join(block, "\n")), &fm) != nil {
		return rest
	}
	title := oneLine(fm.Title)
	if title == "" {
		return rest
	}
	var aliases []string
	add := func(v any) {
		if v == nil {
			return
		}
		if a := oneLine(fmt.Sprint(v)); a != "" {
			aliases = append(aliases, a)
		}
	}
	switch v := fm.Aliases.(type) {
	case []any:
		for _, a := range v {
			add(a)
		}
	default:
		add(v)
	}
	heading := "## " + title
	if len(aliases) > 0 {
		heading += " (aliases: " + strings.Join(aliases, ", ") + ")"
	}
	return heading + "\n" + rest
}

// oneLine collapses s's whitespace runs, newlines included, to one space.
func oneLine(s string) string {
	return strings.Join(strings.Fields(s), " ")
}

// indexedContent is the text a source's file is indexed with, and false
// when the file is not indexed at all (a wiki's non-content file).
func indexedContent(cfg SourceConfig, relPath, data string) (string, bool) {
	if cfg.Kind != SourceKindWiki {
		return data, true
	}
	if WikiSkips(relPath) {
		return "", false
	}
	return WikiContent(data), true
}
