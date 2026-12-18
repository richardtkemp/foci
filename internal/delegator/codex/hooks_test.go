package codex

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"foci/internal/delegator"
	"foci/internal/delegator/pretool"
	"foci/internal/delegator/sessionenv"
	"foci/internal/log"
)

// The hook entry and its trust state are the app-server's own `-c` session
// flags. If either ever became a write into ~/.codex/config.toml it would leak
// foci's settings into the user's codex CLI and race every other codex agent
// on the host, so this pins the flag form.
func TestHookConfigArgs_AreSessionFlags(t *testing.T) {
	args := hookConfigArgs(`/opt/foci/bin/foci-codex-hook --env-dir /tmp/foci/session-env`, hookMatcher(nil))
	if len(args) != 2 || args[0] != "-c" {
		t.Fatalf("want a single -c flag, got %v", args)
	}
	v := args[1]
	for _, want := range []string{
		"hooks.PreToolUse=[{matcher=",
		`"^(?:Bash)$"`,
		`type="command"`,
		"foci-codex-hook --env-dir /tmp/foci/session-env",
		"timeout=10",
	} {
		if !strings.Contains(v, want) {
			t.Errorf("config value missing %q:\n%s", want, v)
		}
	}
}

func TestHookTrustArgs(t *testing.T) {
	args := hookTrustArgs(hookTrust{Key: `/<session-flags>/config.toml:pre_tool_use:0:0`, Hash: "sha256:abc"})
	if len(args) != 2 || args[0] != "-c" {
		t.Fatalf("want a single -c flag, got %v", args)
	}
	want := `hooks.state={"/<session-flags>/config.toml:pre_tool_use:0:0"={enabled=true,trusted_hash="sha256:abc"}}`
	if args[1] != want {
		t.Errorf("\n got  %s\n want %s", args[1], want)
	}
	// An unresolved trust must produce nothing rather than a half-formed
	// entry: codex would load the hook and silently never run it either way,
	// but a malformed hooks.state can reject the whole config.
	if got := hookTrustArgs(hookTrust{Key: "k"}); got != nil {
		t.Errorf("incomplete trust must yield no args, got %v", got)
	}
	if got := hookTrustArgs(hookTrust{Hash: "h"}); got != nil {
		t.Errorf("incomplete trust must yield no args, got %v", got)
	}
}

