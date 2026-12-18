// Command foci-codex-hook is the helper foci installs as a PreToolUse hook on
// every `codex app-server` it launches. It does two jobs.
//
// 1. Pretool rules (#3491). foci's configurable PreToolUse deny rules
// (internal/delegator/pretool, the same set a Claude Code session of the
// agent gets) arrive encoded in $FOCI_CODEX_PRETOOL_RULES on the app-server's
// environment, which codex passes on to this hook (verified live, codex-cli
// 0.169.0, also under shell_environment_policy.inherit="none"). A matching
// rule makes this binary emit permissionDecision "deny" with the rule's reason;
// codex skips the call and hands the model "Command blocked by PreToolUse
// hook: <reason>. Command: <command>" as the tool's error result (verified
// live, 0.169.0, for Bash and apply_patch).
//
// 2. Per-thread env routing. A shared app-server has ONE process environment,
// so FOCI_SOCK / FOCI_SESSION_KEY / BASH_ENV — which foci sets per session —
// are correct only for whichever session started the process. Every other
// session's bash tool calls would go out over the first session's exec bridge
// and land in the first session's chat, silently. session_id IS the codex
// thread id and does vary per thread on a shared app-server, so this binary
// looks up {env-dir}/{session_id}.json — written by foci when it bound that
// thread to a session — and rewrites the command to run under the right
// environment.
//
// It always exits 0. Codex FAILS OPEN on a hook that exits non-zero (other
// than 2), times out or prints malformed JSON: the call runs (verified live,
// 0.169.0). Only exit 2 or a "deny" decision blocks. So every failure path
// here degrades to "emit nothing", which leaves codex's own behaviour exactly
// as it would have been without the hook, and a broken rule set fails open as
// it does on Claude Code.
package main

import (
	"encoding/json"
	"flag"
	"io"
	"os"

	"foci/internal/delegator/pretool"
	"foci/internal/delegator/sessionenv"
)

// envDirFlag must match the flag internal/delegator/codex/hooks.go bakes into
// the hook command string. foci passes the directory explicitly rather than
// letting this binary resolve tempdir itself: the hook is a grandchild of
// foci-gw via codex, and an inherited FOCI_TMPDIR is not something to bet a
// silent misroute on.
const envDirFlag = "env-dir"

// rulesEnv names the environment variable carrying the encoded pretool rules
// (pretool.Encode). foci sets it on the app-server process, never on the hook
// command line: the command line is part of the hook's trust hash, so rules
// there would force a trust re-probe on every rule edit, and the process env
// is out of the agent's reach. Must match internal/delegator/codex rulesEnv.
const rulesEnv = "FOCI_CODEX_PRETOOL_RULES"

// hookInput is the subset of codex's PreToolUse envelope foci consumes.
// Verified against codex-cli 0.145.0 and 0.169.0. Bash and apply_patch both
// carry their text in tool_input.command (the patch body for apply_patch).
type hookInput struct {
	HookEventName string          `json:"hook_event_name"`
	SessionID     string          `json:"session_id"`
	Cwd           string          `json:"cwd"`
	ToolName      string          `json:"tool_name"`
	ToolInput     json.RawMessage `json:"tool_input"`
}

// command returns tool_input.command, or "" when absent.
func (in hookInput) command() string {
	var ti struct {
		Command string `json:"command"`
	}
	_ = json.Unmarshal(in.ToolInput, &ti)
	return ti.Command
}

// hookOutput is codex's PreToolUse decision envelope. permissionDecision
// "allow" is MANDATORY alongside updatedInput — codex rejects the rewrite
// outright otherwise ("PreToolUse hook returned updatedInput without
// permissionDecision:allow"). It does NOT bypass codex's approval flow:
// with approvalPolicy=untrusted an allow-plus-rewrite still raises
// item/commandExecution/requestApproval (verified live, 2 threads, 0.145.0),
// so foci's permission prompt and auto-approve rules keep running.
type hookOutput struct {
	HookSpecificOutput hookSpecificOutput `json:"hookSpecificOutput"`
}

// hookSpecificOutput is the decision itself. A deny carries
// permissionDecisionReason and no updatedInput.
type hookSpecificOutput struct {
	HookEventName            string        `json:"hookEventName"`
	PermissionDecision       string        `json:"permissionDecision"`
	PermissionDecisionReason string        `json:"permissionDecisionReason,omitempty"`
	UpdatedInput             *updatedInput `json:"updatedInput,omitempty"`
}

type updatedInput struct {
	Command string `json:"command"`
}

func main() {
	envDir := flag.String(envDirFlag, "", "directory holding per-thread session-env JSON files")
	flag.Parse()

	if out, ok := decide(os.Stdin, *envDir, decodeRules(os.Getenv(rulesEnv))); ok {
		_ = json.NewEncoder(os.Stdout).Encode(out)
	}
}

// decodeRules decodes the rules variable. Undecodable rules are ignored: a
// broken rule set must fail open rather than block every tool.
func decodeRules(encoded string) []pretool.Rule {
	if encoded == "" {
		return nil
	}
	rules, err := pretool.Decode(encoded)
	if err != nil {
		return nil
	}
	return rules
}

// decide reads one hook envelope and returns the decision to emit, or
// ok=false to stay silent. A matching pretool rule wins: the call is denied
// with the rule's reason, and no rewrite is needed. Otherwise a bound Bash call
// is rewritten to carry its session's env. Silence is the correct answer for
// every other case: a tool no rule denies and that is not Bash, a thread foci
// has no binding for, an unreadable or malformed env file, or a payload we
// can't parse.
func decide(r io.Reader, envDir string, rules []pretool.Rule) (hookOutput, bool) {
	var in hookInput
	if err := json.NewDecoder(r).Decode(&in); err != nil {
		return hookOutput{}, false
	}
	if len(rules) > 0 && in.ToolName != "" {
		// A when-check that fails open has no channel back to foci here:
		// codex keeps a hook's stdout to itself. It denies nothing, as on CC.
		if res := pretool.Match(rules, pretool.Call{Tool: in.ToolName, Input: in.ToolInput, Cwd: in.Cwd}); res.Rule != nil {
			return hookOutput{HookSpecificOutput: hookSpecificOutput{
				HookEventName:            "PreToolUse",
				PermissionDecision:       pretool.ActionDeny,
				PermissionDecisionReason: res.Rule.Reason,
			}}, true
		}
	}
	command := in.command()
	if in.ToolName != "Bash" || in.SessionID == "" || command == "" {
		return hookOutput{}, false
	}
	entry, err := sessionenv.Load(envDir, in.SessionID)
	if err != nil || entry.IsZero() {
		return hookOutput{}, false
	}
	wrapped := sessionenv.WrapCommand(command, entry)
	if wrapped == command {
		return hookOutput{}, false
	}
	return hookOutput{HookSpecificOutput: hookSpecificOutput{
		HookEventName:      "PreToolUse",
		PermissionDecision: "allow",
		UpdatedInput:       &updatedInput{Command: wrapped},
	}}, true
}
