package tools

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/tempdir"
)

// An oversize spawn tool result is spilled into the kept spawn-results class
// dir (/var/tmp/foci/spawn-results in production), not the boot-cleared temp
// root, so it survives a reboot or gateway restart for a later read (#3204).
func TestSpawnGuardResultSpillsToKeptClassDir(t *testing.T) {
	big := strings.Repeat("x", 100)
	msg := spawnGuardResult("grep", big, 10)
	wantDir := tempdir.KeepDir(tempdir.ClassSpawnResults)
	i := strings.Index(msg, wantDir+"/")
	if i < 0 {
		t.Fatalf("guard message %q does not name a file in %s", msg, wantDir)
	}
	path := msg[i:]
	path = path[:strings.Index(path, ".txt")+len(".txt")]
	t.Cleanup(func() { _ = os.Remove(path) })
	if filepath.Dir(path) != wantDir || !strings.HasPrefix(filepath.Base(path), "spawn-result-grep-") {
		t.Fatalf("spill path %q, want spawn-result-grep-* in %s", path, wantDir)
	}
	got, err := os.ReadFile(path)
	if err != nil || string(got) != big {
		t.Fatalf("spill content: err=%v len=%d, want the full result", err, len(got))
	}
}

// A result within the limit is returned unchanged.
func TestSpawnGuardResultUnderLimitInline(t *testing.T) {
	if got := spawnGuardResult("grep", "short", 10); got != "short" {
		t.Fatalf("got %q, want the result inline", got)
	}
}
