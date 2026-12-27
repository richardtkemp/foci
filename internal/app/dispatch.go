package app

import (
	"context"
	"errors"
	"os"
	"strings"
	"time"

	"foci/internal/agent"
	"foci/internal/command"
	"foci/internal/delegator"
	"foci/internal/dispatch"
	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/usercmd"
	"foci/internal/voice"
)

// sendRaw queues a socket-level (non-conversation-scoped) server frame, such as
// the server hello or a pong. These carry no per-conversation seq.
func (c *wsClient) sendRaw(frame fap.ServerFrame) {
	wire, err := fap.Encode(frame, 0, 0, "", "")
	if err != nil {
		appLog.Errorf("encode %s: %v", frame.Type(), err)
		return
	}
	c.enqueue(wire)
}

// dispatchInbound decodes one inbound text frame and routes it. Unknown frame
// types decode to a nil Frame and are ignored (forward-compat). Malformed
// frames are logged and dropped — one bad frame must not kill the socket.
func (h *Hub) dispatchInbound(client *wsClient, data []byte) {
	in, err := fap.Decode(string(data))
	if err != nil {
		// The device names the sender; the payload did not decode, so a
		// frame-specific field (key, conversation) cannot be named here.
		appLog.Warnf("drop malformed inbound frame from device %s: %v", client.device(), err)
		return
	}

	// Reliability gate (§3): for conversation-scoped frames whose durable state
	// already exists, dedup by (conversationId, envelope id) — dropping a resent
	// outbox entry after reconnect — and fold the piggybacked ack to trim our
	// replay buffer. The first message of a brand-new conversation has no state
	// yet; its binding is created downstream in routeUserText.
	//
	// sendAck (#1988) fires for BOTH outcomes, new or a recognized dup (a dup
	// immediately; a new frame after its handler): acceptInbound advanced this client's
	// seqHW either way, and a dup by definition means the server processed this
	// frame before — the client's outbox entry may be stuck from THAT accept
	// never having been followed by an outbound frame (e.g. an archive, after
	// which the server sends nothing more for that conversation). Without this,
	// only downstream processing that happens to call b.send() ever acks a
	// frame, which silently assumed one always follows.
	if convID := inboundConvID(in.Frame); convID != "" {
		if b := h.convForReliability(convID); b != nil {
			if !b.acceptInbound(client, in.ID, in.Seq) {
				b.sendAck(client) // a dup was processed before: ack now
				return
			}
			b.ackInbound(client, in.Ack)
			// A NEW frame is acked only AFTER its handler below has run, so
			// the client never drops an outbox entry for a frame whose side
			// effects have not happened yet (ack-after-apply).
			defer b.sendAck(client)
		}
	}

	switch f := in.Frame.(type) {
	case fap.ClientHello:
		client.mu.Lock()
		// The socket's identity is the AUTHENTICATED device id ServeWS set from
		// the Bearer token; the hello's deviceId is self-reported and never
		// replaces it (#3062). Revocation (closeDeviceSockets), eviction and push
		// ownership all key on client.deviceID, so letting the hello overwrite
		// it let a revoked device keep its live socket by reporting another id.
		// An empty id means no authenticated identity, which production never
		// has (ServePair refuses an empty deviceId); only then is the hello's
		// adopted.
		authDevice := client.deviceID
		helloDevice := f.Client.DeviceID
		conflict := authDevice != "" && helloDevice != authDevice
		if authDevice == "" {
			client.deviceID = helloDevice
		}
		devID := client.deviceID
		logConflict := conflict && !client.helloIDConflictLogged
		if logConflict {
			client.helloIDConflictLogged = true
		}
		client.features = featureSet(f.Features)
		client.os = f.Client.OS
		client.helloAt = time.Now()
		client.helloSeen = true
		client.mu.Unlock()
		// The ONLY record that a socket completed the app-level handshake.
		// Without it, a connect that dies before hello and a hello carrying zero
		// resume points are indistinguishable in the log — both simply produce no
		// replayTo — which is what blocked the #1713 diagnosis. resume is the
		// discriminator: 0 means the client asked to resume nothing.
		// app/os/version answer "which client build is talking to us?" — the
		// server can read its own version from its binary but had no way at all
		// to know the app's, so a client-side regression was invisible here and
		// could not be correlated against a release (#1782). The wire already
		// carried them: fap.ClientInfo has all three and the app populates them.
		appLog.Debugf("hello: device=%s app=%s os=%q version=%s resume=%d features=%d push_token=%t",
			f.Client.DeviceID, f.Client.App, f.Client.OS, f.Client.Version,
			len(f.Resume), len(f.Features), f.PushToken != "")
		if logConflict {
			// Once per socket: the real app reports its own id, so a mismatch is
			// a misbehaving or tampered client. The hello's id is ignored.
			appLog.Warnf("hello: device id %q conflicts with authenticated device %q; keeping the authenticated id", helloDevice, authDevice)
		}
		// Keyed on the AUTHENTICATED identity (#1713): it is the only one a
		// socket dying before its hello ever has, so recovery must reset the
		// same counter the outage was counted against.
		h.noteHelloSeen(authDevice)
		// Re-evict (wire §9, close 4409) so a reconnecting phone never ends up
		// with two live sockets on one conversation. ServeWS already evicted on
		// the same id at connect; this repeats it for a socket whose identity
		// was only set here (no authenticated id).
		h.evictOtherDeviceSockets(client, devID)
		// Register the device's FCM token for offline wake pushes, under the
		// authenticated id so a hello cannot claim another device's pushes.
		h.tokens.hello(devID, f.PushToken, f.Features, time.Now())
		// The replay below catches this device up, consuming any wake it was
		// sent: reopen its coalescing windows so the next offline message wakes it.
		h.pusher.deviceConnected(devID)
		// Count everything queued to this socket from here to the end of the
		// hello handling, and log it as one INFO line (#3407): the reconnect
		// burst's makeup by frame type, so the types that fill the queue are
		// named from the log. Instrumentation only; nothing sent changes.
		client.beginBurst()
		roster := h.pushRoster(client)
		h.pushSettings(client)
		h.pushReads(client)
		h.pushDrafts(client)
		h.pushPins(client)
		h.pushScrolls(client)
		h.pushConvPins(client)
		h.pushCheckboxes(client)
		h.pushOpenSet(client)
		h.pushViewing(client)
		h.pushAskgw(client)
		h.pushLockScreen(client)
		// Reconnect resume: re-attach (which recomputes the capability union across
		// attached clients) + replay each conversation the client still has
		// unrendered frames for.
		h.resumeConversations(client, f.Resume)
		// Transient frames (#1064) sent between the roster build and the
		// attach reached only the sockets attached then: send this one what
		// moved, plus every conversation's palette.
		h.catchUpTransient(client, roster)
		// Persist the capability UNION (not just this client's caps) per ATTACHED
		// conv, so a restart that rebuilds bindings caps-less still resolves checks
		// against every device that was attached. Driven off the attach set and not
		// f.Resume: the resume list is bounded (#1737) and naming ~6 conversations
		// would leave the other ~157 resolving caps-less after the next restart,
		// silently degrading them to sequential asks and plain-text wizards.
		// resumeConversations has already attached every binding, so this set is the
		// same one f.Resume used to describe.
		if idx := h.deps.SessionIndex; idx != nil {
			for _, b := range client.attachedBindings() {
				_ = idx.SetChatMetadata(b.agent(), "app", b.chatID, "features", b.featuresCSV())
			}
		}
		client.endBurst(client.paletteRefs(), len(f.Resume), len(f.Features))
		h.offerHeldImages(client)
		h.phoneWaits.heardFrom(client)

	case fap.ConversationOpen:
		h.handleConversationOpen(client, f)

	case fap.ConversationOpenSet:
		h.handleConversationOpenSet(client, f)

	case fap.ViewingPut:
		h.handleViewingPut(client, f)

	case fap.VoiceModePut:
		h.handleVoiceModePut(client, f)

	case fap.DisplayPut:
		h.handleDisplayPut(client, f)

	case fap.ConversationList:
		h.pushRoster(client)

	case fap.ConversationRename:
		h.handleConversationRename(client, f)

	case fap.ConversationSetDefault:
		h.handleConversationSetDefault(f)

	case fap.ConversationArchive:
		h.handleConversationArchive(client, f)

	case fap.SettingPut:
		h.handleSettingPut(f)

	case fap.DraftPut:
		h.handleDraft(client, f)
	case fap.PinPut:
		h.handlePin(client, f)
	case fap.PinsList:
		h.handlePinsList(client)
	case fap.PinSummarize:
		h.handlePinSummarize(client, f)
	case fap.SubagentSummarize:
		h.handleSubagentSummarize(client, f)
	case fap.UsageAccountGet:
		// Off the socket goroutine: it can read the session index.
		safeGo("usage-account", func() { h.handleUsageAccountGet(client, f) })
	case fap.MessageInfoGet:
		// Off the socket goroutine: it reads app-frames.db and api.db.
		safeGo("message-info", func() { h.handleMessageInfoGet(client, f) })
	case fap.SectionsGet:
		// Off the socket goroutine: it reads the session index.
		safeGo("sections-get", func() { h.handleSectionsGet(client, f) })
	case fap.ScrollPut:
		h.handleScroll(client, f)
	case fap.ConvPinPut:
		h.handleConvPin(client, f)
	case fap.CheckboxPut:
		h.handleCheckboxPut(client, f)
	case fap.ConfigGet:
		h.handleConfigGet(client)

	case fap.ConfigPut:
		h.handleConfigPut(client, f)

	case fap.ConfigUnset:
		h.handleConfigUnset(client, f)

	case fap.ServerRestart:
		h.handleServerRestart(client)

	case fap.ClientMessage:
		// Message info (#2992): when this device sent it and when we got it.
		h.frames.PutUserMessageReceipt(f.ConversationID, in.ID, envelopeMillis(in.TS), time.Now().UnixMilli())
		h.routeUserTurn(client, f.ConversationID, f.AgentID, f.Text, h.resolveAttachments(f.Attachments), h.echoAttachmentRefs(f.Attachments), in.ID, in.Seq, platform.SteerPreferenceFromWire(f.Steer), f.TranscribeOnly, f.Voice)

	case fap.ShellCancel:
		h.shellRuns.cancel(f.ConversationID, f.RunID)

	case fap.DepthAck:
		h.handleDepthAction(client, f.ConversationID, f.LeafID, true)

	case fap.DepthDismiss:
		h.handleDepthAction(client, f.ConversationID, f.LeafID, false)

	case fap.InteractiveResponse:
		h.handleInteractiveResponse(client, f)

	case fap.InteractiveProgress:
		h.handleInteractiveProgress(f)

	case fap.AskgwResponse:
		h.handleAskgwResponse(client, f)

	case fap.LockScreenEvent:
		h.handleLockScreenEvent(client, f)

	case fap.WizardResponse:
		// Off the socket goroutine: HandleMessage runs wizard logic that may
		// block (e.g. config/secrets writes), like command dispatch.
		safeGo("wizard-response", func() { h.handleWizardResponse(f) })

	case fap.Command:
		// The app sends any typed "/..." as a Command frame. "/lb <text>"
		// (#3128) is a message, not a command: it takes the message path,
		// which hands it to the agent when the agent has /limit_break and
		// back to routeCommand when it does not.
		if text := limitBreakText(f); text != "" {
			h.frames.PutUserMessageReceipt(f.ConversationID, in.ID, envelopeMillis(in.TS), time.Now().UnixMilli())
			h.routeUserTurn(client, f.ConversationID, f.AgentID, text, nil, nil, in.ID, in.Seq, platform.SteerDefault, false, false)
			return
		}
		h.routeCommand(client, f, "")

	case fap.Ping:
		client.sendRaw(fap.Pong{})

	case fap.ClientTyping:
		// No upstream surface.

	case fap.Read:
		h.handleRead(client, f)

	case fap.ToolResult:
		// Not conversation-scoped — no reliability gating above. Hand straight
		// to the registry, which routes by InvocationID to the waiting
		// InvokeTool caller (if any; late/unsolicited results are dropped).
		h.deliverToolResult(f)

	default:
		// nil Frame (unknown t) — forward-compat, ignore. But say so (#1884):
		// without a line here a zero-hit log grep can't tell "never sent" from
		// "sent and dropped". Once per (socket, type), since prod logs at DEBUG
		// and a mismatched client may repeat the frame every turn.
		if client.firstUnknownType(in.T) {
			appLog.Infof("ignoring unknown inbound frame type %q from device %s (id=%s; repeats on this socket not logged)",
				in.T, client.device(), in.ID)
		}
	}
}

