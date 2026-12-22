package main

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BurntSushi/toml"

	"foci/internal/delegator/stoprule"
)

// Transcript lines in the shapes CC 2.1.280 writes (probed live for #2089);
// the Monitor and foci_spawn ones are from real transcripts (#3454).
const (
	tPrevPrompt = `{"type":"user","promptId":"p0","message":{"role":"user","content":"earlier"}}`
	tPrevResult = `{"type":"user","promptId":"p0","message":{"content":[{"type":"tool_result","tool_use_id":"old","content":"x"}]},"toolUseResult":{"backgroundTaskId":"old"}}`
	tPrompt     = `{"type":"user","promptId":"p1","message":{"role":"user","content":"deploy it"}}`
	tText       = `{"type":"assistant","message":{"content":[{"type":"text","text":"I'm starting the deploy now."}]}}`

	tFgCall    = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"fg","name":"Bash","input":{"command":"ls"}}]}}`
	tFgResult  = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"fg","content":"x"}]},"toolUseResult":{"stdout":"x","stderr":""}}`
	tBgCall    = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"b1","name":"Bash","input":{"command":"make deploy","run_in_background":true}}]}}`
	tBgResult  = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"b1","content":"Command running in background with ID: x"}]},"toolUseResult":{"stdout":"","backgroundTaskId":"x"}}`
	tBgDenied  = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"b1","is_error":true,"content":"PreToolUse:Bash hook error: no"}]},"toolUseResult":"Error: PreToolUse:Bash hook error: no"}`
	tSideBg    = `{"type":"user","promptId":"p1","isSidechain":true,"message":{"content":[{"type":"tool_result","tool_use_id":"s1","content":"x"}]},"toolUseResult":{"backgroundTaskId":"s"}}`
	tMonCall   = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"m1","name":"Monitor","input":{"command":"until x; do sleep 9; done"}}]}}`
	tMonResult = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"m1","content":"Monitor started (task b, expires in 30m)."}]},"toolUseResult":{"taskId":"b","timeoutMs":1800000,"persistent":false}}`
	tMonDenied = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"m1","is_error":true,"content":"PreToolUse:Monitor hook error: no"}]},"toolUseResult":"Error: PreToolUse:Monitor hook error: no"}`
	// The Agent tool backgrounds by default: only its result says so.
	tAgentCall   = `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a1","name":"Agent","input":{"description":"d","prompt":"p"}}]}}`
	tAgentResult = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"a1","content":[{"type":"text","text":"Async agent launched"}]}]},"toolUseResult":{"isAsync":true,"status":"async_launched","agentId":"ag"}}`
	tOtherTask   = `{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"tk","content":"Updated task #1 status"}]},"toolUseResult":{"success":true,"taskId":"1"}}`
)

// spawnTurn is a foreground Bash call that ran command and printed output.
func spawnTurn(t *testing.T, command, output string) []string {
	t.Helper()
	j := func(v any) string {
		b, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	return []string{
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"sp","name":"Bash","input":{"command":` + j(command) + `}}]}}`,
		`{"type":"user","promptId":"p1","message":{"content":[{"type":"tool_result","tool_use_id":"sp","content":` + j(output) + `}]},"toolUseResult":{"stdout":` + j(output) + `}}`,
	}
}

func writeTranscript(t *testing.T, lines ...string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "t.jsonl")
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func stopBody(t *testing.T, transcript, last string, active bool) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"hook_event_name":        "Stop",
		"transcript_path":        transcript,
		"prompt_id":              "p1",
		"stop_hook_active":       active,
		"last_assistant_message": last,
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// runStop hands body to the helper with rules, as foci installs them, and
// returns the output and its only verdict.
func runStop(t *testing.T, body []byte, rules ...stoprule.Rule) (stopOutput, stoprule.Verdict) {
	t.Helper()
	enc := ""
	if len(rules) > 0 {
		var err error
		if enc, err = stoprule.Encode(rules); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv(stopRulesEnv, enc)
	out, ok := handle([]string{"foci-cc-hook", installIDFlag, "id"}, body)
	if !ok {
		t.Fatal("handle rejected fixture")
	}
	so, isStop := out.(stopOutput)
	if !isStop {
		t.Fatalf("Stop envelope produced %T, want stopOutput", out)
	}
	if so.InstallID != "id" || so.HookEvent != "Stop" {
		t.Errorf("install_id/hook_event = %q/%q", so.InstallID, so.HookEvent)
	}
	if len(so.Verdicts) != 1 {
		t.Fatalf("verdicts = %+v, want one", so.Verdicts)
	}
	return so, so.Verdicts[0]
}

// announceStart is the announce_start rule as docs/CONFIG.md gives it, so the
// entry users copy is the one these tests prove.
func announceStart(t *testing.T) stoprule.Rule {
	t.Helper()
	for _, bin := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(bin); err != nil {
			t.Skipf("%s not available: %v", bin, err)
		}
	}
	doc, err := os.ReadFile("../../docs/CONFIG.md")
	if err != nil {
		t.Fatal(err)
	}
	const start = "[[cc_backend.stop_rules]]\nname = \"announce_start\"\n"
	_, rest, ok := strings.Cut(string(doc), "```toml\n"+start)
	if !ok {
		t.Fatal("docs/CONFIG.md has no announce_start example")
	}
	block, _, ok := strings.Cut(rest, "\n```\n")
	if !ok {
		t.Fatal("the announce_start example is not closed")
	}
	var cfg struct {
		CC struct {
			StopRules []stoprule.Rule `toml:"stop_rules"`
		} `toml:"cc_backend"`
	}
	if _, err := toml.Decode(start+block, &cfg); err != nil {
		t.Fatalf("announce_start example: %v", err)
	}
	rules, skipped := stoprule.Resolve(cfg.CC.StopRules)
	if len(rules) != 1 || len(skipped) != 0 {
		t.Fatalf("announce_start example: rules = %+v, skipped = %v", rules, skipped)
	}
	return rules[0]
}

