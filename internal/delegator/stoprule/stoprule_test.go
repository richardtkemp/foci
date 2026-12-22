package stoprule

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// eval runs Evaluate on text for rules, outside any blocked turn.
func eval(rules []Rule, text string) Outcome { return Evaluate(rules, Input{Text: text}) }

// TestEvaluate_TextAloneBlocks proves the engine has no condition of its own
// (#3454): a rule with no when blocks on its text match, whatever the turn
// did, even with no transcript to read.
func TestEvaluate_TextAloneBlocks(t *testing.T) {
	rules := []Rule{
		{Name: "quiet", Text: []string{"never-matches"}},
		{Name: "shall", Text: []string{`(?i)\bshall I\b`}},
	}
	out := eval(rules, "All read. Shall I go on?")
	want := []Verdict{{Result: ResultFire, Rule: "shall", Excerpt: "Shall I"}}
	if !out.Block || !reflect.DeepEqual(out.Verdicts, want) {
		t.Fatalf("out = %+v, want a block with %+v", out, want)
	}
	out = eval(rules, "The deploy finished.")
	want = []Verdict{{Result: ResultPass, Excerpt: "The deploy finished."}}
	if out.Block || !reflect.DeepEqual(out.Verdicts, want) {
		t.Errorf("out = %+v, want a plain pass", out)
	}
}

// TestEvaluate_Reason proves the default reason names the rule and the match
// and claims nothing else, and a rule's own reason gets both placeholders.
func TestEvaluate_Reason(t *testing.T) {
	r := Rule{Name: "shall", Text: []string{"Shall I"}}
	if got := eval([]Rule{r}, "Shall I?").Reason; !strings.Contains(got, `"Shall I"`) || !strings.Contains(got, "stop rule shall ") {
		t.Errorf("default reason = %q", got)
	}
	r.Reason = "{name}: you said {match}."
	if got := eval([]Rule{r}, "Shall I?").Reason; got != "shall: you said Shall I." {
		t.Errorf("custom reason = %q", got)
	}
}

// TestEvaluate_WhenOutcomes proves exit 0 blocks, exit 1 is a quiet pass, and
// every other end of the check, a timeout included, fails open with the cause.
func TestEvaluate_WhenOutcomes(t *testing.T) {
	for _, tc := range []struct{ when, result, errWant string }{
		{"exit 0", ResultFire, ""},
		{"exit 1", ResultPassWhen, ""},
		{"echo boom >&2; exit 2", ResultPassError, "boom"},
		{"no-such-command-3454", ResultPassError, "command not found"},
		{"sleep 60", ResultPassError, "timed out"},
	} {
		out := eval([]Rule{{Name: "r", Text: []string{"x"}, When: tc.when}}, "x")
		v := out.Verdicts[0]
		if len(out.Verdicts) != 1 || v.Result != tc.result || out.Block != (tc.result == ResultFire) {
			t.Errorf("%q: out = %+v, want %s", tc.when, out, tc.result)
		}
		if (v.Err == "") != (tc.errWant == "") || !strings.Contains(v.Err, tc.errWant) {
			t.Errorf("%q: err = %q, want %q", tc.when, v.Err, tc.errWant)
		}
	}
}

// TestEvaluate_WhenSkipped proves the check never runs when the text does not
// match, nor once the turn has been blocked, where the stop always passes.
func TestEvaluate_WhenSkipped(t *testing.T) {
	mark := filepath.Join(t.TempDir(), "ran")
	rules := []Rule{{Name: "r", Text: []string{"x"}, When: "touch " + mark}}
	if out := eval(rules, "y"); out.Block {
		t.Errorf("no match: out = %+v", out)
	}
	out := Evaluate(rules, Input{Text: "x", StopHookActive: true})
	if out.Block || out.Verdicts[0].Result != ResultPassActive || out.Verdicts[0].Rule != "r" {
		t.Errorf("active: out = %+v, want pass_active", out)
	}
	if _, err := os.Stat(mark); err == nil {
		t.Error("the when-check ran")
	}
	eval(rules, "x")
	if _, err := os.Stat(mark); err != nil {
		t.Error("the when-check did not run on a match, so the check above proves nothing")
	}
}

// TestEvaluate_EveryMatchedRuleReported proves a rule that passes or fails
// open does not hide a later one, each gets its own verdict, and nothing is
// evaluated after the rule that fires.
func TestEvaluate_EveryMatchedRuleReported(t *testing.T) {
	out := eval([]Rule{
		{Name: "no", Text: []string{"x"}, When: "exit 1"},
		{Name: "unmatched", Text: []string{"y"}},
		{Name: "broken", Text: []string{"x"}, When: "exit 7"},
		{Name: "yes", Text: []string{"x"}, Reason: "because"},
		{Name: "after", Text: []string{"x"}},
	}, "x")
	want := []Verdict{
		{Result: ResultPassWhen, Rule: "no", Excerpt: "x"},
		{Result: ResultPassError, Rule: "broken", Excerpt: "x", Err: "exit status 7"},
		{Result: ResultFire, Rule: "yes", Excerpt: "x"},
	}
	if !out.Block || out.Reason != "because" || !reflect.DeepEqual(out.Verdicts, want) {
		t.Errorf("out = %+v, want %+v", out, want)
	}
}

