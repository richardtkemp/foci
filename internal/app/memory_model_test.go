package app

import (
	"context"
	"testing"

	"foci/internal/config"
	"foci/internal/epdispatch"
	"foci/internal/fastload"
)

// TestMemoryTarget (#3452): JIT memory's calls go to their own model, else
// the fast group's, on its endpoint, and no pin_summary_* key moves them or
// turns them off; ready (cheap_judge_first = auto) is whether the call can be
// made. The two live configs keep the model and endpoint they had.
func TestMemoryTarget(t *testing.T) {
	endpoints := map[string]config.EndpointConfig{
		"local":  {Format: "openai", URL: "http://localhost:11434/v1"},
		"claude": {Format: "anthropic", URL: "http://localhost:1/v1"},
		"keyed":  {Format: "openai", URL: "http://localhost:2/v1", APIKey: "keyed.api_key"},
	}
	models := map[string]config.ModelConfig{
		"qwen4_ablit_2bit": {Model: "ollama/qwen4-abl-iq2xs:mtp", Endpoint: "local"},
		"lost":             {Model: "ollama/x", Endpoint: "gone"},
		"wrong_format":     {Model: "anthropic/x", Endpoint: "claude"},
		"no_key":           {Model: "vendor/x", Endpoint: "keyed"},
	}
	const luna, lunaGroup = "~openai/gpt-luna-latest", "openrouter/~openai/gpt-luna-latest"
	const qwen, qwenKey = "qwen4-abl-iq2xs:mtp", "qwen4_ablit_2bit"
	off := &config.AppSpecific{PinSummaryModel: "off"}
	other := &config.AppSpecific{PinSummaryModel: "vendor/other", PinSummaryEndpoint: "openrouter", PinSummaryProvider: "groq"}
	badPin := &config.AppSpecific{PinSummaryModel: "vendor/other", PinSummaryEndpoint: "gone"}

	cases := []struct {
		name            string
		app             *config.AppSpecific
		fast, model     string
		wantID, wantEnd string
		ready           bool
	}{
		{"NUC, query writer", nil, lunaGroup, "", luna, "openrouter", true},
		{"NUC, judge_model", nil, lunaGroup, luna, luna, "openrouter", true},
		{"Mac, pin_summary_model redundant", &config.AppSpecific{PinSummaryModel: qwen, PinSummaryEndpoint: "local"}, qwenKey, "", qwen, "local", true},
		{"Mac, that line deleted", nil, qwenKey, "", qwen, "local", true},
		{"pin_summary_model off", off, qwenKey, "", qwen, "local", true},
		{"pin_summary_model off, judge_model set", off, qwenKey, "judge-x", "judge-x", "local", true},
		{"pin_summary_model another model", other, qwenKey, "", qwen, "local", true},
		{"pin_summary_endpoint unknown", badPin, qwenKey, "judge-x", "judge-x", "local", true},
		{"judge_model a [models] key brings its endpoint", nil, lunaGroup, qwenKey, qwen, "local", true},
		{"no group, pin_summary_model set", other, "", "", "", "", false},
		{"no group, judge_model resolves alone", nil, "", "vendor/judge", "vendor/judge", "openrouter", true},
		{"no group, judge_model does not resolve", nil, "", "judge-x", "", "", false},
		{"fast does not resolve, judge_model not sent elsewhere", nil, "typo", "vendor/judge", "", "", false},
		{"unknown endpoint", nil, "lost", "", "x", "gone", false},
		{"wrong format", nil, "wrong_format", "", "x", "claude", false},
		{"key not set", nil, "no_key", "", "x", "keyed", false},
		{"judge_model off", nil, qwenKey, "off", "off", "", false},
	}
	h := newTestHub()
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h.pinSum = newPinSummariser(c.app, endpoints, summaryGroups{fast: c.fast, models: models},
				func(name string) (string, bool) {
					if name == pinSummarySecret {
						return "sk", true
					}
					return "", false
				})
			tgt := h.pinSum.memoryTarget(c.model)
			if c.ready && (tgt.model != c.wantID || tgt.endpoint != c.wantEnd || len(tgt.providers) != 0) {
				t.Errorf("target = %q on %q (providers %v), want %q on %q", tgt.model, tgt.endpoint, tgt.providers, c.wantID, c.wantEnd)
			}
			if got := MemoryModelReady(c.model); got != c.ready {
				t.Errorf("ready = %v, want %v (problem %q)", got, c.ready, tgt.problem)
			}
		})
	}
	if a := (FastAsk{Memory: true}).summaryAsk(nil); a.dispatchTier() != epdispatch.High {
		t.Error("a memory call is not dispatched High, as before #3452")
	}
	h.pinSum = nil
	if MemoryModelReady("") {
		t.Error("ready with no app provider")
	}
}

