package agent

import (
	"fmt"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/config"
	"foci/internal/convo"
	"foci/internal/provider"
	"foci/internal/session"
)

// ---------------------------------------------------------------------------
// APITransport — TurnContract implementations for the API tool-loop path.
// Each method is a direct extraction from HandleMessageWithAttachments.
// These exist but are NOT called until Stage 6 (the switchover).
// ---------------------------------------------------------------------------

// --- Phase 1: Pre-lock gates and registration ---

// RateLimitGate checks the per-endpoint rate limit gate.
// Extracted from agent.go:286-301.
func (t *APITransport) RateLimitGate(ts *TurnState) error {
	a := t.agent
	endpoint := a.resolveEndpoint(ts.SessionKey)
	gate := a.getOrCreateRateLimitGate(endpoint)
	if limited, until := gate.IsLimited(); limited {
		if isUserTrigger(ts.Trigger) {
			a.logger().Infof("rate limit gate (%s): allowing user probe for session=%s trigger=%s (currently resets %s)",
				endpoint, ts.SessionKey, ts.Trigger, until.Format(time.Kitchen))
			return nil
		}
		gate.Enqueue(ts.SessionKey, ts.Texts[0], ts.Trigger)
		a.logger().Infof("rate limit gate (%s): queued message for session=%s trigger=%s (resets %s)",
			endpoint, ts.SessionKey, ts.Trigger, until.Format(time.Kitchen))
		return &RateLimitedError{Until: until, Endpoint: endpoint}
	}
	return nil
}

// AcquireTurnLock acquires the per-session turn serialization lock.
// Extracted from agent.go:309-316.
func (t *APITransport) AcquireTurnLock(ts *TurnState) func() {
	a := t.agent
	a.logger().Debugf("turn_lock_wait session=%s trigger=%s", ts.SessionKey, ts.Trigger)
	lockStart := time.Now()
	sessionLock := a.lockTurn(ts.SessionKey)
	lockDur := time.Since(lockStart)
	a.logTurnLockWait(ts.SessionKey, lockDur, ts.Trigger)
	return sessionLock.Unlock
}

// RegisterTurn adds a TurnDetail for shutdown diagnostics. An API turn is
// dispatched the moment it registers: the only wait (the session turn lock)
// is already behind it.
func (t *APITransport) RegisterTurn(ts *TurnState) func() {
	now := time.Now()
	td := &TurnDetail{
		SessionKey:   ts.SessionKey,
		Trigger:      ts.Trigger,
		StartTime:    now,
		DispatchedAt: now,
	}
	ts.TurnDetail = td
	ts.TurnID = t.agent.registerTurn(td)
	// After the session lock: this turn runs now, on this input (#2992).
	t.agent.setLiveTurn(ts.SessionKey, ts.RowID())
	t.agent.reportDelivery(ts.SessionKey, InputRefsFromContext(ts.Ctx), DeliveryStarted, ts.RowID())
	return func() { t.agent.unregisterTurn(ts.TurnID) }
}

// --- Phase 2: Turn preparation ---

// ComposePrompt builds the user message with content blocks.
// Extracted from agent.go:409-501 (model resolution through nudge injection
// are separate methods; this handles message preparation).
func (t *APITransport) ComposePrompt(ts *TurnState) error {
	a := t.agent

	// Duplicate messages: suppress when thinking is active with effort > low.
	ts.EffectiveDuplicate = a.duplicateMessages()
	if ts.EffectiveDuplicate && ts.TurnThinking != "" && ts.TurnThinking != "off" && ts.TurnEffort != "low" {
		ts.EffectiveDuplicate = false
		a.logger().Debugf("session=%s duplicate_messages suppressed: thinking=%s effort=%s",
			ts.SessionKey, ts.TurnThinking, ts.TurnEffort)
	}

	// Consume branch orientation.
	orientation := a.Sessions.ConsumeOrientation(ts.SessionKey, a.SessionIndex)

	ts.UserMsg = a.prepareUserMessage(ts.Ctx, ts.SessionKey, ts.Texts, ts.TurnModel,
		ts.Attachments, ts.EffectiveDuplicate, orientation)
	ts.Messages = append(ts.Messages, ts.UserMsg)
	ts.NewMessages = append(ts.NewMessages, ts.UserMsg)

	return nil
}

