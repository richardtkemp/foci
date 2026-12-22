package app

import (
	"strings"
	"testing"

	"foci/internal/config"
)

// TestFastAsk_WholeInput (#3512): a call that asks for its whole input (the
// JIT judge) reaches the model uncut in both forms, its last line included;
// any other call is still cut to its first 8000 runes.
func TestFastAsk_WholeInput(t *testing.T) {
	notes := strings.Repeat("é note ", 3000) // 21000 runes
	text := notes + "\nYour answer: numbers or none."
	jsonText := notes + "\nYour answer: a JSON object, which is a longer closing line."
	judge := FastAsk{What: "jit memory judge", Memory: true, User: text, MaxTokens: 40, WholeInput: true,
		JSON: FastAskJSON{System: "s", User: jsonText, Schema: `{"type":"object"}`}}
	plain := FastAsk{What: "foci_summary", User: text, MaxTokens: 40}

	cases := []struct {
		name  string
		build func(url string) *pinSummariser
		ask   FastAsk
		want  string
	}{
		{"judge, OpenRouter", func(url string) *pinSummariser { return testSummariser(url, &config.AppSpecific{}) }, judge, text},
		{"judge, local", func(url string) *pinSummariser {
			s := thinkingSummariser(url)
			s.configure(nil, s.endpoints, localGroups())
			return s
		}, judge, jsonText},
		{"another caller", thinkingSummariser, plain, string([]rune(text)[:8000])},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			stub := &openRouterStub{reply: "none"}
			s := c.build(stub.serve(t).URL)
			var rep FastCallReport
			if _, err := s.ask(t.Context(), c.ask.summaryAsk(&rep), c.ask.User, "", ""); err != nil {
				t.Fatal(err)
			}
			msgs, _ := stub.requests()[0]["messages"].([]any)
			got, _ := msgs[1].(map[string]any)["content"].(string)
			if got != c.want {
				t.Errorf("user turn: %d runes ending %q, want %d ending %q", len([]rune(got)), tail(got), len([]rune(c.want)), tail(c.want))
			}
		})
	}
}

func tail(s string) string {
	r := []rune(s)
	return string(r[max(0, len(r)-30):])
}
