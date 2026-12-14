package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/platform"
	"foci/internal/provider"
)

// ctxSpawnAgent records each run's session key and whether its context was
// marked as a character spawn's, and answers at once.
type ctxSpawnAgent struct {
	mu        sync.Mutex
	keys      []string
	character []bool
	deadlines []time.Duration
	ran       chan struct{}
}

func newCtxSpawnAgent() *ctxSpawnAgent { return &ctxSpawnAgent{ran: make(chan struct{}, 8)} }

func (a *ctxSpawnAgent) HandleMessage(ctx context.Context, sk string, _ []string, _ []platform.Attachment) error {
	a.mu.Lock()
	a.keys = append(a.keys, sk)
	a.character = append(a.character, IsSpawnCharacter(ctx))
	if dl, ok := ctx.Deadline(); ok {
		a.deadlines = append(a.deadlines, time.Until(dl))
	}
	a.mu.Unlock()
	a.ran <- struct{}{}
	return nil
}

// characterBranches is a fake SpawnDeps.CharacterBranch/PrepareCharacterBranch.
type characterBranches struct {
	mu       sync.Mutex
	created  []string // parent|model
	prepared []string // branch|model
	efforts  []string // the effort of each create, then of each prepare (#3317)
}

func (c *characterBranches) create(_ context.Context, parent, model, effort string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.created = append(c.created, parent+"|"+model)
	c.efforts = append(c.efforts, effort)
	return parent + "/bchar", nil
}

func (c *characterBranches) prepare(bk, model, effort string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.prepared = append(c.prepared, bk+"|"+model)
	c.efforts = append(c.efforts, effort)
}

func newCharacterHarness(agent SpawnAgent) (*followupHarness, *characterBranches) {
	h := newFollowupHarness(agent)
	cb := &characterBranches{}
	h.spawner.deps.CharacterBranch = cb.create
	h.spawner.deps.PrepareCharacterBranch = cb.prepare
	return h, cb
}

// TestSpawnDefaultModeIsCharacter pins #2643 req 1: a spawn with no context
// runs as character wherever character is offered — never a clone, even
// when the agent can fork.
func TestSpawnDefaultModeIsCharacter(t *testing.T) {
	t.Parallel()
	for _, modes := range [][]string{
		apiSpawnModes,
		DelegatedSpawnModes(delegator.Spec{Caps: allBatchCaps}),
		{spawnModeCharacter},
	} {
		if got := defaultMode(modes); got != spawnModeCharacter {
			t.Errorf("defaultMode(%v) = %q, want character", modes, got)
		}
	}
}

// TestDelegatedSpawnTool_DefaultsToCharacter proves a delegated agent's spawn
// with no context runs as a direct character batch on a backend that can
// fork, with the 120s direct default: no branch; tracked only as a finished
// direct spawn (#2656), never as a background one.
func TestDelegatedSpawnTool_DefaultsToCharacter(t *testing.T) {
	t.Parallel()
	runner := &recordingBatchRunner{}
	s := newDelegatedSpawner(runner, allBatchCaps)
	tr := NewSpawnTracker()
	s.deps.Tracker = tr
	res, err := s.SpawnTool().Execute(WithSessionKey(context.Background(), "test/c1"), json.RawMessage(`{"name":"charac1","prompt":"do it"}`))
	if err != nil || res.Text != "answer for spawn_character" {
		t.Fatalf("default spawn = %q, %v; want the character batch's answer", res.Text, err)
	}
	if len(runner.reqs) != 1 || runner.reqs[0].Purpose != delegator.BatchPurposeSpawnCharacter {
		t.Fatalf("batches = %+v, want one spawn_character", runner.reqs)
	}
	if len(runner.deadlines) != 0 {
		t.Errorf("spawn has unexpected deadlines: %v", runner.deadlines)
	}
	if l := tr.List("test/c1"); len(l) != 1 || !l[0].Direct || l[0].Running || l[0].BranchKey != "" || l[0].Outcome != "completed" {
		t.Errorf("tracked = %+v, want one finished direct spawn with no branch", l)
	}
}

