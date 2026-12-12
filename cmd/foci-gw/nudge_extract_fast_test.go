package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"foci/internal/nudge"
)

const nudgeFastRules = `[{"text": "Check first", "source_file": "CRAFT.md", "source_text": "Check before acting", "trigger": {"type": "pre_answer"}, "priority": "high"}]`

// newNudgeExtractor is an Extractor over a fresh workspace with one
// character file, so extraction is needed.
func newNudgeExtractor(t *testing.T, model string) (*nudge.Extractor, string) {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "CRAFT.md"), []byte("Check before acting"), 0o644); err != nil {
		t.Fatal(err)
	}
	e := nudge.NewExtractor("clutch", dir, []string{"CRAFT.md"}, 0o640, true, true)
	e.Model = model
	return e, dir
}

// TestNudgeExtract_UnsetModelUsesFastModel proves an unset
// nudge_extraction_model extracts with the fast model (#3440): the fast call
// carries the character files as its system prompt and the extraction
// prompt, its rules are saved, and the old path (the agent's own model) is
// not run. Fail-arm: before #3440 the attempt was the legacy path itself.
func TestNudgeExtract_UnsetModelUsesFastModel(t *testing.T) {
	t.Parallel()
	e, dir := newNudgeExtractor(t, "")
	fast := &fastStub{ok: true, text: nudgeFastRules}
	legacyRan := false
	attempt := nudgeExtractAttempt(context.Background(), e, fast.call, "clutch/c1", func() error { legacyRan = true; return nil })
	if err := attempt(); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if legacyRan || len(fast.calls) != 1 {
		t.Fatalf("legacy ran %v, fast calls %d; want the fast model only", legacyRan, len(fast.calls))
	}
	c := fast.calls[0]
	if !strings.Contains(c.System, "Check before acting") || c.User == "" || c.Session != "clutch/c1" || c.AgentID != "clutch" || c.MaxInput <= utf8.RuneCountInString(c.User) {
		t.Errorf("fast call = %+v, want the character files, the prompt uncut, the owner session and agent", c)
	}
	rs, err := nudge.LoadRules(nudge.RulesPath(dir))
	if err != nil || rs == nil || len(rs.Rules) != 1 {
		t.Fatalf("saved rules = %+v (err %v), want the fast model's one rule", rs, err)
	}
}

// TestNudgeExtract_ExplicitModelKeepsBackend proves a set
// nudge_extraction_model keeps the old path and never asks the fast model.
func TestNudgeExtract_ExplicitModelKeepsBackend(t *testing.T) {
	t.Parallel()
	e, _ := newNudgeExtractor(t, "haiku")
	fast := &fastStub{ok: true, text: nudgeFastRules}
	legacyRan := false
	attempt := nudgeExtractAttempt(context.Background(), e, fast.call, "clutch/c1", func() error { legacyRan = true; return nil })
	if err := attempt(); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if !legacyRan || len(fast.calls) != 0 {
		t.Fatalf("legacy ran %v, fast calls %d; want the backend path only", legacyRan, len(fast.calls))
	}
}

// TestNudgeExtract_NoFastModelFallsBack proves a host with no fast model
// extracts on the old path.
func TestNudgeExtract_NoFastModelFallsBack(t *testing.T) {
	t.Parallel()
	e, _ := newNudgeExtractor(t, "")
	fast := &fastStub{ok: false}
	legacyRan := false
	attempt := nudgeExtractAttempt(context.Background(), e, fast.call, "clutch/c1", func() error { legacyRan = true; return nil })
	if err := attempt(); err != nil {
		t.Fatalf("attempt: %v", err)
	}
	if !legacyRan || len(fast.calls) != 1 {
		t.Fatalf("legacy ran %v, fast calls %d; want the fast model asked, then the old path", legacyRan, len(fast.calls))
	}
}