// LoadAndRepairSession loads the session history and runs repair passes.
// Extracted from agent.go:357-407.
func (t *APITransport) LoadAndRepairSession(ts *TurnState) error {
	a := t.agent

	messages, err := a.Sessions.LoadFull(ts.SessionKey)
	if err != nil {
		return fmt.Errorf("load session: %w", err)
	}

	if loadStats := provider.ComputeSessionStats(messages); loadStats.Messages > 0 {
		a.logger().Debugf("session_loaded session=%s messages=%d blocks=%d bytes=%d tokens≈%d",
			ts.SessionKey, loadStats.Messages, loadStats.Blocks, loadStats.ApproxBytes, loadStats.ApproxTokens())
	}

	// Repair 1: interrupted tool calls.
	if repair := repairInterruptedToolCalls(messages); len(repair) > 0 {
		messages = append(messages, repair...)
		writer := a.Sessions.For(ts.SessionKey)
		if err := writer.AppendAll(ts.SessionKey, repair); err != nil {
			a.logger().Errorf("session=%s persist tool call repair: %v", ts.SessionKey, err)
		} else {
			a.logger().Infof("session=%s repaired %d interrupted tool calls", ts.SessionKey, len(repair[0].Content))
		}
	}

	// Repair 2: duplicate tool IDs.
	messages, _ = repairDuplicateToolIDs(messages, func(format string, args ...any) {
		a.logger().Warnf("session=%s "+format, append([]any{ts.SessionKey}, args...)...)
	})

	// Repair 3: missing assistant messages.
	if repaired, n := repairMissingAssistantMessages(messages); n > 0 {
		messages = repaired
		sessionFile := ts.SessionKey
		if p, err := a.Sessions.SessionPath(ts.SessionKey); err == nil {
			sessionFile = p
		}
		a.logger().Warnf("session=%s repaired %d missing/empty assistant messages in %s", ts.SessionKey, n, sessionFile)
		writer := a.Sessions.For(ts.SessionKey)
		if err := writer.Replace(ts.SessionKey, messages); err != nil {
			a.logger().Errorf("session=%s persist assistant message repair: %v", ts.SessionKey, err)
		}
	}

	ts.Messages = messages
	return nil
}

// ResolveModelEffort resolves model, client, endpoint, format, effort,
// thinking, and speed for this turn from session overrides and agent/model
// defaults. The model tuple is read as ONE SessionModelTuple snapshot: a
// SetSessionModel on the session or its root while the request is in flight
// must not re-pair this turn's model with another owner's client, gate or
// format — so the post-request paths reuse the snapshotted legs, never a
// fresh resolution: classifyAPIError always (the error path), and
// releaseRateLimit/logAPIResponse when the primary serves. A response a
// fallback hop serves pairs with the serving tuple instead
// (provider.ServedTuple), and an error a hop returned pairs with the failing
// hop's (provider.FailedTuple) — a 429 closes the gate of the endpoint that
// answered it. The snapshot still drives the next iteration's request.
// Extracted from agent.go:409-429.
func (t *APITransport) ResolveModelEffort(ts *TurnState) {
	a := t.agent

	tuple := a.SessionModelTuple(ts.SessionKey)
	ts.TurnModel = tuple.Model
	ts.TurnClient = tuple.Client
	ts.TurnEndpoint = tuple.Endpoint
	ts.TurnFormat = tuple.Format
	ts.TurnEffort = a.SessionEffort(ts.SessionKey)
	ts.TurnThinking = a.SessionThinking(ts.SessionKey)
	ts.TurnSpeed = a.SessionSpeed(ts.SessionKey)

	// Apply per-model defaults as fallback.
	if a.ModelDefaultsFn != nil {
		md := a.ModelDefaultsFn(ts.TurnModel)
		if ts.TurnEffort == "" {
			ts.TurnEffort = md.Effort
		}
		if ts.TurnThinking == "" {
			ts.TurnThinking = md.Thinking
		}
		if ts.TurnSpeed == "" {
			ts.TurnSpeed = md.Speed
		}
	}
}

