package app

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/config"
	"foci/internal/fastload"
	"foci/internal/provider"
)

// #3437: no fast-summary model, endpoint or provider is hard-coded. An unset
// pin_summary_* resolves through the model groups, from the fast group
// (the powerful group's model when fast is unset).

// localGroups is a fast group naming a [models] entry on a local endpoint.
func localGroups() summaryGroups {
	return summaryGroups{fast: "local_fast", models: map[string]config.ModelConfig{
		"local_fast": {Model: "ollama/qwen3.6:35b-a3b", Endpoint: "local"},
	}}
}

// TestFastSummary_UnsetUsesFastGroupModelAndEndpoint: with no pin_summary_*
// set, the pin label goes to the fast group's model on that model's
// endpoint, with no provider preference (the entry sets none), and the
// call is booked on that model and endpoint.
func TestFastSummary_UnsetUsesFastGroupModelAndEndpoint(t *testing.T) {
	local := &openRouterStub{reply: "a label"}
	localSrv := local.serve(t)
	or := &openRouterStub{reply: "wrong place"}
	orSrv := or.serve(t)
	endpoints := map[string]config.EndpointConfig{"local": {Format: "openai", URL: localSrv.URL + "/v1"}}

	s := newPinSummariser(nil, endpoints, localGroups(), func(string) (string, bool) { return "sk", true })
	s.openRouterURL = orSrv.URL
	s.load = fastload.New()

	if got, err := s.summarise(context.Background(), "please summarise this rather long message for me now", "", ""); err != nil || got != "a label" {
		t.Fatalf("summarise = %q, %v", got, err)
	}
	if n := len(or.requests()); n != 0 {
		t.Errorf("OpenRouter got %d requests, want 0 (the fast group is local)", n)
	}
	reqs := local.requests()
	if len(reqs) != 1 {
		t.Fatalf("local requests = %d, want 1", len(reqs))
	}
	if reqs[0]["model"] != "qwen3.6:35b-a3b" {
		t.Errorf("model = %v, want the fast group's model id", reqs[0]["model"])
	}
	if _, has := reqs[0]["provider"]; has {
		t.Errorf("provider preference sent: %v", reqs[0]["provider"])
	}
	tgt := s.target(useShared)
	if tgt.endpoint != "local" || tgt.model != "qwen3.6:35b-a3b" {
		t.Errorf("target = %s on %s, want qwen3.6:35b-a3b on local", tgt.model, tgt.endpoint)
	}
}

// TestFastSummary_RawGroupModelOnOpenRouter: a fast group that is a raw
// model id (the NUC's shape, "openrouter/deepseek/...") resolves as every
// model group does: the openrouter endpoint, the id after the developer.
func TestFastSummary_RawGroupModelOnOpenRouter(t *testing.T) {
	stub := &openRouterStub{reply: "x"}
	srv := stub.serve(t)
	s := newPinSummariser(nil, nil, summaryGroups{fast: "openrouter/deepseek/deepseek-v4-flash"}, func(string) (string, bool) { return "sk", true })
	s.openRouterURL = srv.URL
	s.load = fastload.New()
	if _, err := s.summarise(context.Background(), "please summarise this rather long message for me now", "", ""); err != nil {
		t.Fatal(err)
	}
	reqs := stub.requests()
	if len(reqs) != 1 || reqs[0]["model"] != "deepseek/deepseek-v4-flash" {
		t.Fatalf("requests = %v, want one for deepseek/deepseek-v4-flash", reqs)
	}
	if _, has := reqs[0]["provider"]; has {
		t.Errorf("provider preference sent with none configured: %v", reqs[0]["provider"])
	}
}

// TestFastSummary_FastUnsetFallsBackToPowerful: a config whose [groups]
// sets only powerful resolves the fast-summary target to powerful's model,
// both through Load and through summaryGroupsOf alone.
func TestFastSummary_FastUnsetFallsBackToPowerful(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foci.toml")
	body := "[groups]\npowerful = \"big\"\n\n[models.big]\nmodel = \"openrouter/vendor/big-model\"\n\n" +
		"[[agents]]\nid = \"test\"\nbackend = \"claude-code\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(path, []string{"claude-code"})
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	s := newPinSummariser(appSpecificOf(cfg), endpointsOf(cfg), summaryGroupsOf(cfg), nil)
	if tgt := s.target(useShared); tgt.model != "vendor/big-model" || tgt.endpoint != "openrouter" || tgt.problem != "" {
		t.Errorf("target = %+v, want vendor/big-model on openrouter", tgt)
	}

	// Without Load's own default: fast absent from the map.
	g := summaryGroupsOf(&config.Config{Groups: config.GroupsConfig{Groups: map[string]string{"powerful": "p"}}})
	if g.fast != "p" {
		t.Errorf("summaryGroupsOf fast = %q, want the powerful group's model", g.fast)
	}
	g = summaryGroupsOf(&config.Config{Groups: config.GroupsConfig{Groups: map[string]string{"powerful": "p", "fast": "f"}}})
	if g.fast != "f" {
		t.Errorf("summaryGroupsOf fast = %q, want the fast group's model", g.fast)
	}
}