// TestSpawnContextCharacterDefault proves an API agent's spawn with no
// context runs the character one-shot, not a clone: no branch is made and
// the agent is never handed a branch turn.
func TestSpawnContextCharacterDefault(t *testing.T) {
	t.Parallel()
	mockAgent := &mockSpawnAgent{response: "Done."}
	mockSessions := &mockSessionBrancher{}
	// The one-shot makes its model call (#2977: an unset budget is the
	// default, no longer zero loops), so it needs a model to answer.
	server := mockModelServer(func(*provider.MessageRequest) *provider.MessageResponse {
		return &provider.MessageResponse{
			ID: "msg_test", Type: "message", Role: "assistant",
			Content: provider.TextContent("Done."), StopReason: "end_turn",
		}
	})
	defer server.Close()
	tool := NewSpawner(SpawnDeps{
		Client:         newTestAnthropicClient(server.URL, "test-token"),
		Sessions:       mockSessions,
		AgentID:        "test",
		FallbackModel:  "anthropic/claude-haiku-4-5",
		FallbackFormat: "anthropic",
		MaxInherit:     3,
	}, func() SpawnAgent { return mockAgent }).SpawnTool()
	if _, err := tool.Execute(WithSessionKey(context.Background(), "test/imain"), json.RawMessage(`{"name":"charac2","prompt":"Do something"}`)); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if mockSessions.parentKey != "" {
		t.Error("a spawn with no context forked a branch (clone); want character")
	}
}

// TestBackgroundCharacterSpawn pins #2643 req 2: a character spawn with
// background=true runs on a fresh character branch (CharacterBranch, with the
// caller's model), marked as a character spawn, without a run deadline; its result arrives as [SPAWN RESULT]; spawn_status shows it and
// spawn_send resumes it on the same branch, still as a character spawn.
func TestBackgroundCharacterSpawn(t *testing.T) {
	t.Parallel()
	agent := newCtxSpawnAgent()
	h, cb := newCharacterHarness(agent)
	res, err := h.spawner.SpawnTool().Execute(h.ctx, json.RawMessage(`{"name":"charac6","prompt":"fix the bug","background":true,"model":"cheap"}`))
	if err != nil {
		t.Fatalf("spawn: %v", err)
	}
	m := spawnIDRe.FindStringSubmatch(res.Text)
	if m == nil || !strings.Contains(res.Text, "Character spawn started in background") {
		t.Fatalf("spawn result = %q, want a background character spawn with its id", res.Text)
	}
	id := m[1]
	if len(cb.created) != 1 || cb.created[0] != "test/imain|cheap" {
		t.Fatalf("CharacterBranch calls = %v, want one for test/imain with model cheap", cb.created)
	}
	if msg := h.result(t); !strings.Contains(msg, "[SPAWN RESULT]") || !strings.Contains(msg, id) {
		t.Fatalf("delivered %q, want the spawn's [SPAWN RESULT]", msg)
	}
	agent.mu.Lock()
	if len(agent.keys) != 1 || agent.keys[0] != "test/imain/bchar" || !agent.character[0] {
		t.Fatalf("runs = keys %v character %v, want one character-marked run on the character branch", agent.keys, agent.character)
	}
	if len(agent.deadlines) != 0 {
		t.Errorf("spawn has unexpected deadlines: %v", agent.deadlines)
	}
	agent.mu.Unlock()

	if st := h.status(t, id); !strings.Contains(st, "completed") || !strings.Contains(st, "test/imain/bchar") {
		t.Errorf("spawn_status = %q, want the finished character spawn on its branch", st)
	}
	if out := h.send(t, id, "also add a test"); !strings.Contains(out, "resumed") {
		t.Fatalf("spawn_send to a finished character spawn = %q, want it resumed", out)
	}
	h.result(t)
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.keys) != 2 || agent.keys[1] != "test/imain/bchar" || !agent.character[1] {
		t.Fatalf("resumed run = keys %v character %v, want the same branch, still a character spawn", agent.keys, agent.character)
	}
	if len(agent.deadlines) != 0 {
		t.Errorf("spawn has unexpected deadlines: %v", agent.deadlines)
	}
}

// TestCloneNotMarkedCharacter proves a clone's run carries no character mark
// (its tools that need the user still work, as before #2643).
func TestCloneNotMarkedCharacter(t *testing.T) {
	t.Parallel()
	agent := newCtxSpawnAgent()
	h, _ := newCharacterHarness(agent)
	h.start(t, "clone it")
	h.result(t)
	agent.mu.Lock()
	defer agent.mu.Unlock()
	if len(agent.character) != 1 || agent.character[0] {
		t.Fatalf("clone run character mark = %v, want false", agent.character)
	}
}