func TestBuildHookCommand_QuotesPaths(t *testing.T) {
	got := buildHookCommand("/opt/my foci/bin/foci-codex-hook", "/tmp/foci/session-env")
	want := `'/opt/my foci/bin/foci-codex-hook' --env-dir /tmp/foci/session-env`
	if got != want {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestHookConfigArgs_EmptyCommand(t *testing.T) {
	if got := hookConfigArgs("", hookMatcher(nil)); got != nil {
		t.Errorf("want nil for an unresolved hook binary, got %v", got)
	}
}
func TestBindThreadEnv_KeyedByThreadID(t *testing.T) {
	threadID := "test-thread-" + t.Name()
	t.Cleanup(func() { _ = sessionenv.Remove(threadID) })
	b := &Backend{lg: log.NewComponentLogger("codex")}
	b.startOpts = delegator.StartOptions{
		SessionKey: "agent/c9",
		Env: map[string]string{
			"FOCI_SOCK":        "/tmp/foci/exec-agent-c9.sock",
			"BASH_ENV":         "/tmp/foci/exec-agent-c9-funcs.sh",
			"FOCI_SESSION_KEY": "agent/c9",
			"UNRELATED":        "x",
		},
	}

	b.bindThreadEnv(threadID)

	data, err := os.ReadFile(sessionenv.Path(threadID))
	if err != nil {
		t.Fatalf("binding not written under the thread id: %v", err)
	}
	var entry sessionenv.Entry
	if err := json.Unmarshal(data, &entry); err != nil {
		t.Fatal(err)
	}
	if entry.SessionKey != "agent/c9" || entry.FociSock != "/tmp/foci/exec-agent-c9.sock" {
		t.Errorf("unexpected binding: %+v", entry)
	}
	if strings.Contains(string(data), "UNRELATED") {
		t.Error("only the bridge vars belong in the binding")
	}

	b.unbindThreadEnv(threadID)
	if _, err := os.Stat(sessionenv.Path(threadID)); !os.IsNotExist(err) {
		t.Error("binding must be removed when the thread goes away")
	}
}

func TestBindThreadEnv_NoBridgeWritesNothing(t *testing.T) {
	threadID := "test-thread-" + t.Name()
	t.Cleanup(func() { _ = sessionenv.Remove(threadID) })
	b := &Backend{lg: log.NewComponentLogger("codex")}
	b.startOpts = delegator.StartOptions{Env: map[string]string{"HOME": "/tmp"}}

	b.bindThreadEnv(threadID)

	if _, err := os.Stat(sessionenv.Path(threadID)); !os.IsNotExist(err) {
		t.Error("a session with no exec bridge must not create a binding")
	}
	b.unbindThreadEnv(threadID) // must not panic on a missing file
}

// The matcher is Bash (the env rewrite) plus every ruled tool, or every tool
// when a rule matches any (#3491). Codex compiles it as a regex.
func TestHookMatcher(t *testing.T) {
	cases := []struct {
		rules []pretool.Rule
		want  string
	}{
		{nil, `^(?:Bash)$`},
		{[]pretool.Rule{{Tool: "Bash"}}, `^(?:Bash)$`},
		{[]pretool.Rule{{Tool: "apply_patch"}, {Tool: "AskUserQuestion"}, {Tool: "Bash"}}, `^(?:Bash|AskUserQuestion|apply_patch)$`},
		{[]pretool.Rule{{Tool: "apply_patch"}, {Tool: pretool.AnyTool}}, `.*`},
	}
	for _, tc := range cases {
		if got := hookMatcher(tc.rules); got != tc.want {
			t.Errorf("hookMatcher(%v) = %q, want %q", tc.rules, got, tc.want)
		}
	}
}

// Requirement 4 of #3491: a rule for a Claude-Code-only tool, or one keyed
// on a tool_input field codex does not send, is reported as unable to apply
// on codex rather than silently never matching.
func TestRuleScope(t *testing.T) {
	rules, skipped := pretool.Resolve(pretool.Defaults, []pretool.Rule{
		{Name: "patch_secrets", Tool: "apply_patch", Input: map[string]pretool.Patterns{"command": {`secrets`}}, Action: pretool.ActionDeny, Reason: "r"},
		{Name: "bg_bash", Tool: "Bash", Input: map[string]pretool.Patterns{"run_in_background": {`^true$`}}, Action: pretool.ActionDeny, Reason: "r"},
		{Name: "edit_x", Tool: "Edit", Input: map[string]pretool.Patterns{"file_path": {`x`}}, Action: pretool.ActionDeny, Reason: "r"},
	})
	if len(skipped) > 0 {
		t.Fatalf("skipped: %v", skipped)
	}
	// AnyTool is built-in only (config rejects "*"), so it is added here.
	rules = append(rules, pretool.Rule{Name: "all", Tool: pretool.AnyTool, Action: pretool.ActionDeny, Reason: "r"})
	applies, cannot := ruleScope(rules)
	has := func(list []string, prefix string) bool {
		for _, s := range list {
			if strings.HasPrefix(s, prefix) {
				return true
			}
		}
		return false
	}
	for _, name := range []string{"kill_by_pattern", "patch_secrets", "all"} {
		if !has(applies, name) {
			t.Errorf("%s should apply on codex; applies=%v", name, applies)
		}
	}
	for _, want := range []string{
		"ask_user_question (tool AskUserQuestion:",
		"cron_create (tool CronCreate:",
		"edit_x (tool Edit:",
		"bg_bash (input run_in_background: codex's Bash call has only command)",
	} {
		if !has(cannot, want) {
			t.Errorf("cannot is missing %q: %v", want, cannot)
		}
	}
	if len(applies)+len(cannot) != len(rules) {
		t.Errorf("%d rules sorted into %d+%d", len(rules), len(applies), len(cannot))
	}
}

// The rules ride on the app-server env and round-trip to the hook intact.
func TestRulesEnvValue_RoundTrips(t *testing.T) {
	v, kept, dropped, err := rulesEnvValue(pretool.Defaults)
	if err != nil || len(dropped) > 0 || len(kept) != len(pretool.Defaults) {
		t.Fatalf("err=%v dropped=%v kept=%d", err, dropped, len(kept))
	}
	got, err := pretool.Decode(v)
	if err != nil || len(got) != len(pretool.Defaults) || got[0].Name != pretool.Defaults[0].Name {
		t.Fatalf("decode: %v, %d rules", err, len(got))
	}
	if v, _, _, _ := rulesEnvValue(nil); v != "" {
		t.Errorf("no rules encoded to %q, want empty", v)
	}
}

// A rule edit makes a hooked app-server stale; one launched without its hook
// never is, or it would restart at every Start for rules it cannot apply.
func TestRulesChanged(t *testing.T) {
	rules := []pretool.Rule{{Name: "a", Tool: "Bash", Action: pretool.ActionDeny, Reason: "r"}}
	b := &Backend{lg: log.NewComponentLogger("codex"), preToolRules: func() []pretool.Rule { return rules }}
	launched, _, _, _ := rulesEnvValue(rules)
	b.launchRulesEnv, b.launchHooked = launched, true
	if _, _, changed := b.rulesChanged(); changed {
		t.Error("unchanged rules reported as changed")
	}
	rules = append(rules, pretool.Rule{Name: "b", Tool: "Bash", Action: pretool.ActionDeny, Reason: "r"})
	if _, _, changed := b.rulesChanged(); !changed {
		t.Error("an added rule was not reported as a change")
	}
	b.launchHooked = false
	if _, _, changed := b.rulesChanged(); changed {
		t.Error("an app-server without its hook reported a rule change")
	}
}

func TestOnHookCompleted_ParsesLiveShape(t *testing.T) {
	// Verbatim shape from a live codex-cli 0.169.0 deny (#3491 probe).
	raw := `{"threadId":"t1","turnId":"u1","run":{"id":"pre-tool-use:0","eventName":"preToolUse","handlerType":"command",` +
		`"status":"blocked","entries":[{"kind":"feedback","text":"RULE-REASON-7731: foci rule no_forbidden blocked this call."}]}}`
	var p hookCompletedParams
	if err := json.Unmarshal([]byte(raw), &p); err != nil {
		t.Fatal(err)
	}
	if p.Run.Status != "blocked" || p.Run.EventName != "preToolUse" || len(p.Run.Entries) != 1 || !strings.HasPrefix(p.Run.Entries[0].Text, "RULE-REASON-7731") {
		t.Errorf("parsed %+v", p)
	}
	b := &Backend{lg: log.NewComponentLogger("codex")}
	b.onHookCompleted(json.RawMessage(raw)) // must not panic
}
