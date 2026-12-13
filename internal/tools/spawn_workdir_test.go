package tools

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeWorkDirFile(t *testing.T, p, text string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(text), 0o644); err != nil {
		t.Fatal(err)
	}
}

// workDirRepo builds a repo with instruction files at its root and in sub:
// root CLAUDE.md (importing docs/rules.md, an outside file, an @mention and
// an import inside a code span), root .claude/CLAUDE.md, AGENTS.md as a
// symlink to CLAUDE.md, and sub/agents.md and sub/CLAUDE.local.md.
func workDirRepo(t *testing.T) (repo, sub, outside string) {
	t.Helper()
	base := t.TempDir()
	repo = filepath.Join(base, "repo")
	sub = filepath.Join(repo, "sub")
	outside = filepath.Join(base, "secret.md")
	writeWorkDirFile(t, outside, "OUTSIDE-TEXT")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeWorkDirFile(t, filepath.Join(repo, "CLAUDE.md"),
		"ROOT-CLAUDE\nSee @docs/rules.md and @"+outside+".\nAsk @dick about it.\nNot `@docs/span.md` here.\n```\n@docs/fenced.md\n```\n")
	writeWorkDirFile(t, filepath.Join(repo, "docs", "rules.md"), "RULES-TEXT")
	writeWorkDirFile(t, filepath.Join(repo, "docs", "span.md"), "SPAN-TEXT")
	writeWorkDirFile(t, filepath.Join(repo, "docs", "fenced.md"), "FENCED-TEXT")
	writeWorkDirFile(t, filepath.Join(repo, ".claude", "CLAUDE.md"), "DOTCLAUDE-TEXT")
	if err := os.Symlink("CLAUDE.md", filepath.Join(repo, "AGENTS.md")); err != nil {
		t.Fatal(err)
	}
	writeWorkDirFile(t, filepath.Join(sub, "agents.md"), "SUB-AGENTS")
	writeWorkDirFile(t, filepath.Join(sub, "CLAUDE.local.md"), "SUB-LOCAL")
	return repo, sub, outside
}

// TestWithSpawnWorkDir pins #3349's first message: the cd instruction first,
// then the instruction files from the repo root down to the directory (a
// file reached twice given once, imports inside the repo inlined, one
// outside named only, @mentions and code ignored), marked as already
// provided, then the task as written.
func TestWithSpawnWorkDir(t *testing.T) {
	t.Parallel()
	repo, sub, outside := workDirRepo(t)
	got := withSpawnWorkDir(sub, "THE TASK")

	if !strings.HasPrefix(got, "Your working directory for this task is "+sub+". cd there") {
		t.Errorf("message does not open with the cd instruction:\n%s", got)
	}
	if !strings.Contains(got, "already provided here: you do not need to read them again") {
		t.Errorf("files not marked as already provided:\n%s", got)
	}
	if !strings.HasSuffix(got, "\nYour task:\n\nTHE TASK") {
		t.Errorf("message does not end with the task:\n%s", got)
	}
	order := []string{"ROOT-CLAUDE", "RULES-TEXT", "DOTCLAUDE-TEXT", "SUB-LOCAL", "SUB-AGENTS", "THE TASK"}
	last := -1
	for _, m := range order {
		i := strings.Index(got, m)
		if i < 0 {
			t.Fatalf("%s missing:\n%s", m, got)
		}
		if i < last {
			t.Errorf("%s out of order:\n%s", m, got)
		}
		last = i
	}
	if n := strings.Count(got, "ROOT-CLAUDE"); n != 1 {
		t.Errorf("root CLAUDE.md given %d times (AGENTS.md is a symlink to it), want 1", n)
	}
	for _, absent := range []string{"OUTSIDE-TEXT", "SPAN-TEXT", "FENCED-TEXT"} {
		if strings.Contains(got, absent) {
			t.Errorf("%s inlined, want not:\n%s", absent, got)
		}
	}
	if !strings.Contains(got, outside+" (imported by "+filepath.Join(repo, "CLAUDE.md")+"; outside "+repo) {
		t.Errorf("outside import not named as left out:\n%s", got)
	}
	if !strings.Contains(got, `imported-by="`+filepath.Join(repo, "CLAUDE.md")+`"`) {
		t.Errorf("import not marked with its importer:\n%s", got)
	}
}

