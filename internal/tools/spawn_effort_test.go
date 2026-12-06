package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"

	"foci/internal/provider"
)

// effortLevelsFor is a fake SpawnDeps.EffortLevels: the catalogue lists
// claude-haiku-5-5 (low..max) and claude-haiku-4-5 (no effort); any other
// model is not listed.
func effortLevelsFor(model string) SpawnEffortLevels {
	out := SpawnEffortLevels{Any: []string{"low", "medium", "high", "xhigh", "max"}}
	switch model {
	case "claude-haiku-5-5":
		out.Known, out.Levels = true, []string{"low", "medium", "high", "xhigh", "max"}
	case "claude-haiku-4-5":
		out.Known = true
	}
	return out
}

// TestCheckSpawnEffort pins #3317's checks: a level the model does not take,
// a backend with no effort setting, a clone, and a word that is no level are
// errors when the spawn is asked for; a model the catalogue does not list is
// checked against every level the backend knows, with a note saying so.
func TestCheckSpawnEffort(t *testing.T) {
	t.Parallel()
	withLevels := &Spawner{deps: SpawnDeps{AgentID: "a", EffortLevels: effortLevelsFor, Delegated: &DelegatedSpawn{}}}
	noEffort := &Spawner{deps: SpawnDeps{AgentID: "a", Delegated: &DelegatedSpawn{}}}
	opencode := &Spawner{deps: SpawnDeps{AgentID: "a", Delegated: &DelegatedSpawn{},
		EffortLevels: func(string) SpawnEffortLevels {
			return SpawnEffortLevels{Unsupported: "opencode has no effort setting"}
		}}}
	for _, c := range []struct {
		name       string
		host       *Spawner
		mode       string
		model      string
		effort     string
		wantLevel  string
		wantErr    string
		wantNoteOn bool
	}{
		{"unset", noEffort, spawnModeCharacter, "", "", "", "", false},
		{"valid", withLevels, spawnModeCharacter, "claude-haiku-5-5", "high", "high", "", false},
		{"case and space", withLevels, spawnModeRaw, "claude-haiku-5-5", " XHigh ", "xhigh", "", false},
		{"not taken by model", withLevels, spawnModeCharacter, "claude-haiku-5-5", "ultra", "", `does not take "ultra" (it takes low, medium, high, xhigh, max)`, false},
		{"model takes none", withLevels, spawnModeExplore, "claude-haiku-4-5", "low", "", "model claude-haiku-4-5 takes no effort level", false},
		{"alias checked against backend", withLevels, spawnModeCharacter, "haiku", "high", "high", "", true},
		{"alias with no such level", withLevels, spawnModeCharacter, "haiku", "extreme", "", `"extreme" is not an effort level`, false},
		{"backend has none", opencode, spawnModeCharacter, "", "high", "", "opencode has no effort setting", false},
		{"agent has none", noEffort, spawnModeCharacter, "", "high", "", "backend has no effort setting", false},
		{"clone", withLevels, spawnModeClone, "", "high", "", "a clone runs at your session's effort", false},
	} {
		level, note, err := withLevels.checkSpawnEffort(c.host, c.mode, c.model, "a/imain", c.effort)
		switch {
		case c.wantErr != "":
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Errorf("%s: err = %v, want %q", c.name, err, c.wantErr)
			}
		case err != nil:
			t.Errorf("%s: err = %v", c.name, err)
		case level != c.wantLevel:
			t.Errorf("%s: level = %q, want %q", c.name, level, c.wantLevel)
		case (note != "") != c.wantNoteOn:
			t.Errorf("%s: note = %q, want a note: %v", c.name, note, c.wantNoteOn)
		}
		if c.wantNoteOn && !strings.Contains(note, "effort high applied") {
			t.Errorf("%s: note = %q, want it to say the level was applied (#3324)", c.name, note)
		}
	}
}

// TestDelegatedSpawnEffortReachesBatch proves a delegated direct spawn's
// effort reaches its batch request (the backend's launch effort), and a
// level its model does not take starts no batch (#3317).
func TestDelegatedSpawnEffortReachesBatch(t *testing.T) {
	t.Parallel()
	runner := &recordingBatchRunner{}
	s := newDelegatedSpawner(runner, allBatchCaps)
	s.deps.EffortLevels = effortLevelsFor
	ctx := WithSessionKey(context.Background(), "test/c1")
	if _, err := s.SpawnTool().Execute(ctx, json.RawMessage(`{"name":"eff1","prompt":"p","model":"claude-haiku-5-5","effort":"high"}`)); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	if _, err := s.SpawnTool().Execute(ctx, json.RawMessage(`{"name":"eff2","prompt":"p","model":"claude-haiku-5-5","effort":"ultra"}`)); err == nil {
		t.Fatal("a level the model does not take was not refused")
	}
	if _, err := s.SpawnTool().Execute(ctx, json.RawMessage(`{"name":"eff3","prompt":"p","model":"claude-haiku-5-5"}`)); err != nil {
		t.Fatalf("spawn: %v", err)
	}
	runner.mu.Lock()
	defer runner.mu.Unlock()
	if len(runner.reqs) != 2 || runner.reqs[0].Effort != "high" || runner.reqs[1].Effort != "" {
		t.Fatalf("batches = %+v, want two: effort high, then none", runner.reqs)
	}
}

