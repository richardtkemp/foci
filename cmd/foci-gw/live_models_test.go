package main

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/secrets"
)

// TestLiveApply_GroupsAndModelsReachAPIAgent proves #3439 requirements 1
// and 2 end to end, on an API agent built by the production configureAPI:
// one live edit that adds a [models.local] entry and points powerful, cheap
// and a fallback at it reaches, with no rebuild, the agent's default turn
// model (a session with no override), its per-model defaults lookup, its
// fallback chain, its side calls (the summary tool, cheap group) and the
// shared [models.*] table a later-built agent reads.
func TestLiveApply_GroupsAndModelsReachAPIAgent(t *testing.T) {
	client := &summariserWireClient{}
	p := minimalSetupParams(t, "test")
	p.acfg.Workspace = t.TempDir()
	p.ctx = context.Background()
	p.cfg.Agents = []config.AgentConfig{{ID: "test"}}
	p.cfg.Groups.Groups = map[string]string{
		"powerful": "anthropic/claude-opus-4-6",
		"cheap":    "anthropic/claude-haiku-4-5",
	}
	p.resolved = config.Resolve(p.cfg, p.cfg.Agents[0])
	p.resolvedLive = config.NewLiveValue(p.resolved)
	p.models = newLiveModels(p.cfg.Models)
	p.clientProvider = &summariserWireClientProvider{client: client}
	store, err := secrets.Load(filepath.Join(t.TempDir(), "secrets.toml"))
	if err != nil {
		t.Fatalf("secrets.Load: %v", err)
	}
	p.store = store

	shared := resolveSharedSetup(p)
	ag := shared.newAgent()
	configureUniversal(ag, shared.p, nil)
	fp, ok := configureAPI(ag, shared.p, shared, nil)
	if !ok {
		t.Fatal("configureAPI failed")
	}
	inst := &agentInstance{id: "test", ag: ag, resolved: p.resolvedLive, models: p.models, fallback: fp.fallback}

	const sk = "test/c1"
	if got := ag.SessionModel(sk); got != "anthropic/claude-opus-4-6" {
		t.Fatalf("premise: default model = %q", got)
	}
	if _, _, _, ok := ag.FallbackFunc("openrouter/local-x"); ok {
		t.Fatal("premise: a fallback already exists")
	}

	la := newLiveApply("", nil)
	la.models = p.models
	registerLiveAppliers(la, registryOf(t, inst))
	la.configPath = filepath.Join(t.TempDir(), "foci.toml")
	if err := os.WriteFile(la.configPath, []byte(`
[groups]
powerful = "local"
cheap = "local"

[groups.fallbacks]
local = "anthropic/claude-haiku-4-5"

[models.local]
model = "openrouter/local-x"
effort = "high"
cache_strategy = "explicit"

[[agents]]
id = "test"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	// The edit config set makes for a new entry: models.local.
	if applied, err := la.Apply("models.local", "model"); err != nil || !applied {
		t.Fatalf("Apply(models.local, model) = %v, %v; want applied", applied, err)
	}

	if got := ag.SessionModel(sk); got != "openrouter/local-x" {
		t.Errorf("default model after the edit = %q, want openrouter/local-x (the new powerful)", got)
	}
	if got := ag.DefaultModel(); got != "openrouter/local-x" {
		t.Errorf("DefaultModel = %q, want openrouter/local-x", got)
	}
	if got := ag.ModelDefaultsFn("openrouter/local-x").Effort; got != "high" {
		t.Errorf("per-model effort = %q, want high from the new [models.local]", got)
	}
	fb, _, _, ok := ag.FallbackFunc("openrouter/local-x")
	if !ok || fb != "anthropic/claude-haiku-4-5" {
		t.Errorf("fallback for the new model = %q, %v; want anthropic/claude-haiku-4-5", fb, ok)
	}
	if _, ok := p.models.Get()["local"]; !ok {
		t.Error("the shared [models.*] table a later-built agent reads has no local entry")
	}

	summary := fp.registry.Get("summary")
	file := filepath.Join(p.acfg.Workspace, "notes.txt")
	if err := os.WriteFile(file, []byte("some content worth summarising\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]string{"file": file, "prompt": "what is this?"})
	if _, err := summary.Execute(context.Background(), params); err != nil {
		t.Fatalf("summary execute: %v", err)
	}
	if n := len(client.reqs); n == 0 || client.reqs[n-1].Model != "openrouter/local-x" {
		t.Errorf("summary side call model = %v, want openrouter/local-x (cheap = local)", client.reqs)
	}
}

// TestLiveApply_LiveReportsModelSections proves #3439 requirement 4 at the
// liveApply level: [models.*] edits (any depth) and model group edits report
// live with the next-turn note; a restart-only per-agent key no longer
// reports live through the old "agent" catch-all, while a per-agent group
// key still does.
func TestLiveApply_LiveReportsModelSections(t *testing.T) {
	la := newLiveApply("", nil)
	registerLiveAppliers(la, registryFromMap(map[string]*agentInstance{}))
	for _, c := range []struct {
		section, key string
		live, note   bool
	}{
		{"models", "qwen4", true, true},
		{"models.qwen4", "model", true, true},
		{"models.qwen4.provider", "order", true, true},
		{"groups", "fast", true, true},
		{"groups.calls", "chat", true, true},
		{"groups.fallbacks", "qwen4", true, true},
		{"agent", "groups.fast", true, true},
		{"agent", "groups.calls.chat", true, true},
		{"system.webhooks", "deploy", true, false},
		{"agent", "system.webhooks.deploy", true, false},
		{"logging", "level", true, false},
		{"agent", "notify.startup_notify", true, false},
		{"notify", "startup_notify", true, false},
		{"agent", "platforms", true, false},
		{"agent", "backend", false, false},
		{"agent", "workspace", false, false},
	} {
		if got := la.Live(c.section, c.key); got != c.live {
			t.Errorf("Live(%q, %q) = %v, want %v", c.section, c.key, got, c.live)
		}
		if got := la.LiveNote(c.section, c.key) != ""; got != c.note {
			t.Errorf("LiveNote(%q, %q) set = %v, want %v", c.section, c.key, got, c.note)
		}
	}
}

// TestLiveApply_AgentPlatformsAndStartupNotifyStayLive proves the per-agent
// edits the old "agent" catch-all applied live still do (#3439 review: a key
// never goes from live to restart-only): a [[agents.platforms]] element edit
// (addressed as ("agent", "platforms")) reaches the platform display cascade,
// and [agents.notify] startup_notify reaches PlatformNotify.
func TestLiveApply_AgentPlatformsAndStartupNotifyStayLive(t *testing.T) {
	base := &config.Config{Agents: []config.AgentConfig{{ID: "a"}}}
	inst := &agentInstance{id: "a", ag: &agent.Agent{}, resolved: config.NewLiveValue(config.Resolve(base, base.Agents[0]))}
	la := newLiveApply("", nil)
	registerLiveAppliers(la, registryOf(t, inst))
	la.configPath = filepath.Join(t.TempDir(), "foci.toml")
	if err := os.WriteFile(la.configPath, []byte(`
[groups]
powerful = "anthropic/claude-opus-4-6"

[[agents]]
id = "a"

[agents.notify]
startup_notify = false

[[agents.platforms]]
id = "app"

[agents.platforms.display]
statusline = "NEW-LINE"
`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !inst.LiveConfig().Notify.StartupNotify {
		t.Fatal("premise: startup_notify already off")
	}
	if applied, err := la.Apply("agent", "notify.startup_notify"); err != nil || !applied {
		t.Fatalf("Apply(agent, notify.startup_notify) = %v, %v; want applied", applied, err)
	}
	if inst.LiveConfig().Notify.StartupNotify || inst.LiveConfig().PlatformNotify("app").StartupNotify {
		t.Error("startup_notify still on after the live edit")
	}
	if applied, err := la.Apply("agent", "platforms"); err != nil || !applied {
		t.Fatalf("Apply(agent, platforms) = %v, %v; want applied", applied, err)
	}
	if got := inst.LiveConfig().StatuslineFor("app"); got != "NEW-LINE" {
		t.Errorf("StatuslineFor(app) = %q, want NEW-LINE from the agent platform element", got)
	}
}
