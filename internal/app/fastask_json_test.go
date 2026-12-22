package app

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	"foci/internal/config"
	"foci/internal/fastload"
)

// TestFastAsk_JSONFormByEndpoint (#3459): a call with a JSON form goes to a
// local endpoint in that form, its schema as response_format, and to
// OpenRouter (built in, or an [endpoints] entry on its URL) in its text form
// with no response_format. The report says which form was sent.
func TestFastAsk_JSONFormByEndpoint(t *testing.T) {
	const schema = `{"type":"object","properties":{"notes":{"type":"array"}}}`
	both := FastAsk{What: "judge", System: "text sys", User: "text user", MaxTokens: 40,
		JSON: FastAskJSON{System: "json sys", User: "json user", Schema: schema}}
	textOnly := both
	textOnly.JSON = FastAskJSON{}

	send := func(t *testing.T, a FastAsk, summariser func(url string) *pinSummariser) (map[string]any, FastCallReport) {
		t.Helper()
		stub := &openRouterStub{reply: `{"notes": [2]}`}
		s := summariser(stub.serve(t).URL)
		var rep FastCallReport
		answer, err := s.ask(context.Background(), a.summaryAsk(&rep), a.User, "", "")
		if err != nil || answer != `{"notes": [2]}` {
			t.Fatalf("answer = %q, err = %v", answer, err)
		}
		reqs := stub.requests()
		if len(reqs) != 1 {
			t.Fatalf("%d requests, want 1", len(reqs))
		}
		return reqs[0], rep
	}
	openRouter := func(url string) *pinSummariser { return testSummariser(url, &config.AppSpecific{}) }

	cases := []struct {
		name       string
		ask        FastAsk
		summariser func(url string) *pinSummariser
		json       bool
	}{
		{"local", both, thinkingSummariser, true},
		{"local, no JSON form", textOnly, thinkingSummariser, false},
		{"openrouter", both, openRouter, false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			req, rep := send(t, c.ask, c.summariser)
			form := "text"
			var wantFormat any
			if c.json {
				form = "json"
				var sch any
				if err := json.Unmarshal([]byte(schema), &sch); err != nil {
					t.Fatal(err)
				}
				wantFormat = map[string]any{"type": "json_schema",
					"json_schema": map[string]any{"name": "answer", "strict": true, "schema": sch}}
			}
			wantMsgs := []any{
				map[string]any{"role": "system", "content": form + " sys"},
				map[string]any{"role": "user", "content": form + " user"},
			}
			if !reflect.DeepEqual(req["messages"], wantMsgs) {
				t.Errorf("messages = %v, want %v", req["messages"], wantMsgs)
			}
			if got := req["response_format"]; !reflect.DeepEqual(got, wantFormat) {
				t.Errorf("response_format = %v, want %v", got, wantFormat)
			}
			if rep.JSON != c.json {
				t.Errorf("report JSON = %v, want %v", rep.JSON, c.json)
			}
		})
	}

	// An [endpoints] entry on OpenRouter's URL is OpenRouter too, whatever
	// its name: the form follows summaryTarget.openRouter.
	tgt := resolveSummaryTarget("m", "or2", nil, map[string]config.EndpointConfig{"or2": {Format: "openai", URL: "https://openrouter.ai/api/v1"}})
	t.Run("openrouter by URL", func(t *testing.T) {
		req, rep := send(t, both, func(url string) *pinSummariser {
			s := thinkingSummariser(url)
			tgt.url = url
			s.load = fastload.New()
			s.targets[useShared] = tgt
			return s
		})
		if req["response_format"] != nil || rep.JSON {
			t.Errorf("response_format = %v, report JSON = %v; want the text form", req["response_format"], rep.JSON)
		}
	})
}
