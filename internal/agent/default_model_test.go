package agent

import (
	"sync"
	"testing"

	"foci/internal/session"
)

// TestSetDefaultModel_NextResolutionFollows proves the agent side of #3439:
// after SetDefaultModel, a session with no model override (and a branch of
// it) resolves the new tuple and cache strategy, while a session with its
// own override keeps it — and a session whose override carries no legs
// takes the new default legs.
func TestSetDefaultModel_NextResolutionFollows(t *testing.T) {
	t.Parallel()
	ag := &Agent{Model: "anthropic/claude-opus-4-6", Endpoint: "anthropic", Format: "anthropic", Client: tupleClient{name: "old"}, CacheStrategy: "auto"}
	root := session.SessionKey{AgentID: "bot", Type: 'c', ID: "100"}
	own := "bot/c200"
	legless := "bot/c300"
	ag.SetSessionModel(own, "openai/gpt-5.6", "openai", "openai", tupleClient{name: "own"})
	ag.SetSessionModel(legless, "openrouter/x", "", "", nil)

	newClient := tupleClient{name: "new"}
	ag.SetDefaultModel(ModelTuple{Model: "local/qwen4", Endpoint: "local", Format: "openai", Client: newClient}, "explicit")

	want := ModelTuple{Model: "local/qwen4", Endpoint: "local", Format: "openai", Client: newClient}
	for _, sk := range []string{root.String(), root.Branch().String()} {
		if got := ag.SessionModelTuple(sk); got != want {
			t.Errorf("SessionModelTuple(%s) = %+v, want the new default %+v", sk, got, want)
		}
	}
	if got := ag.SessionModelTuple(own); got.Model != "openai/gpt-5.6" || got.Client != (tupleClient{name: "own"}) {
		t.Errorf("own override = %+v, want it kept", got)
	}
	if got := ag.SessionModelTuple(legless); got.Model != "openrouter/x" || got.Endpoint != "local" || got.Client != newClient {
		t.Errorf("legless override = %+v, want its model on the new default legs", got)
	}
	if got := ag.DefaultModel(); got != "local/qwen4" {
		t.Errorf("DefaultModel = %q, want local/qwen4", got)
	}
	if s, _ := ag.cacheSettingsFor("local/qwen4"); s != "explicit" {
		t.Errorf("cache strategy = %q, want the new default's explicit", s)
	}
	if got := ag.defaultEndpoint(); got != "local" {
		t.Errorf("rate-limit default endpoint = %q, want local", got)
	}
}

// TestSetDefaultModel_ConcurrentWithTurns runs SetDefaultModel against
// tuple reads, for the race detector: a live edit must never race a turn.
func TestSetDefaultModel_ConcurrentWithTurns(t *testing.T) {
	t.Parallel()
	ag := &Agent{Model: "a/m0", Endpoint: "a", Format: "anthropic", Client: tupleClient{name: "0"}}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			ag.SetDefaultModel(ModelTuple{Model: "a/m1", Endpoint: "a", Format: "anthropic", Client: tupleClient{name: "1"}}, "auto")
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 500; i++ {
			if got := ag.SessionModelTuple("bot/c1"); got.Model == "" {
				t.Error("empty model mid-swap")
				return
			}
			_ = ag.defaultEndpoint()
			_, _ = ag.cacheSettingsFor("a/m1")
		}
	}()
	wg.Wait()
}