// BuildSystemAndTools builds system prompt blocks and tool definitions.
// Extracted from agent.go:466-471.
func (t *APITransport) BuildSystemAndTools(ts *TurnState) {
	a := t.agent
	ts.System = a.buildSystemBlocks(ts.SessionKey)
	// Without the spawn tools on a session at the spawn depth limit (#3061).
	ts.ToolDefs = a.Tools.ToolDefsForSession(ts.SessionKey)
	if len(a.ServerTools) > 0 {
		ts.ToolDefs = append(ts.ToolDefs, a.ServerTools...)
	}
}

// InjectNudges prepends behavioral nudge reminders as content blocks.
// Extracted from agent.go:484-501.
func (t *APITransport) InjectNudges(ts *TurnState) {
	a := t.agent
	// Skip before StartTurn on non-user turns so system turns don't advance
	// the every_n_turns counter or fire nudges. (#815)
	if a.Nudger == nil || !nudgesAllowed(ts) {
		return
	}
	a.Nudger.StartTurn(ts.Texts[0])

	var nudgeBlocks []provider.ContentBlock
	// Only the first reminder in the batch opens the <system-reminder> region
	// (via wrapBundledNudge's preamble) — later ones in the same batch are
	// bare text, so two+ simultaneous triggers (e.g. regex + turn-interval)
	// don't each re-open the tag. nudgeUserBoundary below closes it once.
	addBundled := func(r string) {
		if len(nudgeBlocks) == 0 {
			nudgeBlocks = append(nudgeBlocks, provider.ContentBlock{Type: "text", Text: a.wrapBundledNudge(r)})
			return
		}
		nudgeBlocks = append(nudgeBlocks, provider.ContentBlock{Type: "text", Text: r})
	}
	for _, r := range a.Nudger.CheckTurnInterval() {
		addBundled(r)
	}
	for _, r := range a.Nudger.CheckRegex() {
		addBundled(r)
	}
	if len(nudgeBlocks) > 0 {
		// Close the nudge region with a single delimiter so the agent can
		// distinguish where the background nudge ends and the user's text
		// begins. Emitted once after the last nudge, not per-nudge.
		nudgeBlocks = append(nudgeBlocks, provider.ContentBlock{Type: "text", Text: a.nudgeUserBoundary()})
		ts.UserMsg.Content = append(nudgeBlocks, ts.UserMsg.Content...)
		// Update the already-appended message in both slices.
		ts.Messages[len(ts.Messages)-1] = ts.UserMsg
		ts.NewMessages[len(ts.NewMessages)-1] = ts.UserMsg
		a.logger().Infof("nudge: %d trigger(s) prepended to user message for session %s",
			len(nudgeBlocks), ts.SessionKey)
	}
}

// --- Phase 3: Core execution ---

// cacheSettingsFor returns the cache strategy and TTL a request for model
// carries: the model's own [models.*] cache_strategy/cache_ttl, with the
// agent's primary-model strategy as the default when the model sets none.
// A nil ModelDefaultsFn (no models configured) keeps the agent strategy.
func (a *Agent) cacheSettingsFor(model string) (strategy, ttl string) {
	if a.ModelDefaultsFn == nil {
		return a.defaultCacheStrategy(), ""
	}
	md := a.ModelDefaultsFn(model)
	strategy = md.CacheStrategy
	if strategy == "" {
		strategy = a.defaultCacheStrategy()
	}
	return strategy, md.CacheTTL
}

