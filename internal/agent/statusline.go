package agent

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"foci/internal/display"
	"foci/internal/modelinfo"
	"foci/internal/procx"
	"foci/internal/timeutil"
)

// The statusline is the configurable template that builds the per-message
// header an agent receives (the historical [meta] / [state] lines). It replaces
// the old hardcoded buildMetaPrefix / collectStateDashboard generators (#831).
//
// A template is a string with two interpolation forms:
//
//	{field}      — a built-in field from statuslineFields (below). Unknown names
//	               are left verbatim so typos are visible. {default} is not a
//	               field: it expands to DefaultStatuslineTemplate before
//	               rendering (expandStatuslineTemplate).
//	${command}   — run `sh -c command` and embed its stdout. Runs on EVERY turn,
//	               so it is bounded by a tight timeout + output cap and never
//	               blocks the turn: any failure embeds nothing.
//
// Rendering rules (these reproduce the old conditional behaviour without
// hardcoding it):
//  1. Conditional fields ({cost}, {tokens}, {state}, {todos}, …) carry
//     their own label and self-render to "" when their value is absent.
//  2. Runs of spaces are collapsed to one and each line is trimmed, so omitted
//     fields don't leave gaps.
//  3. A line that contains at least one placeholder, all of which rendered
//     empty, is dropped entirely — that is what makes the "[state]" line vanish
//     when every store is empty.
//
// A line with no placeholders (pure literal) is always kept.

// DefaultStatuslineTemplate is the header used when an agent has no `statusline`
// configured. The labels live here (editable); the conditional fields self-omit,
// rule 2 cleans the spacing, and rule 3 drops the "[state]" line when empty.
//
// prev_cost / prev_tokens are deliberately NOT in the default: surfacing a
// running cost/token figure on every turn nudges the agent toward rationing its
// own budget, which is not a goal we want it optimising for. The {cost}/{tokens}
// fields still exist (statuslineFields) for anyone who wants them via config.
//
// The [running] line lists the session's background work (#2127): a deploy or
// restart kills it, and the agent otherwise has to go and look.
//
// {human_gap} is in the [meta] line by Dick's ruling (2026-12-16, #3390: "add
// it to the default message metadata header too"). It carries its own label
// because it self-omits when the agent has no activity source wired.
const DefaultStatuslineTemplate = "[meta] time={time} gap={gap} {human_gap} model={model} via={via}\n[state] {state}\n[running] {running}\n[ask] {ask}"

// statuslineDefaultToken in a custom template expands to the whole default
// template, so a custom header can add lines to the default and keep every
// default line, including ones added later (#2127).
const statuslineDefaultToken = "{default}"

// expandStatuslineTemplate returns the template to render for a configured one:
// the default when empty, with any {default} replaced by the default template.
func expandStatuslineTemplate(tmpl string) string {
	if tmpl == "" {
		return DefaultStatuslineTemplate
	}
	return strings.ReplaceAll(tmpl, statuslineDefaultToken, DefaultStatuslineTemplate)
}

// Statusline command execution bounds. The command runs synchronously before
// every turn, so these are deliberately tight.
const statuslineCmdMaxBytes = 4096

// Vars, not consts, only so the timeout test can shorten them instead of
// waiting 5s of real time (#2351).
var (
	statuslineCmdTimeout  = 3 * time.Second
	statuslineCmdWaitKill = 2 * time.Second // force pipes closed if a child outlives the kill
)

// statuslineInputs carries everything the field providers need for one render.
type statuslineInputs struct {
	now        time.Time
	model      string
	platform   string
	sm         *sessionMeta
	agent      *Agent
	sessionKey string
}

// statuslineFirstMsg reports whether this is the first message of a session
// (no prior-turn cost/token data). The old buildMetaPrefix gated prev_cost AND
// prev_tokens on this single AND-condition; both fields key off it here so the
// behaviour is identical.
func statuslineFirstMsg(sm *sessionMeta) bool {
	return sm.prevCost == 0 && sm.prevInput == 0
}

