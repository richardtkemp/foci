package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"time"

	"foci/internal/agent"
	"foci/internal/command"
	"foci/internal/delegator"
	"foci/internal/fap"
	"foci/internal/livecall"
	"foci/internal/platform"
	"foci/internal/question"
	"foci/internal/session"
	"foci/internal/skills"
	"foci/internal/tools"
	"foci/internal/turn"
	"foci/internal/turnevent"
	"foci/internal/voice"
)

// defaultPromptTTL is the advisory expiry advertised on an interactive prompt
// (wire §8). Foci core owns real expiry; this only tells the app's UI when to
// grey out stale buttons.
const defaultPromptTTL = 24 * time.Hour

// agentCore is the slice of *agent.Agent the app provider drives. Narrowing it
// to an interface keeps the inbound dispatch path (routeUserTurn) and the meta
// status chips testable with a fake, without constructing a full Agent.
type agentCore interface {
	Enqueue(agent.Envelope) bool
	MetaStatus(sessionKey string) (gap string)
	CacheExpiryMs(sessionKey string, at time.Time) int64
	CompactionLimitTokens(sessionKey string) int64
	TransformMessage(text string) string
	// SkillScope is the agent's live skill scope: what the "Loaded skill" chip
	// rule and the /app/skill fetch judge a path against (#2392).
	SkillScope() skills.ReadScope
	// ThinksAfterToolResult: the backend reasons, unseen, between a tool
	// result and its next output, so that gap reads "thinking" (#3118).
	ThinksAfterToolResult() bool
}

// interactiveHeaderState holds pending headers for interactive prompts,
// protected by a mutex. Pointer-based on appConn so shallow clones share it.
type interactiveHeaderState struct {
	mu      sync.Mutex
	pending map[string]string
}

// appConn is the per-agent platform.Connection for the app provider. One
// instance per agent; it routes session-scoped sends to the right physical
// socket via the hub's binding map, and acts as the agent.Driver that builds
// the per-turn streaming sink.
//
// It implements platform.ButtonSender (slice 2): foci's permission / ask / plan
// machinery renders native buttons via `interactive` frames and routes taps back
// through platform.HandleInteractiveCallback — see dispatch.go and the
// SendTextWithButtons/EditMessage* methods below.
type appConn struct {
	hub      *Hub
	agentID  string
	agentRef agentCore
	// routeBatchAnswer feeds a batched ask answer (by promptID) into this agent's
	// ask layer when the hub has no live batchPrompt registration for it — the
	// restart-lost fallback (#1473, fix B). Set once at setupAgent; reads the
	// agent's AskRouter lazily so it is safe before the router is wired. nil = no
	// ask tool on this agent. Reports whether a pending ask matched.
	routeBatchAnswer func(promptID string, answers []string) bool
	// routeLateAnswer delivers an answer to an ask the ask layer no longer holds
	// as a marked late answer (#2080). Same lazy-router contract as above; reports
	// whether anything was delivered.
	routeLateAnswer func(la tools.LateAnswer) bool
	commands        *command.Registry
	cmdCtx          command.CommandContext
	// displayOverride returns the session's display overrides from
	// session_metadata (platform.AgentConnectionParams.DisplayOverrideFn, the
	// same source Telegram's resolveDisplay reads): the per-chat
	// show_tool_calls / show_thinking that win over every device's choice in
	// an app chat (#3478). The config keys themselves do not apply to the app.
	// nil = none.
	displayOverride func(sessionKey string) platform.DisplaySettings
	// redact is the agent's secret redaction (agent.Agent.Redact), applied to
	// tool-call args and results and thinking text before they go on the wire
	// (#999, #3478). Reads the
	// field at call time: it is wired after the platform. nil = none.
	redact func(string) string
	stt    voice.STT // inbound voice transcription; nil = unsupported
	// sttStream resolves the streaming STT for a hands-free voice stream
	// (/app/stt/stream, #3018); nil = unsupported.
	sttStream func() voice.StreamSetup
	// liveCall prepares the agent's live voice calls (/app/call, #3465);
	// nil = none.
	liveCall *livecall.Host
	tts      voice.TTS // outbound voice-mode synthesis (#1439); nil = unconfigured, text-only

	// Pending interactive headers, set by SetInteractiveHeader and consumed
	// by SendTextWithButtons. Keyed by prompt ID. Pointer-based so the
	// shallow clone in BotForSession shares the same map (the clone is
	// the same connection, just session-bound).
	headerState *interactiveHeaderState

	// Platform lifecycle callbacks, wired by the gateway via
	// SetLifecycleCallback (mirror of telegram.Bot's hooks). OnUserMessage
	// fires on each inbound user message/command (the periodic runner's
	// in-process receipt stamp, folded into Runner.LastUserActivity).
	// Stored on the per-agent PrimaryBot instance; set once at startup, read
	// concurrently during turns — the same set-once contract as telegram. The
	// turn-boundary hooks (cache-warm, warning flush) moved to the Agent (see
	// Agent.SetTurnLifecycleHooks) so injected turns fire them too.
	OnUserMessage func()

	// bound is the session this view is pinned to. The stored per-agent instance
	// (PrimaryBot) leaves it empty; hub.BotForSession mints a shallow copy with
	// bound set, so a session-blind send (SendText/SendNotification/media) routes
	// to the right socket without a mutable "default session". An empty bound is
	// the agent-wide instance: session-blind notifications fan out to every live
	// binding rather than guessing whoever-spoke-last (the wrong-chat bug).
	bound string
}

var (
	_ platform.Connection             = (*appConn)(nil)
	_ platform.ButtonSender           = (*appConn)(nil)
	_ platform.BatchButtonSender      = (*appConn)(nil)
	_ platform.BatchButtonRestorer    = (*appConn)(nil)
	_ platform.InteractiveRemover     = (*appConn)(nil)
	_ agent.Driver                    = (*appConn)(nil)
	_ turn.SessionSubagentDeliverer   = (*appConn)(nil)
	_ platform.UrgentNoticeSender     = (*appConn)(nil)
	_ platform.SessionMessageEditor   = (*appConn)(nil)
	_ platform.LatestOnlyNoticeSender = (*appConn)(nil)
	_ platform.UsageNoticeSender      = (*appConn)(nil)
)

