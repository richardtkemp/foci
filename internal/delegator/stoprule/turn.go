package stoprule

import (
	"unicode/utf8"

	"foci/internal/delegator/pretool"
)

// Input is what the Stop hook knows when it evaluates.
type Input struct {
	// Text is the turn's final assistant text (the payload's
	// last_assistant_message).
	Text           string
	StopHookActive bool
	TranscriptPath string
	PromptID       string
	// Cwd is the session's working directory.
	Cwd string
}

// Result values for Verdict.Result, as logged.
const (
	ResultPass       = "pass"        // no rule's text matched
	ResultFire       = "fire"        // the rule applied: block
	ResultPassWhen   = "pass_when"   // the text matched, but the rule's when-check said no
	ResultPassActive = "pass_active" // the text matched, but this turn was already blocked once
	ResultPassError  = "pass_error"  // the text matched, but the when-check failed: fail open
)

// Verdict is what one rule decided about a Stop. The JSON is how foci-cc-hook
// reports it to foci, which logs it.
type Verdict struct {
	Result string `json:"result"`
	// Rule names the matching rule; empty on ResultPass.
	Rule string `json:"rule,omitempty"`
	// Excerpt is the matched text, or on ResultPass the tail of the final text.
	Excerpt string `json:"excerpt,omitempty"`
	// Err is the first when-check failure, always set on ResultPassError. A
	// rule can still fire on another of its matches.
	Err string `json:"error,omitempty"`
}

// Outcome is Evaluate's decision.
type Outcome struct {
	// Verdicts has one entry per rule whose text matched, in rule order and
	// ending at the one that fired, or a single ResultPass when none matched.
	Verdicts []Verdict
	// Block reports whether the stop must be blocked, and Reason is what to
	// tell the agent then.
	Block  bool
	Reason string
}

// maxExcerpt caps the text a verdict carries for the log.
const maxExcerpt = 160

// Evaluate decides one Stop. The first rule that applies blocks it. A rule
// applies when its text matches and its when-check, if it has one, exits 0.
//
// The when-check is a bash script with the outcomes and time limits of a
// pretool rule's (see pretool/when.go): exit 1 is the ordinary "no", and
// anything else, a timeout included, fails open and is reported. It runs once
// for each distinct text the rule matched, until one run exits 0, and gets:
//   - $0: the rule name.
//   - $STOP_MATCH: the matched text.
//   - $STOP_TEXT, and stdin: the turn's whole final text.
//   - $STOP_TRANSCRIPT_PATH: the session's CC transcript (JSONL). The turn is
//     the part from its first user entry whose promptId is $STOP_PROMPT_ID.
//   - $STOP_PROMPT_ID: the id of the prompt that began the turn.
//   - $STOP_CWD, and the working directory: the session's.
//
// It runs only for a rule whose text matched, and never once the turn has
// been blocked, so an ordinary stop costs no process and no file read.
func Evaluate(rules []Rule, in Input) Outcome {
	var out Outcome
	var checks *pretool.Checks
	for i := range rules {
		r := &rules[i]
		found := r.matches(in.Text)
		if len(found) == 0 {
			continue
		}
		v := Verdict{Rule: r.Name, Excerpt: Excerpt(found[0], maxExcerpt)}
		if in.StopHookActive {
			v.Result = ResultPassActive
			out.Verdicts = append(out.Verdicts, v)
			continue
		}
		if r.When != "" && checks == nil {
			checks = newChecks(in)
			defer checks.Close()
		}
		match, applies, err := r.applies(found, checks)
		if err != nil {
			v.Err = err.Error()
		}
		switch {
		case applies:
			v.Result, v.Excerpt = ResultFire, Excerpt(match, maxExcerpt)
			out.Block, out.Reason = true, r.reasonFor(match)
		case err != nil:
			v.Result = ResultPassError
		default:
			v.Result = ResultPassWhen
		}
		out.Verdicts = append(out.Verdicts, v)
		if applies {
			return out
		}
	}
	if len(out.Verdicts) == 0 {
		out.Verdicts = []Verdict{{Result: ResultPass, Excerpt: tail(in.Text, maxExcerpt)}}
	}
	return out
}

// applies returns the first of the texts r matched that its when-check
// accepts (simply the first when it has none), and the first error a check
// failed with.
func (r *Rule) applies(found []string, checks *pretool.Checks) (match string, ok bool, err error) {
	if r.When == "" {
		return found[0], true, nil
	}
	for _, m := range found {
		yes, cerr := checks.Run(r.Name, r.When, nil, []string{"STOP_MATCH=" + m})
		if yes {
			return m, true, err
		}
		if err == nil {
			err = cerr
		}
	}
	return "", false, err
}

func newChecks(in Input) *pretool.Checks {
	return pretool.NewChecks(in.Cwd, []byte(in.Text), []string{
		"STOP_TEXT=" + in.Text,
		"STOP_TRANSCRIPT_PATH=" + in.TranscriptPath,
		"STOP_PROMPT_ID=" + in.PromptID,
		"STOP_CWD=" + in.Cwd,
	})
}

// tail returns the last max bytes of s with whitespace collapsed, marking a
// cut at the front.
func tail(s string, max int) string {
	s = Excerpt(s, len(s))
	if len(s) <= max {
		return s
	}
	start := len(s) - max
	for start < len(s) && !utf8.RuneStart(s[start]) {
		start++
	}
	return "…" + s[start:]
}