// TestBackgroundOnlyForCharacter proves background is refused for a mode
// that returns directly, and a foreground (direct) spawn (here an API
// one-shot, whose calls carry its spawnLink) can start no spawn of any mode,
// foreground or background (#3081).
func TestBackgroundOnlyForCharacter(t *testing.T) {
	t.Parallel()
	agent := newCtxSpawnAgent()
	h, cb := newCharacterHarness(agent)
	for _, mode := range []string{"raw", "explore"} {
		params, _ := json.Marshal(map[string]any{"name": "charac7", "prompt": "p", "context": mode, "background": true})
		if _, err := h.spawner.SpawnTool().Execute(h.ctx, params); err == nil || !strings.Contains(err.Error(), "only a character spawn") {
			t.Errorf("%s with background: err = %v, want refused", mode, err)
		}
	}
	nested := withSpawnLink(h.ctx, spawnLink{s: h.spawner, parent: SessionKeyFromContext(h.ctx), id: "spawn-direct", info: RunningSpawn{ID: "spawn-direct", Direct: true, Depth: 1}})
	// Each call has its own name, so a call that was let through cannot
	// hide the next one's verdict behind a name clash.
	for _, p := range []string{
		`{"name":"charac8","prompt":"p","background":true}`,
		`{"name":"charac9","prompt":"p","context":"clone"}`,
		`{"name":"charac10","prompt":"p","context":"character"}`,
		`{"name":"charac11","prompt":"p","context":"raw"}`,
		`{"name":"charac12","prompt":"p","context":"explore"}`,
	} {
		if _, err := h.spawner.SpawnTool().Execute(nested, json.RawMessage(p)); err == nil || !strings.Contains(err.Error(), "a foreground spawn cannot start a spawn") {
			t.Errorf("%s from a direct spawn: err = %v, want refused", p, err)
		}
	}
	if len(cb.created) != 0 {
		t.Errorf("refused spawns created branches: %v", cb.created)
	}
}

// TestRestoreCharacterSpawnPreparesBranch proves a character spawn a restart
// interrupted has its branch prepared as a character branch again (its
// launch settings were in memory) before it is resumed, marked as one.
func TestRestoreCharacterSpawnPreparesBranch(t *testing.T) {
	t.Parallel()
	agent := newCtxSpawnAgent()
	cb := &characterBranches{}
	h := newPersistHarness(agent, func(d *SpawnDeps) {
		d.CharacterBranch = cb.create
		d.PrepareCharacterBranch = cb.prepare
	})
	rec := runningRecord("spawn-cc")
	rec.Character, rec.SpawnModel = true, "zai/glm-4.6"
	h.store.put(t, rec)
	h.spawner.RestoreSpawns()
	<-agent.ran
	cb.mu.Lock()
	prepared := append([]string(nil), cb.prepared...)
	cb.mu.Unlock()
	if len(prepared) != 1 || prepared[0] != rec.BranchKey+"|zai/glm-4.6" {
		t.Fatalf("PrepareCharacterBranch calls = %v, want the branch with its model", prepared)
	}
	agent.mu.Lock()
	if !agent.character[0] {
		t.Error("the resumed character spawn's run was not marked as a character spawn")
	}
	agent.mu.Unlock()
	h.nextDelivery(t).done(true)
}

// TestCharacterSpawnRecordPersistsMode proves a background character spawn's
// record carries its mode and model, so a restart can prepare it again.
func TestCharacterSpawnRecordPersistsMode(t *testing.T) {
	t.Parallel()
	gated := newScriptedSpawnAgent(1)
	cb := &characterBranches{}
	h := newPersistHarness(gated, func(d *SpawnDeps) {
		d.CharacterBranch = cb.create
		d.PrepareCharacterBranch = cb.prepare
	})
	res, err := h.spawner.SpawnTool().Execute(h.ctx, json.RawMessage(`{"name":"charac9","prompt":"p","background":true,"model":"m1"}`))
	if err != nil {
		t.Fatal(err)
	}
	id := spawnIDRe.FindStringSubmatch(res.Text)[1]
	<-gated.started
	rec, ok := h.store.record(t, id)
	if !ok || !rec.Character || rec.SpawnModel != "m1" || rec.BranchKey != "test/imain/bchar" {
		t.Fatalf("record = %+v (ok %v), want a character spawn with model m1", rec, ok)
	}
	close(gated.gates[0])
	h.nextDelivery(t).done(true)
}