// TestEvaluate_WhenPerDistinctMatch proves the check runs once per distinct
// matched text, so an excused match does not hide a real one, and that the
// verdict and reason carry the match that counted. A failure on an earlier
// match is still reported beside the block.
func TestEvaluate_WhenPerDistinctMatch(t *testing.T) {
	log := filepath.Join(t.TempDir(), "log")
	out := eval([]Rule{{
		Name: "r", Text: []string{`b\d`, `a\d`}, Reason: "{match}",
		When: `echo "$STOP_MATCH" >> ` + log + `; case $STOP_MATCH in b1) exit 1 ;; b2) exit 5 ;; esac`,
	}}, "a1 b1 b1 b2 a2")
	want := []Verdict{{Result: ResultFire, Rule: "r", Excerpt: "a1", Err: "exit status 5"}}
	if !out.Block || out.Reason != "a1" || !reflect.DeepEqual(out.Verdicts, want) {
		t.Errorf("out = %+v, want %+v", out, want)
	}
	if got, _ := os.ReadFile(log); string(got) != "b1\nb2\na1\n" {
		t.Errorf("checked matches = %q", got)
	}
}

// TestEvaluate_WhenInputs pins what a check can read of the turn.
func TestEvaluate_WhenInputs(t *testing.T) {
	dir := t.TempDir()
	log := filepath.Join(dir, "log")
	t.Setenv("STOP_STRAY", "inherited")
	Evaluate([]Rule{{Name: "probe", Text: []string{`tw\w+`}, When: `{ printf '%s|' "$0" "$#" "$STOP_MATCH" "$STOP_TEXT" "$STOP_TRANSCRIPT_PATH" "$STOP_PROMPT_ID" "$STOP_CWD" "$PWD" "$STOP_STRAY"; cat; } > ` + log}},
		Input{Text: "one\ntwo \"é\"", TranscriptPath: "/t.jsonl", PromptID: "p1", Cwd: dir})
	got, err := os.ReadFile(log)
	if err != nil {
		t.Fatal(err)
	}
	want := "probe|0|two|one\ntwo \"é\"|/t.jsonl|p1|" + dir + "|" + dir + "||one\ntwo \"é\""
	if string(got) != want {
		t.Errorf("check saw %q\nwant      %q", got, want)
	}
}

func TestExcerptKeepsUTF8(t *testing.T) {
	s := strings.Repeat("é", 10) // 2 bytes each
	if got := Excerpt(s, 5); got != "éé…" {
		t.Errorf("Excerpt = %q", got)
	}
	if got := tail(s, 5); got != "…éé" {
		t.Errorf("tail = %q", got)
	}
}

func TestResolveDropsDisabledAndInvalid(t *testing.T) {
	off := false
	rules, skipped := Resolve([]Rule{
		{Name: "on", Text: []string{"x"}},
		{Name: "off", Text: []string{"x"}, Enabled: &off},
		{Name: "bad", Text: []string{"("}},
		{Name: "badwhen", Text: []string{"x"}, When: "if true; then"},
	})
	if len(rules) != 1 || rules[0].Name != "on" || len(skipped) != 2 || !strings.Contains(skipped[0], "bad") || !strings.Contains(skipped[1], `"badwhen": when:`) {
		t.Errorf("rules=%+v skipped=%v", rules, skipped)
	}
}

// TestResolveMergesLayersByName proves a later layer overrides only the
// fields it sets, keeps first-seen order, and that a merged rule without
// text is skipped rather than returned (#3124).
func TestResolveMergesLayersByName(t *testing.T) {
	off, on := false, true
	global := []Rule{
		{Name: "a", Text: []string{"x"}, When: "exit 1", Reason: "ga"},
		{Name: "b", Text: []string{"y"}, Enabled: &off},
		{Name: "c", Text: []string{"z"}},
		{Name: "d", Text: []string{"w"}, When: "exit 1", Reason: "gd"},
		{Name: "notext"},
	}
	agent := []Rule{
		{Name: "own", Text: []string{"o"}},
		{Name: "a", Reason: "aa"},
		{Name: "b", Enabled: &on},
		{Name: "c", Enabled: &off},
		{Name: "d", When: "exit 0"},
	}
	rules, skipped := Resolve(global, agent)
	want := []Rule{
		{Name: "a", Text: []string{"x"}, When: "exit 1", Reason: "aa"},
		{Name: "b", Text: []string{"y"}, Enabled: &on},
		{Name: "d", Text: []string{"w"}, When: "exit 0", Reason: "gd"},
		{Name: "own", Text: []string{"o"}},
	}
	if !reflect.DeepEqual(rules, want) {
		t.Errorf("rules = %+v, want %+v", rules, want)
	}
	if len(skipped) != 1 || !strings.Contains(skipped[0], `"notext": text is required`) {
		t.Errorf("skipped = %v, want notext's missing text", skipped)
	}
}

func TestEncodeDecodeRoundTrip(t *testing.T) {
	in := []Rule{{Name: "n", Text: []string{"a", "b"}, When: "exit 0", Reason: "r"}}
	enc, err := Encode(in)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Decode(enc)
	if err != nil || !reflect.DeepEqual(out, in) {
		t.Errorf("round trip = %+v err=%v", out, err)
	}
}