// handleInteractiveResponse routes a button tap back into foci's interactive
// machinery. f.Data is foci's pre-encoded "<promptID>:<index>" token (the app
// echoes Choice.Data verbatim), so it goes straight to HandleInteractiveCallback,
// which fires the registered callback (allow / deny / answer → CC) and returns
// the resolution edit text.
//
// Ordering guard: a tap that advances a multi-question ask re-presents the next
// question — a fresh `interactive` frame on the same binding, re-registering the
// same promptID — *synchronously* inside HandleInteractiveCallback. Emitting the
// "✅ <label>" edit (or deleting the registration) afterward would clobber that
// new question. So if the binding's seq advanced during the callback, we leave
// the prompt and its registration untouched.
func (h *Hub) handleInteractiveResponse(client *wsClient, f fap.InteractiveResponse) {
	// Batched (multi-question) reply. Routed by the batchPrompt registry, not by
	// "Answers non-empty", so a streamed completion — whose answers already
	// arrived as InteractiveProgress, leaving Answers empty — still resolves here.
	// Carried Answers reconcile the accumulated set (covering a dropped progress
	// frame). A Done edit fans out so a second client viewing the form closes it.
	if bp, final, ok := h.claimBatchPrompt(f.PromptID, f.Answers); ok {
		h.resolveBatchedAsk(bp.b, f.PromptID, final, bp.onResp)
		return
	}
	// A submit that lost the claim race to another device's real answer.
	closure, closed := h.batchClosed(f.PromptID)
	if closed && closure.answered {
		appLog.Infof("batched answer for prompt %s already answered on another device — duplicate, ignored", f.PromptID)
		return
	}

	client.mu.Lock()
	b := client.convByID[f.ConversationID]
	client.mu.Unlock()

	// A batched reply (non-empty Answers) with NO live registration: a restart
	// dropped the in-memory batchPrompts map, so a pre-restart batched ask arrives
	// here unrecognised. Route it to the SAME ask-layer entry a registered batched
	// answer uses and fan out the Done edit, instead of the single-prompt dead-end
	// below (which reads the empty Data and fails the callback lookup). #1473 (B).
	// When the ask layer has no pending ask either, the ask is dead: the answer is
	// delivered as a late answer and the form is removed (#1868/#2080).
	if len(f.Answers) > 0 && b != nil {
		if conn := h.PrimaryBot(b.agent()); conn != nil && conn.routeBatchAnswer != nil {
			h.deletePrompt(f.PromptID) // drop any stale single-prompt registration
			if conn.routeBatchAnswer(f.PromptID, f.Answers) {
				b.send(fap.InteractiveProgressEdit{ConversationID: b.convID, PromptID: f.PromptID, Answers: f.Answers, Done: true})
				return
			}
			ph := h.promptHistory(b, f.PromptID)
			ph.removed = ph.removed || closure.removed // the sweep's remove may not be sent yet
			h.resolveDeadPrompt(b, f.PromptID, ph, f.Answers)
			return
		}
	}

	var seqBefore int64
	if b != nil {
		seqBefore = b.currentSeq()
	}

	edit, _, ok := platform.HandleInteractiveCallback(f.Data)
	if !ok {
		// Unknown / expired / already-resolved prompt: no callback fired, so no
		// re-registration could have happened — safe to drop any stale entry.
		h.deletePrompt(f.PromptID)
		// Unless it is a repeat of a recorded answer, the prompt is dead: remove it
		// from the app and deliver the click as a late answer (#1868/#2080).
		switch {
		case b == nil:
		case f.Data == "":
			// A batched answer with no ask router to take it: nothing can be
			// delivered, so only the prompt's last resolution matters (a claim still
			// in flight, else the newest resolution frame) — not its whole history.
			ph := promptHistory{removed: closure.removed}
			if !closed {
				ph = h.lastResolution(b, f.PromptID)
			}
			h.resolveDeadPrompt(b, f.PromptID, ph, nil)
		default:
			ph := h.promptHistory(b, f.PromptID)
			var raw []string
			if a, ok := singleRawAnswer(ph.asked, f.Data); ok {
				raw = []string{a}
			}
			h.resolveDeadPrompt(b, f.PromptID, ph, raw)
		}
		return
	}
	if b != nil && b.currentSeq() != seqBefore {
		// A follow-up question re-rendered + re-registered this promptID; keep both.
		return
	}
	h.deletePrompt(f.PromptID)
	if edit != "" && b != nil {
		b.send(fap.InteractiveEdit{ConversationID: f.ConversationID, PromptID: f.PromptID, Text: edit})
	}
}

