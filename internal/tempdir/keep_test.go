package tempdir

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// Under FOCI_TMPDIR (which the make test targets always set) the keep root is
// <temp root>/keep, never the live /var/tmp/foci: a test or a second instance
// must not write into the live install's kept artifacts (#3204).
func TestKeepRootDirUnderOverrideIsInsideTempRoot(t *testing.T) {
	if os.Getenv(EnvOverride) == "" {
		t.Skip("needs FOCI_TMPDIR, which make test sets")
	}
	got := KeepRootDir()
	want := filepath.Join(Dir(), keepDirName)
	if got != want {
		t.Fatalf("KeepRootDir() = %q, want %q", got, want)
	}
	if strings.HasPrefix(got, KeepRoot+"/") || got == KeepRoot {
		t.Fatalf("KeepRootDir() %q is the live keep root", got)
	}
}

// KeepDir and CreateKept put a class's file in <keep root>/<class>.
func TestCreateKeptWritesIntoClassDir(t *testing.T) {
	f, err := CreateKept(ClassSpawnResults, "spawn-result-test-*.txt")
	if err != nil {
		t.Fatalf("CreateKept: %v", err)
	}
	defer os.Remove(f.Name())
	_ = f.Close()
	if got, want := filepath.Dir(f.Name()), filepath.Join(KeepRootDir(), ClassSpawnResults); got != want {
		t.Fatalf("CreateKept dir = %q, want %q", got, want)
	}
}

// SweepKeep ages out old regular files in every class dir, keeps recent
// ones, keeps directories (class dirs and anything nested), and ignores
// loose files at the root.
func TestSweepKeep(t *testing.T) {
	root := t.TempDir()
	old := time.Now().Add(-15 * 24 * time.Hour)
	backdate := func(p string) {
		t.Helper()
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}

	oldSpawn := filepath.Join(root, "spawn-results", "spawn-result-a.txt")
	newSpawn := filepath.Join(root, "spawn-results", "spawn-result-b.txt")
	oldNightly := filepath.Join(root, "nightly", "race-2026-11-01.log")
	nested := filepath.Join(root, "nightly", "sub", "deep.log")
	loose := filepath.Join(root, "loose.txt")
	for _, p := range []string{oldSpawn, newSpawn, oldNightly, nested, loose} {
		mustWriteFile(t, p, "xx")
	}
	for _, p := range []string{oldSpawn, oldNightly, nested, loose, filepath.Join(root, "nightly", "sub")} {
		backdate(p)
	}

	r := SweepKeep(root, KeepRetention)
	if r.Removed != 2 || r.Failed != 0 || r.Bytes != 4 {
		t.Fatalf("SweepKeep = %+v, want 2 removed (4 bytes), 0 failed", r)
	}
	for _, p := range []string{oldSpawn, oldNightly} {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Errorf("%s should be removed (err=%v)", p, err)
		}
	}
	for _, p := range []string{newSpawn, nested, loose, filepath.Join(root, "spawn-results"), filepath.Join(root, "nightly", "sub")} {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("%s should survive: %v", p, err)
		}
	}
}

// A missing keep root is not an error.
func TestSweepKeepMissingRoot(t *testing.T) {
	if r := SweepKeep(filepath.Join(t.TempDir(), "nope"), time.Hour); r != (SweepResult{}) {
		t.Fatalf("SweepKeep on missing root = %+v, want zero", r)
	}
}
