package jitmemory

import (
	"io/fs"
	"regexp"
	"testing"

	skills "foci/shared/skills"
)

// TestWikiFixLineNamesShippedSkill: the skill WikiFixLine points the agent at
// must ship with foci, so it exists on every install (#3345: it named a skill
// that existed only on one host).
func TestWikiFixLineNamesShippedSkill(t *testing.T) {
	m := regexp.MustCompile(`\(([a-z0-9-]+) skill\)`).FindStringSubmatch(WikiFixLine)
	if m == nil {
		t.Fatalf("WikiFixLine %q names no skill; update this test if that is intended", WikiFixLine)
	}
	if _, err := fs.Stat(skills.FS, m[1]+"/SKILL.md"); err != nil {
		t.Fatalf("WikiFixLine names skill %q, which foci does not ship (shared/skills/%s/SKILL.md): %v", m[1], m[1], err)
	}
}