// TestFastSummary_ExplicitKeysWin: pin_summary_model is sent as written
// and its developer picks the endpoint; pin_summary_endpoint replaces the
// group model's endpoint; pin_summary_provider replaces the [models]
// entry's provider order.
func TestFastSummary_ExplicitKeysWin(t *testing.T) {
	local := &openRouterStub{reply: "x"}
	localSrv := local.serve(t)
	or := &openRouterStub{reply: "x"}
	orSrv := or.serve(t)
	endpoints := map[string]config.EndpointConfig{"local": {Format: "openai", URL: localSrv.URL + "/v1"}}
	mk := func(app *config.AppSpecific, g summaryGroups) *pinSummariser {
		s := newPinSummariser(app, endpoints, g, func(string) (string, bool) { return "sk", true })
		s.openRouterURL = orSrv.URL
		s.load = fastload.New()
		return s
	}
	text := "please summarise this rather long message for me now"

	// Explicit model, no endpoint: sent as written, to OpenRouter (its
	// developer is not a direct endpoint), not to the local fast group.
	s := mk(&config.AppSpecific{PinSummaryModel: "meta-llama/llama-3.1-8b-instruct", PinSummaryProvider: "groq"}, localGroups())
	if _, err := s.summarise(context.Background(), text, "", ""); err != nil {
		t.Fatal(err)
	}
	reqs := or.requests()
	if len(reqs) != 1 || reqs[0]["model"] != "meta-llama/llama-3.1-8b-instruct" {
		t.Fatalf("openrouter requests = %v, want the explicit model as written", reqs)
	}
	if got := bodyJSON(reqs[0], "provider"); !strings.Contains(got, `"groq"`) {
		t.Errorf("provider = %s, want the explicit groq order", got)
	}
	if n := len(local.requests()); n != 0 {
		t.Errorf("local got %d requests, want 0", n)
	}

	// Explicit endpoint, no model: the fast group's model on that endpoint.
	g := summaryGroups{fast: "orfast", models: map[string]config.ModelConfig{
		"orfast": {Model: "openrouter/vendor/fast-model", Provider: &provider.ProviderRouting{Order: []string{"groq"}}},
	}}
	s = mk(&config.AppSpecific{PinSummaryEndpoint: "local"}, g)
	if tgt := s.target(useShared); tgt.endpoint != "local" || tgt.model != "vendor/fast-model" {
		t.Errorf("target = %s on %s, want vendor/fast-model on local", tgt.model, tgt.endpoint)
	}

	// Explicit provider replaces the entry's order; unset takes it.
	s = mk(&config.AppSpecific{PinSummaryProvider: "cerebras"}, g)
	if p := s.target(useShared).providers; len(p) != 1 || p[0] != "cerebras" {
		t.Errorf("providers = %v, want [cerebras]", p)
	}
	s = mk(nil, g)
	if p := s.target(useShared).providers; len(p) != 1 || p[0] != "groq" {
		t.Errorf("providers = %v, want the [models] entry's [groq]", p)
	}
	s = mk(&config.AppSpecific{PinSummaryProvider: "any"}, g)
	if p := s.target(useShared).providers; p != nil {
		t.Errorf("providers = %v, want none for any", p)
	}

	// A [models] key as pin_summary_model sends that entry's model id.
	both := localGroups()
	both.models["orfast"] = g.models["orfast"]
	s = mk(&config.AppSpecific{PinSummaryModel: "orfast"}, both)
	if tgt := s.target(useShared); tgt.model != "vendor/fast-model" || tgt.endpoint != "openrouter" {
		t.Errorf("named model target = %s on %s, want vendor/fast-model on openrouter", tgt.model, tgt.endpoint)
	}
}

// TestFastSummary_OffStaysOff: pin_summary_model = off turns every
// fast-summary task off even with a fast group configured.
func TestFastSummary_OffStaysOff(t *testing.T) {
	stub := &openRouterStub{reply: "x"}
	srv := stub.serve(t)
	s := newPinSummariser(&config.AppSpecific{PinSummaryModel: "off"}, nil, testGroups, func(string) (string, bool) { return "sk", true })
	s.openRouterURL = srv.URL
	for _, u := range []summaryUse{useShared, useAutoName, useSections} {
		if s.usable(u) {
			t.Errorf("use %d usable with pin_summary_model off", u)
		}
	}
	if got, err := s.summarise(context.Background(), "please summarise this rather long message for me now", "", ""); got != "" || err != nil {
		t.Errorf("off: %q, %v; want empty, nil", got, err)
	}
	if p := s.problems(); len(p) != 0 {
		t.Errorf("off reported problems %v", p)
	}
	if n := len(stub.requests()); n != 0 {
		t.Errorf("off made %d requests", n)
	}
}