// handleInteractiveProgress records one answered question of a batched ask and
// mirrors the accumulated answers to the other attached clients, so a form can
// be part-answered on one device and finished on another.
func (h *Hub) handleInteractiveProgress(f fap.InteractiveProgress) {
	bp, ok := h.batchPromptByID(f.PromptID)
	if !ok {
		return
	}
	bp.mu.Lock()
	if f.Index < 0 || f.Index >= len(bp.answers) {
		bp.mu.Unlock()
		return
	}
	bp.answers[f.Index] = f.Answer
	snapshot := append([]string(nil), bp.answers...)
	bp.mu.Unlock()
	bp.b.send(fap.InteractiveProgressEdit{ConversationID: f.ConversationID, PromptID: f.PromptID, Answers: snapshot})
}

// handleConversationOpen creates a server-assigned conversation for an agent
// (the server owns conversationId; the app learns it from the roster reply). A
// supplied sessionKey resumes a specific named/independent session for it.
func (h *Hub) handleConversationOpen(client *wsClient, f fap.ConversationOpen) {
	agentID := f.AgentID
	if agentID == "" || h.PrimaryBot(agentID) == nil {
		agentID = h.defaultAgentID()
	}
	if h.PrimaryBot(agentID) == nil {
		client.sendRaw(fap.ErrorFrame{Code: "no_agent", Message: "no agent available"})
		return
	}

	// Reopening a named session that already has a durable conversation must
	// reuse it, not mint a duplicate that races the existing binding in
	// bySession. Only a fresh open (no session key, or an unknown one) creates a
	// new conversation. Legacy (pre-stable-identity) keys from an older client
	// DB are normalised first so the reopen finds the migrated conversation.
	if f.SessionKey != "" {
		if stable, isLegacy := session.LegacyKeyToStable(f.SessionKey); isLegacy {
			f.SessionKey = stable
		}
		if existing := h.bindingForSession(f.SessionKey); existing != nil {
			existing.attach(client)
			h.pushRoster(client)
			return
		}
	}

	// Adopt a client-assigned id when supplied (#new-conv-instant) so the app can
	// create + open the conversation locally without waiting to learn the id;
	// otherwise mint one. ensureBinding is idempotent, so a reopen of an id that
	// already has a binding (e.g. after the first message already created it)
	// reuses it rather than minting a duplicate.
	convID := f.ConversationID
	if convID == "" {
		convID = fap.NewULID()
	}
	b := h.ensureBinding(client, agentID, convID)
	if f.SessionKey != "" {
		h.adoptSession(b, f.SessionKey)
	}
	// Advertise the new conversation (+ its session key) via an updated roster;
	// the app upserts it from the hello frame. Broadcast, not just to the
	// creating socket: the user's other live devices must learn a new chat the
	// moment it is minted, not on their next reconnect (#1558). The roster is
	// how they get its metadata at all — conversation.openSync carries bare IDs,
	// so a mirrored open-set alone names a conversation the peer knows nothing
	// about.
	h.pushRosterAll()
}

// handleConversationRename sets (or clears, when Title is empty) the user-friendly
// alias for a conversation. The alias persists in the session index's chat_metadata
// keyed by the stable app chatID — so it survives session-key rotation and restarts —
// and the updated roster is broadcast to every live socket, so the new name appears
// on the user's other devices immediately rather than on their next reconnect (#1558).
func (h *Hub) handleConversationRename(client *wsClient, f fap.ConversationRename) {
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		return
	}
	if idx := h.deps.SessionIndex; idx != nil {
		var err error
		if f.Claim {
			err = h.claimAlias(b, f.Title)
		} else {
			err = idx.SetChatAliasUnique(b.agent(), "app", b.chatID, f.Title)
		}
		if err != nil {
			appLog.Warnf("rename %s (claim=%v): persist alias: %v", f.ConversationID, f.Claim, err)
			code, msg := "rename_failed", "Couldn't save that name."
			if errors.Is(err, session.ErrAliasTaken) {
				code, msg = "alias_taken", "That name is already used by another chat."
			}
			client.sendRaw(fap.ErrorFrame{ConversationID: f.ConversationID, Code: code, Message: msg, Retryable: true})
			return
		}
		// Clear alias_auto: user-set names must not be overwritten by
		// future backend-generated thread names.
		if err := idx.SetChatMetadata(b.agent(), "app", b.chatID, "alias_auto", ""); err != nil {
			appLog.Debugf("rename %s: clear alias_auto: %v", f.ConversationID, err)
		}
	}
	h.pushRosterAll()
}

// claimAlias gives title to b's chat and renames each other chat that held it
// to "<title> <its last activity>" (#2709). The holders' last activity is hub
// state, so it is read here; SessionIndex.ClaimChatAlias re-checks the holder
// set and writes every alias in one transaction.
func (h *Hub) claimAlias(b *convBinding, title string) error {
	idx := h.deps.SessionIndex
	holders, err := idx.ChatsHoldingAlias(b.agent(), "app", title, b.chatID)
	if err != nil {
		return err
	}
	displaced := make(map[int64]string, len(holders))
	for chatID, held := range holders {
		// The holder's own spelling of the name, not the claimer's.
		displaced[chatID] = displacedAlias(held, h.lastActivityForChat(b.agent(), chatID))
	}
	renamed, err := idx.ClaimChatAlias(b.agent(), "app", b.chatID, title, displaced)
	if err != nil {
		return err
	}
	for chatID, name := range renamed {
		appLog.Infof("rename %s: claimed %q from chat %d, now %q", b.convID, strings.TrimSpace(title), chatID, name)
	}
	return nil
}

// displacedAlias is the name a chat gets when another chat claims its alias:
// the alias plus the chat's last activity in the server's local time, or
// " (old)" when the chat has no recorded activity.
func displacedAlias(alias string, lastActMs int64) string {
	if lastActMs <= 0 {
		return alias + " (old)"
	}
	return alias + " " + time.UnixMilli(lastActMs).Local().Format("2006-01-02 15:04")
}

