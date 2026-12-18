// Package pretool is the rule engine behind foci's configurable Claude Code
// PreToolUse hook (#2028). Rules are data: each names a tool, optionally
// constrains the call with regexes, and carries an action. The only action is
// "deny": the hook refuses the call and hands the rule's reason to the model
// in place of the tool result.
//
// A rule can constrain these things, all of which must hold (#2033, #2034,
// #2040):
//   - input: raw tool-input fields, each matched against one or more regexes.
//   - command: Bash only. The command is parsed as a shell script and each
//     simple command in it is matched on its own, from its first word. See
//     Parse for exactly what the patterns see.
//   - background, subshell, output: Bash only. Facts about each simple
//     command from the parsed script (see Command); a rule that sets one
//     applies only to commands whose fact has that value, with or without
//     command patterns.
//   - cwd: the session's working directory when the call was made.
//   - when: a bash script run after the others hold, to check live state;
//     the rule denies iff it exits 0, and fails open. See when.go.
//
// Every pattern constraint takes one regex or a list of them, and any one of
// a list may match.
//
// There is deliberately no "allow". A PreToolUse allow short-circuits CC's
// permission check, so emitting one would let a rule bypass foci's approval
// flow; a rule that doesn't match simply stays silent and the normal permission
// path runs.
//
// The package imports only the stdlib and the mvdan.cc/sh parser, because it
// is linked into the foci-cc-hook helper, which CC spawns once per matched
// tool call. For the same reason when-checks spawn bash directly rather than
// through procx.
package pretool

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
)

// ActionDeny refuses the tool call and returns Reason to the model.
const ActionDeny = "deny"

// Rule is one PreToolUse rule. The same struct is the TOML config shape
// ([[cc_backend.pretool_rules]] / [[agents.backend_config.pretool_rules]]) and
// the JSON wire shape handed to the hook binary.
//
// Rules merge by Name across layers (built-in defaults, then global, then
// per-agent): a later layer's non-empty fields override the earlier rule's, so
// `{name = "ask_user_question", enabled = false}` switches a default off and
// `{name = "cron_create", reason = "..."}` rewords one without restating it.
//
// New keys here follow the hot-reload rule at the top of
// internal/config/types.go (#2603): hot:"<when>" tag + live read + applier.
type Rule struct {
	Name string `toml:"name"    json:"name"`
	Tool string `toml:"tool"    json:"tool"`
	// Input maps a tool-input field to regexes matched against its raw value.
	Input map[string]Patterns `toml:"input"   json:"input,omitempty"`
	// Command holds Bash-only regexes matched against each simple command in
	// the script, anchored at its first word.
	Command Patterns `toml:"command" json:"command,omitempty"`
	// Cwd holds regexes matched against the session's working directory.
	Cwd Patterns `toml:"cwd"     json:"cwd,omitempty"`
	// Background, Subshell and Output, when set, restrict the rule to
	// commands whose Command fact of that name has that value (#2040).
	Background *bool `toml:"background" json:"background,omitempty"`
	Subshell   *bool `toml:"subshell"   json:"subshell,omitempty"`
	Output     *bool `toml:"output"     json:"output,omitempty"`
	// When is a bash script run once the patterns match; exit 0 denies.
	When    string `toml:"when"    json:"when,omitempty"`
	Action  string `toml:"action"  json:"action,omitempty"`
	Reason  string `toml:"reason"  json:"reason"`
	Enabled *bool  `toml:"enabled" json:"-"`
	// DenyExamples and AllowExamples are the rule's own test cases (#2039):
	// calls this rule must deny, and calls it must leave alone. Checked
	// against the resolved rule set by `foci pretool test --all` and
	// `foci check config`; see examples.go. They take no part in
	// matching and stay off the hook wire (json:"-").
	DenyExamples  Examples `toml:"deny_examples"  json:"-"`
	AllowExamples Examples `toml:"allow_examples" json:"-"`
}

