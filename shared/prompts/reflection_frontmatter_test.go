package prompts

import (
	"regexp"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestReflectionSkillFrontmatterQuotesDescription covers #3219: the reflection
// prompt's SKILL.md template must show the description double-quoted, so a
// writer that follows it produces valid YAML even when the description holds
// ": " (an unquoted "Use when: X" is a YAML mapping error).
func TestReflectionSkillFrontmatterQuotesDescription(t *testing.T) {
	m := regexp.MustCompile("(?s)```\n---\n(.*?)\n---\n```").FindStringSubmatch(Reflection())
	if m == nil {
		t.Fatal("reflection.md: no fenced SKILL.md frontmatter example found")
	}
	example := m[1]
	line := regexp.MustCompile(`(?m)^description: (.*)$`).FindStringSubmatch(example)
	if line == nil {
		t.Fatalf("frontmatter example has no description line:\n%s", example)
	}
	val := line[1]
	if !strings.HasPrefix(val, `"`) || !strings.HasSuffix(val, `"`) {
		t.Fatalf("description example is not double-quoted: %s", val)
	}

	// A writer following the template with a ": " in the text must still
	// produce parseable frontmatter.
	risky := strings.Replace(example, val, `"Use when: a deploy fails — check the log"`, 1)
	var fm map[string]any
	if err := yaml.Unmarshal([]byte(risky), &fm); err != nil {
		t.Fatalf("template-shaped frontmatter with ': ' does not parse: %v\n%s", err, risky)
	}
	if fm["description"] != "Use when: a deploy fails — check the log" {
		t.Errorf("description = %q", fm["description"])
	}
}