// lastActivityForChat is the chat's last visible frame time (unix ms): the live
// binding's when one exists, else the durable frame store's via the chat's
// conv_id. 0 when neither knows.
func (h *Hub) lastActivityForChat(agentID string, chatID int64) int64 {
	h.mu.RLock()
	var live *convBinding
	for _, c := range h.convs {
		if c.agent() == agentID && c.chatID == chatID {
			live = c
			break
		}
	}
	h.mu.RUnlock()
	if live != nil {
		return live.lastActivity()
	}
	convID, err := h.deps.SessionIndex.GetChatMetadata(agentID, "app", chatID, "conv_id")
	if err != nil || convID == "" {
		return 0
	}
	_, ms, _ := h.frames.LastVisible(convID)
	return ms
}

// handleConversationSetDefault sets (f.IsDefault) or clears this conversation as
// the agent's default chat for the app platform. The default persists in the
// session index keyed by the stable app chatID — surviving session-key rotation
// and restarts — and is used by keepalive/cron routing. The updated roster (with
// ConversationInfo.IsDefault) is broadcast to every live socket, so the moved
// default lands on the user's other devices immediately (#1558) — it must, since
// a stale default there would mis-route a session-blind send. Setting a new default clears any
// previous one for the platform (SetDefaultChat deletes-then-sets). Mirrors
// handleConversationRename (the established per-chat-metadata round-trip).
func (h *Hub) handleConversationSetDefault(f fap.ConversationSetDefault) {
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		return
	}
	if idx := h.deps.SessionIndex; idx != nil {
		var err error
		if f.IsDefault {
			err = idx.SetDefaultChat(b.agent(), "app", b.chatID)
		} else {
			err = idx.ClearDefaultChat(b.agent(), "app")
		}
		if err != nil {
			appLog.Warnf("setDefault %s (isDefault=%v): %v", f.ConversationID, f.IsDefault, err)
		}
	}
	h.pushRosterAll()
}

// handleConversationArchive sets or clears the archived flag on a conversation.
// Reversible — unlike the old destructive archive, this does NOT purge replay
// frames, drop the binding, flip session status, or fire a final reflection.
// It persists only the is_archived flag (keyed by agent+platform+chatID in
// chat_metadata, alongside is_default) and broadcasts an updated roster so the
// app and every other device reconciles at once, rather than on their next
// reconnect (#1558). The binding stays live: inbound frames
// still flow and history is retained, so unarchive (Archived=false) restores the
// full thread. Archiving the agent's default chat is refused with an ErrorFrame
// (the client's Archive control is disabled for the default, so this is a
// belt-and-braces guard for other devices/older clients): a default that could
// be archived would silently degrade session-blind delivery. Mirrors
// handleConversationSetDefault (the established per-chat-metadata round-trip).
// (#app-archive-flag) The root of a depth tree carries its leaves' conversations
// with it (#2613, syncDepthLeavesArchived).
//
// A re-applied archive that MATCHES the current flag is a no-op: skip both the
// write and the broadcast (#1989, part 2 of #1981). This matters because an
// archived conversation gets no further server frames — the server skips
// commands and replay for archived chats — so the archive frame that caused it
// is never acked by a later piggyback and sits in the client's durable outbox
// forever, resent on every reconnect. The server's inbound dedup is in-memory
// only, so the first reconnect after any gateway restart re-applies the whole
// backlog as "fresh" events. Without this guard, 50 stuck archives in one
// burst became 50 full pushRosterAll broadcasts (observed 2026-09-23,
// triggering a client backfill storm and SQLITE_BUSY). No reply is needed for
// the no-op: the sender's optimistic local flag already matches the server, so
// there is nothing to revert (unlike the refused-default case above). Getting
// the stuck frame ACKED so it leaves the client's outbox is a separate fix
// (#1988) — note that dispatchInbound's ackInbound consumes the CLIENT's ack of
// our frames; it does not ack this frame.
func (h *Hub) handleConversationArchive(client *wsClient, f fap.ConversationArchive) {
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		appLog.Debugf("archive %s: no live binding (flag not set)", f.ConversationID)
		return
	}
	if idx := h.deps.SessionIndex; idx != nil {
		if f.Archived && idx.DefaultChatForAgent(b.agent(), "app") == b.chatID {
			appLog.Infof("refused archive of default conversation %s (agent %s)", f.ConversationID, b.agent())
			client.sendRaw(fap.ErrorFrame{ConversationID: f.ConversationID, Code: "archive_default", Message: "This is the default chat. Set another default before archiving it."})
			// Per-socket, deliberately: nothing changed server-side, and only this
			// device applied the optimistic flag that needs reverting.
			h.pushRoster(client)
			return
		}
		changed := true
		if current, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, "is_archived"); err != nil {
			appLog.Warnf("archive %s: read current state: %v", f.ConversationID, err)
		} else if (current == "true") == f.Archived {
			changed = false
		}
		if changed {
			if err := idx.SetArchivedChat(b.agent(), "app", b.chatID, f.Archived); err != nil {
				appLog.Warnf("archive %s (archived=%v): %v", f.ConversationID, f.Archived, err)
			}
		}
		// A depth-mode leaf's conversation follows its root (#2613); a leaf
		// out of step with an unchanged root is still brought into line.
		if n := h.syncDepthLeavesArchived(b, f.Archived); n > 0 {
			changed = true
		}
		if !changed {
			appLog.Debugf("archive %s: already archived=%v, no-op (no broadcast)", f.ConversationID, f.Archived)
			return
		}
	}
	appLog.Infof("archived=%v conversation %s (session %s, frames retained)", f.Archived, f.ConversationID, b.key())
	h.pushRosterAll()
	if !f.Archived {
		// A syncSnapshots socket's connect burst left this conversation's
		// sync state out while it was archived (#3408); the roster that now
		// lists it carries none of it. Its depth leaves came back with it.
		h.pushArchivedSyncAll(append([]*convBinding{b}, h.depthLeavesOf(b)...)...)
	}
}

// handleSettingPut persists one synced app-preference to the global bag and
// re-broadcasts the stored snapshot to every settings-capable client (including
// the sender, whose local guard drops the echo). Save and send run under one
// settingsMu hold so every client sees the snapshots in save order (#2081).
func (h *Hub) handleSettingPut(f fap.SettingPut) {
	if f.Key == "" {
		return
	}
	h.settingsMu.Lock()
	defer h.settingsMu.Unlock()
	if stored, ok := h.storeAppSetting(f.Key, f.Value); ok {
		h.notifySystem.Store(parseNotifySystemMessages(stored))
		h.broadcastSettings(stored)
	}
}

// handleRead persists a conversation's read watermark and mirrors it to the
// user's other devices. The reliability gate already consumed the frame's ack;
// this adds the cross-device half.
func (h *Hub) handleRead(client *wsClient, f fap.Read) {
	if f.MessageID == "" {
		return
	}
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		return
	}
	h.applyRead(client, b, f.MessageID)
}

// applyRead moves b's read watermark to messageID and mirrors it to every
// connected device except sender. A device's Read (handleRead) passes itself
// as sender; a server-originated read (close_session's mark_read, #2592)
// passes nil, so every device, including one showing the chat, follows.
func (h *Hub) applyRead(sender *wsClient, b *convBinding, messageID string) {
	advance := true
	if idx := h.deps.SessionIndex; idx != nil {
		// The watermark only moves forward: a stale device's Read (it read an older
		// message, or its frame arrived late) must not drag the stored value back,
		// since that value is what pushReads replays to every reconnecting device.
		// Compare-and-set under readMu so two devices' reads can't interleave.
		h.readMu.Lock()
		cur, _ := idx.GetChatMetadata(b.agent(), "app", b.chatID, "last_read")
		advance = readWatermarkAdvances(cur, messageID)
		if advance {
			_ = idx.SetChatMetadata(b.agent(), "app", b.chatID, "last_read", messageID)
		}
		h.readMu.Unlock()
		// A Read naming the stored watermark itself is still mirrored (#1515): the
		// client sends one whenever its read state changes, and that includes its
		// unread count changing while the watermark stays put (an answered ask
		// stops counting). Each device derives its unread count from the
		// watermark it applies, so relaying the re-assertion is what lets the
		// others follow. Only a regression is dropped.
		if !advance && messageID != cur {
			return
		}
	}
	h.broadcastExcept(sender, fap.ReadSync{ConversationID: b.convID, MessageID: messageID})
	// A device whose socket is released never hears that ReadSync until it next
	// connects, so its notification for this chat outlives the read (#2182). A
	// re-asserted watermark already sent its wake when it first advanced, so only
	// a real advance sends one; the reconnect's pushReads re-applies it anyway.
	if advance {
		h.pusher.notifyRead(b.convID, messageID, h.connectedDeviceIDs)
	}
}

