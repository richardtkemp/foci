package jitmemory

import (
	"bufio"
	"os"
	"strings"
)

// Wiki notes (#3335). The household wiki's format (wiki _meta/FORMAT.md):
// each page opens with YAML frontmatter holding `updated: YYYY-MM-DD`; a
// fact's source is a footnote marker `[^n]` whose one-line definition
// `[^n]: ...` sits at the end of its section. The search index and the
// section read strip footnotes already, and turn the frontmatter into a
// title heading (memory.WikiContent, #3338); the
// engine strips again, so a section read without the wiki flag cannot
// carry them into an injection.

// frontmatterMaxLines bounds the frontmatter scan.
const frontmatterMaxLines = 60

// FrontmatterUpdated returns the `updated:` value of the YAML frontmatter
// at the top of the file at path, quotes removed; "" when the file has no
// frontmatter, no updated key, or cannot be read.
func FrontmatterUpdated(path string) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	if !sc.Scan() || strings.TrimSpace(sc.Text()) != "---" {
		return ""
	}
	for i := 0; i < frontmatterMaxLines && sc.Scan(); i++ {
		l := sc.Text()
		if strings.TrimSpace(l) == "---" {
			return ""
		}
		if v, ok := strings.CutPrefix(l, "updated:"); ok {
			return strings.Trim(strings.TrimSpace(v), `"'`)
		}
	}
	return ""
}