// TestWithSpawnWorkDir_NoFiles: a directory with no instruction file still
// gets the cd, and says none was found; no work_dir leaves the task as is.
func TestWithSpawnWorkDir_NoFiles(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	got := withSpawnWorkDir(dir, "T")
	if !strings.HasPrefix(got, "Your working directory for this task is "+dir) || !strings.Contains(got, "No agent instruction file") || !strings.HasSuffix(got, "Your task:\n\nT") {
		t.Errorf("got:\n%s", got)
	}
	if got := withSpawnWorkDir("", "T"); got != "T" {
		t.Errorf("no work_dir changed the task to %q", got)
	}
}

// TestWithSpawnWorkDir_CutsLargeFile: a file over the per-file cap is cut,
// with a note naming it.
func TestWithSpawnWorkDir_CutsLargeFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	writeWorkDirFile(t, filepath.Join(dir, "CLAUDE.md"), strings.Repeat("x", workDirFileMax+100))
	got := withSpawnWorkDir(dir, "T")
	if strings.Count(got, "x") > workDirFileMax+10 || !strings.Contains(got, "read the rest of "+filepath.Join(dir, "CLAUDE.md")) {
		t.Errorf("large file not cut with a note (len %d)", len(got))
	}
}

func TestCheckSpawnWorkDir(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	file := filepath.Join(dir, "f")
	writeWorkDirFile(t, file, "x")
	if got, err := checkSpawnWorkDir(" " + dir + "/ "); err != nil || got != dir {
		t.Errorf("valid dir = %q, %v", got, err)
	}
	for _, bad := range []string{"relative/path", filepath.Join(dir, "missing"), file} {
		if _, err := checkSpawnWorkDir(bad); err == nil {
			t.Errorf("checkSpawnWorkDir(%q) accepted", bad)
		}
	}
}

// TestSpawnTool_WorkDir: the spawn tool hands a character spawn the task
// with the cd and files, and refuses work_dir for a raw spawn.
func TestSpawnTool_WorkDir(t *testing.T) {
	t.Parallel()
	_, sub, _ := workDirRepo(t)
	runner := &recordingBatchRunner{}
	s := newDelegatedSpawner(runner, allBatchCaps)
	s.deps.Tracker = NewSpawnTracker()
	ctx := WithSessionKey(context.Background(), "test/wd1")
	params, _ := json.Marshal(map[string]any{"name": "wd1", "prompt": "do it", "work_dir": sub})
	if _, err := s.SpawnTool().Execute(ctx, params); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if len(runner.reqs) != 1 {
		t.Fatalf("batches = %d, want 1", len(runner.reqs))
	}
	p := runner.reqs[0].Prompt
	if !strings.Contains(p, "Your working directory for this task is "+sub) || !strings.Contains(p, "SUB-AGENTS") || !strings.HasSuffix(p, "Your task:\n\ndo it") {
		t.Errorf("character spawn prompt lacks the work_dir preamble:\n%s", p)
	}

	params, _ = json.Marshal(map[string]any{"name": "wd2", "prompt": "do it", "context": "raw", "work_dir": sub})
	if _, err := s.SpawnTool().Execute(ctx, params); err == nil || !strings.Contains(err.Error(), "raw") {
		t.Errorf("raw spawn with work_dir: err = %v, want a refusal", err)
	}
	params, _ = json.Marshal(map[string]any{"name": "wd3", "prompt": "do it", "work_dir": "rel"})
	if _, err := s.SpawnTool().Execute(ctx, params); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Errorf("relative work_dir: err = %v, want a refusal", err)
	}
	if len(runner.reqs) != 1 {
		t.Errorf("a refused spawn ran a batch: %d batches", len(runner.reqs))
	}
}
