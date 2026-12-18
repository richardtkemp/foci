package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/platform"
	"foci/internal/provider"
	"foci/internal/secrets"
	"foci/internal/tools"
)

// charFileMarkers are the per-file sentinels seeded into the fixture workspace,
// one per default character file. Each must survive into both prompt paths so a
// regression that drops any character file (not just CRAFT) is caught.
var charFileMarkers = map[string]string{
	"character/SOUL.md":      "MARKER-SOUL",
	"character/COHERENCE.md": "MARKER-COHERENCE",
	"character/CRAFT.md":     "WORKSPACE-MARKER",
	"character/USER.md":      "MARKER-USER",
	"character/MEMORY.md":    "MARKER-MEMORY",
}

// wiringFixture builds the minimal setupParams + a temp workspace needed to
// drive the real configureDelegated end-to-end. The workspace holds a single
// character file so the bootstrap produces a non-empty workspace block (lets us
// assert env-precedes-workspace ordering). Environment is enabled so the env
// block is built.
func wiringFixture(t *testing.T) (setupParams, *sharedAgentSetup) {
	t.Helper()
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, "character"), 0o755); err != nil {
		t.Fatal(err)
	}
	for rel, marker := range charFileMarkers {
		if err := os.WriteFile(filepath.Join(ws, rel), []byte(marker+" content"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	resolved := &config.ResolvedAgentConfig{}
	// Build the store the way production does (Load of a missing file is the
	// documented empty-store case); the zero value is not a usable Store.
	store, err := secrets.Load(filepath.Join(t.TempDir(), "secrets.toml"))
	if err != nil {
		t.Fatal(err)
	}
	p := setupParams{
		acfg:         config.AgentConfig{ID: "wiretester", Workspace: ws},
		cfg:          &config.Config{},
		resolved:     resolved,
		resolvedLive: config.NewLiveValue(resolved),
		store:        store,
		connMgr:      stubConnMgr{},
		plat:         &platform.Messaging{},
	}
	p.resolved.Environment.Enabled = true
	return p, &sharedAgentSetup{wakeScheduleFn: stubWakeFn}
}

// TestDelegatedSystemPrompt_PrependsEnvBlock locks in that the per-agent
// environment block is prepended ahead of the workspace + skills blocks in the
// single concatenated string CC-backend agents launch with. Empty env => no
// leading separator.
func TestDelegatedSystemPrompt_PrependsEnvBlock(t *testing.T) {
	t.Parallel()

	ws := []provider.SystemBlock{{Type: "text", Text: "CRAFT content"}}
	extra := []provider.SystemBlock{{Type: "text", Text: "Available Skills: foo"}}
	env := "# Environment\n\n## Foci Shell Tools\n- `foci_todo` — manage todos"

	got := delegatedSystemPrompt(env, ws, extra)

	if !strings.Contains(got, "foci_todo") {
		t.Errorf("env block (with foci_todo) missing from prompt:\n%s", got)
	}
	envIdx := strings.Index(got, "# Environment")
	craftIdx := strings.Index(got, "CRAFT content")
	if !(envIdx >= 0 && envIdx < craftIdx) {
		t.Errorf("env block must precede workspace; env=%d craft=%d", envIdx, craftIdx)
	}

	// Empty env block: no leading separator, base unchanged.
	if got := delegatedSystemPrompt("", ws, extra); strings.HasPrefix(got, "\n") {
		t.Errorf("empty env should not add leading newline, got %q", got)
	}
}

// TestNewDelegatedSystemPromptFunc_RetainsEnvBlock is the CC-backend sister to
// TestEnvironmentBlockPrepended (which covers the API path). It proves the
// per-session prompt-rebuild closure — which WINS over the static
// StartOptions.SystemPrompt at every session start (#828/#706) — re-prepends
// the environment block. The #828/#706 disk-reload fix rebuilt the prompt from
// workspace+skills only, silently dropping the env block (and with it the
// "Foci Shell Tools" list), so CC agents never saw foci_todo etc. This guards
// that regression.
func TestNewDelegatedSystemPromptFunc_RetainsEnvBlock(t *testing.T) {
	t.Parallel()

	env := "# Environment\n\n## Backend\nYou run inside Claude Code.\n\n## Foci Shell Tools\n- `foci_todo` — manage todos"
	reload := func() (ws, extra []provider.SystemBlock) {
		return []provider.SystemBlock{{Type: "text", Text: "CRAFT content"}},
			[]provider.SystemBlock{{Type: "text", Text: "Available Skills: foo"}}
	}

	buildEnv := func(string, bool, delegator.BatchAccess, bool) string { return env }
	platformFor := func(string) string { return "" }
	fn := newDelegatedSystemPromptFunc(buildEnv, platformFor, nil, nil, reload, nil)
	got := fn("test/c1")

	for _, want := range []string{"## Backend", "## Foci Shell Tools", "foci_todo", "CRAFT content", "Available Skills"} {
		if !strings.Contains(got, want) {
			t.Errorf("rebuilt prompt missing %q:\n%s", want, got)
		}
	}
}

// TestConfigureDelegated_WiresEnvBlockIntoBothPromptPaths is the real-wiring
// guard the helper tests above cannot provide: it drives the actual
// configureDelegated and asserts the StartOptions it builds carry the env block
// on BOTH prompt sources — the static SystemPrompt AND the per-session
// SystemPromptFunc() rebuild. The original bug was a wiring bug: the rebuild
// closure existed but reconstructed the prompt without the env block, and the
// rebuild wins at every session start. Helper-level tests stay green through
// such a regression because they never exercise configureDelegated's wiring;
// this test fails if either path is wired to drop the env block.
func TestConfigureDelegated_WiresEnvBlockIntoBothPromptPaths(t *testing.T) {
	t.Parallel()
	p, shared := wiringFixture(t)
	ag := &agent.Agent{}

	if _, ok := configureDelegated(ag, p, shared, "claude-code", config.BackendConfig{}); !ok {
		t.Fatal("configureDelegated returned ok=false")
	}
	if ag.DelegatedManager == nil {
		t.Fatal("configureDelegated did not set ag.DelegatedManager")
	}

	static := ag.DelegatedManager.StartOpts.SystemPrompt
	fn := ag.DelegatedManager.StartOpts.SystemPromptFunc
	if fn == nil {
		t.Fatal("StartOpts.SystemPromptFunc is nil — rebuild path unwired")
	}
	rebuilt := fn("test/c1")

	// Both paths must carry the env block (## Backend + shell-tools list) and
	// EVERY character file's identity content, not just CRAFT. foci_send_to_chat
	// is an unconditional core exec tool, so the shell-tools section is always
	// populated.
	wants := []string{"## Backend", "## Foci Shell Tools", "foci_send_to_chat", "jobs scheduled"}
	for _, marker := range charFileMarkers {
		wants = append(wants, marker)
	}
	for _, label := range []struct {
		name string
		got  string
	}{{"static SystemPrompt", static}, {"rebuilt SystemPromptFunc()", rebuilt}} {
		for _, want := range wants {
			if !strings.Contains(label.got, want) {
				t.Errorf("%s missing %q:\n%s", label.name, want, label.got)
			}
		}
		// Env block must precede the workspace identity in both.
		if be, wm := strings.Index(label.got, "## Backend"), strings.Index(label.got, "WORKSPACE-MARKER"); be >= 0 && wm >= 0 && be > wm {
			t.Errorf("%s: env block must precede workspace (backend=%d workspace=%d)", label.name, be, wm)
		}
	}
}

// TestConfigureDelegated_BothPromptPathsAgree encodes the exact property that
// broke: the static SystemPrompt and the per-session rebuild diverged (static
// had the env block, the rebuild dropped it). With the workspace unchanged on
// disk, the two paths MUST produce identical output. A future change that makes
// the rebuild reconstruct the prompt differently from setup-time fails here.
func TestConfigureDelegated_BothPromptPathsAgree(t *testing.T) {
	t.Parallel()
	p, shared := wiringFixture(t)
	ag := &agent.Agent{}

	if _, ok := configureDelegated(ag, p, shared, "claude-code", config.BackendConfig{}); !ok {
		t.Fatal("configureDelegated returned ok=false")
	}
	so := ag.DelegatedManager.StartOpts
	if so.SystemPromptFunc == nil {
		t.Fatal("StartOpts.SystemPromptFunc is nil")
	}
	if got := so.SystemPromptFunc("test/c1"); got != so.SystemPrompt {
		t.Errorf("static SystemPrompt and rebuilt SystemPromptFunc() diverge with unchanged disk:\n--- static ---\n%s\n--- rebuilt ---\n%s", so.SystemPrompt, got)
	}
}

// TestConfigureDelegated_SpawnSessionGetsSpawnReplyRouting (#2986): through
// the real configureDelegated wiring, a spawn's session (here a background
// character spawn's branch) launches with the spawn reply-routing line, and a
// main session with the own-chat line. RunBatch marks a direct spawn's batch
// the same way (batchSpec.spawn; agent.TestIsSpawnSession).
func TestConfigureDelegated_SpawnSessionGetsSpawnReplyRouting(t *testing.T) {
	t.Parallel()
	p, shared := wiringFixture(t)
	ag := &agent.Agent{}
	if _, ok := configureDelegated(ag, p, shared, "claude-code", config.BackendConfig{}); !ok {
		t.Fatal("configureDelegated returned ok=false")
	}
	fn := ag.DelegatedManager.StartOpts.SystemPromptFunc
	const spawnKey = "test/c1/b1700000000"
	ag.DelegatedManager.SetCharacterSpawnBranch(spawnKey, "", "")

	main, spawn := fn("test/c1"), fn(spawnKey)
	if !strings.Contains(main, mainReplyRouting) || strings.Contains(main, spawnReplyRouting) {
		t.Errorf("main session prompt lacks the own-chat reply routing or has the spawn one:\n%s", main)
	}
	if !strings.Contains(spawn, spawnReader) || !strings.Contains(main, mainReader) {
		t.Error("spawn/main session prompt has the wrong Session Structure reader line (Q43)")
	}
	if !strings.Contains(spawn, spawnReplyRouting) || strings.Contains(spawn, mainReplyRouting) {
		t.Errorf("spawn session prompt lacks the spawn reply routing or has the own-chat one:\n%s", spawn)
	}
	if static := ag.DelegatedManager.StartOpts.SystemPrompt; strings.Contains(static, spawnReplyRouting) {
		t.Error("static launch prompt carries the spawn reply routing")
	}
}

// TestConfigureDelegated_CharacterSpawnListsOnlyBridgedShellTools drives the
// real wiring (#3490): a character spawn's session (parent access) has an
// exec bridge without close_session, compact_session, ask and secrets
// (tools.RegistryForAccess), so its environment block must not list them;
// a main session's still does. Every function the bridge defines is listed.
func TestConfigureDelegated_CharacterSpawnListsOnlyBridgedShellTools(t *testing.T) {
	t.Parallel()
	p, shared := wiringFixture(t)
	ag := &agent.Agent{}
	if _, ok := configureDelegated(ag, p, shared, "claude-code", config.BackendConfig{}); !ok {
		t.Fatal("configureDelegated returned ok=false")
	}
	fn := ag.DelegatedManager.StartOpts.SystemPromptFunc
	const spawnKey = "test/c1/b1700000001"
	ag.DelegatedManager.SetCharacterSpawnBranch(spawnKey, "", "")

	main, spawn := fn("test/c1"), fn(spawnKey)
	reg := ag.DelegatedManager.StartOpts.ExecRegistry.(*tools.Registry)
	// The fixture registers compact_session and ask, not close_session or
	// secrets (they need a connection manager and a secrets approver); the
	// ones it registers must be listed for a main session and not a spawn.
	checked := 0
	for _, name := range []string{"close_session", "compact_session", "ask", "secrets"} {
		if reg.Get(name) == nil {
			continue
		}
		checked++
		line := "- `foci_" + name + "`"
		if !strings.Contains(main, line) {
			t.Errorf("main session prompt lacks foci_%s, which its exec bridge defines", name)
		}
		if strings.Contains(spawn, line) {
			t.Errorf("character spawn prompt lists foci_%s, which its exec bridge does not define", name)
		}
	}
	if checked < 2 {
		t.Fatalf("fixture registers %d of the parent-batch-excluded tools, want at least 2: the test checks nothing", checked)
	}
	bridged := tools.RegistryForAccess(reg, delegator.BatchAccessParent, tools.SessionMaySpawn(spawnKey))
	for _, et := range bridged.ExportedTools() {
		if !strings.Contains(spawn, "- `"+et.Name+"`") {
			t.Errorf("character spawn prompt does not list %s, which its exec bridge defines", et.Name)
		}
	}
}

// TestDelegatedPromptOmitsSpawnToolsAtDepthLimit proves a delegated session
// at the spawn depth limit is not told of the spawn tools its exec bridge
// leaves out (#3061): the per-session prompt asks buildEnv with maySpawn
// false. TestConfigureDelegated_DepthLimitListsNoSpawnTools covers the
// listing itself.
func TestDelegatedPromptOmitsSpawnToolsAtDepthLimit(t *testing.T) {
	t.Parallel()
	const parent, atLimit, below = "envdepth/c1", "envdepth/c1/b2", "envdepth/c1/b1"
	tools.Spawns.Add(parent, tools.RunningSpawn{ID: "spawn-ed1", BranchKey: below, Depth: 1}, func() {})
	tools.Spawns.Add(parent, tools.RunningSpawn{ID: "spawn-ed2", BranchKey: atLimit, Depth: tools.MaxSpawnDepth()}, func() {})
	got := map[string]bool{}
	buildEnv := func(platform string, _ bool, _ delegator.BatchAccess, maySpawn bool) string {
		got[platform] = maySpawn
		return "env"
	}
	reload := func() (ws, extra []provider.SystemBlock) { return nil, nil }
	fn := newDelegatedSystemPromptFunc(buildEnv, func(k string) string { return k }, nil, nil, reload, nil)
	for _, k := range []string{parent, below, atLimit} {
		fn(k)
	}
	if !got[parent] || !got[below] || got[atLimit] {
		t.Errorf("maySpawn per session = %v, want true for %s and %s, false for %s", got, parent, below, atLimit)
	}
}

// TestConfigureDelegated_DepthLimitListsNoSpawnTools drives the real wiring
// (#3061, kept by #3490): a session at the spawn depth limit lists no spawn
// tool, while a main session lists them.
func TestConfigureDelegated_DepthLimitListsNoSpawnTools(t *testing.T) {
	t.Parallel()
	p, shared := wiringFixture(t)
	p.acfg.Backend = "claude-code" // spawnEnabled registers the spawn tools for a known backend
	ag := &agent.Agent{}
	if _, ok := configureDelegated(ag, p, shared, "claude-code", config.BackendConfig{}); !ok {
		t.Fatal("configureDelegated returned ok=false")
	}
	reg := ag.DelegatedManager.StartOpts.ExecRegistry.(*tools.Registry)
	if reg.Get("spawn") == nil {
		t.Fatal("fixture registers no spawn tool: the test checks nothing")
	}
	const parent, atLimit = "test/c2", "test/c2/b1700000002"
	tools.Spawns.Add(parent, tools.RunningSpawn{ID: "spawn-ed3", BranchKey: atLimit, Depth: tools.MaxSpawnDepth()}, func() {})
	fn := ag.DelegatedManager.StartOpts.SystemPromptFunc
	main, limited := fn(parent), fn(atLimit)
	if !strings.Contains(main, "- `foci_spawn`") {
		t.Errorf("main session prompt lacks foci_spawn")
	}
	if strings.Contains(limited, "- `foci_spawn") {
		t.Errorf("session at the depth limit lists a spawn tool:\n%s", limited)
	}
}
