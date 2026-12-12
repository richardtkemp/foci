package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator"
)

// fastStub is a delegator.FastCaller that records its calls and answers
// as told.
type fastStub struct {
	calls []delegator.FastCall
	ok    bool
	text  string
	err   error
}

func (f *fastStub) call(_ context.Context, c delegator.FastCall) (string, string, bool, error) {
	f.calls = append(f.calls, c)
	if !f.ok {
		return "", "", false, nil
	}
	return f.text, "openrouter/~openai/gpt-luna-latest", true, f.err
}

// runBackgroundSummary drives foci_summary through the production delegated
// wiring (buildExecRegistry) into a real DelegatedManager with the given
// batch_model resolution and fast caller (#3440). It returns the tool's
// text (or error) and the models the backend launched batches with.
func runBackgroundSummary(t *testing.T, bm config.ResolvedBatchModel, fast *fastStub) (string, error, []string) {
	t.Helper()
	ws := t.TempDir()
	p := minimalSetupParams(t, "clutch")
	p.acfg.Workspace = ws
	p.acfg.Backend = "claude-code"
	resolved := &config.ResolvedAgentConfig{}
	p.resolved = resolved
	p.resolvedLive = config.NewLiveValue(resolved)

	be := &summaryModelBackend{}
	mgr := &agent.DelegatedManager{
		AgentID:      "clutch",
		StartOpts:    delegator.StartOptions{AgentID: "clutch", WorkDir: ws, Model: "opus"},
		NewBackend:   func() (delegator.Delegator, error) { return be, nil },
		BatchModelFn: func() config.ResolvedBatchModel { return bm },
		FastCall:     fast.call,
	}
	mgr.RunBatchTurn = func(ctx context.Context, sessionKey, _, _ string) (string, error) {
		if _, err := mgr.Get(ctx, sessionKey); err != nil {
			return "", err
		}
		return "batch summary", nil
	}
	ag := &agent.Agent{AgentID: "clutch", DelegatedManager: mgr}

	registry := buildExecRegistry(p, stubWakeFn, nil, func() *agent.Agent { return ag }, nil)
	tool := registry.Get("summary")
	if tool == nil {
		t.Fatal("delegated registry has no summary tool")
	}
	file := filepath.Join(ws, "notes.txt")
	if err := os.WriteFile(file, []byte("some content worth summarising\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	params, _ := json.Marshal(map[string]string{"file": file, "prompt": "what is this?"})
	res, err := tool.Execute(context.Background(), params)
	if err != nil {
		return "", err, be.models()
	}
	return res.Text, nil, be.models()
}

// TestBackgroundJob_UnsetBatchModelGoesToFastModel proves an unset
// batch_model sends foci_summary to the fast model (#3440): the fast caller
// answers with the file and prompt, and no batch is launched on the backend
// (a Claude Code agent's batch would have run on haiku).
func TestBackgroundJob_UnsetBatchModelGoesToFastModel(t *testing.T) {
	t.Parallel()
	fast := &fastStub{ok: true, text: "fast summary"}
	text, err, models := runBackgroundSummary(t, config.ResolvedBatchModel{Fallback: "haiku"}, fast)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if text != "fast summary" || len(models) != 0 {
		t.Fatalf("got text %q and batches %q, want the fast model's answer and no batch", text, models)
	}
	if len(fast.calls) != 1 {
		t.Fatalf("fast calls = %d, want 1", len(fast.calls))
	}
	c := fast.calls[0]
	if !strings.Contains(c.User, "some content worth summarising") || !strings.Contains(c.User, "what is this?") || c.System == "" || c.AgentID != "clutch" {
		t.Errorf("fast call = %+v, want the file, the prompt, the system prompt and the agent", c)
	}
}

// TestBackgroundJob_ExplicitBatchModelWins proves a set batch_model keeps
// today's batch on the agent's backend with that model, and the fast model
// is not asked.
func TestBackgroundJob_ExplicitBatchModelWins(t *testing.T) {
	t.Parallel()
	fast := &fastStub{ok: true, text: "fast summary"}
	text, err, models := runBackgroundSummary(t, config.ResolvedBatchModel{Model: "sonnet", Set: true, Fallback: "haiku"}, fast)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if text != "batch summary" || len(models) != 1 || models[0] != "sonnet" || len(fast.calls) != 0 {
		t.Fatalf("got text %q, batches %q, fast calls %d; want a sonnet batch and no fast call", text, models, len(fast.calls))
	}
}

// TestBackgroundJob_ExplicitEmptyIsAgentModel proves batch_model = "" still
// means the agent's own model (a batch on opus here), not the fast model.
func TestBackgroundJob_ExplicitEmptyIsAgentModel(t *testing.T) {
	t.Parallel()
	fast := &fastStub{ok: true, text: "fast summary"}
	_, err, models := runBackgroundSummary(t, config.ResolvedBatchModel{Set: true, Fallback: "haiku"}, fast)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if len(models) != 1 || models[0] != "opus" || len(fast.calls) != 0 {
		t.Fatalf("batches %q, fast calls %d; want one batch on the agent's opus and no fast call", models, len(fast.calls))
	}
}

// TestBackgroundJob_NoFastModelFallsBack proves a host with no fast model
// (the caller reports ok false) keeps the old default: a batch on haiku.
func TestBackgroundJob_NoFastModelFallsBack(t *testing.T) {
	t.Parallel()
	fast := &fastStub{ok: false}
	text, err, models := runBackgroundSummary(t, config.ResolvedBatchModel{Fallback: "haiku"}, fast)
	if err != nil {
		t.Fatalf("summary: %v", err)
	}
	if text != "batch summary" || len(models) != 1 || models[0] != "haiku" || len(fast.calls) != 1 {
		t.Fatalf("got text %q, batches %q, fast calls %d; want the fast model asked, then a haiku batch", text, models, len(fast.calls))
	}
}

// TestBackgroundJob_FastErrorSurfaces proves a failed fast call is reported
// as the tool's error, not hidden behind a second, batch attempt.
func TestBackgroundJob_FastErrorSurfaces(t *testing.T) {
	t.Parallel()
	fast := &fastStub{ok: true, err: errors.New("provider down")}
	_, err, models := runBackgroundSummary(t, config.ResolvedBatchModel{Fallback: "haiku"}, fast)
	if err == nil || !strings.Contains(err.Error(), "provider down") || len(models) != 0 {
		t.Fatalf("err %v, batches %q; want the fast call's error and no batch", err, models)
	}
}

// TestBatchModelFor proves which batch_model key applies to an agent of
// each backend (#3440): the agent's own key wins, else its family's global
// key ([cc_backend] for Claude Code, [opencode_backend] for opencode, none
// for codex); unset falls to the backend's FallbackBatchModel (haiku on
// Claude Code, the agent's own model elsewhere).
func TestBatchModelFor(t *testing.T) {
	t.Parallel()
	cc, ok := delegator.SpecFor("claude-code")
	if !ok {
		t.Fatal("no claude-code spec")
	}
	oc, ok := delegator.SpecFor("opencode")
	if !ok {
		t.Fatal("no opencode spec")
	}
	cx, ok := delegator.SpecFor("codex")
	if !ok {
		t.Fatal("no codex spec")
	}
	ccKey := config.BatchModelKey{Model: "sonnet", Set: true}
	ocKey := config.BatchModelKey{Model: "zai/glm-4.6", Set: true}
	globals := config.ResolvedBatchModels{CCBackend: ccKey, OpencodeBackend: ocKey}
	cases := []struct {
		name string
		keys config.ResolvedBatchModels
		spec delegator.Spec
		want config.ResolvedBatchModel
	}{
		{"cc unset", config.ResolvedBatchModels{}, cc, config.ResolvedBatchModel{Fallback: "haiku"}},
		{"cc global", globals, cc, config.ResolvedBatchModel{Model: "sonnet", Set: true, Fallback: "haiku"}},
		{"cc agent wins", config.ResolvedBatchModels{Agent: config.BatchModelKey{Set: true}, CCBackend: ccKey}, cc, config.ResolvedBatchModel{Set: true, Fallback: "haiku"}},
		{"opencode unset", config.ResolvedBatchModels{CCBackend: ccKey}, oc, config.ResolvedBatchModel{}},
		{"opencode global", globals, oc, config.ResolvedBatchModel{Model: "zai/glm-4.6", Set: true}},
		{"codex ignores globals", globals, cx, config.ResolvedBatchModel{}},
		{"codex agent", config.ResolvedBatchModels{Agent: config.BatchModelKey{Model: "gpt-5-mini", Set: true}}, cx, config.ResolvedBatchModel{Model: "gpt-5-mini", Set: true}},
	}
	for _, c := range cases {
		if got := batchModelFor(c.keys, c.spec); got != c.want {
			t.Errorf("%s: batchModelFor = %+v, want %+v", c.name, got, c.want)
		}
	}
}