// errNoBinding is returned by ButtonSender sends and by media sends when the
// session has no app conversation binding at all (a media send: nor has any
// chat up its family tree, see mediaBinding). A conversation whose device is
// merely offline keeps its binding (restored at startup, frames buffered for
// replay), so the usual cause is a branch session (fork, spawn) that is not a
// depth leaf: it has no conversation of its own. A failed send registers no
// prompt, so there is no expiry to deny it later; the gateway's backend prompt
// path offers the prompt to the parent and default sessions instead, and
// refuses it if none can show it (#2608).
var errNoBinding = errors.New("app: no conversation for session")

// SessionChat is one chat a media send may land in: the session whose chat it
// is, and the origin note the file takes there (#2844).
type SessionChat struct {
	SessionKey string
	Note       string
}

// sessionChats lists, in order, the chats that may show a media send from a
// session of an agent. The gateway owns the family-tree walk and the origin note,
// so it installs them (SetSessionChats); nil = the walk is not installed, and a
// session has only its own chat.
var (
	sessionChatsMu sync.RWMutex
	sessionChats   func(agentID, sessionKey string) []SessionChat
)

// SetSessionChats installs the walk behind sessionChats.
func SetSessionChats(fn func(agentID, sessionKey string) []SessionChat) {
	sessionChatsMu.Lock()
	sessionChats = fn
	sessionChatsMu.Unlock()
}

func sessionChatsOf(agentID, sessionKey string) []SessionChat {
	sessionChatsMu.RLock()
	fn := sessionChats
	sessionChatsMu.RUnlock()
	if fn == nil {
		return nil
	}
	return fn(agentID, sessionKey)
}

// --- identity ---

func (c *appConn) PlatformName() string { return "app" }
func (c *appConn) Username() string     { return c.agentID }

// --- session management ---

func (c *appConn) SessionKey() string { return c.bound }

func (c *appConn) DefaultSessionKey() string        { return c.bound }
func (c *appConn) DefaultSessionKeyOrEmpty() string { return c.bound }

// InvokeTool routes an agent tool call to a connected device via FAP
// `tool.invoke`. Delegates to the Hub, which picks a live wsClient whose device
// can run the tool, registers a pending caller, and awaits the matching
// `tool.result`. Returns ErrNoLiveDevice if no connected device can run it.
//
// The Hub is the routing authority (it owns the live-socket set); the appConn
// is just the per-agent handle the tool layer reaches via connMgr.
func (c *appConn) InvokeTool(ctx context.Context, tool, action string, args json.RawMessage) (fap.ToolResult, error) {
	return c.hub.InvokeTool(ctx, c.agentID, tool, action, args)
}

// CanRunTool reports whether a live device can run tool (tools.AppToolProber).
func (c *appConn) CanRunTool(tool string) bool { return c.hub.CanRunTool(tool) }

var _ tools.AppToolProber = (*appConn)(nil)

// PushAlarm sends a set_alarm to the phone by push when none is connected
// (tools.AlarmPusher, #3194).
func (c *appConn) PushAlarm(args json.RawMessage) error { return c.hub.PushAlarm(args) }

var _ tools.AlarmPusher = (*appConn)(nil)

// SendKlwpImage sends an image to the phone, by push when none is connected
// (tools.KlwpImageSender, #3547).
func (c *appConn) SendKlwpImage(ctx context.Context, variable string, image io.Reader, mimeType string) (fap.ToolResult, error) {
	return c.hub.SendKlwpImage(ctx, c.agentID, variable, image, mimeType)
}

var _ tools.KlwpImageSender = (*appConn)(nil)

// Compile-time guard: *appConn MUST satisfy tools.AppInvoker, because the
// client tool resolves its invoker via a runtime conn.(tools.AppInvoker)
// assertion (cmd/foci-gw/tool_table.go). A signature drift (e.g. a mirror
// return type) would silently fail that assertion at runtime and leave the tool
// reporting "no device connected" — this line turns that into a build error.
var _ tools.AppInvoker = (*appConn)(nil)

// SetSessionKey / SetSessionKeyDirect / SetChatID satisfy platform.Connection
// but are no-ops for the app: a view's session is fixed at mint time (the
// immutable bound field), never mutated in place. Only the /fork facet path
// calls these, and the app has no facets yet (AcquireFacet returns false).
func (c *appConn) SetSessionKey(string)       {}
func (c *appConn) SetSessionKeyDirect(string) {}
func (c *appConn) SetChatID(int64)            {}

func (c *appConn) ChatID() int64 { return session.ChatIDFromKey(c.bound) }

func (c *appConn) SessionKeyForChat(chatID int64) string {
	return c.hub.sessionKeyForChat(c.agentID, chatID)
}

// --- messaging ---

func (c *appConn) SendToSession(sessionKey, text string) error {
	clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
	if clean == "" {
		return nil
	}
	b, fellBack := c.sendBinding(sessionKey)
	if b == nil {
		return nil
	}
	if fellBack {
		clean = misdeliveryBanner(sessionKey, b.convID, clean)
	}
	msgID := fap.NewULID()
	b.send(fap.ServerMessage{
		ConversationID: b.convID,
		MessageID:      msgID,
		Role:           "agent",
		Text:           clean,
		RunnableWords:  c.runnableWordsIn(clean),
	})
	c.speakInVoiceMode(b, msgID, clean)
	return nil
}

// sendSpeakTimeout bounds the synthesis of a message sent outside a turn
// (speakInVoiceMode): there is no turn context to cancel it.
const sendSpeakTimeout = time.Minute

