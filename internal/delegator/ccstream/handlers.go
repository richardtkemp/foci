package ccstream

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/ratelimit"
	"foci/internal/timeutil"
	"foci/internal/toolformat"
)

const (
	// syntheticModel is CC's sentinel model for an assistant message it produced
	// WITHOUT an API call. It has no pricing, so costing it warns.
	syntheticModel = "<synthetic>"
	// syntheticNoResponseText is CC's fixed text for such a message when the
	// agent had nothing to say (a NO_RESPONSE keepalive/proactive tick, a
	// compaction resume). Mirrors one of platform.silencingSentinels; duplicated
	// here because a delegator backend must not import the platform layer.
	syntheticNoResponseText = "No response requested."
)

// prefixedModel qualifies a bare CC model id with its provider.
//
// The prefix is a constant, not a parameter: this is the Claude Code backend,
// so every model it reports is Anthropic's. It WAS a parameter, and unparam
// flagged it once #1880 phase C added enough call sites to trip the threshold —
// every one of them, including the pre-existing three, passed "claude".
func prefixedModel(model string) string {
	const prefix = "claude"
	if model == "" {
		return ""
	}
	// Never prefix the synthetic sentinel: a provider-prefixed "<synthetic>" is
	// meaningless, and — critically — it defeats every downstream exact-match
	// guard (turn_delegated.go's session-model poison filter, SessionModel's
	// fallback, modelinfo.IsSynthetic's zero-cost skip). A prefixed sentinel
	// recorded as the session model relaunches CC with `--model <synthetic>`,
	// which errors into another synthetic result — the self-perpetuating brick
	// the 2026-07-13 keepalive incident documents. Keep the sentinel bare.
	if model == syntheticModel {
		return model
	}
	return prefix + "/" + model
}