// readWatermarkAdvances reports whether next should replace the stored read
// watermark cur. Message ids are ULIDs (server- and client-minted alike), whose
// fixed-width Crockford form sorts by mint time, so a plain string compare
// orders them. An id that isn't a ULID (legacy/foreign) can't be ordered and is
// accepted, which is the pre-#1204 behaviour.
func readWatermarkAdvances(cur, next string) bool {
	if cur == "" {
		return true
	}
	if _, ok := fap.ULIDTime(cur); !ok {
		return true
	}
	if _, ok := fap.ULIDTime(next); !ok {
		return true
	}
	return next > cur
}

// handleConversationOpenSet records this connection's open-set (for keepalive
// warming), persists it as the user's shared open-set, and mirrors it to the
// user's other devices so they reconcile their open tabs. Idempotent full
// replace — but no longer the only writer: mintFacetConversation appends a
// minted facet chat and the auto-close sweep (#1243) removes stale ones, so
// the store + fan-out pair runs under openSetMu (like the sweep's and the
// mint's own pairs), keeping one writer's set from being overwritten by
// another's stale copy.
func (h *Hub) handleConversationOpenSet(client *wsClient, f fap.ConversationOpenSet) {
	// storeOpenChats is the load-bearing half. The per-socket map that used to be
	// built here was written and never read (#1742); OpenSessionsForAgent resolves
	// keepalive warming from the PERSISTED set, precisely because a live-socket
	// view was abandoned the moment the app backgrounded.
	h.openSetMu.Lock()
	prev := h.loadOpenChats()
	h.storeOpenChats(f.ConversationIDs)
	h.broadcastExcept(client, fap.ConversationOpenSync{ConversationIDs: f.ConversationIDs})
	h.openSetMu.Unlock()
	h.logOpenSetChange(client, prev, f.ConversationIDs)
	// Attach this socket as a live fan-out target for every open conversation it
	// already has a binding for but isn't attached to yet. A conversation first
	// learned AFTER the socket's hello — minted on another device and mirrored via
	// conversation.openSync, then rendered from durable HTTP backfill — never joined
	// its binding's client set (attach otherwise happens only via connect-time
	// resumeConversations, a self-minted ConversationOpen, an active send, or a
	// server-side ensureBinding creating it while the socket is connected), so it
	// missed live fan-out until the socket's next reconnect/resume. Seed the ack to
	// the current high-water: the socket backfilled history over HTTP and needs only
	// future frames, and the seed keeps a fresh reader from pinning the replay-buffer
	// trim floor at 0. Idempotent — skip an already-attached socket so an established
	// reader's ack isn't reset. Outside openSetMu: it touches bindings, not the
	// open-set row.
	for _, id := range f.ConversationIDs {
		h.mu.RLock()
		b := h.convs[id]
		h.mu.RUnlock()
		if b == nil || b.isAttached(client) {
			continue
		}
		b.attach(client)
		b.seedClientAck(client, b.currentSeq())
	}
}

// logOpenSetChange records which device replaced the shared open-set and what
// it added and removed, at INFO, so "which device closed my chat" is answerable
// from the log alone (#2576): the replace is mirrored to every other device,
// which then closes the removed tabs. A re-send of the same set changes nothing
// and logs at DEBUG only.
func (h *Hub) logOpenSetChange(client *wsClient, prev, next []string) {
	added, removed := setDelta(prev, next)
	dev := client.device()
	if len(added) == 0 && len(removed) == 0 {
		appLog.Debugf("open-set unchanged: device=%s open=%d", dev, len(next))
		return
	}
	appLog.Infof("open-set replaced: device=%s label=%q open=%d added=%v removed=%v",
		dev, h.devices.label(dev), len(next), added, removed)
}

// setDelta returns the ids in next but not prev (added) and in prev but not
// next (removed), each in its source order.
func setDelta(prev, next []string) (added, removed []string) {
	inPrev := make(map[string]struct{}, len(prev))
	for _, id := range prev {
		inPrev[id] = struct{}{}
	}
	inNext := make(map[string]struct{}, len(next))
	for _, id := range next {
		inNext[id] = struct{}{}
		if _, ok := inPrev[id]; !ok {
			added = append(added, id)
		}
	}
	for _, id := range prev {
		if _, ok := inNext[id]; !ok {
			removed = append(removed, id)
		}
	}
	return added, removed
}

// handleDraft persists a conversation's unsent composer text and mirrors it to
// the user's other devices. Empty Text is a valid clear (composer emptied /
// message sent) — unlike handleRead, there is no non-empty guard. Fire-and-
// forget: DraftPut is not conversation-reliability-scoped (see inboundConvID),
// so there is no ack to fold here.
func (h *Hub) handleDraft(client *wsClient, f fap.DraftPut) {
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	// The length, never the text: a draft is private and this goes to foci.log. The
	// line exists so "did the device's put arrive?" has a direct answer (#2971).
	appLog.Debugf("draft %s: put from device=%s len=%d bound=%t", f.ConversationID, client.deviceID, len(f.Text), b != nil)
	if b == nil {
		return
	}
	if idx := h.deps.SessionIndex; idx != nil {
		if err := idx.SetChatMetadata(b.agent(), "app", b.chatID, "draft", f.Text); err != nil {
			appLog.Warnf("draft %s: persist: %v", f.ConversationID, err)
		}
	}
	h.broadcastExcept(client, fap.DraftSync{ConversationID: f.ConversationID, Text: f.Text})
}