// statuslineFields maps placeholder names to value providers. Composite fields
// (cost/tokens/state, and the per-store todos/tasks/scratchpad) carry their
// own label and self-omit; the *_raw / token-count fields are bare
// values that always render.
var statuslineFields = map[string]func(statuslineInputs) string{
	// Always-present meta fields (bare values; labels live in the template).
	"time": func(in statuslineInputs) string { return timeutil.Format(in.now) },
	// Normalised, because the value reaching here has three possible sources and
	// each spells the same model differently (#1629): the config/session setting
	// (`claude/claude-opus-5`, or a bare alias), and the backend's own id learned
	// from the JSONL watcher (`claude-opus-5`). Which one wins is positional —
	// ResolveModelEffort falls back to the agent-level name until the first turn
	// completes — so one session showed `opus`, then `claude-opus-5`, then
	// `claude/claude-opus-5` across four consecutive messages with no model change.
	//
	// Normalize collapses the provider-qualified and bare forms onto the registry's
	// leaf key, which is the "what actually ran" answer and the one that matters for
	// a cost or behaviour post-mortem.
	//
	// It does NOT collapse a bare alias (`opus` stays `opus`), and deliberately so:
	// that difference is not cosmetic. Before the first turn completes foci has not
	// been told which concrete model the alias resolved to, and mapping it here
	// would mean hardcoding a guess that goes stale every time Anthropic moves an
	// alias. The alias IS the honest answer at that moment.
	//
	// Safe as a pure display change: nothing parses this field — it exists only in
	// DefaultStatuslineTemplate.
	"model": func(in statuslineInputs) string { return modelinfo.Normalize(in.model) },
	"via":   func(in statuslineInputs) string { return in.platform },
	"gap": func(in statuslineInputs) string {
		if in.sm.lastMessageTime.IsZero() {
			return "none"
		}
		return display.FormatDuration(in.now.Sub(in.sm.lastMessageTime))
	},

	// Time since the human last wrote to this agent, in ANY of its sessions
	// (#3390). {gap} cannot answer that: it counts every message, and cron
	// prompts, keepalives, wakes and system notices arrive in the human's own
	// chat. An agent that read a silence length off its own apparatus told its
	// human "27 days of silence" when it had been three (polaris #33).
	//
	// The source is the human-gated stamp the idle gates already use
	// (last_user_activity_at, written only for interactive platform turns or a
	// request declared human; plus the runner's in-process receipts), maxed
	// over every session of the agent: a human has several chats, so pinning
	// one would undercount. On a human's own message it reads ~0s, since that
	// message is already stamped when the header is built.
	//
	// Labelled and conditional: "human_gap=none" when no human interaction is
	// recorded, "" when the agent has no source wired at all (unknown is not
	// "none").
	"human_gap": func(in statuslineInputs) string {
		if in.agent == nil {
			return ""
		}
		last, ok, wired := in.agent.lastHumanActivity()
		if !wired {
			return ""
		}
		if !ok {
			return "human_gap=none"
		}
		// Clamp: the stamp is taken at dispatch, after the receipt time a queued
		// message renders as {time}, so it can be later than now. FormatDuration
		// would print the absolute value, a false gap.
		d := in.now.Sub(last)
		if d < 0 {
			d = 0
		}
		return "human_gap=" + display.FormatDuration(d)
	},

	// Conditional composite fields (label baked in; empty on absence).
	"cost": func(in statuslineInputs) string {
		if statuslineFirstMsg(in.sm) {
			return ""
		}
		return "prev_cost=" + formatCost(in.sm.prevCost)
	},
	"tokens": func(in statuslineInputs) string {
		if statuslineFirstMsg(in.sm) {
			return ""
		}
		return fmt.Sprintf("prev_tokens=in:%d/out:%d/cR:%d/cW:%d",
			in.sm.prevInput, in.sm.prevOutput, in.sm.prevCacheRead, in.sm.prevCacheWrite)
	},
	"state": func(in statuslineInputs) string { return in.agent.stateDashboardBody(in.sessionKey) },
	// Paused-ask reminder (addressed to the agent, who reads the statusline):
	// renders only while an ask is paused, so rule 3 drops its template line
	// otherwise. Names the ask id so the agent knows what's still waiting.
	"ask": func(in statuslineInputs) string {
		if in.agent == nil || in.agent.AskRouter == nil || in.agent.AskRouter.IsPaused == nil {
			return ""
		}
		if !in.agent.AskRouter.IsPaused(in.sessionKey) {
			return ""
		}
		reqID := ""
		if in.agent.AskRouter.PendingForSession != nil {
			reqID = in.agent.AskRouter.PendingForSession(in.sessionKey)
		}
		return fmt.Sprintf("⏸ ask %s paused — user replies routing to you as normal turns, not answering it (/resume to restore)", reqID)
	},

	// Background work (#2127): {running} joins the three, each self-omits.
	"running":     func(in statuslineInputs) string { return in.agent.statusRunning(in.sessionKey) },
	"subagents":   func(in statuslineInputs) string { return in.agent.statusSubagents(in.sessionKey) },
	"bg_commands": func(in statuslineInputs) string { return in.agent.statusBgCommands(in.sessionKey) },
	"spawns":      func(in statuslineInputs) string { return in.agent.statusSpawns(in.sessionKey) },

	// Granular per-store fields (label baked in; self-omit individually).
	"todos":      func(in statuslineInputs) string { return in.agent.statusTodos(in.sessionKey) },
	"tasks":      func(in statuslineInputs) string { return in.agent.statusTasks(in.sessionKey) },
	"scratchpad": func(in statuslineInputs) string { return in.agent.statusScratchpad(in.sessionKey) },

	// Bare/raw fields (always render; no label, no self-omission).
	"cost_raw":    func(in statuslineInputs) string { return formatCost(in.sm.prevCost) },
	"tokens_in":   func(in statuslineInputs) string { return strconv.Itoa(in.sm.prevInput) },
	"tokens_out":  func(in statuslineInputs) string { return strconv.Itoa(in.sm.prevOutput) },
	"cache_read":  func(in statuslineInputs) string { return strconv.Itoa(in.sm.prevCacheRead) },
	"cache_write": func(in statuslineInputs) string { return strconv.Itoa(in.sm.prevCacheWrite) },
}