// RunInference runs the API tool loop. This is the largest extraction —
// the entire for loop from agent.go:521-811 plus the safety-net defer.
// On completion, closes ts.CompletionChan and sets ts.FinalText/FinalUsage.
func (t *APITransport) RunInference(ts *TurnState) error {
	a := t.agent

	// Whatever way the turn ends, its facts close in the ledger.
	var lastStop string
	defer func() { a.recordAPITurnEnd(ts, lastStop) }()

	maxLoops := a.maxToolLoops()
	if maxLoops <= 0 {
		maxLoops = config.DefaultMaxToolLoops
	}
	maxOutput := a.maxOutputTokens()
	if maxOutput <= 0 {
		maxOutput = 16384
	}

	var md config.ModelDefaults
	if a.ModelDefaultsFn != nil {
		md = a.ModelDefaultsFn(ts.TurnModel)
	}
	// Per-model routing lookup so a fallback hop lands on the fallback
	// model's own [models.*.provider] routing.
	routingFor := config.RoutingFor(a.ModelDefaultsFn)
	// The turn model's own cache settings, and the per-model lookup so a
	// fallback hop re-resolves them for the hop model.
	cacheStrategy, cacheTTL := a.cacheSettingsFor(ts.TurnModel)

	displayNoted := false
	verified := false
	var toolCallCount int
	var lastToolError bool
	var batchedText strings.Builder
	primaryWritten := false

	// The turn's primary tuple, from the one snapshot ResolveModelEffort
	// took (#2224): every iteration first tries it, and a response it serves
	// pairs with it. A response a fallback hop serves pairs with the serving
	// tuple instead (ServedTuple below).
	primary := provider.ModelTuple{Model: ts.TurnModel, Endpoint: ts.TurnEndpoint, Format: ts.TurnFormat}

	// sendOrBatchText delivers text respecting batch mode.
	sendOrBatchText := func(r provider.MessageResponse) {
		if text := provider.TextOf(r.Content); text != "" {
			if a.batchPartialAssistantMessages() {
				if batchedText.Len() > 0 {
					batchedText.WriteString(a.batchPartialJoiner())
				}
				batchedText.WriteString(text)
			} else {
				emitIntermediateText(ts.Ctx, text)
				a.logConversationSent(ts, text)
			}
		}
	}

	for i := 0; i < maxLoops; i++ {
		ts.Messages = sanitizeEmptyTextBlocks(ts.Messages)

		req := &provider.MessageRequest{
			Model:           ts.TurnModel,
			MaxTokens:       maxOutput,
			System:          ts.System,
			Messages:        ts.Messages,
			Tools:           ts.ToolDefs,
			CacheStrategy:   cacheStrategy,
			CacheTTL:        cacheTTL,
			ProviderRouting: md.ProviderRouting,
			RoutingFor:      routingFor,
			CacheFor:        a.cacheSettingsFor,
			SessionKey:      ts.SessionKey,
		}
		if ts.TurnEffort != "" && ts.TurnEffort != "off" {
			req.Output = &provider.OutputConfig{Effort: ts.TurnEffort}
		}
		if ts.TurnThinking == "adaptive" {
			req.Thinking = &provider.ThinkingConfig{Type: "adaptive"}
		}
		if ts.TurnSpeed == "fast" {
			req.Speed = "fast"
		}

		logCacheDebug(a.logger(), ts.SessionKey, ts.System, ts.Messages, ts.TurnModel)
		a.logger().Debugf("api_request session=%s model=%s messages=%d tools=%d system_blocks=%d",
			ts.SessionKey, ts.TurnModel, len(ts.Messages), len(ts.ToolDefs), len(ts.System))

		start := time.Now()
		a.logger().Debugf("api_call_start session=%s model=%s streaming=%v", ts.SessionKey, ts.TurnModel, a.streaming())

		var handler *provider.StreamHandler
		if a.streaming() {
			handler = &provider.StreamHandler{
				OnTextDelta: func(delta string) {
					emitTextDelta(ts.Ctx, delta)
					emitActivity(ts.Ctx)
				},
				OnThinkingDelta: func(delta string) {
					emitThinkingDelta(ts.Ctx, delta)
				},
			}
		}

		ctx := provider.WithRetryCallbacks(ts.Ctx, &provider.RetryCallbacks{
			OnFirstRetry: func(endpoint string) {
				emitRetryNotice(ts.Ctx, endpoint)
			},
			OnSuccess: func() {
				emitRetrySuccess(ts.Ctx)
			},
		})

		resp, err := provider.Send(ctx, ts.TurnClient, req, handler,
			a.FallbackFunc, a.ClientProvider, func(f string, args ...any) {
				a.logger().Warnf("session=%s "+f, append([]any{ts.SessionKey}, args...)...)
			})

		duration := time.Since(start)
		keySuffix := ""
		if resp != nil {
			keySuffix = resp.KeySuffix
		}
		a.logger().Debugf("api_call_done session=%s duration=%s key=%s err=%v", ts.SessionKey, duration, keySuffix, err)
		req.Model = ts.TurnModel

		if err != nil {
			// Label the failed request's payload with the model that was being
			// tried when it failed — a fallback hop's when the hop failed.
			a.logErrorPayload(ts.SessionKey, provider.FailedTuple(primary, err).Model, start, duration, req, err)

			errMsg := provider.Message{
				Role:    "assistant",
				Content: provider.TextContent("(API error — response unavailable)"),
			}
			ts.NewMessages = append(ts.NewMessages, errMsg)

			// Pair the error with the tuple that returned it — the turn-start
			// snapshot when the primary failed, the failing hop's when a
			// fallback hop did (FailedTuple fills a reused-client hop's empty
			// legs with the snapshot's) — never a fresh resolution: a model
			// switch mid-request must not close a gate the request never hit.
			// A 429 closes the gate of the endpoint that answered it.
			return a.classifyAPIError(ts.Ctx, err, ts.SessionKey, provider.FailedTuple(primary, err).Endpoint, duration)
		}

		// Any successful response proves the endpoint that SERVED is
		// accepting requests again — after a fallback, that is the hop's
		// endpoint, not the primary's. Release that endpoint's prior gate
		// immediately; queued system work remains queued for the normal
		// drain tick. With no fallback it is the turn-start snapshot
		// endpoint, the same one-owner pairing as the error path.
		served := provider.ServedTuple(primary, resp)
		a.releaseRateLimit(served.Endpoint)
		// The ledger turn row's FinalModel names the model that served
		// the turn's LAST response — this runs after every response.
		ts.LastServedModel = served.Model

		// Primary HTTP roundtrip succeeded — analog of the delegated
		// transport's stdin write completing. Signal the inbox so
		// turnActive flips true and any further follow-ups can route via
		// the steer buffer (drained at the next tool boundary) instead of
		// the channel. See WithOnPrimaryWritten / TODO #777.
		if !primaryWritten {
			OnPrimaryWrittenFromContext(ts.Ctx)()
			primaryWritten = true
		}

		if ts.Ctx.Err() != nil {
			errMsg := provider.Message{
				Role:    "assistant",
				Content: provider.TextContent("(API error — response unavailable)"),
			}
			ts.NewMessages = append(ts.NewMessages, errMsg)
			return ts.Ctx.Err()
		}

		cost := a.logAPIResponse(ts, served, start, duration, req, resp, len(ts.Messages))
		lastStop = resp.StopReason
		a.processAPIResponse(ts.SessionKey, ts.SessionMeta, resp, cost, maxOutput)

		assistantMsg := provider.Message{
			Role:    resp.Role,
			Content: resp.Content,
		}
		ts.Messages = append(ts.Messages, assistantMsg)
		ts.NewMessages = append(ts.NewMessages, assistantMsg)

		notifyResponseBlocks(ts.Ctx, resp.Content)

		// Log thinking blocks to conversation DB.
		if thinking := provider.ThinkingOf(resp.Content); thinking != "" {
			a.logConversationThinking(ts, thinking)
		}

		if resp.StopReason == "pause_turn" {
			continue
		}

		if resp.StopReason != "tool_use" {
			// Pre-answer verification gate.
			if !verified && a.Nudger != nil && a.Nudger.PreAnswerGate() && i >= a.Nudger.PreAnswerMinTools() && nudgesAllowed(ts) {
				if reminder := a.Nudger.CheckPreAnswer(); reminder != "" {
					verifyMsg := provider.Message{
						Role:    "user",
						Content: provider.TextContent(a.wrapStandaloneNudge(reminder)),
					}
					ts.Messages = append(ts.Messages, verifyMsg)
					ts.NewMessages = append(ts.NewMessages, verifyMsg)
					verified = true
					a.logger().Infof("nudge: pre-answer gate fired at loop %d for session %s", i, ts.SessionKey)
					sendOrBatchText(*resp)
					continue
				}
			}

			// Turn complete — set results. Save and metadata update
			// happen in post-turn (SaveSession / UpdateSessionMeta).
			ts.FinalUsage = &resp.Usage
			ts.FinalCost = cost
			ts.FinalText = provider.TextOf(resp.Content)

			// Handle batched partial messages.
			if a.batchPartialAssistantMessages() && batchedText.Len() > 0 {
				if ts.FinalText != "" {
					batchedText.WriteString(a.batchPartialJoiner())
					batchedText.WriteString(ts.FinalText)
				}
				ts.FinalText = batchedText.String()
			}

			close(ts.CompletionChan)
			return nil
		}

		// Handle text in tool_use responses.
		sendOrBatchText(*resp)

		// Last allowed iteration — don't execute tools, inject error results.
		if i+1 >= maxLoops {
			var toolResults []provider.ContentBlock
			errText := fmt.Sprintf("Tool call not executed: max tool loop depth reached (limit: %d)", maxLoops)
			for _, block := range resp.Content {
				if block.Type != "tool_use" {
					continue
				}
				toolResults = append(toolResults, provider.ToolResultBlock(block.ID, errText, true))
			}
			toolMsg := provider.Message{Role: "user", Content: toolResults}
			ts.NewMessages = append(ts.NewMessages, toolMsg)
			break
		}

		// Execute tool calls.
		// The turn is saved only when it ends; a fork taken inside a tool call
		// (depth_fanout) reads the unsaved part from the context (#2617).
		toolCtx := session.WithUnsavedTurn(ts.Ctx, ts.NewMessages)
		toolResults, err := a.executeToolCalls(toolCtx, ts.TurnDetail, ts.TurnClient, ts.SessionKey, ts.TurnModel, resp.Content, ts.Messages)
		if err != nil {
			return err
		}

		// Strip unmatched tool_use blocks (steer skipped them).
		if filtered, stripped := stripUnmatchedToolUse(resp.Content, toolResults); stripped {
			ts.Messages[len(ts.Messages)-1].Content = filtered
			ts.NewMessages[len(ts.NewMessages)-1].Content = filtered
		}

		// Track tool calls and errors for nudge triggers.
		lastToolError = false
		for _, block := range resp.Content {
			if block.Type == "tool_use" {
				toolCallCount++
				// Record per-tool so tool_pattern rules see the
				// full batch in the recent-tools ring buffer when
				// CheckAfterTools evaluates below.
				if a.Nudger != nil {
					a.Nudger.RecordToolCall(block.Name, string(block.Input))
				}
			}
		}
		for _, tr := range toolResults {
			if tr.Type == "tool_result" && tr.IsError {
				lastToolError = true
				break
			}
		}

		// Tool display note (once per turn).
		if !displayNoted {
			toolResults = append(toolResults, provider.ContentBlock{
				Type: "text",
				Text: toolDisplayNote(a.effectiveShowToolCalls(ts.SessionKey)),
			})
			displayNoted = true
		}

		// Nudge reminders.
		if a.Nudger != nil && nudgesAllowed(ts) {
			if reminders := a.Nudger.CheckAfterTools(toolCallCount, lastToolError); len(reminders) > 0 {
				for _, r := range reminders {
					toolResults = append(toolResults, provider.ContentBlock{Type: "text", Text: a.wrapStandaloneNudge(r)})
				}
				a.logger().Debugf("nudge: injected %d reminder(s) at loop %d for session %s", len(reminders), i, ts.SessionKey)
			}
		}

		// Steer check: catch messages arriving after tool batch.
		if blocks := steerBlocks(ts.Ctx); len(blocks) > 0 {
			toolResults = append(toolResults, blocks...)
			a.logger().Infof("steer: injected %d user message(s) after tool batch for session %s", len(blocks), ts.SessionKey)
		}

		toolMsg := provider.Message{Role: "user", Content: toolResults}
		ts.Messages = append(ts.Messages, toolMsg)
		ts.NewMessages = append(ts.NewMessages, toolMsg)
	}

	// Max loops reached.
	sessionFile := ts.SessionKey
	if p, err := a.Sessions.SessionPath(ts.SessionKey); err == nil {
		sessionFile = p
	}
	a.logger().Warnf("max tool call depth reached for session %s", sessionFile)

	// foci's notice, not the agent's words: sinks show it as a system notice
	// (#3005).
	ts.FinalText = "Max tool call depth reached."
	ts.FinalNotice = ts.FinalText
	close(ts.CompletionChan)
	return nil
}