// TestBackgroundCharacterSpawnEffort proves a background character spawn's
// effort reaches its branch, its persisted record, and the branch prepared
// again after a restart (#3317).
func TestBackgroundCharacterSpawnEffort(t *testing.T) {
	t.Parallel()
	gated := newScriptedSpawnAgent(1)
	cb := &characterBranches{}
	h := newPersistHarness(gated, func(d *SpawnDeps) {
		d.CharacterBranch = cb.create
		d.PrepareCharacterBranch = cb.prepare
		d.EffortLevels = effortLevelsFor
	})
	res, err := h.spawner.SpawnTool().Execute(h.ctx, json.RawMessage(`{"name":"eff4","prompt":"p","background":true,"model":"claude-haiku-5-5","effort":"high"}`))
	if err != nil {
		t.Fatal(err)
	}
	id := spawnIDRe.FindStringSubmatch(res.Text)[1]
	<-gated.started
	cb.mu.Lock()
	efforts := append([]string(nil), cb.efforts...)
	cb.mu.Unlock()
	if len(efforts) != 1 || efforts[0] != "high" {
		t.Errorf("CharacterBranch efforts = %v, want [high]", efforts)
	}
	rec, ok := h.store.record(t, id)
	if !ok || rec.SpawnEffort != "high" {
		t.Errorf("record = %+v (ok %v), want spawn_effort high", rec, ok)
	}
	close(gated.gates[0])
	h.nextDelivery(t).done(true)

	// A restart prepares the branch at the recorded effort.
	agent := newCtxSpawnAgent()
	cb2 := &characterBranches{}
	h2 := newPersistHarness(agent, func(d *SpawnDeps) {
		d.CharacterBranch = cb2.create
		d.PrepareCharacterBranch = cb2.prepare
	})
	saved := runningRecord("spawn-eff")
	saved.Character, saved.SpawnModel, saved.SpawnEffort = true, "claude-haiku-5-5", "max"
	h2.store.put(t, saved)
	h2.spawner.RestoreSpawns()
	<-agent.ran
	cb2.mu.Lock()
	efforts = append([]string(nil), cb2.efforts...)
	cb2.mu.Unlock()
	if len(efforts) != 1 || efforts[0] != "max" {
		t.Errorf("PrepareCharacterBranch efforts = %v, want [max]", efforts)
	}
	h2.nextDelivery(t).done(true)
}

// TestAPISpawnEffortOnRequest proves an API one-shot's effort goes out on
// each of its model requests (output_config.effort), and none when unset
// (#3317).
func TestAPISpawnEffortOnRequest(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var efforts []string
	server := mockModelServer(func(req *provider.MessageRequest) *provider.MessageResponse {
		mu.Lock()
		e := ""
		if req.Output != nil {
			e = req.Output.Effort
		}
		efforts = append(efforts, e)
		mu.Unlock()
		return &provider.MessageResponse{ID: "msg", Type: "message", Role: "assistant", Content: provider.TextContent("ok"), StopReason: "end_turn"}
	})
	defer server.Close()
	tool := NewSpawner(SpawnDeps{
		Client:         newTestAnthropicClient(server.URL, "test-token"),
		AgentID:        "test",
		FallbackModel:  "claude-haiku-5-5",
		FallbackFormat: "anthropic",
		EffortLevels:   effortLevelsFor,
	}, nil).SpawnTool()
	for _, p := range []string{
		`{"name":"eff5","prompt":"p","context":"raw","effort":"medium"}`,
		`{"name":"eff6","prompt":"p","context":"raw"}`,
	} {
		if _, err := tool.Execute(context.Background(), json.RawMessage(p)); err != nil {
			t.Fatalf("%s: %v", p, err)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if len(efforts) != 2 || efforts[0] != "medium" || efforts[1] != "" {
		t.Fatalf("request efforts = %q, want [medium, \"\"]", efforts)
	}
}