// TestCharacterSpawnRefusesUserTools proves a tool that would need the user
// refuses inside a character spawn (API: the context mark; delegated: the
// parent-access exec bridge leaves ask and close_session out).
func TestCharacterSpawnRefusesUserTools(t *testing.T) {
	t.Parallel()
	ctx := WithSpawnCharacter(WithSessionKey(context.Background(), "test/imain/bchar"))
	askTool, _ := NewAskTool(nil, nil, nil, nil, nil, "test")
	for _, tool := range []*Tool{askTool, NewCloseSessionTool(nil, nil)} {
		_, err := tool.Execute(ctx, json.RawMessage(`{"questions":[{"question":"q?","options":[{"label":"a"},{"label":"b"}]}]}`))
		if err == nil || !strings.Contains(err.Error(), "refused in a character spawn") {
			t.Errorf("%s in a character spawn: err = %v, want refused", tool.Name, err)
		}
	}
	reg := NewRegistry()
	for _, n := range []string{"ask", "close_session", "spawn", "read"} {
		reg.Register(&Tool{Name: n})
	}
	sub := RegistryForAccess(reg, delegator.BatchAccessParent, false)
	for _, n := range []string{"ask", "close_session", "spawn"} {
		if sub.Get(n) != nil {
			t.Errorf("parent-access bridge at the spawn depth limit keeps %s", n)
		}
	}
	if sub.Get("read") == nil {
		t.Error("parent-access bridge dropped read")
	}
	// Below the limit it may spawn (#3061); ask and close_session stay out.
	sub = RegistryForAccess(reg, delegator.BatchAccessParent, true)
	if sub.Get("spawn") == nil || sub.Get("ask") != nil || sub.Get("close_session") != nil {
		t.Errorf("parent-access bridge below the limit: spawn=%v ask=%v close_session=%v, want spawn only", sub.Get("spawn") != nil, sub.Get("ask") != nil, sub.Get("close_session") != nil)
	}
	if spawnCharacterBlacklist["ask"] != true {
		t.Error("the API character one-shot keeps ask")
	}
}