// Defaults are the rules foci ships preinstalled. Config disables one with
// `enabled = false` under the same name.
var Defaults = []Rule{
	{
		Name:   "ask_user_question",
		Tool:   "AskUserQuestion",
		Action: ActionDeny,
		Reason: "AskUserQuestion is disabled in foci. To ask the user something, use the foci_ask shell " +
			"function instead. It is asynchronous: it posts the question to the user's chat and returns " +
			"at once, and the answer arrives later as a new message, so end your turn after asking.",
	},
	{
		Name:   "cron_create",
		Tool:   "CronCreate",
		Action: ActionDeny,
		Reason: "CronCreate is disabled in foci: its jobs live only in this session and are lost on restart, " +
			"reload or compaction. For REPEATING events use crontab (see the crontab-edit skill). " +
			"For SINGLE (one-shot) events use the foci_remind shell function.",
	},
	{
		// #2743: CC's /loop dynamic-mode scheduler. Its wakeups live only in
		// the CC session, unlike foci_remind --wake rows, which foci restores
		// at startup.
		Name:   "schedule_wakeup",
		Tool:   "ScheduleWakeup",
		Action: ActionDeny,
		Reason: "ScheduleWakeup is disabled in foci: its wakeups live only in this Claude Code session and are " +
			"lost on restart, reload or compaction. For a SINGLE (one-shot) wakeup use foci_remind --wake, which " +
			"foci keeps across restarts. For REPEATING events use crontab (see the crontab-edit skill).",
	},
	{
		// #2441: the Bash tool runs the call as `bash -c '<script>'`, so a
		// pattern written in the script is in that shell's own command line,
		// and a full-command-line match finds the shell too and kills it
		// (exit 144, no output, the real target left half-dead). -A
		// (--ignore-ancestors, procps-ng 4) excludes the shell, so it is
		// allowed. The when-check sees the pkill/pgrep words as $@.
		Name:    "kill_by_pattern",
		Tool:    bashTool,
		Command: Patterns{`(sudo (\S+ )*)?(\S*/)?(pkill|pgrep)( |$)`},
		When:    killByPatternWhen,
		Action:  ActionDeny,
		Reason: "Do not kill by command-line pattern (pkill -f, kill $(pgrep -f ...), pgrep -f ... | xargs kill): " +
			"the pattern is in your own shell's command line, so the match kills the shell running this call " +
			"(exit 144, no output) and leaves the target half-dead. Find the PID first, e.g. " +
			"ps -eo pid,args | grep \"[x]yz\" (the brackets stop grep matching itself), then kill that PID " +
			"in a separate call. Or add -A (--ignore-ancestors), which excludes your own shell.",
	},
	{
		// #2471: `--` ends option parsing, so a later `--include=*.go` is a
		// file operand. grep errors on the missing file (ugrep then exits 2
		// even after a match; GNU grep -q exits 0) and the filter is never
		// applied. Only words after the one following `--` count: that one
		// is the pattern, which may legitimately start with -.
		Name:    "grep_option_after_dashdash",
		Tool:    bashTool,
		Command: Patterns{`(sudo (\S+ )*)?(\S*/)?(grep|egrep|fgrep|zgrep|rg|ugrep|ug)( \S+)* -- \S+( \S+)* -\S`},
		Action:  ActionDeny,
		Reason: "An option after a standalone -- in grep/rg is not an option: -- ends option parsing, so it is " +
			"read as a FILE name. The option is silently not applied, grep reports a missing file, and the exit " +
			"status can read as no match. Move every option before --, and quote globs: " +
			"grep -rqw --include='*.go' -- \"$pat\" DIR...",
	},
}

