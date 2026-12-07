package ccstream

import (
	"foci/internal/delegator/pretool"
)

// ---------------------------------------------------------------------------
// No-tools sessions (#3402): a JIT memory judge fork
//
// A JIT judge fork (StartOptions.NoTools) answers one question from the
// conversation it was forked from and must run no tool. It launches with the
// parent's exact tool list (--tools/--allowedTools unchanged): the tool
// definitions head the prompt-cache prefix, so a changed list would make the
// fork miss its parent's cache and rewrite the whole prefix (tested
// 2026-12-07: --disallowedTools removes tools from the init list). The
// tools are refused instead by noToolsRules, one PreToolUse deny rule for
// every tool (matcher "*"), ahead of the agent's own rules. Start refuses a
// no-tools launch when the hook cannot be installed. The agent layer also
// stops the fork at its first tool call.
// ---------------------------------------------------------------------------

// noToolsRuleName names the deny-every-tool rule.
const noToolsRuleName = "jit_judge_no_tools"

// NoToolsRefusal is the tool result a no-tools session's model gets.
const NoToolsRefusal = "Tools are disabled in this session: it is a background check that must answer in text only. Reply with the answer the prompt asks for."

// noToolsRules are the PreToolUse rules of a no-tools session. They are not
// part of any config layer, so no config can disable them.
func noToolsRules() []pretool.Rule {
	return []pretool.Rule{{Name: noToolsRuleName, Tool: pretool.AnyTool, Action: pretool.ActionDeny, Reason: NoToolsRefusal}}
}