// TestStop_AnnounceStart_Launches proves what the documented announce_start
// counts as started work: each kind of background launch in this turn passes;
// foreground work, a refused launch, a subagent's or an earlier turn's launch
// and a mere mention of foci_spawn do not, and the stop is blocked.
func TestStop_AnnounceStart_Launches(t *testing.T) {
	rule := announceStart(t)
	const started = "Character spawn started in background.\nName: x\nSpawn: spawn-1\nBranch: b"
	for _, tc := range []struct {
		name  string
		turn  []string
		block bool
	}{
		{"nothing", nil, true},
		{"foreground bash", []string{tFgCall, tFgResult}, true},
		{"background bash", []string{tBgCall, tBgResult}, false},
		{"refused background bash", []string{tBgCall, tBgDenied}, true},
		{"background subagent", []string{tAgentCall, tAgentResult}, false},
		{"subagent's own background job", []string{tSideBg}, true},
		{"monitor", []string{tMonCall, tMonResult}, false},
		{"refused monitor", []string{tMonCall, tMonDenied}, true},
		{"another tool's task id", []string{tOtherTask}, true},
		{"foci_spawn", spawnTurn(t, "foci_spawn --background --name x 'do it'", started), false},
		{"foci_spawn as another agent", spawnTurn(t, "foci_spawn --agent codex --background --name x y", strings.Replace(started, "spawn", "spawn as codex", 1)), false},
		{"foci_spawn clone", spawnTurn(t, "cd /x && foci_spawn --context clone --name x y", "Spawn started in background.\nName: x"), false},
		{"foci_spawn queued", spawnTurn(t, "foci_spawn --background --name x y", "Character spawn QUEUED, not started: 20 spawn runs are going"), false},
		{"foci_spawn piped to tail", spawnTurn(t, "foci_spawn --background --name x y | tail -1", "Background ID: x"), false},
		{"foci_spawn as JSON", spawnTurn(t, "foci_spawn --background --name x y --json", `{"result":"Character spawn started in background.\nName: x"}`), false},
		{"foci_spawn refused", spawnTurn(t, "foci_spawn --background --name x y", "NOT started: the usage hold is on"), true},
		{"foreground foci_spawn", spawnTurn(t, "foci_spawn --name x y", "The answer is 4."), true},
		{"foci_spawn help", spawnTurn(t, "foci_spawn --help", "Usage: foci_spawn <prompt> [flags...]"), true},
		{"a log about spawns", spawnTurn(t, "cat spawn.log", started), true},
		{"a half-written line", []string{tBgCall, tBgResult, `{"type":"assist`}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			lines := append([]string{tPrevPrompt, tPrevResult, tPrompt}, tc.turn...)
			out, v := runStop(t, stopBody(t, writeTranscript(t, append(lines, tText)...), "Done reading. I'm starting the deploy now.", false), rule)
			want := stoprule.ResultPassWhen
			if tc.block {
				want = stoprule.ResultFire
			}
			if v.Result != want || (out.Decision == "block") != tc.block || v.Rule != "announce_start" {
				t.Fatalf("out = %+v, want %s", out, want)
			}
			if tc.block && (!strings.Contains(out.Reason, "I'm starting") || !strings.Contains(out.Reason, "nothing is running")) {
				t.Errorf("reason = %q", out.Reason)
			}
		})
	}
}