// speakInVoiceMode sends the voiceMode clip of an agent message that went out
// through SendToSession rather than a turn sink (a broadcast /send reply),
// when a device has b's chat in persistent voice mode (#3047). Same clip as a
// sink bubble's (#1439, #2985): blocks summarised (#3050) and text normalised for speech, sent after the
// text and naming it. Synchronous, so a later message cannot overtake its
// clip. A failure is logged; the text already went out.
func (c *appConn) speakInVoiceMode(b *convBinding, textMessageID, text string) {
	if !voice.Configured(c.tts) || !c.hub.voiceModeOn(b.convID) {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), sendSpeakTimeout)
	defer cancel()
	audio, rate, err := voice.SynthesizeRated(ctx, c.tts, voice.NormalizeForSpeech(c.hub.voiceSpeechText(ctx, text, b.key(), b.agent())))
	if err != nil {
		appLog.Warnf("voice-mode: TTS of a sent message (conv=%s): %v", b.convID, err)
		return
	}
	if err := c.sendVoiceModeAttachment(b, audio, rate, textMessageID); err != nil {
		appLog.Warnf("voice-mode: attach synthesized audio (conv=%s): %v", b.convID, err)
	}
}

// SendEditableInjected sends a system message like SendInjectedMessage and
// returns its messageID, so EditInjectedMessage can rewrite it later.
// Implements platform.SessionMessageEditor (#2384, system role #3003).
func (c *appConn) SendEditableInjected(sessionKey, text string) (string, error) {
	return c.sendEditableInjected(sessionKey, text, false)
}

// SendUrgentEditableInjected is SendEditableInjected for a message the user
// must see whatever their settings (the sign-in link, #3180): it marks the
// chat unread, moves it up and pushes. Implements platform.UrgentNoticeSender.
func (c *appConn) SendUrgentEditableInjected(sessionKey, text string) (string, error) {
	return c.sendEditableInjected(sessionKey, text, true)
}

func (c *appConn) sendEditableInjected(sessionKey, text string, urgent bool) (string, error) {
	clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
	if clean == "" {
		return "", fmt.Errorf("editable message for session %q is empty", sessionKey)
	}
	b, fellBack := c.sendBinding(sessionKey)
	if b == nil {
		return "", fmt.Errorf("no conversation for session %q", sessionKey)
	}
	if fellBack {
		clean = misdeliveryBanner(sessionKey, b.convID, clean)
	}
	msgID := fap.NewULID()
	b.send(fap.ServerMessage{ConversationID: b.convID, MessageID: msgID, Role: "system", Text: clean, Urgent: urgent, RunnableWords: c.runnableWordsIn(clean)})
	return msgID, nil
}

// EditInjectedMessage rewrites the system message msgID in place with a
// fap.MessageEdit: same row, position and role, no unread bump, no push. It
// resolves the conversation the same way the send did. Implements
// platform.SessionMessageEditor (#2384).
func (c *appConn) EditInjectedMessage(sessionKey, msgID, text string) error {
	clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
	if clean == "" {
		return fmt.Errorf("edit of message %s is empty", msgID)
	}
	b, fellBack := c.sendBinding(sessionKey)
	if b == nil {
		return fmt.Errorf("no conversation for session %q", sessionKey)
	}
	if fellBack {
		clean = misdeliveryBanner(sessionKey, b.convID, clean)
	}
	b.send(fap.MessageEdit{ConversationID: b.convID, MessageID: msgID, Text: clean, RunnableWords: c.runnableWordsIn(clean)})
	return nil
}

func (c *appConn) SendInjectedMessage(sessionKey, text string) error {
	b, fellBack := c.sendBinding(sessionKey)
	if b == nil {
		return nil
	}
	if fellBack {
		text = misdeliveryBanner(sessionKey, b.convID, text)
	}
	b.send(fap.ServerMessage{
		ConversationID: b.convID,
		MessageID:      fap.NewULID(),
		Role:           "system",
		Text:           text,
		RunnableWords:  c.runnableWordsIn(text),
	})
	return nil
}

func (c *appConn) DeliverSubagentStartToSession(sessionKey, groupKey, label string, runIndex int, prompt string) {
	if b, _ := c.sendBinding(sessionKey); b != nil {
		b.send(fap.SubagentStart{ConversationID: b.convID, GroupKey: groupKey, Label: label, RunIndex: runIndex, Prompt: prompt})
	}
}

func (c *appConn) DeliverSubagentTextToSession(sessionKey, groupKey, text string, runIndex int) {
	if b, _ := c.sendBinding(sessionKey); b != nil {
		b.send(fap.SubagentText{ConversationID: b.convID, GroupKey: groupKey, Text: text, RunIndex: runIndex})
	}
}

func (c *appConn) DeliverSubagentEndToSession(sessionKey, groupKey string, runIndex int) {
	if b, _ := c.sendBinding(sessionKey); b != nil {
		b.send(fap.SubagentEnd{ConversationID: b.convID, GroupKey: groupKey, RunIndex: runIndex})
	}
}

func (c *appConn) DeliverSubagentPromptToSession(sessionKey, groupKey, prompt string, runIndex int) {
	if b, _ := c.sendBinding(sessionKey); b != nil {
		b.send(fap.SubagentPrompt{ConversationID: b.convID, GroupKey: groupKey, Prompt: prompt, RunIndex: runIndex})
	}
}

// sendBinding resolves the target binding for an unsolicited send. When
// sessionKey has no binding — an agent-initiated/independent session the app
// never opened — it falls back to the agent's default app chat so the message
// surfaces instead of vanishing (#959). It logs LOUDLY either way, so the
// never-bound case is never a silent recovery and we can see how often it fires.
func (c *appConn) sendBinding(sessionKey string) (b *convBinding, fellBack bool) {
	if b := c.hub.bindingForSession(sessionKey); b != nil {
		return b, false
	}
	// No binding for this session — resolve (or create) the agent's default
	// conversation. The app can mint conversations freely, so an unsolicited
	// send always has somewhere sensible to land (see Hub.deliverBinding).
	b, via := c.hub.deliverBinding(c.agentID)
	if b == nil {
		appLog.Warnf("unsolicited send to unbound session %q (agent %s) DROPPED: conversation creation failed", sessionKey, c.agentID)
		return nil, false
	}
	if sessionKey != "" {
		// A session-TARGETED send whose own conversation couldn't be found: it's
		// being routed to a different conversation. fellBack=true so the caller
		// annotates it as misdelivered (a session-blind send, sessionKey=="",
		// has no intended target to miss — that's normal routing, not a miss).
		appLog.Infof("unsolicited send to unbound session %q (agent %s) routed to %s conversation %s", sessionKey, c.agentID, via, b.convID)
		return b, true
	}
	return b, false
}