// --- Phase 4: Post-turn ---

// SaveSession persists new messages accumulated during the turn.
// On success, nils NewMessages so the safety-net defer in RunInference
// won't double-save.
func (t *APITransport) SaveSession(ts *TurnState) error {
	if len(ts.NewMessages) == 0 {
		return nil
	}
	a := t.agent
	writer := a.Sessions.For(ts.SessionKey)
	if err := writer.AppendAll(ts.SessionKey, ts.NewMessages); err != nil {
		return err
	}
	ts.NewMessages = nil // saved — RunInference's safety-net defer won't double-save

	endStats := provider.ComputeSessionStats(ts.Messages)
	a.logger().Debugf("turn_end session=%s messages=%d blocks=%d bytes=%d tokens≈%d",
		ts.SessionKey, endStats.Messages, endStats.Blocks, endStats.ApproxBytes, endStats.ApproxTokens())
	return nil
}

// UpdateSessionMeta updates per-session cost/token tracking from the
// completed turn. Per-iteration cache tracking (processAPIResponse)
// still happens inside RunInference's loop; this handles the final update.
func (t *APITransport) UpdateSessionMeta(ts *TurnState) {
	if ts.SessionMeta == nil || ts.FinalUsage == nil {
		return
	}
	t.agent.metaMu.Lock()
	defer t.agent.metaMu.Unlock()
	ts.SessionMeta.prevCost = ts.FinalCost
	ts.SessionMeta.prevInput = ts.FinalUsage.InputTokens
	ts.SessionMeta.prevOutput = ts.FinalUsage.OutputTokens
	ts.SessionMeta.prevCacheWrite = ts.FinalUsage.CacheCreationInputTokens
}

