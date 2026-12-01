package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/tempdir"
)

// The startup sweep removes foci's own expired files from tools.temp_dir and
// from the keep root's class dirs, and leaves recent files and files foci did
// not write (#3204).
func TestStartKeepSweepAgesOutFociFilesOnly(t *testing.T) {
	toolDir := t.TempDir()
	old := time.Now().Add(-tempdir.KeepRetention - time.Hour)
	write := func(p string, backdate bool) string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		if backdate {
			if err := os.Chtimes(p, old, old); err != nil {
				t.Fatal(err)
			}
		}
		return p
	}
	oldResult := write(filepath.Join(toolDir, "tool-result-shell-ab.txt"), true)
	oldSpill := write(filepath.Join(toolDir, "foci-spill-1.tmp"), true)
	oldOther := write(filepath.Join(toolDir, "operator-notes.txt"), true)
	newResult := write(filepath.Join(toolDir, "tool-result-shell-cd.txt"), false)
	oldKept := write(filepath.Join(tempdir.KeepDir("sweeptest"), "run.log"), true)
	t.Cleanup(func() { _ = os.RemoveAll(filepath.Dir(oldKept)) })

	stop := startKeepSweep(toolDir)
	stop()

	for _, p := range []string{oldResult, oldSpill, oldKept} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be swept (err=%v)", p, err)
		}
	}
	for _, p := range []string{oldOther, newResult} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should survive: %v", p, err)
		}
	}
}
