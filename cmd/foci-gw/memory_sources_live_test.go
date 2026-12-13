package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/config"
	"foci/internal/convo"
	flog "foci/internal/log"
	"foci/internal/memory"
)

// memSourcesFixture writes a foci.toml for one agent "a" (bleve, its own
// workspace), plus an extra source dir holding a note with a word found
// nowhere else. extra is the TOML of the agent's extra source entry ("" =
// none).
type memSourcesFixture struct {
	t          *testing.T
	dir        string
	configPath string
	extraDir   string
}

func newMemSourcesFixture(t *testing.T) *memSourcesFixture {
	t.Helper()
	dir := t.TempDir()
	f := &memSourcesFixture{t: t, dir: dir, configPath: filepath.Join(dir, "foci.toml"), extraDir: filepath.Join(dir, "extra")}
	for _, d := range []string{filepath.Join(dir, "ws", "memory"), filepath.Join(dir, "ws", ".data"), filepath.Join(dir, "data"), f.extraDir} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "ws", "memory", "own.md"), []byte("ownonlyword is in the default source"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.extraDir, "page.md"), []byte("extraonlyword is in the extra source"), 0o644); err != nil {
		t.Fatal(err)
	}
	f.write("")
	return f
}

func (f *memSourcesFixture) write(extra string) {
	f.t.Helper()
	toml := fmt.Sprintf(`
data_dir = %q

[groups]
powerful = "anthropic/claude-haiku-4-5"

[memory]
search_backend = "bleve"

[[agents]]
id = "a"
workspace = %q
%s
`, filepath.Join(f.dir, "data"), filepath.Join(f.dir, "ws"), extra)
	if err := os.WriteFile(f.configPath, []byte(toml), 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func (f *memSourcesFixture) extraEntry(dir string) string {
	return fmt.Sprintf("[[agents.memory.sources]]\nname = \"extra\"\ndir = %q\nweight = 1.0\nkind = \"wiki\"\n", dir)
}

// searchSources returns the sources of agent a's hits for q.
func searchSources(t *testing.T, m *memorySystem, q string) []string {
	t.Helper()
	b := m.forAgent("a").backends["bleve"]
	if b == nil {
		t.Fatal("agent a has no bleve backend")
	}
	res, err := b.Search(q, "", nil)
	if err != nil {
		t.Fatalf("Search(%q): %v", q, err)
	}
	var out []string
	for _, r := range res {
		out = append(out, r.Source)
	}
	return out
}

// TestMemorySourcesApplyLive is #3337's requirements 1 to 3 through the real
// applier: a config add of an agent memory source indexes it and memory
// search finds its words, with a log line naming agent and source; unsetting
// it makes them unfindable; a source that cannot be indexed leaves the old
// set working and logs why.
func TestMemorySourcesApplyLive(t *testing.T) {
	var buf syncBuf
	flog.SetOutput(&buf)
	oldHook := convo.Hook
	t.Cleanup(func() { flog.SetOutput(os.Stderr); convo.Hook = oldHook })

	f := newMemSourcesFixture(t)
	cfg, err := loadGatewayConfig(f.configPath)
	if err != nil {
		t.Fatalf("loadGatewayConfig: %v", err)
	}
	m := initMemorySystem(cfg)
	t.Cleanup(m.cleanup)
	la := newLiveApply(f.configPath, nil)
	registerMemorySourcesLiveApplier(la, m)

	// The agent's search view, as setupAgent wires it.
	dirs, wiki := memSourceViews(setupParams{memSources: func() map[string]memory.SourceConfig { return m.sourcesFor("a") }})
	if _, ok := dirs()["agent/extra"]; ok {
		t.Fatal("agent/extra in the source dirs before it was added")
	}

	apply := func(what string) {
		t.Helper()
		applied, err := la.Apply("agent", "memory.sources")
		if err != nil || !applied {
			t.Fatalf("%s: Apply(agent, memory.sources) = %v, %v; want true, nil", what, applied, err)
		}
		m.backfillWG.Wait()
	}

	// Add.
	f.write(f.extraEntry(f.extraDir))
	apply("add")
	if got := searchSources(t, m, "extraonlyword"); len(got) != 1 || got[0] != "agent/extra" {
		t.Fatalf("after the add, extraonlyword hits = %v, want [agent/extra]", got)
	}
	if got := searchSources(t, m, "ownonlyword"); len(got) != 1 {
		t.Fatalf("after the add, ownonlyword hits = %v, want the default source kept", got)
	}
	if dirs()["agent/extra"] != f.extraDir || !wiki()["agent/extra"] {
		t.Fatalf("search view after the add: dirs=%v wiki=%v, want agent/extra (wiki) at %s", dirs(), wiki(), f.extraDir)
	}
	if out := buf.String(); !strings.Contains(out, `agent "a": memory source "agent/extra" indexed live`) {
		t.Fatalf("no log line naming the agent and the added source; log:\n%s", out)
	}

	// A source that cannot be indexed: the old set stays.
	bad := filepath.Join(f.dir, "bad")
	locked := filepath.Join(bad, "locked")
	if err := os.MkdirAll(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if _, err := os.ReadDir(locked); err == nil {
		t.Skip("running with permission to read a mode-0 dir (root?): cannot make a reindex fail")
	}
	f.write(f.extraEntry(bad))
	apply("bad")
	if got := searchSources(t, m, "extraonlyword"); len(got) != 1 {
		t.Fatalf("after a failed re-source, extraonlyword hits = %v, want the old source kept", got)
	}
	if dirs()["agent/extra"] != f.extraDir {
		t.Fatalf("after a failed re-source, the search view moved to %q", dirs()["agent/extra"])
	}
	if out := buf.String(); !strings.Contains(out, `agent "a": memory sources not applied`) {
		t.Fatalf("no log line for the failed re-source; log:\n%s", out)
	}

	// Remove.
	f.write("")
	apply("remove")
	if got := searchSources(t, m, "extraonlyword"); len(got) != 0 {
		t.Fatalf("after the remove, extraonlyword hits = %v, want none", got)
	}
	if _, ok := dirs()["agent/extra"]; ok {
		t.Fatal("agent/extra still in the search view after the remove")
	}
	if got := searchSources(t, m, "ownonlyword"); len(got) != 1 {
		t.Fatalf("after the remove, ownonlyword hits = %v, want the default source", got)
	}
}

// TestMemorySourcesApplyLiveRestartCases: a process that started with
// memory search off cannot turn it on live, and says so.
func TestMemorySourcesApplyLiveRestartCases(t *testing.T) {
	m := &memorySystem{}
	if err := m.applySourcesLive(&config.Config{}); err == nil || !strings.Contains(err.Error(), "restart") {
		t.Fatalf("applySourcesLive with memory search off = %v, want a restart error", err)
	}
}

// TestMemorySourcesLiveNote: every CLI path of a source edit (foci config
// add/set/unset) reaches the applier, and the approval reply says the edit
// applies in the background.
func TestMemorySourcesLiveNote(t *testing.T) {
	la := newLiveApply("", nil)
	registerMemorySourcesLiveApplier(la, &memorySystem{})
	for _, path := range []string{"memory.sources", "memory.sources[docs].weight", "agents[clutch].memory.sources", "agents[clutch].memory.sources[wiki]", "agents[clutch].memory.sources[0].dir"} {
		kp, err := config.ParseKeyPath(path)
		if err != nil {
			t.Fatalf("ParseKeyPath(%q): %v", path, err)
		}
		section, key := kp.LiveApplyAddress()
		if !la.Live(section, key) {
			t.Errorf("%s: address (%q, %q) has no applier", path, section, key)
		}
	}
	for _, a := range [][2]string{{"memory", "sources"}, {"memory.sources", ""}, {"agent", "memory.sources"}} {
		if !la.Live(a[0], a[1]) {
			t.Errorf("Live(%q, %q) = false", a[0], a[1])
		}
		if got := la.LiveNote(a[0], a[1]); got != memorySourcesLiveNote {
			t.Errorf("LiveNote(%q, %q) = %q", a[0], a[1], got)
		}
	}
}