// LogUsage is a no-op for API — usage is logged per-call inside RunInference
// via logAPIResponse. Self-invoked contract method, not called by orchestrator.
func (t *APITransport) LogUsage(ts *TurnState) {}

// RunCompaction checks if compaction is needed and runs it.
// Extracted from agent.go:690.
func (t *APITransport) RunCompaction(ts *TurnState) {
	a := t.agent
	if ts.FinalUsage == nil {
		return
	}
	// The compaction is booked on this turn (ts.Ctx carries it), after the
	// turn ended: the turn's spending activity closes when it does (R8).
	// One the agent asked for during the turn (#3040) runs whatever the
	// threshold.
	if a.runRequestedCompaction(ts) || a.maybeCompact(ts.Ctx, ts.SessionKey, ts.Messages, ts.System, ts.FinalUsage, ts.SessionMeta) {
		a.recordAPITurnActivity(ts)
	}
}

// ---------------------------------------------------------------------------
// API transport helpers — only called from APITransport methods above.
// ---------------------------------------------------------------------------

// logTurnLockWait logs a warning when the turn lock was held longer than the
// configured threshold, including details about the current holder if found.
func (a *Agent) logTurnLockWait(sessionKey string, lockDur time.Duration, waiterTrigger string) {
	warnThreshold := a.turnLockWarnThreshold()
	if warnThreshold <= 0 {
		warnThreshold = 3 * time.Minute
	}
	if lockDur > warnThreshold && waiterTrigger != "proactive_warning" {
		holder := ""
		for _, td := range a.ProcessingDetails() {
			if td.SessionKey == sessionKey {
				holder = fmt.Sprintf(" holder_trigger=%s holder_tool=%s holder_elapsed=%s",
					td.Trigger, td.ToolName, time.Since(td.StartTime).Truncate(time.Millisecond))
				break
			}
		}
		a.logger().Warnf("turn_lock_held session=%s waited=%s waiter_trigger=%s%s", sessionKey, lockDur, waiterTrigger, holder)
	} else {
		a.logger().Debugf("turn_lock_acquired session=%s waited=%s", sessionKey, lockDur)
	}
}