// lastHumanActivity is the agent-wide time of the last genuine human
// interaction (#3390), whether one is recorded, and whether any source is
// wired: the runner's LastUserActivity when set, else the session index's
// per-agent max.
func (a *Agent) lastHumanActivity() (last time.Time, ok, wired bool) {
	if a.LastUserActivityFn != nil {
		last, ok = a.LastUserActivityFn()
		return last, ok, true
	}
	if a.SessionIndex != nil && a.AgentID != "" {
		last, ok = a.SessionIndex.LastUserActivityForAgent(a.AgentID)
		return last, ok, true
	}
	return time.Time{}, false, false
}

// MetaStatus returns the status chips for a session that platforms with a
// structured meta channel (the app provider's `meta` frame) render instead of
// the text [meta] header: the human-readable gap since the previous message.
func (a *Agent) MetaStatus(sessionKey string) (gap string) {
	if sm := a.snapshotSessionMeta(sessionKey); !sm.lastMessageTime.IsZero() {
		gap = display.FormatDuration(time.Since(sm.lastMessageTime))
	}
	return
}

// warnedStatuslineFields tracks unknown field names already logged, so an
// unknown placeholder in a static template warns once per process, not per turn.
var warnedStatuslineFields sync.Map

func (a *Agent) warnUnknownStatuslineField(name string) {
	if _, loaded := warnedStatuslineFields.LoadOrStore(name, true); !loaded {
		a.logger().Warnf("statusline: unknown field {%s} — left verbatim; check the statusline config", name)
	}
}