// handlePin folds one message's pin toggle into the conversation's stored pinned
// set and mirrors the WHOLE resulting set to the user's other devices. Message
// pin only: the roster's conversation pin is a separate scalar mirror
// (handleConvPin / chatMetaConvPinned, #2313).
//
// Unlike handleDraft/handleRead this is a read-modify-write, so it is serialised
// on pinsMu: two devices toggling different messages in the same chat at the same
// instant would otherwise each write a set computed from the same stale base and
// one pin would vanish. Fire-and-forget on the wire like DraftPut (no ack), but
// the store update is not an idempotent overwrite the way a draft is, which is
// why the lock is here and not there.
//
// With no SessionIndex there is nowhere to fold the change into, so nothing is
// broadcast either — a PinSync computed from an unreadable set would tell the
// other devices to unpin everything.
//
// Labels (#2670) live beside the set under chatMetaPinMeta and are written in
// the same critical section. A label is taken only when the message goes from
// unpinned to pinned; a PinPut for a message already pinned (a re-delivery, or
// a second device that had not seen the pin yet) leaves its label alone, so no
// path edits a label. At that same transition the server snapshots the
// message's snippet and send time from the frame store, so the All pins view
// can still list the pin after the frame store trims the message. An unpin
// drops the entry, so pinning again takes the new label.
func (h *Hub) handlePin(client *wsClient, f fap.PinPut) {
	if f.MessageID == "" {
		return
	}
	h.mu.RLock()
	b := h.convs[f.ConversationID]
	h.mu.RUnlock()
	if b == nil {
		return
	}
	idx := h.deps.SessionIndex
	if idx == nil {
		return
	}
	h.pinsMu.Lock()
	stored, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, chatMetaPins)
	if err != nil {
		h.pinsMu.Unlock()
		appLog.Warnf("pin %s/%s: read pins: %v", f.ConversationID, f.MessageID, err)
		return
	}
	old := session.DecodeChatSet(stored)
	wasPinned := false
	for _, id := range old {
		if id == f.MessageID {
			wasPinned = true
			break
		}
	}
	ids := applyPin(old, f.MessageID, f.Pinned)
	if err := idx.SetChatMetadata(b.agent(), "app", b.chatID, chatMetaPins, session.EncodeChatSet(ids)); err != nil {
		h.pinsMu.Unlock()
		appLog.Warnf("pin %s/%s: write pins: %v", f.ConversationID, f.MessageID, err)
		return
	}
	metaStored, err := idx.GetChatMetadata(b.agent(), "app", b.chatID, chatMetaPinMeta)
	if err != nil {
		// The set is written and authoritative; fan it out unlabelled rather
		// than leave the other devices with a stale set.
		h.pinsMu.Unlock()
		appLog.Warnf("pin %s/%s: read pin meta: %v", f.ConversationID, f.MessageID, err)
		h.broadcastExcept(client, fap.PinSync{ConversationID: f.ConversationID, MessageIDs: ids})
		return
	}
	meta := decodePinMeta(metaStored)
	changed := prunePinMeta(meta, ids)
	if f.Pinned && !wasPinned {
		m := pinMeta{Label: normalisePinLabel(f.Label)}
		if p, ok := h.frames.MessagePreviews(b.convID, map[string]struct{}{f.MessageID: {}})[f.MessageID]; ok {
			m.Snippet, m.SentMs = p.Snippet, p.SentMs
		}
		if m != (pinMeta{}) {
			meta[f.MessageID] = m
			changed = true
		}
	}
	if changed {
		if err := idx.SetChatMetadata(b.agent(), "app", b.chatID, chatMetaPinMeta, encodePinMeta(meta)); err != nil {
			appLog.Warnf("pin %s/%s: write pin meta: %v", f.ConversationID, f.MessageID, err)
		}
	}
	h.pinsMu.Unlock()
	h.broadcastExcept(client, fap.PinSync{ConversationID: f.ConversationID, MessageIDs: ids, Labels: pinLabels(ids, meta)})
}

// limitBreakText is the message text of a Command frame that is a
// limit-break message with text ("/lb hey", #3128), or "" for any other
// command.
func limitBreakText(f fap.Command) string {
	text := "/" + strings.TrimPrefix(f.Name, "/")
	if args := strings.TrimSpace(f.Args); args != "" {
		text += " " + args
	}
	if rest, ok := platform.ParseLimitBreak(text); !ok || rest == "" {
		return ""
	}
	return text
}

// routeCommand dispatches a slash command through the agent's command registry,
// returning its response as message frame(s). Dispatch runs off the read pump
// because some commands do real work.
// echoID is the message id for the user echo of the command. It is the
// inbound message's id when the command arrived as message text (typed, or
// produced by a message transform such as "st" → "/stop"): the sending device
// shows an optimistic bubble under that id, so the echo replaces its text with
// the command instead of adding a second bubble (#2830). Empty (a Command
// frame, which has no bubble) mints a fresh id.
func (h *Hub) routeCommand(client *wsClient, f fap.Command, echoID string) {
	if f.ConversationID == "" || f.Name == "" {
		return
	}
	client.mu.Lock()
	deviceID := client.deviceID
	client.mu.Unlock()
	// Agent comes from the frame (the conversation's owner), not a socket-wide
	// focus; bind first so b.agentID stays authoritative for a warm conversation.
	agentID := f.AgentID
	if agentID == "" {
		agentID = h.defaultAgentID()
	}
	h.mu.RLock()
	existed := h.convs[f.ConversationID] != nil
	h.mu.RUnlock()
	b := h.ensureBinding(client, agentID, f.ConversationID)
	if existed && f.AgentID != "" && f.AgentID != b.agent() {
		appLog.Warnf("frame agentId %q disagrees with conversation owner %q (conv=%q) — routing to owner", f.AgentID, b.agent(), f.ConversationID)
	}
	conn := h.PrimaryBot(b.agent())
	if conn == nil || conn.commands == nil {
		client.sendRaw(fap.ErrorFrame{ConversationID: f.ConversationID, Code: "no_commands", Message: "commands unavailable"})
		return
	}
	// A command is user activity too — record interaction so the periodic
	// runner (reflection/consolidation/reset-idle-guard) sees the user as active
	// even when the turn is a slash-command rather than an enqueued message.
	if conn.OnUserMessage != nil {
		conn.OnUserMessage()
	}
	req := command.Request{
		Name:       strings.ToLower(strings.TrimPrefix(f.Name, "/")),
		Args:       f.Args,
		SessionKey: b.key(),
		UserID:     deviceID,
		ChatID:     b.chatID,
		Source:     "app",
		QuotedText: f.QuotedText,
	}
	safeGo("dispatch-command", func() { h.dispatchCommand(client, conn, b, req, echoID) })
}

func (h *Hub) dispatchCommand(client *wsClient, conn *appConn, b *convBinding, req command.Request, echoID string) {
	ctx := h.deps.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// Inject the session key into ctx so commands that read it via
	// tools.SessionKeyFromContext (e.g. /stop, /reset, /plan) work in the
	// app path. Telegram's Dispatcher does this at dispatchRequest; the app
	// path bypasses the queue and calls Dispatch directly. Without this,
	// /stop from the app UI returns "no active session". See TODO #88.
	ctx = tools.WithSessionKey(ctx, req.SessionKey)

	// Echo the user's command back as a user-role message BEFORE dispatch.
	// Telegram's client renders outgoing text natively; the app relies on
	// server-pushed frames, so without this echo the user sees only the
	// system response (e.g. "📋 Planning…") with no indication of what they
	// sent. Mirrors Telegram's "your command always appears" behaviour.
	// Emitted before dispatch so it shows regardless of outcome (success,
	// error, unknown) — same as a typed /command on Telegram.
	userText := "/" + req.Name
	if req.Args != "" {
		userText += " " + req.Args
	}
	if echoID == "" {
		echoID = fap.NewULID()
	}
	b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: echoID, Role: "user", Text: userText})

	// Snapshot the session's wizard generation so maybeStartWizard can tell
	// whether this dispatch activated a (new) wizard for it.
	wizardGenBefore := conn.commands.WizardGen(req.SessionKey)

	resp, handled, err := conn.commands.Dispatch(ctx, req, conn.cmdCtx)
	switch {
	case err != nil:
		b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: fap.NewULID(), Role: "system", Text: "command error: " + err.Error()})
		return
	case !handled:
		b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: fap.NewULID(), Role: "system", Text: "unknown command: /" + req.Name})
		return
	}
	// A command that activated a wizard delivers its prompt as a structured
	// wizard.step frame (capable clients only) — the plain-text render below
	// would duplicate it.
	if !h.maybeStartWizard(conn, b, resp, userText, req.SessionKey, wizardGenBefore) {
		for _, part := range resp.DisplayParts() {
			b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: fap.NewULID(), Role: "system", Text: part})
		}
	}
	_ = platform.SendDocAndRemove(conn, b.chatID, resp.DocPath, "")
	// Foreground a conversation on the requesting device only (e.g. the new
	// conversation /facet just minted). Existence + open-set already synced to
	// all devices; focus is device-local, so this frame targets one socket.
	if resp.OpenConversationID != "" && client != nil {
		client.sendRaw(fap.ConversationForeground{ConversationID: resp.OpenConversationID})
	}
	// Commands that change the model (e.g. /model, /effort) can flip the
	// visibility of capability-gated commands — re-evaluate and push.
	if req.Name == "model" || req.Name == "effort" || req.Name == "thinking" || req.Name == "speed" || req.Name == "mode" {
		h.pushCommands(b)
	}
}