// registerTurn adds a TurnDetail and returns its ID.
func (a *Agent) registerTurn(d *TurnDetail) uint64 {
	id := atomic.AddUint64(&a.turnIDCounter, 1)
	a.turnDetailsMu.Lock()
	if a.turnDetails == nil {
		a.turnDetails = make(map[uint64]*TurnDetail)
	}
	a.turnDetails[id] = d
	a.turnDetailsMu.Unlock()
	return id
}

// unregisterTurn removes a TurnDetail by ID.
func (a *Agent) unregisterTurn(id uint64) {
	a.turnDetailsMu.Lock()
	delete(a.turnDetails, id)
	a.turnDetailsMu.Unlock()
}

// logConversationSent logs an outbound conversation entry for ts, tagged with
// the turn's kind when it is a recorded non-delivered turn (#2060), and
// skipped for an unrecorded one (recordTurnEntry).
func (a *Agent) logConversationSent(ts *TurnState, text string) {
	if text == "" {
		return
	}
	recordTurnEntry(ts.Trigger, convo.Entry{
		Direction: "sent",
		UserID:    ts.Meta.UserID,
		Username:  ts.Meta.Username,
		ChatID:    ts.ConvChatID,
		Text:      text,
		Session:   ts.SessionKey,
	})
}

// logConversationThinking logs thinking/reasoning content to the conversation log.
func (a *Agent) logConversationThinking(ts *TurnState, thinking string) {
	if thinking == "" {
		return
	}
	recordTurnEntry(ts.Trigger, convo.Entry{
		Direction:   "sent",
		UserID:      ts.Meta.UserID,
		Username:    ts.Meta.Username,
		ChatID:      ts.ConvChatID,
		Text:        thinking,
		Session:     ts.SessionKey,
		ContentType: "thinking",
	})
}

// toolDisplayNote returns a short system note describing whether the user can see tool results.
func toolDisplayNote(mode string) string {
	switch mode {
	case "full":
		return "[display] tool_results=visible — the user can see your tool calls, inputs, and outputs, so you may refer to those rather than restate them in full, but you should still narrate the outline of what you are doing or what you have learned."
	case "preview":
		return "[display] tool_results=preview — the user sees tool names and inputs briefly, but not inputs or outputs."
	default:
		return "[display] tool_results=hidden — the user cannot see tool calls or results. Narrate important actions and findings in your replies."
	}
}