// killByPatternWhen decides kill_by_pattern for one pkill or pgrep command
// (its words are $@): deny a full-command-line match (-f/--full) that does
// not exclude its ancestors (-A/--ignore-ancestors) when it kills: pkill
// always, pgrep only when its PIDs go to kill, through xargs or a kill
// $(pgrep ...) in the same call. A plain pgrep -f lists the shell too, but
// harms nothing.
const killByPatternWhen = `prog= full=0
for a in "$@"; do
  if [ -z "$prog" ]; then
    case ${a##*/} in pkill|pgrep) prog=${a##*/} ;; esac
    continue
  fi
  case $a in
    --) break ;;
    --ignore-ancestors) exit 1 ;;
    --full) full=1 ;;
    --*) ;;
    -*A*) exit 1 ;;
    -*f*) full=1 ;;
  esac
done
[ "$full" = 1 ] || exit 1
[ "$prog" = pkill ] && exit 0
printf '%s\n' "$CMD_PIPE" | grep -Eq '^(sudo( \S+)* )?xargs( \S+)* (sudo( \S+)* )?kill( |$)' && exit 0
printf '%s\n' "$TOOL_COMMANDS" | grep -Eq '^(sudo( \S+)* )?kill .*\$\((sudo` + WordSpace + `)?pgrep` + WordSpace + `' && exit 0
exit 1
`

// toolNameRe is the shape CC's hook matcher treats as an exact name list when
// joined with "|" (anything else is compiled as a regex). Holding tool names
// to it keeps the generated matcher an exact list.
var toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

// ValidateLayer checks one config layer's rules in isolation. A rule may omit
// tool/action/reason when it overrides a rule of the same name from an earlier
// layer, so completeness is checked after merging (Resolve), not here.
func ValidateLayer(rules []Rule) error {
	seen := map[string]bool{}
	for i, r := range rules {
		if r.Name == "" {
			return fmt.Errorf("pretool_rules[%d]: name is required", i)
		}
		if seen[r.Name] {
			return fmt.Errorf("pretool_rules %q: duplicate name", r.Name)
		}
		seen[r.Name] = true
		if r.Tool != "" && !toolNameRe.MatchString(r.Tool) {
			return fmt.Errorf("pretool_rules %q: tool %q must be an exact tool name (letters, digits, underscore)", r.Name, r.Tool)
		}
		if r.Action != "" && r.Action != ActionDeny {
			return fmt.Errorf("pretool_rules %q: action %q unsupported (only %q)", r.Name, r.Action, ActionDeny)
		}
		if fs := r.commandFields(); len(fs) > 0 && r.Tool != "" && r.Tool != bashTool {
			return fmt.Errorf("pretool_rules %q: %s applies only to tool %q, not %q", r.Name, fs[0], bashTool, r.Tool)
		}
		for field, pats := range r.Input {
			if err := pats.validate(); err != nil {
				return fmt.Errorf("pretool_rules %q: input.%s: %w", r.Name, field, err)
			}
		}
		if err := r.Command.validate(); err != nil {
			return fmt.Errorf("pretool_rules %q: command: %w", r.Name, err)
		}
		if err := r.Cwd.validate(); err != nil {
			return fmt.Errorf("pretool_rules %q: cwd: %w", r.Name, err)
		}
		if r.When != "" {
			if err := parsesAsBash(r.When); err != nil {
				return fmt.Errorf("pretool_rules %q: when: %w", r.Name, err)
			}
		}
	}
	return nil
}

// Resolve merges layers by name (later layers override earlier ones field by
// field), drops disabled rules, and returns the enabled rules in first-seen
// order. A rule left incomplete by the merge (no tool or reason, or an invalid
// regex) is returned in skipped with the reason, rather than failing the
// whole set: one bad rule must not strip the defaults.
func Resolve(layers ...[]Rule) (rules []Rule, skipped []string) {
	var order []string
	byName := map[string]Rule{}
	for _, layer := range layers {
		for _, r := range layer {
			prev, ok := byName[r.Name]
			if !ok {
				order = append(order, r.Name)
				byName[r.Name] = r
				continue
			}
			byName[r.Name] = overlay(prev, r)
		}
	}
	for _, name := range order {
		r := byName[name]
		if r.Enabled != nil && !*r.Enabled {
			continue
		}
		if r.Action == "" {
			r.Action = ActionDeny
		}
		if err := ValidateLayer([]Rule{r}); err != nil {
			skipped = append(skipped, err.Error())
			continue
		}
		if r.Tool == "" || r.Reason == "" {
			skipped = append(skipped, fmt.Sprintf("pretool_rules %q: tool and reason are required", name))
			continue
		}
		rules = append(rules, r)
	}
	return rules, skipped
}

