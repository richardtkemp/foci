package ccstream

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"foci/internal/fociroot"
)

// TestTranscriptPathsResolveSymlinkedWorkDir is the regression for #3326. On
// macOS /tmp is a symlink to /private/tmp, and a raw spawn runs in
// /tmp/foci/spawn/foci-spawn-N. CC resolves its cwd and writes under the slug
// of /private/tmp/...; foci tailed the slug of the unresolved path, a folder
// that never exists, so every main-thread call of the batch went unbooked.
// Every transcript path ccstream builds — the main transcript (init tail,
// resume, delivery), a fork's folder and a subagent's file — must use the
// resolved path's slug.
func TestTranscriptPathsResolveSymlinkedWorkDir(t *testing.T) {
	home := isolateCCEnv(t)
	base := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "private", "spawn-1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "private"), filepath.Join(base, "tmp")); err != nil {
		t.Fatal(err)
	}
	workDir := filepath.Join(base, "tmp", "spawn-1")
	resolved, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		t.Fatal(err)
	}
	slugDir := filepath.Join(home, ccProjectsRel, fociroot.CCProjectSlug(resolved))

	b := newTestBackend(&bytes.Buffer{})
	b.workDir = workDir
	b.sessionID = "sid"

	got, err := b.transcriptPath(workDir, "sid")
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(slugDir, "sid.jsonl"); got != want {
		t.Errorf("main transcript path = %s, want %s", got, want)
	}
	if got, want := b.subagentTranscriptPath("a1"), filepath.Join(slugDir, "sid", "subagents", "agent-a1.jsonl"); got != want {
		t.Errorf("subagent transcript path = %s, want %s", got, want)
	}
	if got, want := filepath.Join(home, ccProjectsRel, projectSlug(workDir)), slugDir; got != want {
		t.Errorf("fork project folder = %s, want %s", got, want)
	}
}