// TestStop_AnnounceStart_Quoted proves the documented announce_start does not
// fire on a phrase the reply only quotes, and still fires when the reply also
// says it in its own words or merely has quotes near it.
func TestStop_AnnounceStart_Quoted(t *testing.T) {
	rule := announceStart(t)
	path := writeTranscript(t, tPrompt, tText)
	for _, tc := range []struct {
		name, text string
		block      bool
	}{
		{"double quotes", `The rule matched "I'm running X", an example.`, false},
		{"double quotes over a line break", "It matched \"and then\nI'm running X\" there.", false},
		{"curly quotes", "It matched “I'm running X” there.", false},
		{"single quotes", "It matched 'I'm running X' there.", false},
		{"curly single quotes", "It matched ‘I'm running X’ there.", false},
		{"backticks", "It matched `I'm running X` there.", false},
		{"double backticks", "It matched ``I'm running `X` ``.", false},
		{"code block", "Log:\n\n```text\nI'm running X\n```\nDone.", false},
		{"tilde code block", "Log:\n~~~\nI'm running X\n~~~", false},
		{"unclosed code block", "Log:\n```\nI'm running X", false},
		{"blockquote", "It said:\n\n> Fine.\n> I'm running X\n\nDone.", false},
		{"own words", "I'm running X.", true},
		{"own words after quoting it", `It matched "I'm running X". I'm running Y.`, true},
		{"own words, other phrase quoted", `It matched "I'm running X". I am sending it.`, true},
		{"object quoted", `I'm starting "the build" now.`, true},
		{"object in backticks", "I'm running `make test` now.", true},
		{"between two quotes", `Not "a". I'm running X, not "b".`, true},
		{"between two apostrophes", "Don't wait: I'm running X, it's quick.", true},
		{"after a code block", "```\nls\n```\nI'm running X.", true},
		{"after a blockquote", "> ok\n\nI'm running X.", true},
		{"non-ASCII", "Θαλεία — ναι. I'm running X.", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, v := runStop(t, stopBody(t, path, tc.text, false), rule)
			if v.Err != "" || (out.Decision == "block") != tc.block {
				t.Fatalf("out = %+v, want block = %v", out, tc.block)
			}
		})
	}
}

// TestStop_AnnounceStart_FailsOpen proves a turn the check cannot read ends
// normally, with the cause reported.
func TestStop_AnnounceStart_FailsOpen(t *testing.T) {
	rule := announceStart(t)
	for name, tc := range map[string]struct{ path, want string }{
		"no such file":   {"/nonexistent/t.jsonl", "No such file"},
		"turn not in it": {writeTranscript(t, tPrevPrompt, tText), "turn not found"},
	} {
		out, v := runStop(t, stopBody(t, tc.path, "I'm starting it now.", false), rule)
		if out.Decision != "" || v.Result != stoprule.ResultPassError || !strings.Contains(v.Err, tc.want) {
			t.Errorf("%s: out = %+v, want pass_error with %q", name, out, tc.want)
		}
	}
}

// anyStart is a rule with no when-check.
var anyStart = stoprule.Rule{Name: "any_start", Text: []string{`I'm starting`}, Reason: "No."}

// TestStop_NoWhenBlocksOnText proves a rule with no when blocks whatever the
// turn launched (#3454: the launch condition is announce_start's own).
func TestStop_NoWhenBlocksOnText(t *testing.T) {
	path := writeTranscript(t, tPrompt, tBgCall, tBgResult, tText)
	out, v := runStop(t, stopBody(t, path, "I'm starting the deploy now.", false), anyStart)
	if out.Decision != "block" || out.Reason != "No." || v.Result != stoprule.ResultFire {
		t.Fatalf("out = %+v, want a block", out)
	}
}

// TestStop_ActiveAllows: the Stop after a block (stop_hook_active) is always
// allowed, so a turn is blocked at most once.
func TestStop_ActiveAllows(t *testing.T) {
	out, v := runStop(t, stopBody(t, "", "I'm starting the deploy now.", true), anyStart)
	if out.Decision != "" || v.Result != stoprule.ResultPassActive {
		t.Fatalf("out = %+v, want pass_active and no decision", out)
	}
}

// TestStop_NonMatchingPasses: a reply with no start claim passes.
func TestStop_NonMatchingPasses(t *testing.T) {
	out, v := runStop(t, stopBody(t, "", "The deploy finished; all green.", false), anyStart)
	if out.Decision != "" || v.Result != stoprule.ResultPass || v.Rule != "" {
		t.Fatalf("out = %+v, want a plain pass", out)
	}
	if v.Excerpt == "" {
		t.Error("a pass should still carry an excerpt for the log")
	}
}

// TestStop_NoRulesPasses: a Stop with no stop rules never blocks.
func TestStop_NoRulesPasses(t *testing.T) {
	out, v := runStop(t, stopBody(t, "", "I'm starting it now.", false))
	if out.Decision != "" || v.Result != stoprule.ResultPass {
		t.Fatalf("out = %+v, want no decision", out)
	}
}

// TestStop_UndecodableRulesFailOpen: a broken rule set never holds a turn
// open, and is reported.
func TestStop_UndecodableRulesFailOpen(t *testing.T) {
	t.Setenv(stopRulesEnv, "%%%")
	out, _ := handle([]string{"foci-cc-hook"}, stopBody(t, "", "I'm starting it now.", false))
	so := out.(stopOutput)
	if so.Decision != "" || len(so.Verdicts) != 1 || so.Verdicts[0].Result != stoprule.ResultPassError || so.Verdicts[0].Err == "" {
		t.Fatalf("out = %+v, want pass_error with a cause", so)
	}
}