// TestMemoryAsk_IgnoresPinSummary (#3452): a memory call and a pin label made
// side by side go to their own endpoints, and the memory call's form (JSON on
// a local endpoint, #3459) follows the endpoint it goes to, not the pin
// label's.
func TestMemoryAsk_IgnoresPinSummary(t *testing.T) {
	local, or := &openRouterStub{reply: "1"}, &openRouterStub{reply: "1"}
	endpoints := map[string]config.EndpointConfig{"local": {Format: "openai", URL: local.serve(t).URL + "/v1"}}
	orURL := or.serve(t).URL
	ask := FastAsk{What: "jit memory judge", Memory: true, System: "s", MaxTokens: 40,
		JSON: FastAskJSON{System: "json s", User: "json u", Schema: `{"type":"object"}`}}
	build := func(app *config.AppSpecific, groups summaryGroups) *pinSummariser {
		s := newPinSummariser(app, endpoints, groups, func(string) (string, bool) { return "sk", true })
		s.openRouterURL = orURL
		s.load = fastload.New()
		return s
	}

	s := build(&config.AppSpecific{PinSummaryModel: "vendor/pin", PinSummaryEndpoint: "openrouter"}, localGroups())
	if body := fastAskOnce(t, s, local, ask); body["model"] != "qwen3.6:35b-a3b" || body["response_format"] == nil {
		t.Errorf("memory on a local fast model: model %v, response_format %v; want the fast model in the JSON form", body["model"], body["response_format"])
	}
	if body := fastAskOnce(t, s, or, FastAsk{What: "foci_summary", MaxTokens: 40}); body["model"] != "vendor/pin" {
		t.Errorf("another fast call's model = %v, want pin_summary_model", body["model"])
	}

	s = build(&config.AppSpecific{PinSummaryModel: "pin", PinSummaryEndpoint: "local", PinSummaryProvider: "cerebras"}, testGroups)
	body := fastAskOnce(t, s, or, ask)
	if body["model"] != testFastModel || body["response_format"] != nil {
		t.Errorf("memory on an OpenRouter fast model: model %v, response_format %v; want the fast model in the text form", body["model"], body["response_format"])
	}
	if got := bodyJSON(body, "provider"); got != `{"allow_fallbacks":true,"order":["groq"]}` {
		t.Errorf("provider = %s, want the [models] entry's order", got)
	}

	s = build(&config.AppSpecific{PinSummaryModel: "off"}, localGroups())
	if body := fastAskOnce(t, s, local, ask); body["model"] != "qwen3.6:35b-a3b" {
		t.Errorf("pin_summary_model off: memory model = %v, want the fast model", body["model"])
	}
	if got, err := s.summarise(context.Background(), "a message long enough to be summarised by the model", "", ""); got != "" || err != nil {
		t.Errorf("pin label with pin_summary_model off = %q, %v; want none", got, err)
	}
}

// TestMemoryModel_AppliesLive (#3452): an edit to [groups], [models] or
// [endpoints], applied by ConfigurePinSummary, moves the memory calls and
// their readiness.
func TestMemoryModel_AppliesLive(t *testing.T) {
	h := newTestHub()
	h.pinSum = newPinSummariser(nil, nil, summaryGroups{}, nil)
	setActiveHub(h)
	t.Cleanup(func() { setActiveHub(nil) })
	if MemoryModelReady("") {
		t.Fatal("ready with no model anywhere")
	}

	apply := func(fast, modelID string, eps map[string]config.EndpointConfig) {
		ConfigurePinSummary(&config.Config{
			Groups:    config.GroupsConfig{Groups: map[string]string{"fast": fast}},
			Models:    map[string]config.ModelConfig{"m": {Model: "ollama/" + modelID, Endpoint: "local"}},
			Endpoints: eps,
		})
	}
	local := map[string]config.EndpointConfig{"local": {Format: "openai", URL: "http://localhost:1/v1"}}
	apply("m", "one", nil)
	if MemoryModelReady("") {
		t.Error("ready on an endpoint that is not configured")
	}
	apply("m", "one", local)
	if !MemoryModelReady("") || h.pinSum.memoryTarget("").model != "one" {
		t.Errorf("after the [endpoints] edit: ready %v, model %q", MemoryModelReady(""), h.pinSum.memoryTarget("").model)
	}
	apply("m", "two", local)
	if got := h.pinSum.memoryTarget("").model; got != "two" {
		t.Errorf("after the [models] edit: model %q, want two", got)
	}
	apply("", "two", local)
	if MemoryModelReady("") {
		t.Error("ready after the fast group was removed")
	}
}