// misdeliveryBanner wraps a message that could not reach its addressed session's
// own conversation and was routed to another (the deliverBinding fallback). Per
// Dick's spec (2026-07-11): a visible top-and-bottom banner naming the intended
// session and the conversation it actually landed in, so a misrouted message is
// never silently absorbed into the wrong chat. There is no "target convID" to
// cite — the fallback fires precisely because the session has no bound
// conversation — so the banner names the session key as the thing not found.
func misdeliveryBanner(sessionKey, deliveredConvID, text string) string {
	line := fmt.Sprintf("⚠ Addressed to session %s — no conversation for it could be found; delivered to %s instead.", sessionKey, deliveredConvID)
	const sep = "———"
	return line + "\n" + sep + "\n" + text + "\n" + sep + "\n" + line
}

func (c *appConn) SendText(text string) error {
	return c.SendToSession(c.SessionKey(), text)
}

func (c *appConn) SendTextToChat(chatID int64, text string) error {
	return c.SendToSession(c.SessionKeyForChat(chatID), text)
}

func (c *appConn) SendNotification(text string) { c.notify(text, false) }

// SendUrgentNotification is SendNotification for a notice the user must see
// whatever their settings (the sign-in expiry notice, #3180): it marks the
// chat unread, moves it up and pushes. Implements platform.UrgentNoticeSender.
func (c *appConn) SendUrgentNotification(text string) { c.notify(text, true) }

// SendNotificationDirect returns the delivered notification's messageID so the
// caller can later edit it in place via EditMessageText (the compaction ⏳→✅
// flow). Empty when nothing was delivered or this is the unbound fan-out
// instance (agent-wide notices like rate-limit warnings are not edited).
func (c *appConn) SendNotificationDirect(text string) string {
	return c.notify(text, false)
}

// notify delivers an agent notification and returns its messageID. A bound
// view targets its pinned session; the unbound stored instance (broadcast
// warnings, AllForAgent fallbacks in the compaction/tasklist hooks) targets
// the agent's default conversation via the same resolve-or-create ladder as
// every other session-blind send (Hub.deliverBinding) — one destination, not
// a fan-out to every conversation. Session-targeted notices that must land
// in a SPECIFIC chat use a bound view (the wrong-chat compaction-notice bug,
// #911). The messageID is registered so a later EditMessageText can replace
// the notification in place. urgent sets fap.Notification.Urgent (#3180).
func (c *appConn) notify(text string, urgent bool) string {
	return c.notifyAs(text, urgent, "", nil)
}

// SendLatestOnlyNotification delivers a notice of which only the newest of
// kind stays in the chat (#3248). It goes where SendNotification would, with
// the conversation's fixed messageID for kind (latestNoticeID): the client's
// full-row upsert replaces the earlier row, which takes the new timestamp and
// so moves to the bottom, and the frame store deletes the earlier stored
// copies (supersedeKey), so a replay or history reload holds only the newest.
// Implements platform.LatestOnlyNoticeSender.
func (c *appConn) SendLatestOnlyNotification(kind, text string) {
	c.notifyAs(text, false, kind, nil)
}

// SendUsageNotice sends a usage warning as the chat's latest-only usage
// notice (#3248), carrying usage as fap.Notification.Usage so the app draws
// it as a pill (#3249). Implements platform.UsageNoticeSender.
func (c *appConn) SendUsageNotice(text string, usage *platform.UsageSnapshot) {
	c.notifyAs(text, false, platform.NoticeKindUsage, usageNoticeWire(usage))
}

// usageNoticeWire is u's wire form (nil u: nil).
func usageNoticeWire(u *platform.UsageSnapshot) *fap.UsageNotice {
	if u == nil {
		return nil
	}
	n := &fap.UsageNotice{Windows: make([]fap.UsageWindow, 0, len(u.Windows)), Warned: u.Warned}
	for _, w := range u.Windows {
		uw := fap.UsageWindow{Label: w.Label, LengthMs: w.Length.Milliseconds(), UsedPct: w.UsedPct, LimitReached: w.LimitReached}
		if !w.ResetsAt.IsZero() {
			uw.ResetsMs = w.ResetsAt.UnixMilli()
		}
		n.Windows = append(n.Windows, uw)
	}
	return n
}

// notifyAs is notify; a non-empty latestKind sends under the conversation's
// fixed id for that kind instead of a new one, not registered for an edit.
// usage is the frame's Usage (nil: none).
func (c *appConn) notifyAs(text string, urgent bool, latestKind string, usage *fap.UsageNotice) string {
	clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
	if clean == "" {
		return ""
	}
	var b *convBinding
	if c.bound != "" {
		b = c.hub.bindingForSession(c.bound)
	} else {
		b, _ = c.hub.deliverBinding(c.agentID)
	}
	if b == nil {
		return ""
	}
	var msgID string
	if latestKind != "" {
		msgID = latestNoticeID(latestKind, b.convID)
	} else {
		msgID = fap.NewULID()
		c.hub.registerNotification(msgID, b)
	}
	b.send(fap.Notification{ConversationID: b.convID, MessageID: msgID, Text: clean, Level: "info", Urgent: urgent, Usage: usage})
	return msgID
}