// TestSpawnToolTextIsApproved pins #2643 req 5: the tool and parameter text
// say what Dick approved, on API and delegated agents alike.
func TestSpawnToolTextIsApproved(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		name  string
		modes []string
		deleg bool
	}{
		{"api", apiSpawnModes, false},
		{"delegated", DelegatedSpawnModes(delegator.Spec{Caps: allBatchCaps}), true},
	} {
		desc := spawnToolDescription(c.modes)
		for _, want := range []string{
			"Spawn a sub-call to a model. Modes: raw, character, clone, explore.",
			"Default to 'character' for any task you hand off, including long multi-step work such as a bugfix or feature.",
			"It gets your system prompt, tools and permission rules, but not this conversation, so write the prompt to carry everything the task needs: the ticket id, file paths, what done means.",
			"Use 'clone' only when the task needs so much of this conversation that you could not reasonably write it into a prompt. A clone copies the whole conversation, which costs far more.",
			"Use 'raw' for a question that needs no context of yours, and 'explore' for read-only research.",
			// #2662/#2656: new text, listed for Dick's approval.
			"With agent=<id>, the spawn runs as another agent, in character mode. spawn_status lists your spawns while they run, and spawn_stop stops one.",
			// #3081: Dick's Q3 ruling (2026-11-13 17:53), in STE.
			"A foreground spawn (not in the background) blocks you until it returns: you cannot talk to the user meanwhile.",
			"Keep a session the user talks to interactive: use a foreground spawn only for a short task or a special case, or when you are yourself in the background.",
			"A foreground spawn cannot start a spawn of its own, so give a task that needs one to a background spawn.",
		} {
			if !strings.Contains(desc, want) {
				t.Errorf("%s description lacks %q:\n%s", c.name, want, desc)
			}
		}
		var schema struct {
			Properties map[string]struct {
				Description string `json:"description"`
			} `json:"properties"`
		}
		if err := json.Unmarshal(spawnParams(c.modes, c.deleg), &schema); err != nil {
			t.Fatal(err)
		}
		ctxDoc := schema.Properties["context"].Description
		for _, want := range []string{
			"- 'character' (default): your prompt plus your full system prompt, with your own tools and permission rules. It cannot use ask. Runs in the background with background=true; otherwise it returns its result directly.",
			"- 'clone': a fork of this session that starts from a copy of your conversation. Always runs in the background. The result arrives as [SPAWN RESULT]; steer it with spawn_send and check on it with spawn_status. Use it only when the context can't be written down.",
			"- 'raw': just your prompt, with no other context or prompt provided.",
			"- 'explore': read-only. Reads and searches files and the web, and queries them with read-only commands (jq, sqlite3 -readonly -safe, find, …), and changes nothing. Returns directly.",
		} {
			if !strings.Contains(ctxDoc, want) {
				t.Errorf("%s context doc lacks %q:\n%s", c.name, want, ctxDoc)
			}
		}
		if _, ok := schema.Properties["timeout"]; ok {
			t.Errorf("%s still advertises a spawn timeout", c.name)
		}
		if _, ok := schema.Properties["background"]; !ok {
			t.Errorf("%s schema has no background parameter", c.name)
		}
		if got := schema.Properties["agent"].Description; got != spawnAgentDoc || !strings.Contains(got, "Naming an agent implies character mode: leave context unset.") {
			t.Errorf("%s agent doc = %q", c.name, got)
		}
		if got := schema.Properties["use_reserve"].Description; got != spawnUseReserveDoc || !strings.Contains(got, "(default 10%)") {
			t.Errorf("%s use_reserve doc = %q", c.name, got)
		}
	}
	// #2662 round 3 (Dick 2026-10-30 12:18): send_to_spawner, listed for
	// Dick's approval.
	stsp := (&Spawner{}).SendToSpawnerTool()
	if want := "Send a message to the session that spawned you, while you run. Only inside a spawn. " +
		"If you run in the background, it reaches your spawner now, and your spawner can answer with spawn_send. " +
		"If your spawner is waiting for your result, it cannot read anything until you finish: the message is kept and heads your result. " +
		"Your final answer still goes back as your result."; stsp.Description != want {
		t.Errorf("send_to_spawner description = %q, want %q", stsp.Description, want)
	}
	var stspSchema struct {
		Properties map[string]struct {
			Description string `json:"description"`
		} `json:"properties"`
	}
	if err := json.Unmarshal(stsp.Parameters, &stspSchema); err != nil {
		t.Fatal(err)
	}
	if got := stspSchema.Properties["message"].Description; got != "What to tell your spawner." {
		t.Errorf("send_to_spawner message doc = %q", got)
	}
	// A character-only agent's text names no mode it lacks.
	only := spawnToolDescription([]string{spawnModeCharacter})
	for _, absent := range []string{"'clone'", "'raw'", "'explore'"} {
		if strings.Contains(only, absent) {
			t.Errorf("character-only description mentions %s:\n%s", absent, only)
		}
	}
}

// TestBackgroundCharacterSpawnEntryNamesAskedModel is #3380's repro: on a
// delegated backend a character branch has no model of its own until its
// first turn ends, so ModelFor reads the parent's model through the root.
// The spawn's app entry named the parent's model (claude/claude-opus-5-5 for
// a --model haiku spawn, seen live) for the whole first turn. It names the
// model the caller asked for; with none asked, the session's model as before.
func TestBackgroundCharacterSpawnEntryNamesAskedModel(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, model, want string }{
		{"asked", "sonnet", "sonnet"},
		{"default", "", "parent-model"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			agent := newCtxSpawnAgent()
			h, _ := newCharacterHarness(agent)
			h.spawner.deps.Delegated = &DelegatedSpawn{}
			h.spawner.deps.ModelFor = func(string) string { return "parent-model" }
			params, _ := json.Marshal(map[string]any{"name": "model3380", "prompt": "fix it", "context": "character", "background": true, "model": tc.model})
			if _, err := h.spawner.SpawnTool().Execute(h.ctx, params); err != nil {
				t.Fatalf("spawn: %v", err)
			}
			h.result(t)
			h.obs.mu.Lock()
			defer h.obs.mu.Unlock()
			if len(h.obs.started) != 1 || h.obs.started[0].Model != tc.want {
				t.Fatalf("started = %+v, want one entry with model %q", h.obs.started, tc.want)
			}
		})
	}
}