// TestFastSummary_PerTaskFallbackChain: auto_name_* and chat_sections_*
// unset follow the shared (fast group) target; set, they win; the JIT
// FastAsk call follows the shared target too.
func TestFastSummary_PerTaskFallbackChain(t *testing.T) {
	local := &openRouterStub{reply: "x"}
	localSrv := local.serve(t)
	endpoints := map[string]config.EndpointConfig{"local": {Format: "openai", URL: localSrv.URL + "/v1"}}
	s := newPinSummariser(nil, endpoints, localGroups(), nil)
	s.load = fastload.New()
	for _, u := range []summaryUse{useAutoName, useSections} {
		if tgt := s.target(u); tgt.model != "qwen3.6:35b-a3b" || tgt.endpoint != "local" {
			t.Errorf("use %d target = %s on %s, want the fast group's", u, tgt.model, tgt.endpoint)
		}
	}
	body := fastAskOnce(t, s, local, FastAsk{What: "jit memory judge", MaxTokens: 40})
	if body["model"] != "qwen3.6:35b-a3b" {
		t.Errorf("FastAsk model = %v, want the fast group's", body["model"])
	}
	// A FastAsk model override (judge_model) keeps the shared endpoint.
	body = fastAskOnce(t, s, local, FastAsk{What: "jit memory judge", Model: "judge-x", MaxTokens: 40})
	if body["model"] != "judge-x" {
		t.Errorf("FastAsk override model = %v, want judge-x", body["model"])
	}

	s.configure(&config.AppSpecific{AutoNameModel: "own-name-model", ChatSectionsModel: "off"}, endpoints, localGroups())
	if tgt := s.target(useAutoName); tgt.model != "own-name-model" || tgt.endpoint != "local" {
		t.Errorf("auto name target = %s on %s, want own-name-model on the shared endpoint", tgt.model, tgt.endpoint)
	}
	if s.usable(useSections) {
		t.Error("chat_sections_model off still usable")
	}
	if tgt := s.target(useShared); tgt.model != "qwen3.6:35b-a3b" {
		t.Errorf("shared target moved to %s", tgt.model)
	}
}

// TestFastSummary_NoGroupNoModelIsAProblem: no pin_summary_model and no
// fast or powerful group gives no hard-coded fallback: the tasks are not
// usable, the startup check names why, and a call fails with the reason.
func TestFastSummary_NoGroupNoModelIsAProblem(t *testing.T) {
	stub := &openRouterStub{reply: "x"}
	srv := stub.serve(t)
	s := newPinSummariser(nil, nil, summaryGroups{}, func(string) (string, bool) { return "sk", true })
	s.openRouterURL = srv.URL
	if s.usable(useShared) || s.usable(useAutoName) {
		t.Error("usable with no model anywhere")
	}
	p := s.problems()
	if len(p) != 1 || !strings.Contains(p[0], "[groups]") {
		t.Errorf("problems = %v, want one naming [groups]", p)
	}
	var rep FastCallReport
	if _, err := s.ask(context.Background(), FastAsk{What: "judge", Model: "x/y"}.summaryAsk(&rep), "msg", "", ""); err == nil || !strings.Contains(err.Error(), "[groups]") {
		t.Errorf("ask err = %v, want the problem", err)
	}
	if n := len(stub.requests()); n != 0 {
		t.Errorf("made %d requests", n)
	}
}

// TestFastSummary_GroupEditAppliesLive: ConfigurePinSummary, called by the
// [groups] applier, moves the summaries to the new fast group's model.
func TestFastSummary_GroupEditAppliesLive(t *testing.T) {
	h := newTestHub()
	h.pinSum = newPinSummariser(nil, nil, summaryGroups{}, nil)
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })

	cfg := &config.Config{Groups: config.GroupsConfig{Groups: map[string]string{"fast": "openrouter/vendor/one"}}}
	ConfigurePinSummary(cfg)
	if m := h.pinSum.target(useShared).model; m != "vendor/one" {
		t.Fatalf("model = %q, want vendor/one", m)
	}
	cfg.Groups.Groups["fast"] = "openrouter/vendor/two"
	ConfigurePinSummary(cfg)
	if m := h.pinSum.target(useShared).model; m != "vendor/two" {
		t.Errorf("model after the group edit = %q, want vendor/two", m)
	}
}
