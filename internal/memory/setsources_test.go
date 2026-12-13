package memory

import (
	"os"
	"path/filepath"
	"testing"
)

// setSourcesIndex is the part of both backends a live source edit (#3337) uses.
type setSourcesIndex interface {
	Searcher
	Reindex() error
	SetSources(map[string]SourceConfig) error
}

// sourcesFixture makes two source dirs, each with one note holding a word
// found nowhere else.
func sourcesFixture(t *testing.T) (dir, aDir, bDir string) {
	t.Helper()
	dir = t.TempDir()
	aDir = filepath.Join(dir, "a")
	bDir = filepath.Join(dir, "b")
	for d, text := range map[string]string{aDir: "alphaonlyword lives here", bDir: "betaonlyword lives here"} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "note.md"), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, aDir, bDir
}

// hitSources returns the sources of idx's hits for q.
func hitSources(t *testing.T, idx Searcher, q string) []string {
	t.Helper()
	res, err := idx.Search(q, "", nil)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	var out []string
	for _, r := range res {
		out = append(out, r.Source)
	}
	return out
}

// testSetSources: adding a source makes its files searchable, removing it
// makes them unsearchable, and a failed re-source changes nothing (#3337
// requirements 1 and 3).
func testSetSources(t *testing.T, idx setSourcesIndex, aDir, bDir, dir string) {
	t.Helper()
	if err := idx.Reindex(); err != nil {
		t.Fatalf("Reindex: %v", err)
	}
	if got := hitSources(t, idx, "betaonlyword"); len(got) != 0 {
		t.Fatalf("before the add, betaonlyword hits = %v, want none", got)
	}

	both := map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}, "b": {Dir: bDir, Weight: 1}}
	if err := idx.SetSources(both); err != nil {
		t.Fatalf("SetSources(a, b): %v", err)
	}
	if got := hitSources(t, idx, "betaonlyword"); len(got) != 1 || got[0] != "b" {
		t.Fatalf("after the add, betaonlyword hits = %v, want [b]", got)
	}

	// A source whose walk fails: an unreadable subdirectory.
	badDir := filepath.Join(dir, "bad")
	locked := filepath.Join(badDir, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "x.md"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("running with permission to read a mode-0 dir (root?): cannot make a walk fail")
	}
	if err := idx.SetSources(map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}, "bad": {Dir: badDir, Weight: 1}}); err == nil {
		t.Fatal("SetSources with an unwalkable source: no error")
	}
	// The failed call removed b in its request: b must still be searched.
	if got := hitSources(t, idx, "betaonlyword"); len(got) != 1 || got[0] != "b" {
		t.Fatalf("after a failed SetSources, betaonlyword hits = %v, want [b] (old sources kept)", got)
	}

	if err := idx.SetSources(map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}}); err != nil {
		t.Fatalf("SetSources(a): %v", err)
	}
	if got := hitSources(t, idx, "betaonlyword"); len(got) != 0 {
		t.Fatalf("after the remove, betaonlyword hits = %v, want none", got)
	}
	if got := hitSources(t, idx, "alphaonlyword"); len(got) != 1 || got[0] != "a" {
		t.Fatalf("after the remove, alphaonlyword hits = %v, want [a]", got)
	}
}

func TestBleveSetSources(t *testing.T) {
	dir, aDir, bDir := sourcesFixture(t)
	idx, err := NewBleveIndex(filepath.Join(dir, "s.bleve"), map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}}, 0, 0.1)
	if err != nil {
		t.Fatalf("NewBleveIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	testSetSources(t, idx, aDir, bDir, dir)
}

func TestFTS5SetSources(t *testing.T) {
	dir, aDir, bDir := sourcesFixture(t)
	idx, err := NewIndex(filepath.Join(dir, "m.db"), map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}}, 0, 0.1)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	t.Cleanup(func() { _ = idx.Close() })
	testSetSources(t, idx, aDir, bDir, dir)
}

// TestBleveSetSourcesAfterClose: a live edit racing shutdown fails cleanly.
func TestBleveSetSourcesAfterClose(t *testing.T) {
	dir, aDir, _ := sourcesFixture(t)
	idx, err := NewBleveIndex(filepath.Join(dir, "s.bleve"), map[string]SourceConfig{"a": {Dir: aDir, Weight: 1}}, 0, 0.1)
	if err != nil {
		t.Fatalf("NewBleveIndex: %v", err)
	}
	_ = idx.Close()
	if err := idx.SetSources(map[string]SourceConfig{}); err == nil {
		t.Fatal("SetSources on a closed index: no error")
	}
}