// SetTyping is intentionally a no-op for the app. The app's activity indicator is
// owned exclusively by appSink, which brackets each turn with a single
// fap.Activity{Kind:"warming"} at TurnStart and {Kind:"idle"} at TurnComplete
// (guaranteed via defer, even on error). The platform TypingFunc path — designed for Telegram/
// Discord's refresh-and-auto-expire SetChatAction — must NOT drive the app, or its
// periodic re-asserts (refresh `true`s) and intermediate cancels (round-end `false`s)
// leak through as redundant frames and mid-session flicker. App clients have no
// auto-expire, so every frame is literal and must be paired exactly once per turn.
func (c *appConn) SetTyping(bool) {}

// --- media (slice 4) ---
//
// Each Sender method stores the payload as a blob (decoupling it from the
// caller's temp file) and emits a `media` frame referencing it; the app fetches
// the bytes out-of-band via GET /app/blob/<id>. Offline (no live socket) the
// media frame buffers like any other and replays on reconnect — the blob
// survives independently under its own TTL.

func (c *appConn) SendDocument(path, caption string) error {
	return c.sendMediaFile(c.SessionKey(), path, caption, fap.MediaDocument)
}
func (c *appConn) SendVoice(path string) error {
	return c.sendMediaFile(c.SessionKey(), path, "", fap.MediaVoice)
}
func (c *appConn) SendVideo(path, caption string) error {
	return c.sendMediaFile(c.SessionKey(), path, caption, fap.MediaVideo)
}
func (c *appConn) SendPhoto(path, caption string) error {
	return c.sendMediaFile(c.SessionKey(), path, caption, fap.MediaPhoto)
}
func (c *appConn) SendAudio(path, caption string) error {
	return c.sendMediaFile(c.SessionKey(), path, caption, fap.MediaAudio)
}
func (c *appConn) SendAnimation(path, caption string) error {
	return c.sendMediaFile(c.SessionKey(), path, caption, fap.MediaAnimation)
}
func (c *appConn) SendVoiceData(audioData []byte) error {
	return c.sendMediaBytes(c.SessionKey(), audioData, fap.MediaVoice, "voice.mp3", "audio/mpeg", 0)
}

// SendRenderedPhoto implements platform.RenderedPhotoSender: the photo is sent
// like SendPhoto / SendPhotoToChat, but not announced in voice mode, as it
// shows a file whose own send was announced (#3048). chatID 0 = own session.
func (c *appConn) SendRenderedPhoto(chatID int64, path string) error {
	key := c.SessionKey()
	if chatID != 0 {
		key = c.SessionKeyForChat(chatID)
	}
	b, note, err := c.mediaBinding(key)
	if err != nil {
		return err
	}
	return c.emitMediaFile(b, path, delegator.PrependOrigin(note, ""), fap.MediaPhoto, false)
}

func (c *appConn) SendDocumentToChat(chatID int64, path, caption string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, caption, fap.MediaDocument)
}
func (c *appConn) SendVoiceToChat(chatID int64, path string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, "", fap.MediaVoice)
}
func (c *appConn) SendVideoToChat(chatID int64, path, caption string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, caption, fap.MediaVideo)
}
func (c *appConn) SendPhotoToChat(chatID int64, path, caption string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, caption, fap.MediaPhoto)
}
func (c *appConn) SendAudioToChat(chatID int64, path, caption string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, caption, fap.MediaAudio)
}
func (c *appConn) SendAnimationToChat(chatID int64, path, caption string) error {
	return c.sendMediaFile(c.SessionKeyForChat(chatID), path, caption, fap.MediaAnimation)
}
func (c *appConn) SendVoiceDataToChat(chatID int64, audioData []byte) error {
	return c.sendMediaBytes(c.SessionKeyForChat(chatID), audioData, fap.MediaVoice, "voice.mp3", "audio/mpeg", 0)
}

// SendVoiceDataRated implements platform.RatedVoiceSender: a synthesized voice
// note (send_to_chat send_as="voice", #3366) goes out like SendVoiceData /
// SendVoiceDataToChat, carrying the speech rate the voice applied, so the
// app's speed control can show its effective speed. chatID 0 = own session.
func (c *appConn) SendVoiceDataRated(chatID int64, audioData []byte, rate float64) error {
	key := c.SessionKey()
	if chatID != 0 {
		key = c.SessionKeyForChat(chatID)
	}
	return c.sendMediaBytes(key, audioData, fap.MediaVoice, "voice.mp3", "audio/mpeg", rate)
}

// SendDocumentOwnChat implements platform.OwnChatDocumentSender: the document
// goes to this session's own conversation or nowhere. It returns errNoBinding
// and does not walk up the family tree.
func (c *appConn) SendDocumentOwnChat(path, caption string) error {
	b := c.hub.bindingForSession(c.SessionKey())
	if b == nil {
		return errNoBinding
	}
	return c.emitMediaFile(b, path, caption, fap.MediaDocument, true)
}

// mediaBinding resolves the conversation a media send for sessionKey lands in
// (#2755, Dick 2026-11-04: "send up"): the session's own, else the first chat
// up its family tree that has one (SetSessionChats). A session that no chat
// can show gets errNoBinding, so the sender is never told "Sent" for a file
// that went nowhere. note is the origin note of a file that moved (#2844); a
// file in its own chat has none.
func (c *appConn) mediaBinding(sessionKey string) (b *convBinding, note string, err error) {
	if b := c.hub.bindingForSession(sessionKey); b != nil {
		return b, "", nil
	}
	for _, chat := range sessionChatsOf(c.agentID, sessionKey) {
		if b := c.hub.bindingForSession(chat.SessionKey); b != nil {
			appLog.Infof("media for session %q (agent %s) sent to the chat of %s: the session has no conversation", sessionKey, c.agentID, chat.SessionKey)
			return b, chat.Note, nil
		}
	}
	return nil, "", fmt.Errorf("%w %q or any chat above it", errNoBinding, sessionKey)
}

func (c *appConn) sendMediaFile(sessionKey, path, caption, kind string) error {
	b, note, err := c.mediaBinding(sessionKey)
	if err != nil {
		return err
	}
	return c.emitMediaFile(b, path, delegator.PrependOrigin(note, caption), kind, true)
}