// renderStatusline renders a template against the turn inputs. See the package
// doc comment above for the syntax and the three rendering rules.
func (a *Agent) renderStatusline(ctx context.Context, tmpl string, in statuslineInputs) string {
	lines := strings.Split(tmpl, "\n")
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		rendered, placeholders, nonEmpty := a.renderStatuslineLine(ctx, line, in)
		if placeholders > 0 && nonEmpty == 0 {
			continue // rule 3: every placeholder on this line rendered empty
		}
		out = append(out, collapseStatuslineSpaces(rendered)) // rule 2
	}
	return strings.Join(out, "\n")
}

// renderStatuslineLine renders one template line, returning the rendered text,
// the number of placeholders it contained, and how many rendered non-empty.
func (a *Agent) renderStatuslineLine(ctx context.Context, line string, in statuslineInputs) (string, int, int) {
	var b strings.Builder
	b.Grow(len(line))
	placeholders, nonEmpty := 0, 0

	for i := 0; i < len(line); {
		// ${command} — executable embedding.
		if line[i] == '$' && i+1 < len(line) && line[i+1] == '{' {
			rel := strings.IndexByte(line[i+2:], '}')
			if rel < 0 {
				b.WriteByte(line[i])
				i++
				continue
			}
			cmd := line[i+2 : i+2+rel]
			val := a.runStatuslineCommand(ctx, cmd)
			placeholders++
			if val != "" {
				nonEmpty++
			}
			b.WriteString(val)
			i = i + 2 + rel + 1
			continue
		}

		// {field} — built-in field.
		if line[i] == '{' {
			rel := strings.IndexByte(line[i+1:], '}')
			if rel < 0 {
				b.WriteByte(line[i])
				i++
				continue
			}
			name := line[i+1 : i+1+rel]
			if fn, ok := statuslineFields[name]; ok {
				val := fn(in)
				placeholders++
				if val != "" {
					nonEmpty++
				}
				b.WriteString(val)
			} else {
				a.warnUnknownStatuslineField(name)
				b.WriteString(line[i : i+1+rel+1]) // leave "{name}" verbatim
			}
			i = i + 1 + rel + 1
			continue
		}

		b.WriteByte(line[i])
		i++
	}
	return b.String(), placeholders, nonEmpty
}

// runStatuslineCommand runs `sh -c command` with a tight timeout and output cap.
// Any failure (non-zero exit, timeout, not-found) returns "" — the statusline
// degrades silently and never blocks the turn. Stdout newlines are flattened to
// spaces so a multi-line script can't break the single-line statusline.
func (a *Agent) runStatuslineCommand(ctx context.Context, command string) string {
	if strings.TrimSpace(command) == "" {
		return ""
	}
	cctx, cancel := context.WithTimeout(ctx, statuslineCmdTimeout)
	defer cancel()

	// procx.Spawn strips the foci-secrets group from the child and puts it in
	// its own process group.
	// Operator: the statusline command is operator-authored and typically pipes
	// the operator's own tools (jq, mdq, ...).
	// Interpreter pinned absolute, environment left Operator — see the same
	// note in internal/command/builtins.go. This one runs EVERY turn, so a
	// shadowed "sh" would execute on every statusline refresh.
	cmd := procx.Spawn(cctx, procx.Operator, "/bin/sh", "-c", command)
	// WaitDelay forces the pipes closed shortly after the context is cancelled,
	// so a grandchild that inherits stdout can't hang the turn (the backstop for
	// the case a per-turn timeout alone can't cover).
	cmd.WaitDelay = statuslineCmdWaitKill

	out, err := cmd.Output()
	if err != nil {
		a.logger().Debugf("statusline command %q failed: %v", command, err)
		return ""
	}
	s := strings.TrimRight(string(out), "\n")
	if len(s) > statuslineCmdMaxBytes {
		s = s[:statuslineCmdMaxBytes]
		// Don't split a multibyte rune at the cut.
		for len(s) > 0 && !utf8.ValidString(s) {
			s = s[:len(s)-1]
		}
	}
	return strings.ReplaceAll(s, "\n", " ")
}

// collapseStatuslineSpaces collapses runs of spaces to a single space and trims
// the line (rule 2). It only touches ' ' so emoji and other content are intact.
func collapseStatuslineSpaces(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}