// inboundConvID returns the conversationId a client frame is scoped to, or ""
// for socket-level frames (hello / conversation.open / list / ping) that carry
// no conversation and bypass the reliability gate.
func inboundConvID(frame any) string {
	switch f := frame.(type) {
	case fap.ClientMessage:
		return f.ConversationID
	case fap.InteractiveResponse:
		return f.ConversationID
	case fap.WizardResponse:
		return f.ConversationID
	case fap.Command:
		return f.ConversationID
	case fap.ShellCancel:
		return f.ConversationID
	case fap.ClientTyping:
		return f.ConversationID
	case fap.Read:
		return f.ConversationID
	case fap.ConversationRename:
		return f.ConversationID
	case fap.ConversationSetDefault:
		return f.ConversationID
	case fap.ConversationArchive:
		return f.ConversationID
	case fap.DepthAck:
		return f.ConversationID
	case fap.DepthDismiss:
		return f.ConversationID
	default:
		return ""
	}
}

// routeUserTurn resolves the agent + conversation binding and enqueues a user
// turn. A turn with neither text nor attachments, or no conversation, is ignored.
//
// inID/inSeq are the inbound frame's envelope id/seq. The reliability gate in
// dispatchInbound only dedups frames whose binding already exists; the first
// message of a brand-new conversation creates its binding *here*, so the gate
// skipped it. We seed the freshly created binding's dedup set below so a copy
// replayed from the client outbox after a reconnect is dropped (the image
// double-send bug). A warm binding was already recorded by the gate, so we
// only seed when we just created it.
//
// echoRefs are the message's attachment refs as the client sent them (see
// echoAttachmentRefs); they ride on the user-role echo so the user's other
// devices can show the files (#2161). atts is the resolved form the agent gets.
//
// A depth-mode leaf is a conversation of its own (#2611), so a reply to one
// arrives here like any message; the depth manager hears of it first
// (LeafUserMessage: a done leaf becomes a side thread).
//
// spoken marks the text as a transcript the app streamed through /app/stt/stream
// (fap.ClientMessage.Voice, #3018). A spoken text is treated like a
// transcribed voice note: the turn is tagged voice (Envelope.Voice) when the
// sending device has the chat in voice mode (#3048), and it is
// never a "!cmd", a command or a message transform, which a voice note's
// transcript never reaches either (it is transcribed after them).
func (h *Hub) routeUserTurn(client *wsClient, convID, agentID, text string, atts []platform.Attachment, echoRefs []fap.AttachmentRef, inID string, inSeq int64, steer platform.SteerPreference, transcribeOnly, spoken bool) {
	if convID == "" || (text == "" && len(atts) == 0) {
		return
	}

	// A typed "!cmd" (#2812): only text with no attachment. A transcribe-only send
	// never runs anything: its text is headed for the composer.
	shellScript, isShell := "", false
	if len(atts) == 0 && len(echoRefs) == 0 && !transcribeOnly && !spoken {
		shellScript, isShell = usercmd.Parse(text)
	}

	// Command interception: if the text is a routable command (/cmd or .cmd),
	// divert to the command dispatch path instead of enqueuing an agent turn.
	// This mirrors Telegram/Discord's interception pipeline — without it,
	// "/misc pprof on" would start a turn (firing a typing indicator) and be
	// sent to the LLM as a user message rather than executed as a command.
	// IsRoutableCommand already guards against file paths (/home/foci/x has an
	// embedded slash in its first token → not a command) and only routes .cmd
	// when the command is actually registered (so ".sigh" reaches the agent).
	if text != "" && !spoken && (text[0] == '/' || text[0] == '.') {
		aid := agentID
		if aid == "" {
			aid = h.defaultAgentID()
		}
		if conn := h.PrimaryBot(aid); conn != nil && conn.commands != nil {
			if dispatch.IsRoutableCommand(text, conn.commands) {
				name, args, _ := strings.Cut(text[1:], " ")
				h.routeCommand(client, fap.Command{
					ConversationID: convID,
					AgentID:        agentID,
					Name:           name,
					Args:           args,
				}, inID)
				return
			}
		}
	}

	// Apply message transforms (mirrors the Telegram/Discord interceptor).
	// A transform can rewrite the text or turn it into a command (e.g. "st" → "/stop").
	if text != "" && !isShell && !spoken {
		aid := agentID
		if aid == "" {
			aid = h.defaultAgentID()
		}
		if conn := h.PrimaryBot(aid); conn != nil && conn.agentRef != nil {
			if transformed := conn.agentRef.TransformMessage(text); transformed != text {
				text = transformed
				// A transform may have produced a command — try dispatching it.
				if text != "" && (text[0] == '/' || text[0] == '.') && conn.commands != nil {
					if dispatch.IsRoutableCommand(text, conn.commands) {
						name, args, _ := strings.Cut(text[1:], " ")
						h.routeCommand(client, fap.Command{
							ConversationID: convID,
							AgentID:        agentID,
							Name:           name,
							Args:           args,
						}, inID)
						return
					}
				}
			}
		}
	}

	client.mu.Lock()
	deviceID := client.deviceID
	client.mu.Unlock()

	// The conversation determines its agent. A warm binding records the owning
	// agent (fixed at creation) and its session key is prefixed with it; the
	// frame's agentId is authoritative only to seed a cold binding (e.g. after a
	// server restart evicted it from memory). Either way we route to b.agentID —
	// never a socket-wide "current agent", which on a multi-agent socket could
	// disagree with the conversation, enqueue to the wrong agent carrying this
	// conversation's session key, and get the turn silently dropped by the
	// ownership invariant (#906/#907). agentId empty (legacy/forward-compat) only
	// seeds the default agent when minting a brand-new conversation.
	frameAgent := agentID
	if agentID == "" {
		agentID = h.defaultAgentID()
	}
	h.mu.RLock()
	existed := h.convs[convID] != nil
	h.mu.RUnlock()
	b := h.ensureBinding(client, agentID, convID)

	// Tripwire: a well-behaved client derives agentId from the conversation row,
	// so it can never disagree with the owning binding. If it does, a client has
	// regressed — route to the owner (b.agentID, authoritative) but make the
	// mismatch loud so we catch it instead of silently correcting (#906/#907).
	if existed && frameAgent != "" && frameAgent != b.agent() {
		appLog.Warnf("frame agentId %q disagrees with conversation owner %q (conv=%q) — routing to owner", frameAgent, b.agent(), convID)
	}

	conn := h.PrimaryBot(b.agent())
	if conn == nil {
		appLog.Warnf("no agent for inbound message (agent=%q conv=%q)", b.agent(), convID)
		client.sendRaw(fap.ErrorFrame{
			ConversationID: convID,
			Code:           "no_agent",
			Message:        "no agent is available for this conversation",
		})
		return
	}

	if !existed {
		// First message on a cold binding: record its envelope id so the gate
		// drops the replayed copy after a reconnect.
		b.acceptInbound(client, inID, inSeq)
		// This message just MINTED the conversation — the app can send into an id
		// the server has never seen (ConversationOpen is fire-and-forget and is
		// dropped outright if the socket was down when the chat was created), and
		// ensureBinding pushes no roster of its own. Without this the conversation
		// exists server-side yet appears on no device's roster until each one
		// reconnects, which is #1558 through a second entry point.
		h.pushRosterAll()
	}
	if isShell && h.startShellCommand(conn, b, shellScript, text, inID, deviceID, steer) {
		return
	}
	text, atts, voiceTranscribed := h.transcribeVoice(conn, text, atts)
	// Only a device in voice mode sends voice turns (#3048, Dick 2026-11-11:
	// "One off voice notes should no longer start voice mode. They are
	// transcribed and sent, end of. Reply is text-only"). A one-off voice note
	// from a device not in voice mode is a plain text turn: no via=voice, no
	// low effort, no spoken reply.
	voiceTranscribed = (voiceTranscribed || spoken) && client.inVoiceMode(convID)
	if transcribeOnly {
		// Return the transcript for the user to edit; don't echo or run a turn.
		// Ephemeral (sendRaw, no seq/durability) to the recording device only: it's a
		// one-shot composer drop, not conversation content. Persisting it (b.send) made it
		// replay on every backfill and re-inject as a "stuck draft"; worse, a seq-scoped
		// frame the client can't advance past would pin the resume mark. Best-effort is
		// fine — the sender's socket is live (it just sent the note over it).
		client.sendRaw(fap.Transcript{ConversationID: convID, Text: text})
		return
	}
	if text == "" && len(atts) == 0 {
		return // voice transcription yielded nothing and there's no other content
	}
	// Echo the user's message back as a durable user-role frame so it persists to
	// the replay store and reaches other devices. The sending device reconciles it
	// against its optimistic copy by MessageID (the inbound envelope id), so it
	// doesn't double-render. Without this the message lives only on the sender; a
	// freshly-paired device (which rebuilds from replayed server frames) never sees
	// it — only agent/system messages, which already flow as server frames.
	// The echo carries the attachment refs too, and is sent for a file with no
	// caption, so other devices show the files as placeholders they fetch on
	// tap (#2161).
	if text != "" || len(echoRefs) > 0 {
		b.send(fap.ServerMessage{ConversationID: convID, MessageID: inID, Role: "user", Text: text, Attachments: echoRefs, RunnableWords: conn.runnableWordsIn(text)})
	}
	if b.depthLeafOf() != nil {
		if ctl := depthController(); ctl != nil {
			ctl.LeafUserMessage(b.key())
		}
	}
	// User message confirmed bound for the agent — record interaction. The turn
	// it starts also writes last_user_activity_at, but only once it runs; this
	// receipt stamp covers the gap while it queues behind an in-flight turn
	// (both feed Runner.LastUserActivity).
	if conn.OnUserMessage != nil {
		conn.OnUserMessage()
	}
	accepted := conn.agentRef.Enqueue(agent.Envelope{
		SessionKey:  b.key(),
		Text:        text,
		Attachments: atts,
		UserID:      deviceID,
		ChatID:      b.chatID,
		ReceivedAt:  time.Now(),
		Original:    convID,
		Driver:      conn,
		Steer:       steer,
		Voice:       voiceTranscribed,
		// The client reconciles its bubble by this id (the echo above carries
		// it too), so the backend's consumption ack can tick it ✓✓ (#2050).
		Ref: delegator.InputRef{ConversationID: convID, MessageID: inID},
	})
	if !accepted {
		// The durable echo above went to every device, so the refusal does too,
		// and it survives a reconnect: an ErrorFrame reaches only this socket.
		appLog.Warnf("conversation %s: message refused by the agent inbox (session %s)", convID, b.key())
		b.send(fap.ServerMessage{ConversationID: convID, MessageID: fap.NewULID(), Role: "system", Text: agent.InboxRefusedNotice})
	}
}