// emitMediaFile stores path and sends it as a file; announce = say it aloud in
// voice mode (#3048).
func (c *appConn) emitMediaFile(b *convBinding, path, caption, kind string, announce bool) error {
	meta, err := c.hub.blobs.putFile(path, kind)
	if err != nil {
		return err
	}
	c.emitMedia(b, meta, caption, announce, 0)
	return nil
}

// sendMediaBytes stores data and sends it as a file. ttsRate is the speech
// rate applied to synthesized audio (#3366), 0 for anything else.
func (c *appConn) sendMediaBytes(sessionKey string, data []byte, kind, name, mimeType string, ttsRate float64) error {
	b, note, err := c.mediaBinding(sessionKey)
	if err != nil {
		return err
	}
	meta, err := c.hub.blobs.putBytes(data, kind, name, mimeType)
	if err != nil {
		return err
	}
	c.emitMedia(b, meta, note, true, ttsRate)
	return nil
}

func (c *appConn) emitMedia(b *convBinding, meta *blobMeta, caption string, announce bool, ttsRate float64) {
	b.send(fap.Media{
		ConversationID: b.convID,
		MessageID:      fap.NewULID(),
		BlobID:         meta.id,
		MIME:           meta.mime,
		Name:           meta.name,
		Caption:        caption,
		Size:           meta.size,
		TTSRate:        wireTTSRate(ttsRate),
	})
	// In persistent voice mode a file is announced aloud (#3048, Dick
	// 2026-11-11: "File sends should say something like 'received file
	// $name'"). The clip goes out unlinked: a file's row cannot carry a voice
	// clip (#2985 links only to a text row), so it is its own presentation row.
	if announce {
		c.speakInVoiceMode(b, "", fileAnnouncement(meta, caption))
	}
}

// fileAnnouncement is what persistent voice mode says for a file the agent
// sent (#3048): "Received file <name>." (a voice note: "Received voice
// note."), then the caption, which is the agent's text with the file.
func fileAnnouncement(meta *blobMeta, caption string) string {
	var text string
	switch {
	case meta.kind == fap.MediaVoice:
		text = "Received voice note."
	case meta.name == "":
		text = "Received file."
	default:
		text = "Received file " + meta.name + "."
	}
	if caption = strings.TrimSpace(caption); caption != "" {
		text += " " + caption
	}
	return text
}

// sendVoiceModeAttachment uploads synthesized reply audio (#1439) and emits it
// as a fap.Media frame tagged VoiceMode=true on the turn's own binding b — the
// same binding the reply text was just delivered to, so no sessionKey lookup
// (unlike sendMediaBytes, which is the tool-invoked send_to_chat voice-note
// path and resolves its own binding). textMessageID names the text message
// the clip reads aloud (#2985); "" sends an unlinked clip. rate is the speech
// rate the voice applied (#3366), sent as Media.TTSRate.
func (c *appConn) sendVoiceModeAttachment(b *convBinding, audio []byte, rate float64, textMessageID string) error {
	meta, err := c.hub.blobs.putBytes(audio, fap.MediaVoice, "voice-mode.mp3", "audio/mpeg")
	if err != nil {
		return err
	}
	b.send(fap.Media{
		ConversationID: b.convID,
		MessageID:      fap.NewULID(),
		BlobID:         meta.id,
		MIME:           meta.mime,
		Name:           meta.name,
		Size:           meta.size,
		VoiceMode:      true,
		TextMessageID:  textMessageID,
		TTSRate:        wireTTSRate(rate),
	})
	return nil
}

// wireTTSRate is a clip's applied speech rate as Media.TTSRate carries it
// (#3366): 0, so omitted, for rate 1 or an unknown rate, else the rate.
func wireTTSRate(rate float64) float64 {
	if rate <= 0 || rate == 1 {
		return 0
	}
	return rate
}

// --- platform.ButtonSender (slice 2: interactive prompts) ---

// SetInteractiveHeader stores a header to be included in the next Interactive
// frame sent for this prompt ID. Implements platform.InteractiveHeaderSetter.
// Called by SendInteractiveMessageWithID before SendTextWithButtons.
func (c *appConn) SetInteractiveHeader(promptID, header string) {
	if c.headerState == nil {
		return
	}
	c.headerState.mu.Lock()
	c.headerState.pending[promptID] = header
	c.headerState.mu.Unlock()
}

// SendTextWithButtons emits an `interactive` frame for the in-flight turn's
// conversation. foci pre-encodes each button's Data as "<promptID>:<index>"
// (platform.SendInteractiveMessageWithID), so we carry it verbatim and the app
// echoes it back in InteractiveResponse.data for routing — no app-side button
// registry needed. The returned msgID is the promptID, which proactive edits
// (cancel/expiry) pass to EditMessageText to address the prompt.
func (c *appConn) SendTextWithButtons(text string, buttons []platform.ButtonChoice, _ string) (string, error) {
	b := c.hub.bindingForSession(c.SessionKey())
	if b == nil {
		return "", errNoBinding
	}
	// The app's click dispatch deletes the prompt binding on any resolved
	// callback, so a non-terminal toggle would orphan the remaining buttons.
	// Drop toggle buttons here; the app shows only the terminal choices.
	buttons = dropToggleButtons(buttons)
	promptID := promptIDFromButtons(buttons)
	// Consume any pending header set by SetInteractiveHeader.
	var header string
	if c.headerState != nil {
		c.headerState.mu.Lock()
		header = c.headerState.pending[promptID]
		delete(c.headerState.pending, promptID)
		c.headerState.mu.Unlock()
	}
	c.hub.registerPrompt(promptID, b)
	b.send(fap.Interactive{
		ConversationID: b.convID,
		PromptID:       promptID,
		Text:           text,
		Header:         header,
		Choices:        toChoices(buttons),
		ExpiresAt:      time.Now().Add(defaultPromptTTL).Format(time.RFC3339),
	})
	return promptID, nil
}

