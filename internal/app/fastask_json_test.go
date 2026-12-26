package app

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"foci/internal/config"
)

// labelReply is a stub model's answer to the request raw: a label call
// (labelJSONName) gets reply as {"text": reply}, any other call reply itself.
func labelReply(raw []byte, reply string) string {
	if !strings.Contains(string(raw), `"name":"`+labelJSONName+`"`) {
		return reply
	}
	b, _ := json.Marshal(map[string]string{"text": reply})
	return string(b)
}

// bothEndpoints builds a summariser on OpenRouter and one on a local endpoint.
var bothEndpoints = map[string]func(url string) *pinSummariser{
	"openrouter": func(url string) *pinSummariser { return testSummariser(url, &config.AppSpecific{}) },
	"local":      thinkingSummariser,
}

func wantFormat(t *testing.T, name, schema string) map[string]any {
	t.Helper()
	var sch any
	if err := json.Unmarshal([]byte(schema), &sch); err != nil {
		t.Fatal(err)
	}
	return map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": name, "strict": true, "schema": sch}}
}

// TestFastAsk_Schema (#3459, #3551): a call with a schema sends it as
// response_format on every endpoint, prompts and answer untouched; one
// without a schema sends none.
func TestFastAsk_Schema(t *testing.T) {
	const schema = `{"type":"object","properties":{"notes":{"type":"array"}}}`
	for name, build := range bothEndpoints {
		for _, sch := range []string{schema, ""} {
			stub := &openRouterStub{reply: `{"notes": [2]}`}
			a := FastAsk{What: "judge", System: "sys", User: "user", MaxTokens: 40, Schema: sch}
			answer, err := build(stub.serve(t).URL).ask(context.Background(), a.summaryAsk(nil), a.User, "", "")
			if err != nil || answer != `{"notes": [2]}` {
				t.Fatalf("%s: answer = %q, err = %v", name, answer, err)
			}
			reqs := stub.requests()
			if len(reqs) != 1 {
				t.Fatalf("%s: %d requests, want 1", name, len(reqs))
			}
			var want any
			if sch != "" {
				want = wantFormat(t, "answer", sch)
			}
			if got := reqs[0]["response_format"]; !reflect.DeepEqual(got, want) {
				t.Errorf("%s: response_format = %v, want %v", name, got, want)
			}
			wantMsgs := []any{map[string]any{"role": "system", "content": "sys"}, map[string]any{"role": "user", "content": "user"}}
			if !reflect.DeepEqual(reqs[0]["messages"], wantMsgs) {
				t.Errorf("%s: messages = %v, want %v", name, reqs[0]["messages"], wantMsgs)
			}
		}
	}
}

// TestLabelAsk_JSON (#3551): a label call asks for {"text": "..."} on its
// first and only request, on every endpoint, and uses the text alone. An
// answer that is not that object is not used, and not asked for again.
func TestLabelAsk_JSON(t *testing.T) {
	cases := []struct {
		name, reply, want string
	}{
		{"label", `{"text": "write review brief for branch"}`, "write review brief for branch"},
		{"cleaned as before", "{\n  \"text\": \"\\\"Check the logs.\\\"\"\n}", "Check the logs"},
		{"after a think block", `The user wants {"text": "x"}</think>{"text": "check the logs"}`, "check the logs"},
		{"prose", "The command is writing a brief. write review brief", ""},
		{"prose around it", `Here it is: {"text": "check the logs"}`, ""},
		{"cut off", `{"text": "check the`, ""},
		{"no text", `{}`, ""},
		{"empty text", `{"text": ""}`, ""},
		{"too long", `{"text": "one two three four five six seven eight nine ten"}`, ""},
	}
	for name, build := range bothEndpoints {
		for _, c := range cases {
			t.Run(name+"/"+c.name, func(t *testing.T) {
				stub := &openRouterStub{reply: c.reply, asWritten: true}
				got, err := build(stub.serve(t).URL).ask(context.Background(), commandSummaryAsk, "ls", "", "")
				if got != c.want || (err != nil) != (c.want == "") {
					t.Errorf("label = %q, err = %v; want %q", got, err, c.want)
				}
				reqs := stub.requests()
				if len(reqs) != 1 {
					t.Fatalf("%d requests, want 1", len(reqs))
				}
				if f := reqs[0]["response_format"]; !reflect.DeepEqual(f, wantFormat(t, labelJSONName, labelJSONSchema)) {
					t.Errorf("response_format = %v", f)
				}
				sys, _ := reqs[0]["messages"].([]any)[0].(map[string]any)["content"].(string)
				if sys != commandSummaryPrompt+labelJSONSentence {
					t.Errorf("system prompt = %q", sys)
				}
			})
		}
	}
}