// transcribeVoice replaces voice attachments with their STT transcript, merged
// into the turn text. Non-voice attachments pass through. With no transcriber,
// or on a transcription error, the voice attachment is kept as-is (the agent can
// still see the audio bytes). Mirrors telegram's inbound voice-note handling.
//
// The third return value reports whether a voice attachment was actually
// transcribed (produced non-empty text) — the caller tags the resulting
// Envelope.Voice with it so the turn's trigger reads "voice" rather than the
// transport's default (#1436). False when there was nothing to transcribe, no
// transcriber, or the transcription failed/errored.
func (h *Hub) transcribeVoice(conn *appConn, text string, atts []platform.Attachment) (string, []platform.Attachment, bool) {
	if len(atts) == 0 || !voice.STTConfigured(conn.stt) {
		return text, atts, false
	}
	ctx := h.deps.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	kept := make([]platform.Attachment, 0, len(atts))
	var transcripts []string
	for _, a := range atts {
		if a.Type != fap.MediaVoice || len(a.Data) == 0 {
			kept = append(kept, a)
			continue
		}
		tr, err := conn.stt.Transcribe(ctx, a.Data, voiceFilename(a))
		if err != nil {
			appLog.Warnf("voice transcribe: %v", err)
			kept = append(kept, a) // fall back to passing the audio through
			continue
		}
		if tr = strings.TrimSpace(tr); tr != "" {
			transcripts = append(transcripts, tr)
		}
	}
	if len(transcripts) > 0 {
		joined := strings.Join(transcripts, " ")
		if text == "" {
			text = joined
		} else {
			text += "\n" + joined
		}
	}
	return text, kept, len(transcripts) > 0
}

// voiceFilename derives a filename (the STT backend may use its extension for
// format detection) from a voice attachment's MIME type.
func voiceFilename(a platform.Attachment) string {
	switch {
	case strings.Contains(a.MimeType, "ogg"), strings.Contains(a.MimeType, "opus"):
		return "voice.ogg"
	case strings.Contains(a.MimeType, "mp4"), strings.Contains(a.MimeType, "m4a"), strings.Contains(a.MimeType, "aac"):
		return "voice.m4a"
	case strings.Contains(a.MimeType, "mpeg"), strings.Contains(a.MimeType, "mp3"):
		return "voice.mp3"
	case strings.Contains(a.MimeType, "wav"):
		return "voice.wav"
	default:
		return "voice.ogg"
	}
}

// resolveAttachments turns a message's blob references into platform
// attachments, reading each blob from the store. Small blobs are loaded into
// Data (for in-memory consumers like vision); SavedPath always points at the
// on-disk blob. Unknown/unreadable blobs are skipped with a warning.
func (h *Hub) resolveAttachments(refs []fap.AttachmentRef) []platform.Attachment {
	if len(refs) == 0 {
		return nil
	}
	out := make([]platform.Attachment, 0, len(refs))
	for _, r := range refs {
		meta, ok := h.blobs.get(r.BlobID)
		if !ok {
			appLog.Warnf("inbound attachment blob %q not found", r.BlobID)
			continue
		}
		var data []byte
		if meta.size <= inlineAttachmentMax {
			if d, err := os.ReadFile(meta.path); err == nil {
				data = d
			} else {
				appLog.Warnf("read attachment blob %q: %v", r.BlobID, err)
			}
		}
		out = append(out, platform.Attachment{
			Type:      firstNonEmpty(r.Kind, meta.kind),
			Data:      data,
			MimeType:  firstNonEmpty(r.MIME, meta.mime),
			SavedPath: meta.path,
		})
	}
	return out
}

// echoAttachmentRefs is the attachment list a user-role echo carries (#2161):
// every ref the client sent, in its order — an unknown blob is NOT dropped, so
// ref n on the echo is always ref n of the send, which is what the sending
// device's optimistic rows (<id>:att<n>) reconcile by. A ref's blank MIME or
// name is filled from the stored blob when there is one.
func (h *Hub) echoAttachmentRefs(refs []fap.AttachmentRef) []fap.AttachmentRef {
	if len(refs) == 0 {
		return nil
	}
	out := make([]fap.AttachmentRef, len(refs))
	for i, r := range refs {
		if meta, ok := h.blobs.get(r.BlobID); ok {
			r.Kind = firstNonEmpty(r.Kind, meta.kind)
			r.MIME = firstNonEmpty(r.MIME, meta.mime)
			r.Name = firstNonEmpty(r.Name, meta.name)
		}
		out[i] = r
	}
	return out
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}