// SendInteractiveBatch emits ONE `interactive` frame carrying every question of
// a multi-question ask, for clients that advertised the "interactiveBatch"
// capability. The app renders a single form and replies with one
// InteractiveResponse.Answers (all answers, positional), routed back via the
// hub's batched-prompt registry. Returns batched=false when it can't batch — no
// binding, or the app never advertised the capability — so the ask layer falls
// back to the sequential SendTextWithButtons path. A capable app that's merely
// offline still batches: the cached capability keeps supportsFeature true and the
// frame persists for replay on reconnect. Implements platform.BatchButtonSender.
func (c *appConn) SendInteractiveBatch(promptID string, questions []platform.BatchQuestion, onResponse func(answers []string)) (bool, error) {
	b := c.hub.bindingForSession(c.SessionKey())
	if b == nil {
		return false, nil // no binding for this conv → sequential path
	}
	if !b.supportsFeature(featureInteractiveBatch) {
		return false, nil // app never advertised batch support → sequential one-at-a-time
	}
	c.hub.registerBatchPrompt(promptID, b, len(questions), onResponse)
	qs := make([]fap.Question, len(questions))
	choiceCounts := make([]string, len(questions))
	for i, q := range questions {
		qs[i] = fap.Question{Text: q.Text, Header: q.Header, Choices: toChoices(q.Choices), Quiz: toQuiz(q.Quiz), MultiSelect: q.MultiSelect}
		choiceCounts[i] = strconv.Itoa(len(q.Choices))
	}
	appLog.Debugf("SendInteractiveBatch: conv=%s prompt=%s questions=%d choicesPerQ=[%s]",
		b.convID, promptID, len(qs), strings.Join(choiceCounts, ","))
	b.send(fap.Interactive{
		ConversationID: b.convID,
		PromptID:       promptID,
		Questions:      qs,
		ExpiresAt:      time.Now().Add(defaultPromptTTL).Format(time.RFC3339),
	})
	return true, nil
}

// RegisterInteractiveBatch re-registers a batched ask's answer callback after a
// restart WITHOUT sending a frame — the app still shows the form it rendered
// before the restart, but the hub's in-memory batchPrompts entry was lost, so an
// answer would otherwise match nothing and be dropped (#1473). Implements
// platform.BatchButtonRestorer. Returns false when the session has no durable
// binding to register against (the answer-time fallback then catches it).
func (c *appConn) RegisterInteractiveBatch(promptID string, questionCount int, onResponse func(answers []string)) bool {
	b := c.hub.bindingForSession(c.SessionKey())
	if b == nil {
		return false
	}
	c.hub.registerBatchPrompt(promptID, b, questionCount, onResponse)
	return true
}

// EditMessageText edits a previously-sent message in place. msgID is either a
// promptID (from SendTextWithButtons → replace text, drop buttons) or a
// notification messageID (from SendNotificationDirect → re-send the notification
// with the same id so the client replaces the row, e.g. compaction ⏳→✅).
// Idempotent — an unknown id (already resolved/consumed) is a no-op.
func (c *appConn) EditMessageText(msgID, text string) error {
	if b := c.hub.bindingForPrompt(msgID); b != nil {
		c.hub.deletePrompt(msgID)
		b.send(fap.InteractiveEdit{ConversationID: b.convID, PromptID: msgID, Text: text})
		return nil
	}
	if b := c.hub.bindingForNotification(msgID); b != nil {
		c.hub.deleteNotification(msgID)
		clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
		if clean != "" {
			// Same messageID → the client upserts (replaces) the existing row.
			b.send(fap.Notification{ConversationID: b.convID, MessageID: msgID, Text: clean, Level: "info"})
		}
		return nil
	}
	return nil
}

// RemoveInteractive implements platform.InteractiveRemover: it deletes a prompt
// from every attached client (fap.InteractiveRemove) instead of editing it to an
// "expired" state — a question that died unanswered disappears (#2080/#1868).
// Covers both single prompts and batched forms: bindingForPrompt falls back to
// the durable app_prompts row, which both registration paths write. Idempotent —
// an unknown id is a no-op.
func (c *appConn) RemoveInteractive(msgID string) error {
	b := c.hub.bindingForPrompt(msgID)
	if b == nil {
		return nil
	}
	c.hub.deletePrompt(msgID)
	b.send(fap.InteractiveRemove{ConversationID: b.convID, PromptID: msgID})
	return nil
}

// AttachDetail implements platform.DetailAttacher. Registers `detail` as a
// blob (same store used for media/documents — fetched via GET
// /app/blob/<id>) and re-sends the notification with the same msgID plus
// the blob reference, so the client can upsert the row into a tappable
// chit. Mirrors EditMessageText's idempotency: an unknown/already-consumed
// msgID is a silent no-op.
func (c *appConn) AttachDetail(msgID, text, detail string) error {
	b := c.hub.bindingForNotification(msgID)
	if b == nil {
		return nil
	}
	meta, err := c.hub.blobs.putBytes([]byte(detail), fap.MediaDocument, "compaction-summary.md", "text/markdown")
	if err != nil {
		return err
	}
	c.hub.deleteNotification(msgID)
	clean := platform.StripSilencingSuffix(platform.StripSpuriousPrefix(text))
	if clean == "" {
		return nil
	}
	b.send(fap.Notification{ConversationID: b.convID, MessageID: msgID, Text: clean, Level: "info", DetailBlobID: meta.id})
	return nil
}

// EditMessageWithButtons replaces a prompt's text and buttons (non-terminal).
// foci core never calls this today — multi-question asks re-present via a fresh
// SendInteractiveMessageWithID (same promptID, last-writer-wins) rather than an
// edit — but the ButtonSender contract requires it, so it mirrors the send path.
func (c *appConn) EditMessageWithButtons(msgID, text string, buttons []platform.ButtonChoice, _ string) error {
	b := c.hub.bindingForPrompt(msgID)
	if b == nil {
		return nil
	}
	b.send(fap.InteractiveEdit{
		ConversationID: b.convID,
		PromptID:       msgID,
		Text:           text,
		Choices:        toChoices(buttons),
	})
	return nil
}

