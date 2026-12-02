package memory

import (
	"path/filepath"
	"regexp"
	"strings"
)

// Wiki sources (#3335). A wiki's pages are its content; two kinds of file
// in it are not: the `_meta/` tree (the wiki's own process files: format
// rules, fold logs, prompts) and the root `index.md` (a map of the pages).
// Neither is indexed. Footnotes (`[^n]` markers and their one-line
// `[^n]: source` definitions) are sources, not facts: they are stripped
// before indexing and before a section is read, so a footnote can neither
// match a query nor take up a hit's section window.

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
		out = append(out, footnoteRef.ReplaceAllString(l, ""))
	}
	return strings.TrimRight(strings.Join(out, "\n"), " \t\n")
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
	return StripFootnotes(data), true
}
