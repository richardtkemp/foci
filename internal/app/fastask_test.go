package app

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"foci/internal/config"
	"foci/internal/fastload"
)

// bodyJSON renders a request body field for comparison ("<absent>" when the
// body lacks it).
func bodyJSON(body map[string]any, key string) string {
	v, ok := body[key]
	if !ok {
		return "<absent>"
	}
	raw, _ := json.Marshal(v)
	return string(raw)
}

// fastAskOnce sends a through s and returns the one request body it made.
func fastAskOnce(t *testing.T, s *pinSummariser, stub interface{ requests() []map[string]any }, a FastAsk) map[string]any {
	t.Helper()
	before := len(stub.requests())
	var rep FastCallReport
	if _, err := s.ask(context.Background(), a.summaryAsk(&rep), "the message", "", ""); err != nil {
		t.Fatalf("%+v: %v", a, err)
	}
	reqs := stub.requests()
	if len(reqs) != before+1 {
		t.Fatalf("%+v: %d requests, want 1", a, len(reqs)-before)
	}
	return reqs[len(reqs)-1]
}

// TestFastAsk_JudgeCallSettingsReachTheBody (#3304): a FastAsk's reasoning
// effort, token cap and provider routing reach the OpenRouter request body;
// a FastAsk that sets none of them sends exactly the body every fast-summary
// call sent before (reasoning_effort none, no reasoning object, the
// target's own provider order with fallbacks allowed).
func TestFastAsk_JudgeCallSettingsReachTheBody(t *testing.T) {
	stub := &openRouterStub{reply: "1, 2"}
	s := testSummariser(stub.serve(t).URL, &config.AppSpecific{PinSummaryProvider: "not-for-memory"})

	cases := []struct {
		name              string
		ask               FastAsk
		maxTokens         float64
		effort, reasoning string
		provider          string
	}{
		{"unset = today's body", FastAsk{What: "judge", Memory: true, MaxTokens: 40},
			40, `"none"`, "<absent>", `{"allow_fallbacks":true,"order":["groq"]}`},
		{"luna low, any provider", FastAsk{What: "judge", Memory: true, Model: "~openai/gpt-luna-latest", MaxTokens: 2000, Reasoning: "low", Provider: "any"},
			2000, "<absent>", `{"effort":"low"}`, "<absent>"},
		{"off, pinned to groq", FastAsk{What: "judge", Memory: true, MaxTokens: 300, Reasoning: "off", Provider: "groq", NoFallbacks: true},
			300, "<absent>", `{"enabled":false}`, `{"allow_fallbacks":false,"order":["groq"]}`},
		{"provider list, fallbacks on", FastAsk{What: "judge", Memory: true, MaxTokens: 40, Provider: "groq, cerebras"},
			40, `"none"`, "<absent>", `{"allow_fallbacks":true,"order":["groq","cerebras"]}`},
	}
	for _, c := range cases {
		body := fastAskOnce(t, s, stub, c.ask)
		if body["max_tokens"] != c.maxTokens {
			t.Errorf("%s: max_tokens = %v, want %v", c.name, body["max_tokens"], c.maxTokens)
		}
		if got := bodyJSON(body, "reasoning_effort"); got != c.effort {
			t.Errorf("%s: reasoning_effort = %s, want %s", c.name, got, c.effort)
		}
		if got := bodyJSON(body, "reasoning"); got != c.reasoning {
			t.Errorf("%s: reasoning = %s, want %s", c.name, got, c.reasoning)
		}
		if got := bodyJSON(body, "provider"); got != c.provider {
			t.Errorf("%s: provider = %s, want %s", c.name, got, c.provider)
		}
	}
	if m := stub.requests()[1]["model"]; m != "~openai/gpt-luna-latest" {
		t.Errorf("model = %v, want the FastAsk's", m)
	}
}

// TestFastAsk_ReasoningOnOtherEndpoint (#3304): on an endpoint that is not
// OpenRouter the effort goes as reasoning_effort (off as none), never as
// OpenRouter's reasoning object, and no provider order is sent.
func TestFastAsk_ReasoningOnOtherEndpoint(t *testing.T) {
	stub := &openRouterStub{reply: "none"}
	srv := stub.serve(t)
	s := newPinSummariser(&config.AppSpecific{PinSummaryModel: "m", PinSummaryEndpoint: "local"},
		map[string]config.EndpointConfig{"local": {Format: "openai", URL: srv.URL + "/v1"}}, testGroups, nil)
	s.load = fastload.New()
	for effort, want := range map[string]string{"low": `"low"`, "off": `"none"`, "": `"none"`} {
		body := fastAskOnce(t, s, stub, FastAsk{What: "judge", MaxTokens: 40, Reasoning: effort, Provider: "groq", NoFallbacks: true})
		if got := bodyJSON(body, "reasoning_effort"); got != want {
			t.Errorf("effort %q: reasoning_effort = %s, want %s", effort, got, want)
		}
		if got := bodyJSON(body, "reasoning"); got != "<absent>" {
			t.Errorf("effort %q: reasoning object sent to a non-OpenRouter endpoint: %s", effort, got)
		}
		if got := bodyJSON(body, "provider"); got != "<absent>" {
			t.Errorf("effort %q: provider sent to a non-OpenRouter endpoint: %s", effort, got)
		}
	}
}

// TestFastAsk_ExplicitReasoningRefusedIsNotRetried (#3304): a call that sets
// its own effort is not resent without it when the endpoint refuses the
// field (the default call is, #3026): the error reaches the caller.
func TestFastAsk_ExplicitReasoningRefusedIsNotRetried(t *testing.T) {
	stub := &thinkingStub{reply: "1", rejectField: true}
	srv := stub.serve(t)
	s := newPinSummariser(&config.AppSpecific{PinSummaryModel: "m", PinSummaryEndpoint: "plain"},
		map[string]config.EndpointConfig{"plain": {Format: "openai", URL: srv.URL + "/v1"}}, testGroups, nil)
	s.load = fastload.New()
	var rep FastCallReport
	if _, err := s.ask(context.Background(), FastAsk{What: "judge", MaxTokens: 40, Reasoning: "low"}.summaryAsk(&rep), "msg", "", ""); err == nil {
		t.Fatal("refused explicit effort: no error")
	}
	if n := len(stub.requests()); n != 1 {
		t.Fatalf("requests = %d, want 1 (no retry without the field)", n)
	}
	if !reflect.DeepEqual(stub.requests()[0]["reasoning_effort"], "low") {
		t.Fatalf("reasoning_effort = %v", stub.requests()[0]["reasoning_effort"])
	}
}