// promptIDFromButtons recovers the promptID foci encoded into each button's
// Data ("<promptID>:<index>", colon-free promptID). All buttons share it; the
// first suffices. Falls back to a fresh ULID if buttons are absent (defensive —
// a prompt always carries at least Allow/Deny).
func promptIDFromButtons(buttons []platform.ButtonChoice) string {
	if len(buttons) > 0 {
		if i := strings.IndexByte(buttons[0].Data, ':'); i >= 0 {
			return buttons[0].Data[:i]
		}
	}
	return fap.NewULID()
}

// dropToggleButtons returns buttons with non-terminal toggle buttons removed.
func dropToggleButtons(buttons []platform.ButtonChoice) []platform.ButtonChoice {
	out := buttons[:0:0]
	for _, b := range buttons {
		if b.Toggle == nil {
			out = append(out, b)
		}
	}
	return out
}

// toChoices maps foci's ButtonChoice slice onto the wire Choice slice.
func toChoices(buttons []platform.ButtonChoice) []fap.Choice {
	if len(buttons) == 0 {
		return nil
	}
	out := make([]fap.Choice, 0, len(buttons))
	for _, b := range buttons {
		out = append(out, fap.Choice{Label: b.Label, Data: b.Data, Row: b.Row, Description: b.Description})
	}
	return out
}

// toQuiz maps a question's quiz data onto the wire Quiz type (#1316); nil
// passes through so a non-quiz question's frame omits the key entirely.
func toQuiz(q *question.Quiz) *fap.Quiz {
	if q == nil {
		return nil
	}
	return &fap.Quiz{Correct: q.Correct, ModelAnswer: q.ModelAnswer, Explanation: q.Explanation}
}

// fromQuiz is toQuiz's inverse: it maps a wire Quiz back onto the ask layer's
// type. Used when rebuilding questions from a stored frame (the late-answer
// path), so a late answer to a quiz question still carries its verdict and
// reveal data (#1316). nil passes through.
func fromQuiz(q *fap.Quiz) *question.Quiz {
	if q == nil {
		return nil
	}
	return &question.Quiz{Correct: q.Correct, ModelAnswer: q.ModelAnswer, Explanation: q.Explanation}
}

// --- agent.Driver ---

// WrapTurn runs the turn. The app has no platform-delivery-hygiene state to
// manage (typing lifecycle is handled by the streaming sink's
// TurnStart/TurnComplete), and the session/keepalive hooks (cache-warm,
// warning flush) now fire at the turn boundary in Agent.HandleMessage (see
// Agent.SetTurnLifecycleHooks), so this is a straight pass-through kept only
// to satisfy agent.Driver.
func (c *appConn) WrapTurn(_ context.Context, fn func() error) error {
	return fn()
}

// NewTurnSink builds the per-turn streaming sink bound to the envelope's
// conversation. Returns a nil sink if no live binding exists for the session
// (the socket dropped) — the agent skips rendering in that case.
func (c *appConn) NewTurnSink(env agent.Envelope) (turnevent.Sink, func()) {
	b := c.hub.bindingForSession(env.SessionKey)
	if b == nil {
		return nil, nil
	}
	// No per-turn "default session" stamp here: the sink is bound directly to
	// this envelope's binding (b), and async notifications resolve their own
	// session via hub.BotForSession. Stamping a shared default was last-speaker-
	// wins and misrouted compaction notices to whoever spoke most recently.
	sink := newAppSink(b)
	sink.backend.runnableWords = c.runnableWordsIn
	if c.agentRef != nil {
		sk := env.SessionKey
		sink.statusFn = func() string { return c.agentRef.MetaStatus(sk) }
		sink.cacheExpiryFn = func() int64 { return c.agentRef.CacheExpiryMs(sk, time.Now()) }
		sink.compactionLimitFn = func() int64 { return c.agentRef.CompactionLimitTokens(sk) }
		sink.skillScopeFn = c.agentRef.SkillScope
		sink.thinksAfterTool = c.agentRef.ThinksAfterToolResult()
	}
	// A shell call with no description of its own is described by the fast
	// model while it runs (#3118). The command is redacted first: it leaves
	// for a third-party model.
	sink.describeCommand = func(ctx context.Context, command string) (string, error) {
		if c.redact != nil {
			command = c.redact(command)
		}
		return c.hub.commandSummary(ctx, command, b.key(), b.agent())
	}
	// Voice-mode bundling (#1439): reuse the agent's already-resolved TTS
	// provider (same voice.TTS/resolveTTS machinery the send_to_chat
	// voice notes use) to synthesize this turn's reply when it originated from
	// spoken input (trigger=="voice"). With no voice configured (c.tts nil, or
	// a live resolver that resolves to none: voice.Configured), appSink
	// degrades to text-only — no error.
	sink.tts = c.tts
	sink.attachVoice = func(audio []byte, rate float64, textMessageID string) error {
		return c.sendVoiceModeAttachment(b, audio, rate, textMessageID)
	}
	// Persistent voice mode (#3047): read live at each bubble, so turning it
	// on or off mid-turn applies from the next bubble.
	sink.voiceModeOn = func() bool { return c.hub.voiceModeOn(b.convID) }
	sink.speechText = func(ctx context.Context, text string) string {
		return c.hub.voiceSpeechText(ctx, text, b.key(), b.agent())
	}
	sink.afterTurn = func() { c.hub.finishTurnRead(b) }
	// Who gets this turn's tool calls and thinking is fixed now, at its
	// start (#3478): a device's change of setting applies from its next turn.
	tool, think := c.displayAudiences(env.SessionKey)
	if tool != nil {
		sink.toolCalls = newToolCallEmitter(b, tool, c.redact)
	}
	if think != nil {
		sink.thinking = newThinkingEmitter(b, think, c.redact)
	}
	return sink, sink.cleanup
}

func (c *appConn) Connection() platform.Connection { return c }