// commandFields names the Bash-only per-command constraints r sets.
func (r *Rule) commandFields() []string {
	var out []string
	if len(r.Command) > 0 {
		out = append(out, "command")
	}
	for _, f := range []struct {
		name string
		v    *bool
	}{{"background", r.Background}, {"subshell", r.Subshell}, {"output", r.Output}} {
		if f.v != nil {
			out = append(out, f.name)
		}
	}
	return out
}

func overlay(base, over Rule) Rule {
	if over.Tool != "" {
		base.Tool = over.Tool
	}
	if over.Input != nil {
		base.Input = over.Input
	}
	if over.Command != nil {
		base.Command = over.Command
	}
	if over.Cwd != nil {
		base.Cwd = over.Cwd
	}
	if over.Background != nil {
		base.Background = over.Background
	}
	if over.Subshell != nil {
		base.Subshell = over.Subshell
	}
	if over.Output != nil {
		base.Output = over.Output
	}
	if over.When != "" {
		base.When = over.When
	}
	if over.Action != "" {
		base.Action = over.Action
	}
	if over.Reason != "" {
		base.Reason = over.Reason
	}
	if over.Enabled != nil {
		base.Enabled = over.Enabled
	}
	if over.DenyExamples != nil {
		base.DenyExamples = over.DenyExamples
	}
	if over.AllowExamples != nil {
		base.AllowExamples = over.AllowExamples
	}
	return base
}

// AnyTool is the Tool of a built-in rule that matches every tool (#3402:
// a JIT judge fork runs none). No config layer can use it: ValidateLayer
// holds a configured tool to an exact name. A rule set holding it needs the
// PreToolUse matcher "*".
const AnyTool = "*"

// HasAnyTool reports whether rules hold an AnyTool rule.
func HasAnyTool(rules []Rule) bool {
	for _, r := range rules {
		if r.Tool == AnyTool {
			return true
		}
	}
	return false
}

// ToolNames returns the distinct tool names the rules match, sorted — the
// set the PreToolUse hook matcher must cover.
func ToolNames(rules []Rule) []string {
	seen := map[string]bool{}
	var out []string
	for _, r := range rules {
		if !seen[r.Tool] {
			seen[r.Tool] = true
			out = append(out, r.Tool)
		}
	}
	sort.Strings(out)
	return out
}

// Encode serialises rules for the hook command line. base64url keeps the
// argument free of shell metacharacters, so the command string needs no
// quoting beyond what it already has.
func Encode(rules []Rule) (string, error) {
	body, err := json.Marshal(rules)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(body), nil
}

// Decode is Encode's inverse.
func Decode(s string) ([]Rule, error) {
	body, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, err
	}
	var rules []Rule
	if err := json.Unmarshal(body, &rules); err != nil {
		return nil, err
	}
	return rules, nil
}

// MaxEnvBytes bounds one encoded rules variable on a backend process's
// environment. Linux caps a single environment string at 128 KiB
// (MAX_ARG_STRLEN); past it execve fails with E2BIG and the process would not
// start.
const MaxEnvBytes = 120 * 1024

// Fit keeps rules, in order, while the base64(JSON array) encoding stays
// within max bytes, and skips (drops) any rule that would push it over. A
// smaller later rule can still fit after a large one is skipped, so as many
// rules as possible survive (#2416). Sizes are computed incrementally from each
// rule's own JSON; the caller re-encodes the kept set for the real value.
// Generic so stop rules (internal/delegator/stoprule) share it.
func Fit[T any](rules []T, max int, name func(T) string) (kept []T, dropped []string, err error) {
	jsonLen := 2 // "[]"
	for _, r := range rules {
		body, merr := json.Marshal(r)
		if merr != nil {
			return nil, nil, merr
		}
		add := len(body)
		if len(kept) > 0 {
			add++ // comma
		}
		if (jsonLen+add)*4/3+2 > max {
			dropped = append(dropped, name(r))
			continue
		}
		jsonLen += add
		kept = append(kept, r)
	}
	return kept, dropped, nil
}
