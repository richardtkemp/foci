package ccstream

import (
	"encoding/json"
	"strings"
	"testing"

	"foci/internal/delegator"
	"foci/internal/delegator/pretool"
)

// TestNoTools_RefusesEveryToolKeepsToolList (#3402 req 4): a no-tools
// session (a JIT judge fork) gets a PreToolUse hook for every tool (matcher
// "*") whose rules refuse any call, ahead of the agent's own; its argv is
// the same as a plain session's, so its tool list (the head of the prompt
// cache prefix) matches its parent's.
func TestNoTools_RefusesEveryToolKeepsToolList(t *testing.T) {
	own := pretool.Rule{Name: "own_rule", Tool: "Grep", Action: pretool.ActionDeny, Reason: "no"}
	fork := launchWith(t, func(o *delegator.StartOptions) { o.NoTools = true }, nil, []pretool.Rule{own})
	rules, matcher := rulesSeen(t, fork)
	if matcher != "*" {
		t.Fatalf("PreToolUse matcher = %q, want * (CC must call the hook for every tool)", matcher)
	}
	if len(rules) != 2 || rules[0].Name != noToolsRuleName || rules[1].Name != own.Name {
		t.Fatalf("rules = %+v, want the no-tools rule then the agent's own", rules)
	}
	for _, c := range append(append([]leafCall{}, refusedInLeaf...), allowedInLeaf...) {
		res := pretool.Match(rules, pretool.Call{Tool: c.tool, Input: json.RawMessage(c.input), Cwd: "/tmp"})
		if res.Rule == nil || res.Rule.Name != noToolsRuleName {
			t.Errorf("%s %s not refused by the no-tools rule (got %+v)", c.tool, c.input, res.Rule)
		}
	}
	if res := pretool.Match(rules, pretool.Call{Tool: "mcp__x__y", Input: json.RawMessage(`{}`)}); res.Rule == nil {
		t.Error("an MCP tool was not refused")
	}

	plain := launchWith(t, func(*delegator.StartOptions) {}, nil, []pretool.Rule{own})
	strip := func(args []string) string {
		var out []string
		for i := 0; i < len(args); i++ {
			if args[i] == "--settings" { // hook settings differ by design
				i++
				continue
			}
			out = append(out, args[i])
		}
		return strings.Join(out, "\n")
	}
	if strip(fork.args) != strip(plain.args) {
		t.Fatalf("a no-tools launch changed the argv (tool list must match the parent's):\nfork:\n%s\nplain:\n%s", strip(fork.args), strip(plain.args))
	}
	_, plainMatcher := rulesSeen(t, plain)
	if plainMatcher == "*" {
		t.Fatal("a plain session got the every-tool matcher")
	}
}