// isSyntheticNoResponse reports whether m is CC's synthetic no-response
// placeholder: the sentinel model carrying nothing but that exact text. Keyed on
// BOTH the model and the text so a genuine reply that merely quotes the phrase,
// or a real [[NO_RESPONSE]] the agent emits (which has a real model and cost),
// is never dropped.
func isSyntheticNoResponse(m BetaMessage) bool {
	if m.Model != syntheticModel {
		return false
	}
	var text strings.Builder
	for _, block := range m.Content {
		if block.Type == "tool_use" {
			return false // real work in the turn — not a bare no-response
		}
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return strings.TrimSpace(text.String()) == syntheticNoResponseText
}

// syntheticSessionLimitText returns the text of m when it is CC's synthetic
// usage-limit message, else "": the sentinel model carrying "You've hit your
// session limit …", "… weekly limit …" or any other "hit your <kind> limit"
// (#2488), or any other message of CC's own limit family (ccLimitPrefixes):
// "You're out of usage credits · resets …", "Your org is out of usage · add
// funds to continue", "You've hit your team's shared budget" (#3262). CC
// builds all of them when the plan limit rejected a call and usage credits
// could not cover it. The "<model> requires usage credits" message is left
// out: it is a model block (#3106, syntheticModelBlockText). Only the
// synthetic sentinel model is read, never a real reply, so a reply that
// merely discusses limits cannot close the gate (#1238). Unlike a direct-API
// 429 or 402, this arrives as an assistant message on the stream, not as an
// API error, so the delegated backend detects it here to engage the
// rate-limit gate.
func syntheticSessionLimitText(m BetaMessage) string {
	s := syntheticText(m)
	if syntheticLimitRe.MatchString(s) {
		return s
	}
	if isCCLimitText(s) && !syntheticModelBlockRe.MatchString(s) {
		return s
	}
	return ""
}

// syntheticModelBlockRe matches CC's "<model> requires usage credits" text
// (model_requires_usage_credits, CC 2.1.325, #3106), e.g. "Fable 5 requires
// usage credits. Switch to another model, or manage usage credits at <url>,
// to continue." The pattern is CC's own matcher for this message, read from
// the 2.1.325 binary: a model family at the start, an optional version of up
// to 40 characters, then the phrase. "Fast mode requires usage credits" and
// "You're out of usage credits" are other messages and do not match (the
// second is a limit, ccLimitPrefixes, #3262).
var syntheticModelBlockRe = regexp.MustCompile(`^(?:Fable|Haiku|Mythos|Opus|Sonnet)(?: [^\x{00B7}\n]{1,40})? requires usage credits\b`)

// syntheticModelBlockText returns the text of m when it is CC's synthetic
// "<model> requires usage credits" message, else "". As for limits, only the
// synthetic sentinel model is read, never a real reply.
func syntheticModelBlockText(m BetaMessage) string {
	s := syntheticText(m)
	if syntheticModelBlockRe.MatchString(s) {
		return s
	}
	return ""
}

// syntheticText is the trimmed text of m when m is a synthetic-model message
// with no tool_use block, else "".
func syntheticText(m BetaMessage) string {
	if m.Model != syntheticModel {
		return ""
	}
	var text strings.Builder
	for _, block := range m.Content {
		if block.Type == "tool_use" {
			return ""
		}
		if block.Type == "text" {
			text.WriteString(block.Text)
		}
	}
	return strings.TrimSpace(text.String())
}

// noteSyntheticNotice adds s, the text of a top-level message CC synthesised
// itself, to the open turn's notice (#3352). It reports false, and records
// nothing, when no foci turn is open.
func (b *Backend) noteSyntheticNotice(s string) bool {
	b.turnMu.Lock()
	defer b.turnMu.Unlock()
	if !b.turnActive {
		return false
	}
	if b.turnNotice.Len() > 0 {
		b.turnNotice.WriteString("\n\n")
	}
	b.turnNotice.WriteString(s)
	b.logger().Infof("synthetic message held as the turn's notice, not the agent's reply (%d bytes)", len(s))
	return true
}

// usageIsZero reports a message that billed nothing: no input, cache or output.
func usageIsZero(u TokenUsage) bool {
	return u.InputTokens == 0 && u.CacheReadInputTokens == 0 &&
		u.CacheCreationInputTokens == 0 && u.OutputTokens == 0
}

// OnAssistant handles assistant messages from CC's stdout.
//
// Sub-agent messages (ParentToolUseID != nil) are filtered out of the
// turn-state updates and handler callbacks below — sub-agents run their own
// turn via the Agent tool, and their text / tool_use blocks belong to the
// sub-agent's transcript rather than the parent turn the caller is
// observing. Without this guard, sub-agent text would fire OnText onto the
// parent's StreamingSink (rendering nested text twice) and sub-agent
// tool_use blocks would fire OnToolStart onto the parent tracker. Model /
// usage tracking is already gated on isTopLevel to protect the primary
// model name from subagent haiku overrides.
func (b *Backend) OnAssistant(msg *AssistantMessage) {
	b.touchActivity()
	isTopLevel := msg.ParentToolUseID == nil
	if isTopLevel {
		b.quietOnAsk("assistant message") // a gentle stop's next ask (#3372)
	}

	// Refused credentials: start the re-login (#2863). The gate single-flights
	// this with the OnResult and stderr sites.
	if detail, ok := assistantAuthFailure(msg); ok {
		b.fireAuthFailure(detail)
	}

	// Before any filtering: every guard below this point drops messages for
	// reasons that have nothing to do with what was billed.
	b.checkCacheWriteSplit(msg)
	// The stream names which main-thread calls this process made; their
	// usage is booked from the main transcript (ccbook.go). The frame's uuid
	// rides along: a refusal fallback's retraction names those uuids (#2255).
	// A call that failed (an auth error, a failed local command) cost
	// nothing and may have no transcript line (a failed /compact has none):
	// it books at $0 (#3002, #3211).
	if isTopLevel {
		e := ccEvent{kind: ccNamed, id: msg.Message.ID, turn: b.openTurnRowID(), uuid: msg.UUID, at: time.Now()}
		if assistantFailedNoCost(msg) {
			e.failed = failedCallLine(msg, e.at)
		}
		b.ledger.Load().enqueue(e)
		if msg.Message.Model != syntheticModel {
			b.turnMu.Lock()
			b.turnModelReplied = true
			b.turnMu.Unlock()
		}
	}

	// CC's synthetic "No response requested." placeholder is a no-API-call turn,
	// not a real reply: drop it here so it never records the (unpriced, warning-
	// triggering) <synthetic> model, appends to the turn text, reaches delivery,
	// or logs. touchActivity above still runs — a NO_RESPONSE keepalive tick did
	// happen, so liveness/keepalive timing should reflect it.
	if isTopLevel && isSyntheticNoResponse(msg.Message) {
		return
	}

	// A synthetic session-limit message is a signal, not a reply. The reset hint
	// is optional; shared policy supplies the usage fallback when it is absent.
	if isTopLevel {
		if s := syntheticSessionLimitText(msg.Message); s != "" {
			signal := ratelimit.Signal{Kind: ratelimit.KindUsage, Detail: s}
			if parsed, ok := parseSessionLimitReset(s, timeutil.Now()); ok {
				signal = parsed
			}
			b.fireSessionLimit(signal)
			return
		}
		// The session's model needs usage credits (#3106): a model block,
		// not a time limit, so it does not close the gate. The agent stops
		// sending this session turns until its model changes, and posts one
		// notice; the frame itself is not a reply.
		if s := syntheticModelBlockText(msg.Message); s != "" {
			if b.onModelBlocked != nil {
				b.onModelBlocked(b.startOpts.SessionKey, s)
			}
			return
		}
		// The model is gone: the turn goes on at idle, on the model name the
		// conversation was remembered for (#3508).
		b.noteModelGone(msg)
		// Any other text CC synthesised itself ("API Error: Can't reach the
		// API server ...", after its retries) is CC's notice, not the
		// agent's reply (#3352; Dick 2026-12-13: "catch every synthetic
		// message to send as system"). Inside a foci turn it is held for the
		// result (TurnResult.Notice), never streamed as agent text. With no
		// turn open there is no result to carry it, so it is delivered as
		// before.
		if s := syntheticText(msg.Message); s != "" && b.noteSyntheticNotice(s) {
			return
		}
	}

	// Block-type breakdown for diagnostics — distinguishes "model
	// produced text but it didn't reach delivery" from "model produced
	// no text block at all" when investigating delivery gaps.
	if isTopLevel {
		var textBlocks, toolUseBlocks, thinkingBlocks, totalTextBytes int
		for _, block := range msg.Message.Content {
			switch block.Type {
			case "text":
				textBlocks++
				totalTextBytes += len(block.Text)
			case "tool_use":
				toolUseBlocks++
			case "thinking":
				thinkingBlocks++
			}
		}
		stopReason := ""
		if msg.Message.StopReason != nil {
			stopReason = *msg.Message.StopReason
		}
		b.logger().Debugf("OnAssistant: text_blocks=%d tool_use_blocks=%d thinking_blocks=%d text_bytes=%d stop_reason=%s",
			textBlocks, toolUseBlocks, thinkingBlocks, totalTextBytes, stopReason)
	}

	// A message that made no API call (the <synthetic> model, or usage all
	// zero) says nothing about the context fill or the model, so it must not
	// replace the last real call's: OnResult hands that fill to compaction, and
	// a zero there skips auto-compaction for the turn (#2167). The early drops
	// above catch the two known synthetic texts; this covers the rest.
	synthetic := msg.Message.Model == syntheticModel
	b.mu.Lock()
	if isTopLevel && msg.Message.Model != "" && !synthetic {
		b.learnModelLocked(msg.Message.Model)
	}
	realCall := isTopLevel && !synthetic && !usageIsZero(msg.Message.Usage)
	if realCall {
		u := msg.Message.Usage
		b.lastUsage = &u
	}
	b.mu.Unlock()

	// A real top-level call is the agent layer's cache-warmth evidence
	// (#2509): report its usage now, mid-turn, not only at the result.
	if realCall {
		b.turnMu.Lock()
		turn := b.turnEvents
		b.turnMu.Unlock()
		u := msg.Message.Usage
		turn.ReportModelUsage(delegator.TurnUsage{
			InputTokens:              u.InputTokens,
			OutputTokens:             u.OutputTokens,
			CacheCreationInputTokens: u.CacheCreationInputTokens,
			CacheReadInputTokens:     u.CacheReadInputTokens,
		})
	}

	// Delivery callbacks come from the session-scoped SessionEvents — never
	// nil after first AttachSessionEvents, so text/tool blocks always have
	// somewhere to go regardless of per-turn TurnEvents state. This is what
	// kills the "text block dropped: handler nil" failure mode at backend
	// layer; see TODO #747.
	se := b.sessionEvents.Load()

	if !isTopLevel {
		// Surface sub-agent text as blockquoted intermediate replies so
		// the user can follow sub-agent progress. Tool_use blocks are not
		// delivered — the parent tracker owns tool visibility — but they are
		// reported through OnSubagentTool as the subagent's activity (#2960).
		//
		// Route via OnSubagentText (carrying the parent tool_use id as the
		// group key) when the consumer supports it — that lets the platform
		// attach a rolling "Hide this" control and delete the group on demand.
		// Fall back to OnText for consumers without subagent support.
		groupKey := ""
		if msg.ParentToolUseID != nil {
			groupKey = *msg.ParentToolUseID
		}
		// A subagent calling the Agent tool spawns a grandchild (#1554). This
		// block is the one event carrying both the nested Agent id and the
		// spawner's group, and it precedes the nested task_started, so record the
		// parentage now: the task_* events that follow carry none.
		for _, block := range msg.Message.Content {
			if block.Type == "tool_use" && block.Name == "Agent" {
				b.registerNestedAgent(block.ID, groupKey)
			}
		}
		// A BACKGROUND grandchild's text is tagged with its OWN Agent id, a group
		// the app never opened (verified live). Attribute it to the depth-1 chit
		// it belongs to; if no ancestor is known, drop it rather than let the
		// client open a provisional chit for a nested agent.
		if ancestor, nested := b.topLevelAncestor(groupKey); nested {
			if ancestor == "" {
				b.logger().Debugf("subagent text dropped: nested group=%s has no resolved ancestor", groupKey)
				if b.typingFunc != nil {
					b.typingFunc(true)
				}
				return
			}
			groupKey = ancestor
		}
		if se != nil {
			for _, block := range msg.Message.Content {
				// A subagent's tool call is its activity too: the app's Stop
				// view summarises it (#2960). Not delivered as text.
				if block.Type == "tool_use" && se.OnSubagentTool != nil {
					se.OnSubagentTool(groupKey, block.Name, string(block.Input))
					continue
				}
				if block.Type != "text" || block.Text == "" {
					continue
				}
				switch {
				case se.OnSubagentText != nil:
					// Raw text; the label rides SubagentStart, and blockquote is a
					// per-platform choice applied in the renderer, not here.
					se.OnSubagentText(groupKey, block.Text, b.runIndexForGroup(groupKey))
				case se.OnText != nil:
					se.OnText(block.Text)
				}
			}
		}
		// Keep typing indicator alive during sub-agent work.
		if b.typingFunc != nil {
			b.typingFunc(true)
		}
		return
	}

	// Separate this message's text from any text already accumulated by PRIOR
	// assistant messages in this turn (segments split by tool calls) with a
	// blank line — otherwise pre-tool-call narration glues onto the next
	// segment (e.g. "...correctly.Καλημέρα"). Text blocks WITHIN a single
	// message are still concatenated directly: the model may split one sentence
	// across blocks ("Hello " + "world!"). See TODO #819.
	b.turnMu.Lock()
	needSep := b.turnText.Len() > 0
	b.turnMu.Unlock()

	for _, block := range msg.Message.Content {
		switch block.Type {
		case "text":
			b.turnMu.Lock()
			if block.Text != "" {
				if needSep {
					b.turnText.WriteString("\n\n")
					needSep = false
				}
				b.turnText.WriteString(block.Text)
			}
			b.turnMu.Unlock()

			if se != nil && se.OnText != nil {
				se.OnText(block.Text)
			}

		case "tool_use":
			if se != nil && se.OnToolStart != nil {
				inputStr := string(block.Input)
				se.OnToolStart(block.ID, block.Name, inputStr)
			}

			// Track background work for status reporting AND the pending-work gate
			// (spec §4). Agent-tool subagents and run_in_background Bash both
			// outlive their turn and drive a task_notification / autonomous run on
			// completion, so both must count toward Pending(). A synchronous Bash
			// completes inside the turn and is not tracked.
			if block.Name == "Agent" {
				desc := delegator.ExtractToolDescription(block.Input)
				model, subagentType := delegator.ExtractAgentModel(block.Input)
				b.agents.AddEntry(delegator.TrackedSubagent{ID: block.ID, Description: desc,
					Kind: delegator.SubagentKindAgent, Model: model, SubagentType: subagentType})
				// Stash the label + prompt by the Agent tool_use_id (= the stable
				// groupKey) so the first task_started can bind the reactivation run
				// state (#1355) and, when the PreToolUse hook never fires, supply
				// the task_started fallback SubagentStart's content (#1425) — the
				// hook path normally reads label/prompt straight off its own
				// payload, but the fallback has only the native task_started event
				// (no prompt field), so it needs this stash instead.
				b.setAgentLabel(block.ID, desc)
				b.setAgentPrompt(block.ID, delegator.ExtractAgentPrompt(block.Input))
				// A FOREGROUND subagent's assistant text never reaches the parent
				// stdout stream, so mark its (always-started) transcript tail to
				// forward TEXT as well as usage. Arm HERE — the earliest,
				// race-free point: the model emits this tool_use before the task
				// can start, so expectForeground is set before task_started. A
				// background subagent is still tailed (for usage, #1880) but its
				// text already streams, so it must NOT be marked (double-delivery).
				if !delegator.ExtractAgentBackground(block.Input) {
					b.subagentTails().expectForeground(block.ID)
				}
			} else if block.Name == "Bash" && delegator.ExtractBashBackground(block.Input) {
				// Label it with the call's own description, as the foreground
				// tool line is (#2735); the generic label only when it has none.
				desc := delegator.ExtractToolDescription(block.Input)
				if desc == "" {
					desc = "background command"
				}
				b.agents.AddEntry(delegator.TrackedSubagent{ID: block.ID, Description: desc,
					Kind: delegator.SubagentKindCommand, Command: toolformat.FullCommand(block.Name, block.Input)})
			} else if block.Name == "Bash" {
				b.noteMainShellCall(block.ID)
			} else if block.Name == "SendMessage" {
				// A SendMessage can target a subagent (keyed by task_id == the
				// SendMessage `to`) in either of two states (#1419):
				//  - STILL RUNNING (task_started seen, not yet completed): CC never
				//    refires task_started for this case (verified live) — there is no
				//    later event to hang the prompt on, so surface it immediately as a
				//    mid-run OnSubagentPrompt at the run's CURRENT index. No new chit.
				//  - ALREADY ENDED (#1355): stash the message; the reactivation's
				//    task_started (which bumps runIndex and emits a fresh SubagentStart)
				//    follows this block in the stream and consumes the stash.
				if to, msg := delegator.ExtractSendMessage(block.Input); to != "" {
					if run, active := b.activeRunForTask(to); active {
						b.logger().Infof("subagent_prompt signal=send_message group=%s run=%d", run.groupKey, run.runIndex)
						if se := b.sessionEvents.Load(); se != nil && se.OnSubagentPrompt != nil {
							se.OnSubagentPrompt(run.groupKey, msg, run.runIndex)
						}
					} else {
						b.stashResumePrompt(to, msg)
					}
				}
			}

		case "thinking":
			// Thinking blocks are informational; optionally log.
		}
	}

	// Restart typing indicator if the turn hasn't ended.
	if msg.Message.StopReason == nil || *msg.Message.StopReason != "end_turn" {
		if b.typingFunc != nil {
			b.typingFunc(true)
		}
	}
}

// OnResult handles a result message. Under the idle-keyed lifecycle a result
// is NOT the turn boundary — it is one internal ask cycle's accounting. CC
// mints 0, 1 or N results per logical turn (a "now" steer aborts the current
// ask and adds one; a steer landing mid-tool folds and adds none; results are
// withheld while background agents run), so the result is stashed (latest
// wins; output tokens accumulate across cycles) and the turn completes when
// CC's session_state_changed:idle arrives — see onSessionIdle.
//
// Its cost is not computed here: every call is booked by the ledger adapter
// (ccbook.go), to which the result hands CC's cumulative modelUsage as the
// figure its remainder is measured against.
//
// Legacy fallback: when CC has emitted no session-state events this session
// (env unset, older binary), complete on the result as the pre-idle design
// did. See docs/WIRING.md → "Idle-keyed turn completion".
func (b *Backend) OnResult(msg *ResultMessage) {
	b.touchActivity()
	b.quietOnResult() // a gentle stop's ask has ended (#3372)
	b.dropUnregisteredShellCalls()
	var stop string
	if msg.StopReason != nil {
		stop = *msg.StopReason
	}
	b.ledger.Load().enqueue(ccEvent{kind: ccResultEv, mu: msg.ModelUsage, running: b.agents.Pending(), stop: stop})
	b.checkModelUsageMonotonic(msg.ModelUsage)
	b.logSuggestionExpected()

	b.turnMu.Lock()
	turnActive := b.turnActive
	turnText := b.turnText.String()
	notice := b.turnNotice.String()
	b.turnMu.Unlock()

	// Build TurnResult. Prefer turnText (accumulated from all assistant
	// messages in the turn) over msg.Result (which only contains the last
	// segment). Multi-segment turns (text → tool → text) need the full text.
	// CC's own notice (#3352) ends the text, so a caller that reads only Text
	// (a spawn, sync HTTP) still gets it; Notice names that part.
	text := turnText
	if notice != "" {
		if text != "" {
			text += "\n\n"
		}
		text += notice
	}
	if text == "" {
		text = msg.Result
	}

	// Detect an auth failure surfaced as an error result and trigger automated
	// re-login (#843). Firing here and on the subprocess exit path is safe — the
	// re-login gate single-flights. The match reads the result, which holds the
	// error, not the turn text: earlier text may only quote a login message
	// (#2863). The turn text is the fallback for a result with no text.
	authText := msg.Result
	if authText == "" {
		authText = text
	}
	if msg.IsError && isAuthFailure(authText) {
		b.fireAuthFailure(authText)
	}
	b.reportLoginExpiry(msg.CredentialExpiresAt)

	// Determine model from lastModel — the id the process last named: the
	// system/init message, a top-level assistant message (subagent models are
	// excluded), or a get_context_usage response; a CONFIRMED set_model clears
	// it until one of those restates the new id, so a turn that follows a /model
	// switch whose refresh failed reports "" (never the stale pre-switch id).
	// Use per-call usage from the last assistant message (not the result's
	// accumulated total) — this matches what the tmux watcher reports and gives
	// compaction the actual context window fill, not a sum of all calls.
	b.mu.Lock()
	resultModel := b.lastModel
	lastUsage := b.lastUsage
	b.lastUsage = nil // reset for next turn
	closing := b.closing
	b.mu.Unlock()

	// Pick context window from ModelUsage deterministically: prefer the
	// entry matching resultModel (the primary model from assistant messages);
	// otherwise take the largest context window to avoid spurious compaction
	// from subagent models (e.g. haiku) winning the random map iteration.
	if usage, ok := msg.ModelUsage[resultModel]; ok {
		b.mu.Lock()
		b.contextWindow = usage.ContextWindow
		b.mu.Unlock()
	} else {
		var bestCW int
		for _, usage := range msg.ModelUsage {
			if usage.ContextWindow > bestCW {
				bestCW = usage.ContextWindow
			}
		}
		if bestCW > 0 {
			b.mu.Lock()
			b.contextWindow = bestCW
			b.mu.Unlock()
		}
	}

	// Input/cache come from the last assistant message — the FINAL call's
	// context fill, which compaction needs (not a sum of all calls). Fall back
	// to the result's own usage if no assistant messages were seen. These are
	// display and sizing figures only: the turn's cost is the ledger's.
	turnUsage := &delegator.TurnUsage{
		InputTokens:              msg.Usage.InputTokens,
		OutputTokens:             msg.Usage.OutputTokens,
		CacheCreationInputTokens: msg.Usage.CacheCreationInputTokens,
		CacheReadInputTokens:     msg.Usage.CacheReadInputTokens,
	}
	if lastUsage != nil {
		turnUsage.InputTokens = lastUsage.InputTokens
		turnUsage.CacheCreationInputTokens = lastUsage.CacheCreationInputTokens
		turnUsage.CacheReadInputTokens = lastUsage.CacheReadInputTokens
		// Output is the run's own total (result.usage, this ask cycle's main
		// loop) unless the last message reports more: the stream's last
		// message carries an early placeholder, never revised (#721).
		turnUsage.OutputTokens = max(lastUsage.OutputTokens, msg.Usage.OutputTokens)
	}

	result := &delegator.TurnResult{
		Text:   text,
		Notice: notice,
		Model:  prefixedModel(resultModel),
		Usage:  turnUsage,
	}

	// Stash this cycle's result; the turn's output is the sum across cycles,
	// while text (turnText spans the whole turn), tool count, model and
	// input/cache (the FINAL cycle's context fill — what compaction needs) are
	// latest-wins. A fresh result also satisfies any pre-answer re-dispatch
	// that was holding the turn open at idle.
	b.turnMu.Lock()
	b.turnCalls++
	cycle := b.turnCalls
	b.turnOutputTokens += result.Usage.OutputTokens
	result.Usage.OutputTokens = b.turnOutputTokens
	b.stashedResult = result
	b.stashedResultMsg = msg
	// CC answers the interrupt of foci's own Close with this result, before it
	// exits (live, 2.1.354: terminal_reason aborted_tools or
	// aborted_streaming). It stays set for the turn: CC may still run a
	// message it had queued, and that ask's success is not the turn's
	// (#3511). An ask that finished as the close began reports "success".
	if closing && msg.Subtype == "error_during_execution" {
		b.turnCutByClose = true
	}
	b.redispatchInFlight = false
	stateSeen := b.stateEventsSeen
	b.turnMu.Unlock()

	b.logger().Debugf("OnResult: stashed ask-cycle result (turn_active=%v cycle=%d textlen=%d out_total=%d)",
		turnActive, cycle, len(text), result.Usage.OutputTokens)
	b.logger().Debugf("turn_lifecycle event=result_stash cycle=%d turn_active=%v subtype=%s textlen=%d out_total=%d",
		cycle, turnActive, msg.Subtype, len(text), result.Usage.OutputTokens)

	// A non-success result (error_during_execution — includes a user /stop
	// interrupt, per Backend.Interrupt/SendInterrupt; error_max_turns;
	// error_max_budget_usd; error_max_structured_output_retries) means this
	// ask cycle was cut short. Any subagent this cycle spawned in the
	// background is now orphaned exactly like the finalizeExit case just
	// below (subprocess gone: pending agents can never complete) — except
	// here the PROCESS survives, only the current ask aborted, so
	// finalizeExit's ClearAll() never runs. Without this, an interrupted
	// background subagent's tracker entry sits pending for the full
	// defaultAgentMaxAge (2h), blocking the session via the sink-delivery
	// gate (#767) and the pending-work gate (spec §4) the whole time — clutch
	// #1350, 2026-07-17: a /stop mid-subagent-spawn wedged the session for
	// ~29 minutes waiting on a task_notification that never arrived because
	// the subagent it was tracking had already been killed by the interrupt.
	if msg.Subtype != "" && msg.Subtype != "success" {
		b.agents.ClearAll()
	}

	if !turnActive {
		// Autonomous turn (no foci turn open — e.g. a background-agent or Bash
		// completion triggers a task-notification run). Its text already
		// delivered via the always-live SessionEvents; nothing to complete.
		return
	}

	if !stateSeen {
		// CC is not emitting session-state events — no idle will ever come.
		// Complete on the result, the pre-idle-keyed behaviour (including the
		// pre-answer verification gate, which normally runs at idle).
		b.turnMu.Lock()
		warned := b.fallbackWarned
		b.fallbackWarned = true
		turn := b.turnEvents
		b.turnMu.Unlock()
		if !warned {
			b.logger().Warnf("no session_state_changed events from CC (CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS unset or unsupported); falling back to complete-on-result — steers folded mid-turn may complete early")
		}
		if b.leaveGoneModel() || b.tryPreAnswerRedispatch(turn, result) {
			return
		}
		b.completeTurn("result-fallback")
	}
}

// OnSystem handles system messages (init, status, compact_boundary, etc.).
func (b *Backend) OnSystem(subtype string, raw json.RawMessage) {
	b.touchActivity()
	switch subtype {
	case "init":
		var init InitMessage
		if err := json.Unmarshal(raw, &init); err != nil {
			b.logger().Warnf("drop init message (unmarshal failed): %v — WaitReady will stall", err)
			return
		}
		// A fresh session's transcript starts with this process.
		if lg := b.ledger.Load(); lg != nil {
			lg.book.setVersion(init.ClaudeCodeVersion)
			if path, err := b.transcriptPath(b.workDir, init.SessionID); err == nil {
				lg.startMainTail(path, 0)
			}
		}
		b.mu.Lock()
		b.sessionID = init.SessionID
		b.initMsg = &init
		b.permMode = init.PermissionMode
		b.learnModelLocked(init.Model)
		b.mu.Unlock()
		b.checkPermissionMode(init.PermissionMode, init.Model)
		// So an expectation violation can be tied to the CC update behind it.
		b.expectations().NoteVersion(b.logger(), expectBackend, init.ClaudeCodeVersion)
		b.readyOnce.Do(func() { close(b.readyCh) })
		if b.onSessionReady != nil {
			b.onSessionReady(init.SessionID)
		}

	case "permission_denied":
		b.onPermissionDenied(raw)

	case "status":
		var status StatusMessage
		if err := json.Unmarshal(raw, &status); err != nil {
			b.logger().Warnf("drop status message (unmarshal failed): %v — compaction-start waiter may stall", err)
			return
		}
		if status.Status != nil && *status.Status == "compacting" {
			// Signal any armed compaction start waiter (one-shot).
			b.turnMu.Lock()
			sch := b.compactStartCh
			b.compactStartCh = nil
			b.turnMu.Unlock()
			if sch != nil {
				select {
				case sch <- struct{}{}:
				default:
				}
			}
		}
		if status.CompactResult != nil && *status.CompactResult == "failed" {
			// CC tried to compact and could not: resolve the wait now with
			// the failure, so the idle that follows does not report it as a
			// decline ("Nothing to compact", #3281).
			b.turnMu.Lock()
			err, resolved := b.signalCompactionFailed(status.CompactError)
			b.turnMu.Unlock()
			if resolved {
				b.logger().Infof("compaction: CC reported compact_result=failed: %v", err)
			}
		}

	case "compact_boundary":
		var cb CompactBoundaryMessage
		if err := json.Unmarshal(raw, &cb); err != nil {
			b.logger().Warnf("drop compact_boundary message (unmarshal failed): %v — compaction-done waiter may stall", err)
			return
		}
		b.ledger.Load().enqueue(ccEvent{kind: ccBoundaryEv, turn: b.openTurnRowID()})
		// Resolve any armed compaction waiter with success. This also makes
		// the following idle's abort check (signalCompactionAbort) a no-op —
		// see resolveCompactionWait.
		b.turnMu.Lock()
		b.resolveCompactionWait(nil)
		b.turnMu.Unlock()

	case "session_state_changed":
		// CC's authoritative run-loop boundary (opt-in via
		// CLAUDE_CODE_EMIT_SESSION_STATE_EVENTS=1, set at launch). `running`
		// fires at run() entry; `idle` fires at run() exit, AFTER the held-back
		// result flush — it is the turn-completion signal. See OnResult and
		// docs/WIRING.md → "Idle-keyed turn completion".
		var ss SessionStateMessage
		if err := json.Unmarshal(raw, &ss); err != nil {
			b.logger().Warnf("drop session_state_changed (unmarshal failed): %v — turn completion may fall to the orchestrator timeout", err)
			return
		}
		b.turnMu.Lock()
		b.stateEventsSeen = true
		b.ccRunning = ss.State == "running"
		turnActive := b.turnActive
		autonomousOpen := false
		var triggers []string
		if ss.State == "running" {
			// Whatever ended while idle is what this run (if CC opened it) is
			// reacting to; a foci-initiated run starts the next collection afresh.
			triggers = b.idleRetiredTasks
			b.idleRetiredTasks = nil
		}
		if ss.State == "running" && !turnActive && b.onAutonomousOpen != nil {
			// CC opened a run foci didn't (autonomous: background-agent
			// completion, task-notification, continuation). Adopt it as a
			// first-class turn. Enqueue the open so it fires off turnMu but still
			// synchronously on this reader goroutine (via drainEdgeCallbacks
			// below, before the next stream event is read) — so the streaming
			// sink is registered with no early deltas lost (#1261). The tasks
			// that ended since the last run are its triggers (#2093).
			open := b.onAutonomousOpen
			// Until open has adopted the run (or found a foci turn owns it),
			// the run is neither a turn nor pending work: it counts as an
			// autonomous run about to start (AwaitingAutonomousRun, #3322).
			b.autonomousOpening = true
			b.edgeCallbacks = append(b.edgeCallbacks, func() {
				defer func() {
					b.turnMu.Lock()
					b.autonomousOpening = false
					b.turnMu.Unlock()
				}()
				// Nobody asked for this run. CC reads the switch when the run
				// ends, so this is in time (#2922).
				b.setPromptSuggestions(false)
				open(triggers)
			})
			autonomousOpen = true
		}
		b.turnMu.Unlock()
		b.drainEdgeCallbacks()
		b.logger().Debugf("turn_lifecycle event=session_state state=%s turn_active=%v autonomous_open=%v triggers=%v", ss.State, turnActive, autonomousOpen, triggers)
		if ss.State == "idle" {
			// If a compaction wait is still armed at idle, no compact_boundary
			// arrived — the backend declined to compact (e.g. "Not enough
			// messages to compact"). Unblock WaitForCompaction now so the
			// caller doesn't stall out the full timeout with the session's
			// inbox held (#1267). A real compaction fires compact_boundary
			// before idle, which already cleared the wait, so this no-ops there.
			b.turnMu.Lock()
			b.signalCompactionAbort()
			b.turnMu.Unlock()
			b.onSessionIdle()
		}
		b.quietOnState(ss.State) // a gentle stop (#3372)

	case "task_started", "task_progress", "task_notification":
		var task TaskEvent
		if err := json.Unmarshal(raw, &task); err != nil {
			b.logger().Warnf("drop %s message (unmarshal failed): %v — task tracker may not clear", subtype, err)
			return
		}
		switch subtype {
		case "task_started":
			// Bind or advance the reactivation run state (#1355). The FIRST
			// task_started binds the run — run 1's SubagentStart is NORMALLY
			// hook-driven (fires earlier, at the Agent tool_use itself), but the
			// PreToolUse hook drops for ~7% of background subagents (#1423), so
			// this also emits a FALLBACK start, guarded by markSubagentStarted so
			// exactly one goes out regardless of which signal wins the race
			// (#1425). A SUBSEQUENT task_started for the same task_id is a
			// SendMessage resume: re-Add to the tracker so the activity chip
			// re-opens, and emit a fresh SubagentStart for the new run so the app
			// draws a new chit — unconditional, since no hook exists for
			// SendMessage. groupKey stays the ORIGINAL Agent tool_use_id (the
			// subagent's text keeps it as parent_tool_use_id across resumes), so all
			// runs collapse into one continuous view.
			//
			// A nested (depth >= 2) subagent gets neither (#1554). Its tail below
			// still runs, for its calls. Without this, onTaskStarted would find no
			// label stash and rehydrate it from the meta sidecar as a spurious
			// "reactivation" chit whenever the sidecar was already on disk.
			//
			// It also names the TAIL (#2056). A resumed run's task_started carries
			// the SendMessage tool_use id, and keying the tail by it booked every
			// run after the first on its own subagent_turn row under that id, so
			// subagent_id stopped naming the subagent (#1946) and cost per
			// delegation read short. Key the tail by the subagent's own group key
			// instead, the same one its task_notification finalizes. Only a task
			// neither branch identifies keeps the raw id, as it did before.
			//
			// A reactivation's tail reads from byte 0; the ledger adapter books
			// each call once, and none billed before this process launched, so
			// the earlier runs are not booked again (#2057, #2087).
			b.recordTaskDesc(task.TaskID, task.Description)
			tailKey := task.ToolUseID
			nestedKey, nested := b.nestedTask(task.TaskID, task.ToolUseID)
			if nested {
				tailKey = nestedKey
				b.logger().Infof("subagent_start suppressed=nested group=%s task_id=%s", nestedKey, task.TaskID)
			} else if run, reactivated, prompt := b.onTaskStarted(task.TaskID, task.ToolUseID); reactivated {
				tailKey = run.groupKey
				b.agents.Add(run.groupKey, run.label)
				// Unconditional start, but still recorded: a run rehydrated after a
				// restart has no run-1 mark, and without one its end would be
				// suppressed below as a group never opened.
				b.markSubagentStarted(run.groupKey)
				b.logger().Infof("subagent_reactivate task_id=%s group=%s run=%d", task.TaskID, run.groupKey, run.runIndex)
				if se := b.sessionEvents.Load(); se != nil && se.OnSubagentStart != nil {
					se.OnSubagentStart(run.groupKey, run.label, prompt, run.runIndex)
				}
			} else if run != nil {
				tailKey = run.groupKey
				if !b.markSubagentStarted(run.groupKey) {
					b.logger().Infof("subagent_start signal=task_started_fallback group=%s run=%d (PreToolUse hook missing/late)", run.groupKey, run.runIndex)
					if se := b.sessionEvents.Load(); se != nil && se.OnSubagentStart != nil {
						se.OnSubagentStart(run.groupKey, run.label, prompt, run.runIndex)
					}
				}
			}
			// The tracker keys by tailKey (groupKey, or a background Bash's
			// tool_use_id); stop_task needs the task_id (#2138).
			if !nested {
				b.recordTaskID(tailKey, task.TaskID)
			}
			// Start tailing EVERY subagent's transcript, foreground or
			// background: the tail is the only source of its completed USAGE
			// (the parent stream never finalises output_tokens, #1880).
			// maybeStart's recorded foreground flag (wantText) decides only
			// whether the tail ALSO forwards TEXT — a foreground subagent's text
			// never reaches the parent stream (CC filters it), a background
			// one's already does. The foreground flag is not consulted when
			// stopping: the tail ends at task_notification for both kinds.
			// NARRATE EVERY OUTCOME (#1934). Each of the three ways this can
			// decline to tail was previously silent, so "no usage for that
			// subagent" was indistinguishable from "no subagent ran" — which
			// cost a full day of probing a production system one 100-second
			// experiment at a time.
			switch {
			case task.ToolUseID == "" || task.TaskID == "":
				b.logger().Debugf("subagent tail: NOT started, task_started missing ids (tool_use_id=%q task_id=%q)",
					task.ToolUseID, task.TaskID)
			case task.TaskType == taskTypeBash:
				// task_started also fires for run_in_background Bash, which has no
				// agent transcript: a tail would poll a path that never appears for
				// subagentTailFileWait (#1935). Skip ONLY the known non-agent kind:
				// an unknown kind still tails, because a wasted 60s tail is cheap
				// and a skipped real subagent silently loses its usage.
				b.logger().Debugf("subagent tail: NOT started, task_type=%s is a background Bash task, no transcript (tool_use_id=%s task_id=%s)",
					task.TaskType, task.ToolUseID, task.TaskID)
			case task.TaskType == taskTypeWorkflow:
				// A Workflow run has no transcript at agent-<task_id>.jsonl
				// either: its agents write under subagents/workflows/<run id>/,
				// which the Workflow's PostToolUse names (workflow_tail.go).
				b.logger().Debugf("subagent tail: NOT started, task_type=%s: its agents are read from the run's transcript dir (tool_use_id=%s task_id=%s)",
					task.TaskType, task.ToolUseID, task.TaskID)
				b.subagentTails().expectWorkflow(task.ToolUseID)
			default:
				path := b.subagentTranscriptPath(task.TaskID)
				if path == "" {
					b.logger().Debugf("subagent tail: NOT started, no transcript path for task_id=%s (session id or workdir unknown)",
						task.TaskID)
					break
				}
				b.logger().Debugf("subagent tail: starting for group=%s task_id=%s tool_use_id=%s path=%s",
					tailKey, task.TaskID, task.ToolUseID, path)
				b.subagentTails().maybeStart(tailKey, path)
			}
		case "task_notification":
			if !isTerminalTaskStatus(task.Status) {
				b.logger().Debugf("task_notification status=%q is not terminal, ignored (task_id=%s tool_use_id=%s)",
					task.Status, task.TaskID, task.ToolUseID)
			} else {
				b.forgetTaskDesc(task.TaskID)
				// A nested (depth >= 2) subagent finishing (#1554). Stop its OWN tail
				// (keyed by its own group key, not the id this event carries, which
				// is a SendMessage's on a resumed run, #2056) and nothing else: it was
				// never Add()ed to the tracker and opened no chit, so there is no entry
				// to retire and no end to send, and its spawner's group is still
				// running and must be neither finalized nor tail-stopped.
				if nestedKey, nested := b.nestedTask(task.TaskID, task.ToolUseID); nested {
					b.subagentTails().finalize(nestedKey)
					b.logger().Infof("subagent_end suppressed=nested group=%s task_id=%s", nestedKey, task.TaskID)
					break
				}
				// The task's true end, for foreground AND background alike (a
				// background Agent tool_use resolves at launch, so its PostToolUse end
				// is premature; this fires at actual completion). EVERY terminal status
				// ends it, not only "completed" (#2022): a background Bash that exits
				// non-zero arrives as "failed", and a TaskStop'd or killed task as
				// "stopped", carrying the task's own tool_use_id. That is also why a
				// TaskStop tool_use no longer decrements the tracker itself: it used to
				// (count-based, on the belief that no notification follows a stop),
				// and would now retire a second, unrelated entry. Map task_id -> the
				// stable groupKey + runIndex (#1355): a resumed run's task_notification
				// carries the SendMessage tool_use_id, NOT the group key, so ending on
				// task.ToolUseID would close a group the app never opened. Fall back to
				// the raw tool_use_id (runIndex 0) only when task_started was missed.
				// endRunForTask also flips the run inactive (#1419): a SendMessage
				// arriving AFTER this point (before any reactivation) must stash for
				// the eventual resume, not try to surface immediately.
				//
				// RESOLVED FIRST because the tracker removal below needs it: groupKey is
				// exactly the key every Add site uses — the Agent tool_use id (:246), the
				// background Bash tool_use id (:267), or the same stable groupKey on a
				// reactivation (:687) — so it is the one value that identifies the entry.
				groupKey, runIndex := task.ToolUseID, 0
				if run := b.endRunForTask(task.TaskID); run != nil {
					groupKey, runIndex = run.groupKey, run.runIndex
				}
				// A task ending while no turn runs is what CC's next autonomous run
				// reacts to: collect it as that run's trigger (#2093).
				if groupKey != "" {
					b.turnMu.Lock()
					if !b.turnActive {
						b.idleRetiredTasks = append(b.idleRetiredTasks, groupKey)
						b.idleRetiredAt = time.Now()
					}
					b.turnMu.Unlock()
				}
				// Retire the entry this notification NAMES, not merely one of them
				// (#1770). The count-based RemoveOne this replaces was justified by the
				// gate reading only a count — true, but the count is self-correcting
				// only while every Add is balanced by exactly one completion, and the
				// max-age prune breaks that BY DESIGN: it drops an entry whose
				// completion is still to come. That late completion then retired an
				// unrelated, still-running entry and released the spec-§4 inject gate
				// underneath it. Observed 2026-08-21 — two ~45-minute background
				// commands against the 30-minute backstop.
				//
				// No count-based fallback when the id is unknown: an unmatched id means
				// the entry was already pruned or never tracked, and decrementing
				// something else is the bug. The cost of matching nothing is that a
				// genuinely missed Add lingers until its own prune, which holds the
				// gate — the safe direction, since the gate exists to stop a system
				// turn beginning mid-run (#1068).
				//
				// groupKey == "" is the one case that still decrements blind: a
				// notification carrying neither a tool_use id nor a resolvable task_id
				// names nothing, so there is no better information to act on. The same
				// emptiness already suppresses OnSubagentEnd below, and the 2026-08-21
				// notifications were fully identified (group=toolu_…), so this fallback
				// does not reopen the defect.
				removed := false
				if groupKey != "" {
					removed = b.agents.Remove(groupKey)
					b.forgetTaskID(groupKey)
				} else {
					removed = b.agents.RemoveOne()
				}
				if !removed && b.agents.Pending() == 0 {
					// Nothing tracked at all: the resolved state is already "no
					// subagents running", so clear any stale indicator.
					b.agents.NotifyIdle()
				}
				if groupKey != "" {
					// The real end for BOTH kinds, and the only safe place to stop a
					// BACKGROUND tail: its Agent PostToolUse fired at launch, before
					// CC had written a byte of the transcript (#1924). Drains any
					// lines appended right before completion.
					b.subagentTails().finalize(groupKey)
					b.subagentTails().finalizeWorkflow(groupKey)
					// End only a group this backend opened (#2010). CC notifies for
					// every task kind, but only an Agent run sends a SubagentStart: a
					// background Bash — the main thread's own, or one CC auto-
					// backgrounded inside a subagent — never does, so its end closed
					// a group the app never had. The tracker removal above still
					// runs for it.
					if !b.subagentStartEmitted(groupKey) {
						b.logger().Infof("subagent_end suppressed=never_started status=%s group=%s task_id=%s",
							task.Status, groupKey, task.TaskID)
						break
					}
					b.logger().Infof("subagent_end signal=task_notification status=%s group=%s run=%d", task.Status, groupKey, runIndex)
					if se := b.sessionEvents.Load(); se != nil && se.OnSubagentEnd != nil {
						se.OnSubagentEnd(groupKey, runIndex)
					}
				}
			}
		}

	case "api_retry":
		// CC retries its own API calls (unbounded under the retry watchdog,
		// env.go), and says so on the MAIN thread only. Logged at INFO and
		// handed to the agent layer, which shows it as the app's ephemeral
		// "retrying" activity — never a RetryNotice, so Telegram/Discord stay
		// silent (#2260).
		b.handleAPIRetry(raw)

	case "hook_response":
		// PostToolUse / PostToolUseFailure hook completions. Parsed and
		// dispatched to the sessions SessionEvents.OnToolEnd via the
		// helper defined in hooks.go.
		b.handleHookResponse(raw)

	case "model_refusal_fallback":
		// CC can swap a session's model mid-process, silently: a safeguard
		// flags the primary model's turn (stop_reason "refusal") and CC
		// retries once on a fallback model. Nothing else in foci.log records
		// this — the per-turn cost INFO line just starts naming a different
		// model, which reads as normal output (#1968). This is the ONLY
		// wire event carrying the fact, and its `content` is the ONLY place
		// that states which model refused and which it switched to in
		// prose (structured fields give the model IDs; the WHY — the
		// refusal category — is comparatively terse). It is logged at INFO
		// (Dick, 2026-10-06 on #2200: a known, expected event), shown in the
		// session's chat so the user knows which model is now answering, and
		// handed to the ledger, which books the refused attempt — in no
		// transcript — by its refusal billing rather than as unexplained
		// overhead. Its retracted_message_uuids also reach the ledger
		// (#2255): the adapter retracts the named calls they match, so a
		// retracted attempt is not awaited for a line that may never come.
		var mrf ModelRefusalFallbackMessage
		if err := json.Unmarshal(raw, &mrf); err != nil {
			b.logger().Warnf("drop model_refusal_fallback message (unmarshal failed): %v — model switch will go unlogged", err)
			return
		}
		scope := mrf.Scope
		if scope == "" {
			scope = "session" // absent on older CLIs; "session" is the documented default
		}
		sessionID := mrf.SessionID
		if sessionID == "" {
			b.mu.Lock()
			sessionID = b.sessionID
			b.mu.Unlock()
		}
		category := ""
		if mrf.APIRefusalCategory != nil {
			category = *mrf.APIRefusalCategory
		}
		b.logger().Infof("model_refusal_fallback session=%s scope=%s from_model=%s to_model=%s category=%s retracted=%d content=%q",
			sessionID, scope, mrf.OriginalModel, mrf.FallbackModel, category, len(mrf.RetractedMessageUUIDs), mrf.Content)
		r := &ccRefusal{model: mrf.OriginalModel, fallback: mrf.FallbackModel, category: category,
			retracted: mrf.RetractedMessageUUIDs}
		if mrf.RequestID != nil {
			r.requestID = *mrf.RequestID
		}
		b.ledger.Load().enqueue(ccEvent{kind: ccRefusalEv, turn: b.openTurnRowID(), refusal: r})
		if b.onModelFallback != nil {
			b.onModelFallback(b.startOpts.SessionKey, FormatModelFallbackNotice(scope, mrf.OriginalModel, mrf.FallbackModel, category))
		}

	case "elicitation_complete":
		// CC re-broadcasts an MCP server's elicitation_complete notification
		// when a URL-mode flow was completed externally. Match by
		// elicitation_id and auto-accept so the user doesn't have to click
		// Done after already finishing in the browser.
		var done ElicitationCompleteMessage
		if err := json.Unmarshal(raw, &done); err != nil {
			b.logger().Warnf("drop elicitation_complete message (unmarshal failed): %v — URL elicitation will not auto-resolve", err)
			return
		}
		b.OnElicitationComplete(&done)
	}
}

// OnPermissionRequest handles can_use_tool control requests from CC.
// Dispatches to tool-specific handlers (e.g. AskUserQuestion) or the
// standard permission prompt flow.
func (b *Backend) OnPermissionRequest(msg *PermissionRequest) {
	b.touchActivity()
	b.handleToolRequest(msg)
}

// OnControlResponse handles responses to our control requests (e.g. initialize,
// get_context_usage). Routes to pending waiters by request_id.
//
// For fresh sessions (no --resume), CC responds to the initialize control
// request with a control_response rather than emitting a system/init message.
// When we detect the initialize response, we close readyCh so WaitReady
// unblocks.
func (b *Backend) OnControlResponse(raw json.RawMessage) {
	b.touchActivity()
	var env controlResponseInbound
	if err := json.Unmarshal(raw, &env); err != nil {
		b.logger().Debugf("unmarshal control_response: %v", err)
		return
	}
	reqID := env.Response.RequestID
	if reqID == "" {
		return
	}
	if b.logSuggestionSwitchAnswer(reqID, &env) {
		return
	}

	// Check if this is the response to our initialize request.
	b.mu.Lock()
	isInit := b.initReqID != "" && reqID == b.initReqID
	if isInit {
		b.initReqID = "" // consume — only match once
	}
	b.mu.Unlock()
	if isInit {
		b.readyOnce.Do(func() { close(b.readyCh) })
	}

	b.pendingControlMu.Lock()
	ch, ok := b.pendingControls[reqID]
	if ok {
		delete(b.pendingControls, reqID)
	}
	b.pendingControlMu.Unlock()
	if ok {
		select {
		case ch <- raw:
		default:
		}
	}
}

// OnUnknownControlRequest refuses a control_request subtype foci does not
// handle. Before #2168 these were logged at debug and never answered; if CC was
// blocked on the reply, the turn hung until CC's own timeout (if any).
func (b *Backend) OnUnknownControlRequest(reqID, subtype string) {
	b.logger().Warnf("unknown control_request subtype %q req_id=%s — refusing with an error response", subtype, reqID)
	if reqID == "" {
		return // nothing to answer
	}
	msg := fmt.Sprintf("foci does not support control_request subtype %q", subtype)
	if err := b.writer.SendControlError(reqID, msg); err != nil {
		b.logger().Warnf("unknown control_request %q req_id=%s: error response not sent: %v", subtype, reqID, err)
	}
}

// OnControlCancelRequest handles CC cancelling a pending control request.
func (b *Backend) OnControlCancelRequest(reqID string) {
	b.touchActivity()
	b.handleControlCancel(reqID)
}

// OnKeepAlive handles heartbeat events. Touches activity so the idle/timeout
// tracker sees the stream as alive during periods where CC is blocked (e.g.
// waiting for a permission prompt response) and not emitting work events.
//
// NOTE: As of CC 1.x, keep_alive frames are only sent on WebSocket transports
// (remote control sessions). In --pipe mode (stdin/stdout, which foci uses),
// CC never sends keep_alive — so this handler is effectively dead code.
// The idle tracker must be kept alive by other means (e.g. touchActivity on
// permission request arrival). See also runKeepAlive which sends keep_alive
// TO CC (also a no-op: CC silently ignores them in pipe mode).
func (b *Backend) OnKeepAlive() {
	b.touchActivity()
}

// promptSuggestionEnv is the variable CC checks when a turn ends, before it
// starts a suggestion (2.1.314). apply_flag_settings can set it at runtime, which
// is the only per-turn switch that works on our account (#2922, measured live):
//   - promptSuggestionEnabled in apply_flag_settings: CC accepts it, and forks
//     continue, because print mode reads that setting once at launch;
//   - set_prompt_suggestions_paused: acknowledged, and forks continue, because it
//     sits behind a server flag that is off.
const (
	promptSuggestionEnv = "CLAUDE_CODE_ENABLE_PROMPT_SUGGESTION"
	promptSuggestionOff = "false"
	// On is "true", not empty (#2931). CC skips a suggestion when the
	// rate-limit status is not "allowed", unless this value is exactly true,
	// which also passes "allowed_warning". A subscription's seven-day window
	// warns from 75% and stays there until it resets, so an empty value (read
	// as unset) gave no suggestion at all for days: measured live on 7 Nov at
	// allowed_warning, empty forked 0 times in 5 turns and true after each.
	// foci's own usage gate (suggestionUsageAllowsLocked) replaces CC's: the
	// switch goes off at the configured limit, and on "rejected".
	promptSuggestionOn = "true"
)

// defaultPromptSuggestionMaxUsage is the usage percent limit for a turn that
// wants a prediction but names no limit. It is not the config default: that
// is 0, off (#2951), and a limit of 0 never reaches here because the agent
// sends PromptSuggestion false instead.
const defaultPromptSuggestionMaxUsage = 90

// setPromptSuggestions records what this turn wants and writes the switch.
// A session launched without --prompt-suggestions has no switch, so nothing
// is written.
func (b *Backend) setPromptSuggestions(want bool) {
	b.setPromptSuggestionsLimit(want, 0)
}

// setPromptSuggestionsLimit is setPromptSuggestions with the turn's usage
// limit; maxUsage <= 0 keeps the last one.
func (b *Backend) setPromptSuggestionsLimit(want bool, maxUsage int) {
	if !b.promptSuggestions {
		return
	}
	b.suggestMu.Lock()
	defer b.suggestMu.Unlock()
	b.suggestWanted = want
	if maxUsage > 0 {
		b.suggestMaxUsage = maxUsage
	}
	b.applyPromptSuggestionsLocked()
}

// applyPromptSuggestionsLocked writes the switch when its value changes: on
// while the turn wants a prediction and the usage gate allows it (#2931).
// Called under suggestMu, after a turn's decision or a rate-limit event.
func (b *Backend) applyPromptSuggestionsLocked() {
	on := b.suggestWanted
	if on {
		if ok, why := b.suggestionUsageAllowsLocked(); !ok {
			on = false
			if b.suggestionsOn.Load() {
				b.logger().Debugf("prompt suggestion held off: %s", why)
			}
		}
	}
	if b.suggestionsOn.Swap(on) == on {
		return
	}
	b.writePromptSuggestionSwitch(on)
}

// suggestionUsageAllowsLocked is the usage gate: no prediction once the
// highest reported window is at or above the turn's limit, or the account is
// rejected. Below it the switch's "true" also passes CC's own
// allowed_warning skip, by Dick's ruling (Q24, 7 Nov: "override below default
// 90%"). why describes the state either way.
func (b *Backend) suggestionUsageAllowsLocked() (ok bool, why string) {
	limit := b.suggestMaxUsage
	if limit <= 0 {
		limit = defaultPromptSuggestionMaxUsage
	}
	top, window := 0.0, ""
	now := float64(timeutil.Now().Unix())
	for w, r := range b.windowUsage {
		if r.resetsAt > 0 && r.resetsAt <= now {
			continue
		}
		if r.util > top || window == "" {
			top, window = r.util, w
		}
	}
	pct := top * 100
	desc := fmt.Sprintf("usage %.0f%% (%s), limit %d%%, rate limit status %s", pct, orUnknown(window), limit, orUnknown(b.rateLimitStatus))
	if b.rateLimitStatus == "rejected" {
		return false, desc
	}
	return pct < float64(limit), desc
}

// windowReading is one rate-limit window's last utilization (0-1) and its
// reset time (unix seconds, 0 when not reported).
type windowReading struct {
	util     float64
	resetsAt float64
}

func orUnknown(s string) string {
	if s == "" {
		return "unknown"
	}
	return s
}

// noteRateLimitForSuggestions records a rate_limit_event for the usage gate
// and re-applies the switch: CC reads it when the run ends, so a crossing
// mid-turn is in time.
func (b *Backend) noteRateLimitForSuggestions(info RateLimitInfo) {
	if !b.promptSuggestions || info.Status == "" {
		return
	}
	b.suggestMu.Lock()
	defer b.suggestMu.Unlock()
	b.rateLimitStatus = info.Status
	// Overage is paid usage past the plan, not a plan window: its
	// utilization says nothing about how near the plan's limit is.
	if info.RateLimitType != "" && !strings.HasPrefix(info.RateLimitType, "overage") {
		if b.windowUsage == nil {
			b.windowUsage = make(map[string]windowReading)
		}
		var r windowReading
		if info.Utilization != nil {
			r.util = *info.Utilization
		}
		if info.ResetsAt != nil {
			r.resetsAt = *info.ResetsAt
		}
		b.windowUsage[info.RateLimitType] = r
	}
	b.applyPromptSuggestionsLocked()
}

// raisePromptSuggestions turns the switch on for user input folding into a
// running run. It never lowers it: a fold from elsewhere (a spawn steer) says
// nothing about the run it joins.
func (b *Backend) raisePromptSuggestions(inj delegator.Inject) {
	if inj.PromptSuggestion {
		b.setPromptSuggestionsLimit(true, inj.PromptSuggestionMaxUsage)
	}
}

// writePromptSuggestionSwitch sends the switch and logs it. CC's answer is
// logged by OnControlResponse through suggestionControls (#2931).
func (b *Backend) writePromptSuggestionSwitch(on bool) {
	value := promptSuggestionOff
	if on {
		value = promptSuggestionOn
	}
	reqID := newRequestID()
	b.pendingControlMu.Lock()
	if b.suggestionControls == nil {
		b.suggestionControls = make(map[string]bool)
	}
	b.suggestionControls[reqID] = on
	b.pendingControlMu.Unlock()
	err := b.writer.SendControl(reqID, &ApplyFlagSettingsRequest{
		Subtype:  "apply_flag_settings",
		Settings: map[string]any{"env": map[string]string{promptSuggestionEnv: value}},
	})
	if err != nil {
		b.pendingControlMu.Lock()
		delete(b.suggestionControls, reqID)
		b.pendingControlMu.Unlock()
		b.logger().Warnf("prompt suggestion switch on=%v not written: %v", on, err)
		return
	}
	b.logger().Debugf("prompt suggestion switch on=%v sent (%s=%q, request %s)", on, promptSuggestionEnv, value, reqID)
}

// logSuggestionSwitchAnswer logs CC's answer to a switch write, and reports
// whether reqID was one.
func (b *Backend) logSuggestionSwitchAnswer(reqID string, env *controlResponseInbound) bool {
	b.pendingControlMu.Lock()
	on, ok := b.suggestionControls[reqID]
	delete(b.suggestionControls, reqID)
	b.pendingControlMu.Unlock()
	if !ok {
		return false
	}
	if env.Response.Subtype != "success" {
		b.logger().Warnf("prompt suggestion switch on=%v: CC answered %s: %s", on, env.Response.Subtype, env.Response.Error)
	} else {
		b.logger().Debugf("prompt suggestion switch on=%v: CC answered success", on)
	}
	return true
}

// logSuggestionExpected says, at a result, that CC may now generate a
// suggestion. CC reports none of its skips on the stream (2.1.314: too few
// assistant messages, a cold cache, a rate limit, an empty or filtered
// prediction), so this line followed by no "received" line is a skip; the
// rate-limit one is named because foci can see it (#2931).
func (b *Backend) logSuggestionExpected() {
	if !b.promptSuggestions || !b.suggestionsOn.Load() {
		return
	}
	b.suggestMu.Lock()
	_, why := b.suggestionUsageAllowsLocked()
	b.suggestMu.Unlock()
	b.logger().Debugf("prompt suggestion: turn ended with the switch on (%s); no received line after this means CC skipped it", why)
}

// OnPromptSuggestion passes CC's predicted next prompt to the session (#2916).
// CC generates it after a result and aborts the generation when the next input
// arrives, but a line already on the pipe still reaches here: a suggestion that
// lands while a turn runs predicts a message the user has already passed, so it
// is dropped. So is one that lands with the switch off: it follows a turn that
// was not the user's, and this holds even if a CC build ignores the switch.
func (b *Backend) OnPromptSuggestion(msg *PromptSuggestionMessage) {
	text := strings.TrimSpace(msg.Suggestion)
	b.logger().Debugf("prompt suggestion received (%d bytes)", len(text))
	if text == "" {
		return
	}
	if !b.suggestionsOn.Load() {
		b.logger().Debugf("prompt suggestion dropped: the switch is off")
		return
	}
	if b.IsTurnInFlight() {
		b.logger().Debugf("prompt suggestion dropped: a turn is in flight")
		return
	}
	if se := b.sessionEvents.Load(); se != nil && se.OnPromptSuggestion != nil {
		se.OnPromptSuggestion(text)
	}
}

// OnRateLimit handles CC's structured rate_limit_event: CC emits it on status
// transitions (allowed → allowed_warning → rejected) with the API's
// utilization. Past the "allowed" threshold we surface a WARNING via the
// rate-limit hook. A warning does NOT gate periodic work; a rejection of the
// five-hour or weekly window closes the rate-limit gate (#2488).
//
// CC repeats the event, so a warning per event would flood (#1211/#1238).
// We throttle via a shared RateLimitThrottle (one per agent, so main + facet
// sessions don't each fire independently) keyed by status|type, re-armed when
// resetsAt changes. A warning fires only when utilization climbs to a new
// level of [notify] usage_warning_levels (#3145: default 50..90 in 10s, then
// 95..99), and only when no usage read already announced that level in the
// window; the levels replace Claude Code's own 5%/1% steps, so CC's warning
// at 96% and foci's 96% level are one message. A rejection always fires.
func (b *Backend) OnRateLimit(ev *RateLimitEvent) {
	b.touchActivity()
	if ev == nil {
		return
	}
	info := ev.RateLimitInfo
	// Log every event in full, before any filtering, so an early/late warning
	// can be explained from the log: the server picks the warning threshold
	// (surpassedThreshold), not foci (#2120).
	b.logger().Debugf("rate_limit_event received: %s", describeRateLimitInfo(info))
	b.noteRateLimitForSuggestions(info)
	b.reportUsageWindow(info)
	b.reportUsageEvent(ev)
	if info.Status == "" || info.Status == "allowed" {
		return
	}
	// A rejected five-hour or weekly window is the limit itself (#2488): close
	// the agent's rate-limit gate until the window resets, so periodic work
	// and keepalives stop firing into it. This reads only the structured
	// event, never reply text (#1238). Every rejected event re-closes the
	// gate, so a successful user probe that opened it early is undone by the
	// next rejection.
	if info.Status == "rejected" && (info.RateLimitType == "five_hour" || info.RateLimitType == "seven_day") {
		b.fireSessionLimit(rejectedWindowSignal(info, timeutil.Now()))
	}
	resetsAt := int64(0)
	if info.ResetsAt != nil {
		resetsAt = int64(*info.ResetsAt)
	}
	key := fmt.Sprintf("%s|%s", info.Status, info.RateLimitType)
	// bucket is the warning level reached (#3145); a rejection keeps its
	// whole percent (it always fires) and an unknown utilization is -1.
	bucket := rateLimitPercent(info.Utilization)

	utilStr := "nil"
	if info.Utilization != nil {
		utilStr = fmt.Sprintf("%.4f", *info.Utilization)
	}

	if info.Status != "rejected" && bucket >= 0 {
		bucket = delegator.UsageLevelReached(delegator.UsageWarningLevelsOrDefault(b.usageWarningLevels), bucket)
		if bucket == 0 {
			b.logger().Debugf("rate_limit_event under every usage warning level (skip): key=%s util=%s resetsAt=%d",
				key, utilStr, resetsAt)
			return
		}
	}

	// #3242: a warning whose use is not ahead of the time gone in its window
	// is not sent, and its level is not marked told, so a later event that
	// is ahead announces it. A rejection always fires.
	if info.Status != "rejected" && info.Utilization != nil && resetsAt != 0 &&
		!delegator.UsageAheadOfWindow(*info.Utilization*100, time.Unix(resetsAt, 0),
			delegator.UsageWindowLength(info.RateLimitType), timeutil.Now()) {
		b.logger().Debugf("rate_limit_event not ahead of its window (skip): key=%s util=%s bucket=%d resetsAt=%d",
			key, utilStr, bucket, resetsAt)
		return
	}

	res := b.rlThrottle.evaluateStream(key, info.RateLimitType, info.Status, resetsAt, bucket)
	switch {
	case res.byRead:
		b.logger().Debugf("rate_limit_event suppressed (level already announced in this window): key=%s util=%s bucket=%d resetsAt=%d",
			key, utilStr, bucket, resetsAt)
	case !res.fire:
		b.logger().Debugf("rate_limit_event suppressed: key=%s util=%s bucket=%d resetsAt=%d prev{bucket=%d,resetsAt=%d}",
			key, utilStr, bucket, resetsAt, res.prev.bucket, res.prev.resetsAt)
	case !res.seen:
		b.logger().Debugf("rate_limit_event FIRED (first-seen): key=%s util=%s bucket=%d resetsAt=%d",
			key, utilStr, bucket, resetsAt)
	case res.prev.resetsAt != resetsAt:
		b.logger().Debugf("rate_limit_event FIRED (resetsAt changed %d->%d): key=%s util=%s bucket=%d",
			res.prev.resetsAt, resetsAt, key, utilStr, bucket)
	default:
		b.logger().Debugf("rate_limit_event FIRED (bucket climbed %d->%d): key=%s util=%s resetsAt=%d",
			res.prev.bucket, bucket, key, utilStr, resetsAt)
	}

	if !res.fire {
		return
	}
	b.fireRateLimited(FormatRateLimitNotice(info))
}

// handleAPIRetry logs one api_retry event and hands it to the agent layer
// (#2260). A malformed one is logged at WARN and dropped.
func (b *Backend) handleAPIRetry(raw json.RawMessage) {
	var retry APIRetryMessage
	if err := json.Unmarshal(raw, &retry); err != nil {
		b.logger().Warnf("dropping malformed api_retry event: %v: %s", err, truncateRaw(raw))
		return
	}
	status := 0
	if retry.ErrorStatus != nil {
		status = *retry.ErrorStatus
	}
	noResp := ""
	if nr := retry.NoResponse; nr != nil {
		noResp = fmt.Sprintf(" no_response_waited_ms=%d no_response_retry_wait_ms=%d", nr.WaitedMS, nr.RetryWaitMS)
	}
	b.logger().Infof("api_retry attempt=%d max_retries=%d retry_delay_ms=%d status=%s error=%s%s",
		retry.Attempt, retry.MaxRetries, retry.RetryDelayMS, retryStatus(retry.ErrorStatus), retry.Error, noResp)
	if se := b.sessionEvents.Load(); se != nil && se.OnAPIRetry != nil {
		se.OnAPIRetry(delegator.APIRetry{Endpoint: "Claude Code", Attempt: retry.Attempt, MaxRetries: retry.MaxRetries,
			Delay: time.Duration(retry.RetryDelayMS) * time.Millisecond, Status: status, Category: retry.Error})
	}
}

// retryStatus renders a retry's HTTP status for a log line ("none" for null).
func retryStatus(s *int) string {
	if s == nil {
		return "none"
	}
	return strconv.Itoa(*s)
}

// truncateRaw is raw for a log line, cut to a bound.
func truncateRaw(raw json.RawMessage) string {
	const limit = 300
	if len(raw) > limit {
		return string(raw[:limit]) + "..."
	}
	return string(raw)
}

// logSubagentRetry logs a subagent's API retry and its recovery (#2260; Dick
// 2026-10-23: subagent retries are logged only, never shown). CC sends
// tool_progress with subagent_retry while the subagent waits to retry, then
// one without it once the subagent recovers; that one is logged only after a
// retry, so ordinary Agent heartbeats stay silent.
func (b *Backend) logSubagentRetry(msg *ToolProgressMessage) {
	group := msg.ToolUseID
	if msg.ParentToolUseID != nil && *msg.ParentToolUseID != "" {
		group = *msg.ParentToolUseID
	}
	b.subagentRetryMu.Lock()
	defer b.subagentRetryMu.Unlock()
	if r := msg.SubagentRetry; r != nil {
		if b.subagentRetrying == nil {
			b.subagentRetrying = map[string]bool{}
		}
		b.subagentRetrying[group] = true
		b.logger().Infof("subagent api_retry group=%s agent_id=%s attempt=%d max_retries=%d retry_delay_ms=%d status=%s error_category=%s",
			group, r.AgentID, r.Attempt, r.MaxRetries, r.RetryDelayMS, retryStatus(r.ErrorStatus), r.ErrorCategory)
		return
	}
	if b.subagentRetrying[group] {
		delete(b.subagentRetrying, group)
		b.logger().Infof("subagent api_retry recovered group=%s", group)
	}
}

// OnToolProgress handles heartbeats during long-running tool execution, and
// logs a subagent's API retries carried on an Agent tool's frames (#2260).
func (b *Backend) OnToolProgress(msg *ToolProgressMessage) {
	b.logSubagentRetry(msg)
	b.touchActivity()
	// Keep typing indicator alive during tool execution.
	if b.typingFunc != nil {
		b.typingFunc(true)
	}
}

// OnStreamEvent handles token-level streaming events. CC wraps Anthropic
// SDK stream parts in these envelopes (services/api/claude.ts:2300), so the
// event payload is a verbatim SDK `content_block_delta` with subtypes like
// `text_delta` and `thinking_delta` that we extract separately.
//
// Sub-agent stream events (ParentToolUseID != nil) are filtered out, matching
// the guard in OnAssistant. Sub-agent text is delivered as complete blocks
// (blockquoted) via OnAssistant instead. Without this filter, sub-agent
// deltas leak into the parent turn's StreamWriter — accumulating text that
// is never Finish()ed by OnReply, which corrupts the parent's stream message
// and silently discards the parent's reply text.
func (b *Backend) OnStreamEvent(raw json.RawMessage) {
	b.touchActivity()
	var env struct {
		ParentToolUseID *string `json:"parent_tool_use_id,omitempty"`
		Event           struct {
			Type  string `json:"type"`
			Delta struct {
				Type     string `json:"type"`
				Text     string `json:"text"`
				Thinking string `json:"thinking"`
			} `json:"delta"`
		} `json:"event"`
	}
	if json.Unmarshal(raw, &env) != nil {
		return
	}
	if env.Event.Type == "message_start" && env.ParentToolUseID == nil {
		b.quietOnAsk("message_start") // a gentle stop's next ask (#3372)
	}
	if env.Event.Type != "content_block_delta" || env.ParentToolUseID != nil {
		return
	}
	// Deltas route through SessionEvents so they survive across stacked
	// turns / post-OnResult emission, same reasoning as OnAssistant text.
	se := b.sessionEvents.Load()
	if se == nil {
		return
	}
	switch env.Event.Delta.Type {
	case "text_delta":
		if env.Event.Delta.Text != "" && se.OnTextDelta != nil {
			se.OnTextDelta(env.Event.Delta.Text)
		}
	case "thinking_delta":
		// Fire on event presence, not content: this model streams thinking with
		// empty plaintext (only the signature), so gating on non-empty text would
		// never light the indicator. renderer.OnThinkingDelta no-ops on empty.
		if se.OnThinkingDelta != nil {
			se.OnThinkingDelta(env.Event.Delta.Thinking)
		}
	}
}

// FormatModelFallbackNotice renders a model_refusal_fallback as a notice for
// the session's chat (#2200): which model refused, which is answering instead,
// and whether the session as a whole now runs on the fallback ("session"
// scope, sticky) or only a subagent or side request fell back ("local").
func FormatModelFallbackNotice(scope, from, to, category string) string {
	why := "its safeguards flagged the request"
	if category != "" {
		why = fmt.Sprintf("its safeguards flagged the request (category: %s)", category)
	}
	if scope == "local" {
		return fmt.Sprintf("Model fallback: %s declined a subagent or background request because %s, so %s answered it instead. The session's model is unchanged.",
			from, why, to)
	}
	return fmt.Sprintf("Model fallback: %s declined this message because %s, so %s is answering instead. This session now runs on %s.",
		from, why, to, to)
}
