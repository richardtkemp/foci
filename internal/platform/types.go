package platform

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"foci/internal/config"
	"foci/internal/livecall"
	"foci/internal/question"
	"foci/internal/secrets"
	"foci/internal/session"

	"foci/internal/voice"
	"foci/internal/warnings"
)

type Message struct {
	ID        string
	Text      string
	SenderID  string
	ChatID    string
	Timestamp time.Time
	Media     []Attachment
	ReplyTo   *string
}

type Attachment struct {
	Type      string
	Data      []byte
	MimeType  string
	SavedPath string
}

// legacyMIMEMap maps legacy MIME types to their modern convertible equivalents.
var legacyMIMEMap = map[string]string{
	"application/msword":            "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/vnd.ms-excel":      "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.ms-powerpoint": "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.openxmlformats-officedocument.wordprocessingml.template": "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/vnd.openxmlformats-officedocument.spreadsheetml.template":    "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.openxmlformats-officedocument.presentationml.template":   "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.openxmlformats-officedocument.presentationml.slideshow":  "application/vnd.openxmlformats-officedocument.presentationml.presentation",
	"application/vnd.ms-word.document.macroEnabled.12":                        "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
	"application/vnd.ms-excel.sheet.macroEnabled.12":                          "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
	"application/vnd.ms-powerpoint.presentation.macroEnabled.12":              "application/vnd.openxmlformats-officedocument.presentationml.presentation",
}

// NormalizeMIME strips parameters (e.g. "; charset=utf-8") and maps legacy
// MIME types to their modern equivalents.
func NormalizeMIME(mime string) string {
	if i := strings.IndexByte(mime, ';'); i >= 0 {
		mime = strings.TrimSpace(mime[:i])
	}
	if mapped, ok := legacyMIMEMap[mime]; ok {
		return mapped
	}
	return mime
}

// IsConvertibleDocMIME returns true if the MIME type is a document format
// that can be converted to text for LLM consumption.
// Handles parameterized and legacy MIME types.
func IsConvertibleDocMIME(mime string) bool {
	switch NormalizeMIME(mime) {
	case "application/vnd.openxmlformats-officedocument.wordprocessingml.document",
		"application/vnd.openxmlformats-officedocument.spreadsheetml.sheet",
		"application/vnd.openxmlformats-officedocument.presentationml.presentation",
		"text/html", "text/csv", "text/plain":
		return true
	}
	return false
}

// SessionIndex abstracts session index operations used by chat session
// management (session key lookup, default chat tracking, username recording).
// Implemented by *session.SessionIndex; extracted as an interface for testability.
type SessionIndex interface {
	GetChatMetadata(agentID, platform string, chatID int64, key string) (string, error)
	SetChatMetadata(agentID, platform string, chatID int64, key, value string) error
	SetAgentMetadata(agentID, key, value string) error
	SetDefaultChat(agentID, platform string, chatID int64) error
	DefaultChatForAgent(agentID, platform string) int64
	ClearDefaultChat(agentID, platform string) error
	SetArchivedChat(agentID, platform string, chatID int64, archived bool) error
	ArchivedChatsForAgent(agentID, platform string) map[int64]bool
}

type SendOptions struct {
	ParseMode string
	ReplyTo   string
}

// TextSender is implemented by platform bots for text delivery.
//
// Silent-message filtering (platform.IsSilent) is applied upstream of the
// platform layer, at the renderer/sink chokepoints (turn.TurnRenderer.OnReply
// and Finalize, turn.SessionSink.Emit) and at the BufferSink→platform
// forwarding site (asyncDispatch in cmd/foci-gw/http.go). SendText and
// SendTextToChat themselves only filter whitespace-empty input — they trust
// that any caller routing through them has already applied the silencing
// policy, or has an explicit reason not to.
type TextSender interface {
	SendText(text string) error
	SendTextToChat(chatID int64, text string) error
}

// silencingSentinels are the literal strings (post-TrimSpace) that suppress
// delivery: empty, the [[NO_RESPONSE]] marker agents emit when they have
// nothing to say, and CC's synthetic "No response requested." message.
// IsSilent and IsSilencingPrefix are both built from this list.
var silencingSentinels = []string{"[[NO_RESPONSE]]", "No response requested."}

// decorationCutset is the set of markdown decoration characters that an agent
// may wrap a silencing sentinel in — e.g. `[[NO_RESPONSE]]` (backticks),
// **[[NO_RESPONSE]]** (bold), _[[NO_RESPONSE]]_ (italic). Models routinely
// echo the backtick formatting the sentinel is shown with in prompts, and the
// wrapped form must still suppress. These characters are peeled ONLY as part
// of removing a sentinel (never from arbitrary text), so a normal reply that
// merely ends in a backtick or asterisk is left untouched.
const decorationCutset = " \t\r\n`*_~"

// StripSilencingSuffix removes one or more trailing silencing sentinels (and
// surrounding whitespace / markdown decoration) from text.
// "real reply.[[NO_RESPONSE]]" becomes "real reply."; a message that is
// *entirely* sentinel(s) — including markdown-wrapped forms like
// `[[NO_RESPONSE]]` or **[[NO_RESPONSE]]** — becomes "". The loop handles
// stacked/repeated trailing sentinels (an agent emitting two in a row).
//
// Only trailing sentinels are stripped — a sentinel embedded mid-text
// ("use `[[NO_RESPONSE]]` in code") is left untouched, matching the observed
// failure where agents append the marker to a real reply. Decoration is peeled
// only when it wraps a matched sentinel: a plain reply ending in a backtick or
// asterisk ("see footnote *", "`**bold**`") is returned verbatim. Idempotent:
// stripping already-clean text is a no-op.
//
// This is the single matcher; IsSilent is defined in terms of it so adding a
// new sentinel to silencingSentinels updates both behaviours at once.
func StripSilencingSuffix(text string) string {
	s := strings.TrimSpace(text)
	for {
		// Peek past any trailing decoration to see whether a sentinel hides
		// behind it. The peek is committed only if a sentinel actually matches,
		// so non-sentinel text keeps its trailing decoration (we return s, not
		// the peeled candidate, on no match).
		candidate := strings.TrimRight(s, decorationCutset)
		trimmed := false
		for _, sent := range silencingSentinels {
			if strings.HasSuffix(candidate, sent) {
				// Remove the sentinel, then peel the opening decoration that
				// wrapped it (leading backtick/asterisk) plus any whitespace.
				s = strings.TrimRight(strings.TrimSuffix(candidate, sent), decorationCutset)
				trimmed = true
			}
		}
		if !trimmed {
			return strings.TrimSpace(s)
		}
	}
}

// IsSilent returns true if text should not be sent to users: empty/whitespace,
// or text that is entirely silencing sentinel(s) (possibly stacked or padded).
// Equivalently, nothing remains after stripping trailing sentinels.
//
// Note this is exact-suppression only: "real reply.[[NO_RESPONSE]]" is NOT
// silent (it has real content). Callers that deliver must run the text through
// StripSilencingSuffix first so the trailing marker is removed before sending —
// IsSilent alone no longer guarantees a clean payload for non-silent text.
func IsSilent(text string) bool {
	return StripSilencingSuffix(text) == ""
}

// IsSilencingPrefix returns true if the streamed text-so-far might still
// resolve to a silencing sentinel (see IsSilent). Used by streaming
// transports to gate partial flushes — while a stream's accumulated text
// is a prefix of "[[NO_RESPONSE]]" or "No response requested.", hold
// delivery. Once divergence is established (this returns false), release
// the buffer and stream normally; the final IsSilent check at TurnComplete
// remains the authoritative gate for the eventual full text.
//
// Whitespace and leading markdown decoration (see decorationCutset) are
// trimmed before the prefix check, mirroring StripSilencingSuffix's tolerance
// so a wrapped sentinel like `[[NO_RESPONSE]] doesn't escape the streaming
// hold on its opening backtick. An empty/decoration-only buffer returns true
// (could still go either way).
func IsSilencingPrefix(text string) bool {
	t := strings.Trim(strings.TrimSpace(text), decorationCutset)
	if t == "" {
		return true
	}
	for _, s := range silencingSentinels {
		if strings.HasPrefix(s, t) {
			return true
		}
	}
	return false
}

// spuriousLeadingTokens are bare words the model has been observed to emit as a
// standalone leading text block on system-injected turns (keepalive, cron) — a
// decoding artifact, not content. Observed with Opus 4.8: a lone "court"
// prepended before the turn's first tool call, which then ships to the user as
// a junk message. The glitch never occurs on real user turns. Tokens here are
// stripped from the START of delivered text only (see StripSpuriousPrefix).
var spuriousLeadingTokens = []string{"court"}

// StripSpuriousPrefix removes a single leading spurious token (see
// spuriousLeadingTokens) when it stands alone at the very start of the text —
// the token must be the entire text or be immediately followed by whitespace.
// The whitespace after the token is consumed too, so "court\n\nreal reply"
// becomes "real reply" and a bare "court" becomes "" (then suppressed by the
// IsSilent gate upstream). A token embedded in a larger word ("courthouse",
// "courtship") or appearing anywhere but the start ("see you in court") is
// left untouched. Idempotent: clean text is returned verbatim.
//
// This mirrors StripSilencingSuffix but at the front of the message: it is the
// single matcher for leading-junk removal, applied at the same delivery
// chokepoints, before the silencing check.
func StripSpuriousPrefix(text string) string {
	s := strings.TrimLeft(text, " \t\r\n")
	for _, tok := range spuriousLeadingTokens {
		if !strings.HasPrefix(s, tok) {
			continue
		}
		rest := s[len(tok):]
		if rest == "" {
			// The token is the entire (trimmed) message.
			return ""
		}
		// Require a word boundary so we never bite into "courthouse": the
		// character after the token must be ASCII whitespace.
		switch rest[0] {
		case ' ', '\t', '\r', '\n':
			return strings.TrimLeft(rest, " \t\r\n")
		}
	}
	return text
}

type Sender interface {
	TextSender

	SessionKey() string

	// File-send methods take a caption string. Empty means no caption —
	// equivalent to the previous (caption-less) behaviour. Captioned sends
	// produce a single platform message instead of separate text+file.
	// Caption length limits are platform-specific (Telegram: 1024 chars,
	// Discord: 2000 chars); over-limit captions fall back to a separate
	// text message via the helper in this package.
	SendDocument(filePath, caption string) error
	SendVoice(filePath string) error
	SendVideo(filePath, caption string) error
	SendPhoto(filePath, caption string) error
	SendAudio(filePath, caption string) error
	SendAnimation(filePath, caption string) error
	SendVoiceData(audioData []byte) error

	SendDocumentToChat(chatID int64, filePath, caption string) error
	SendVoiceToChat(chatID int64, filePath string) error
	SendVideoToChat(chatID int64, filePath, caption string) error
	SendPhotoToChat(chatID int64, filePath, caption string) error
	SendAudioToChat(chatID int64, filePath, caption string) error
	SendAnimationToChat(chatID int64, filePath, caption string) error
	SendVoiceDataToChat(chatID int64, audioData []byte) error
}

// MaxCaptionLen is the lowest common caption-length limit across supported
// platforms. Telegram: 1024 chars. Discord allows 2000 in message Content.
// Captions longer than this should be sent as a separate text message
// followed by an uncaptioned file (the fallback path in tools/message.go).
const MaxCaptionLen = 1024

// Connection is the runtime interface for a platform instance (e.g. a Telegram
// bot, a Discord guild connection, etc.). Used by commands, notifications,
// HTTP handlers, and periodic tasks.
type Connection interface {
	Sender

	// Identity
	PlatformName() string // "telegram", "discord", "slack", "app", …

	// Session management
	SessionKeyForChat(chatID int64) string
	DefaultSessionKey() string
	SetSessionKey(key string)
	SetSessionKeyDirect(key string)
	SetChatID(chatID int64)
	ChatID() int64
	Username() string

	// Messaging
	SendInjectedMessage(sessionKey, text string) error // sends with system injection header
	SendToSession(sessionKey, text string) error       // sends without header (for agent replies)
	SendNotification(text string)
	SendNotificationDirect(text string) string // sends immediately, bypassing turn buffering; returns platform msg ID ("" if unknown)
	SetTyping(typing bool)                     // true starts typing indicator, false stops it
}

// ButtonChoice represents an inline keyboard button for interactive prompts.
type ButtonChoice struct {
	Label       string // button text shown to user
	Data        string // callback data sent when pressed
	Row         int    // which row this button goes in (0-indexed)
	Description string // optional sub-label (batched-app ask options only)

	// Toggle, when non-nil, makes this a NON-TERMINAL button: a press toggles
	// ExtraBody in/out of the message body and re-renders the prompt in place
	// (keeping every button) instead of firing the resolving callback. Used
	// for show/hide-diff on Edit permission prompts. See
	// HandleInteractiveCallback. Platforms that can't re-render in place drop
	// toggle buttons at send time (see appConn.SendTextWithButtons).
	Toggle *ButtonToggle
}

// ButtonToggle carries the collapsible content and the labels for a
// non-terminal toggle button (see ButtonChoice.Toggle).
type ButtonToggle struct {
	ExtraBody string // appended to the prompt body when shown
	ShowLabel string // button label while hidden (e.g. "Show diff")
	HideLabel string // button label while shown (e.g. "Hide diff")
}

// ButtonSender is optionally implemented by Connection types that support
// inline keyboard buttons and message editing. Platforms that implement this
// get interactive messages (buttons with callbacks that edit the message).
//
// The three methods address the connection's DEFAULT chat (falling back to
// the last chat) on default-chat transports (Telegram, Discord); on a
// session-bound transport (the app, Slack's bound views) they address the
// session the view is pinned to. A prompt that must reach a SPECIFIC
// session's chat on a default-chat transport — a question the agent asks
// its own user, on a multi-user bot where the default chat belongs to
// someone else — goes through SessionButtonSender instead (see
// sessionChatResolver in cmd/foci-gw).
type ButtonSender interface {
	// SendTextWithButtons sends a message with inline buttons.
	// Returns the platform message ID (as string) for later editing.
	SendTextWithButtons(text string, buttons []ButtonChoice, callbackPrefix string) (msgID string, err error)
	// EditMessageText edits an existing message's text (removes buttons).
	EditMessageText(msgID string, text string) error
	// EditMessageWithButtons edits an existing message's text and replaces its buttons.
	EditMessageWithButtons(msgID string, text string, buttons []ButtonChoice, callbackPrefix string) error
}

// SessionButtonSender is optionally implemented by multi-chat ButtonSender
// connections (Telegram, Discord) with session-addressed versions of the
// three ButtonSender operations: each one posts to / edits in the chat that
// owns sessionKey instead of the connection's default chat. It exists for
// prompts the AGENT asks its own user (the ask tool, AskUserQuestion, MCP
// elicitation): on a shared primary bot the default chat belongs to the
// first user, and a question must reach the asking session's chat so its
// user can answer it (#2275). The target chat is the chat ID embedded in
// the session key, falling back to the default chat for chatless keys
// (agent/i<name>) — the same rule as SessionNotifier. A connection that is
// already session-bound (the app transport, Slack's bound views) does NOT
// implement this; it is returned unchanged by the session-chat resolver so
// its other capabilities keep working.
type SessionButtonSender interface {
	// SendTextWithButtonsToSession sends a message with inline buttons to
	// the chat owning sessionKey. Returns the platform message ID (as
	// string) for later editing.
	SendTextWithButtonsToSession(sessionKey, text string, buttons []ButtonChoice, callbackPrefix string) (msgID string, err error)
	// EditMessageTextInSession edits an existing message's text (removes
	// buttons) in the chat owning sessionKey.
	EditMessageTextInSession(sessionKey, msgID, text string) error
	// EditMessageWithButtonsInSession edits an existing message's text and
	// replaces its buttons in the chat owning sessionKey.
	EditMessageWithButtonsInSession(sessionKey, msgID, text string, buttons []ButtonChoice, callbackPrefix string) error
}

// InteractiveHeaderSetter is optionally implemented by connections that
// support a header/title on interactive prompts (currently app-only).
// The header is set BEFORE the SendTextWithButtons call and consumed
// during frame creation. Telegram/Discord ignore it.
type InteractiveHeaderSetter interface {
	SetInteractiveHeader(promptID, header string)
}

// SessionNotifier is optionally implemented by Connection types that can deliver
// a notification to a SPECIFIC session's chat rather than the connection's default
// chat. It exists for multi-user transports (Telegram primary bot serving several
// DMs): a per-session notice — e.g. a compaction ⏳/✅ for a non-default user — must
// land in that user's chat, not the default (#911). Transports that don't implement
// it fall back to the default-chat SendNotificationDirect/EditMessageText, unchanged.
// SessionButtonSender is the interactive-prompt counterpart of the same rule.
type SessionNotifier interface {
	// SendNotificationToSession sends text to the chat owning sessionKey,
	// returning the platform message ID (for a later in-place edit) or "".
	SendNotificationToSession(sessionKey, text string) string
	// EditNotificationInSession edits message msgID in the chat owning sessionKey.
	EditNotificationInSession(sessionKey, msgID, text string) error
}

// SessionMessageEditor is optionally implemented by connections that can send
// a system (injected) message to a session's chat and later rewrite that same
// message in place: the updatable-notice class (#2384). The message has the
// same standing as SendInjectedMessage: the app shows it with the system role,
// and the chat transports prepend the injected_message_header (#3003). The
// rewrite keeps the message where it is and shows no "edited" marker; on the
// app it fires no unread bump or push either. It exists for a notice whose
// content goes stale while the conversation moves on, where only the newest
// version may stay visible (the CC sign-in link: only the latest link is
// valid). The app implements it with fap.MessageEdit; Telegram, Discord and
// Slack with their edit-message APIs.
type SessionMessageEditor interface {
	// SendEditableInjected sends text as a system message to the chat owning
	// sessionKey and returns an id for EditInjectedMessage. An error means
	// nothing was sent.
	SendEditableInjected(sessionKey, text string) (msgID string, err error)
	// EditInjectedMessage replaces the text of message msgID (from
	// SendEditableInjected on this connection) in the chat owning sessionKey.
	// The message stays a system message.
	EditInjectedMessage(sessionKey, msgID, text string) error
}

// UrgentNoticeSender is optionally implemented by connections on which a
// system message is ambient by default: it lands in the chat but does not mark
// it unread, move it up or push, unless the user asked to be notified for
// system messages (the app, #3180). The few notices the user must see whatever
// their settings (Dick, 2026-11-19: the sign-in link and the sign-in expiry
// notice) are sent through it. A transport without it notifies for every
// message already, so its callers fall back to the plain send.
type UrgentNoticeSender interface {
	// SendUrgentNotification is SendNotification, urgent.
	SendUrgentNotification(text string)
	// SendUrgentEditableInjected is SessionMessageEditor.SendEditableInjected,
	// urgent. Its EditInjectedMessage rewrites stay silent.
	SendUrgentEditableInjected(sessionKey, text string) (msgID string, err error)
}

// LatestOnlyNoticeSender is optionally implemented by connections that can
// keep only the newest notice of a kind visible in each chat (the app,
// #3248). Sending one replaces the chat's earlier notice of the same kind:
// live, and in the stored history a reconnecting device replays. Dick,
// 2026-11-21, on the usage warnings: "only the most-rceently-rceieved should
// ever be visible in chat". A transport without it gets the plain
// SendNotification (Telegram and Discord are out of scope).
type LatestOnlyNoticeSender interface {
	// SendLatestOnlyNotification is SendNotification, replacing the chat's
	// previous notice of kind (a short, stable name such as NoticeKindUsage).
	SendLatestOnlyNotification(kind, text string)
}

// UsageNoticeSender is optionally implemented by connections that can show
// a usage warning graphically (the app, #3249: a one-line pill with a mini
// ring per window). It is the usage kind of LatestOnlyNoticeSender: the chat
// keeps only the newest. text is the whole notice, kept for a client that
// cannot draw it; usage nil sends the text alone.
type UsageNoticeSender interface {
	SendUsageNotice(text string, usage *UsageSnapshot)
}

// UsageSnapshot is an account's usage windows when a warning was raised
// (#3249), shortest window first. Warned is the Label of the window the
// warning is about ("" when not known).
type UsageSnapshot struct {
	Windows []UsageSnapshotWindow
	Warned  string
}

// UsageSnapshotWindow is one window of a UsageSnapshot. Label is short
// ("5h", "7d", "7d opus"); UsedPct is 0-100 (100 for a reached limit with
// no figure); ResetsAt is zero when unknown.
type UsageSnapshotWindow struct {
	Label        string
	Length       time.Duration
	UsedPct      int
	ResetsAt     time.Time
	LimitReached bool
}

// NoticeKindUsage is the LatestOnlyNoticeSender kind of the usage and
// rate-limit notices (approaching a limit and limit reached, from every
// backend): one kind, so a chat shows only the newest of them (#3248).
const NoticeKindUsage = "usage"

// OwnChatDocumentSender is optionally implemented by connections whose plain
// SendDocument can land above the addressed session, in another chat of its
// family tree (the app, #2755). A backend prompt's attachment must land exactly
// where its buttons do: the prompt walk retries chat by chat, so an attachment
// that moved up on its own would appear once per retry.
type OwnChatDocumentSender interface {
	// SendDocumentOwnChat sends the document to this connection's own session's
	// chat, or fails when that chat does not exist.
	SendDocumentOwnChat(path, caption string) error
}

// RenderedPhotoSender is optionally implemented by connections that treat a
// photo rendered from a file just sent (send_to_chat's mermaid PNG, #2195) as
// part of that send, not as a file of its own: the app, whose persistent voice
// mode announces each file the agent sends, announces the diagram once (#3048).
// chatID 0 means the connection's own session.
type RenderedPhotoSender interface {
	SendRenderedPhoto(chatID int64, path string) error
}

// RatedVoiceSender is optionally implemented by connections whose client can
// adjust a voice note's playback speed (#3366: the app shows the EFFECTIVE
// speed, so it must know the speech rate the server already applied). It
// sends synthesized voice-note audio like SendVoiceData / SendVoiceDataToChat,
// with rate, the speech rate the voice applied to it. chatID 0 means the
// connection's own session.
type RatedVoiceSender interface {
	SendVoiceDataRated(chatID int64, audioData []byte, rate float64) error
}

// DetailAttacher is optionally implemented by connections that can attach a
// large supplementary payload (e.g. a compaction summary) to an
// already-sent message, addressable by its platform message ID. Only the
// app connector implements this — chat platforms have no "tap to expand"
// affordance.
type DetailAttacher interface {
	// AttachDetail re-sends message msgID with the given text plus a
	// reference to detail (e.g. blob-backed), so the client can render a
	// tappable "view details" affordance. detail may be large (markdown).
	// A no-op (nil error) if msgID is unknown/already consumed, mirroring
	// ButtonSender.EditMessageText's idempotency.
	AttachDetail(msgID, text, detail string) error
}

// BatchQuestion is one question within a batched interactive prompt. Text is the
// RAW question (the app renders its own layout); Header is an optional bold title;
// Choices are the option buttons (empty ⇒ typed-answer-only) with NO Cancel — the
// app's full-screen form supplies its own. The button Data carries the unprefixed
// "qa:<index>" token — the answer's POSITION in the reply identifies its question.
// Quiz carries the question's quiz data verbatim (#1316) so the app frame holds
// the answer the form hides until the user reveals it; nil = a plain question
// (the wire frame omits the key entirely). MultiSelect asks the app to render
// the choices as checkboxes (#2308); the answer is then a multi token (see
// question.multiPrefix).
type BatchQuestion struct {
	Text        string
	Header      string
	Choices     []ButtonChoice
	Quiz        *question.Quiz
	MultiSelect bool
}

// BatchButtonSender is optionally implemented by Connection types that can render
// MULTIPLE questions as a single interactive form and return all answers at once
// (currently only the native app). It is the batched counterpart to ButtonSender;
// transports that do not implement it keep the sequential one-question-at-a-time
// flow unchanged.
type BatchButtonSender interface {
	// SendInteractiveBatch presents every question as one form under promptID and
	// arranges onResponse to fire ONCE with one raw answer per question
	// (positional). It returns batched=false when the live client cannot batch
	// (offline, or it did not advertise the "interactiveBatch" capability), so the
	// caller falls back to sequential presentation.
	SendInteractiveBatch(promptID string, questions []BatchQuestion, onResponse func(answers []string)) (batched bool, err error)
}

// BatchButtonRestorer is optionally implemented by Connection types that can
// RE-REGISTER a batched prompt's answer callback after a restart WITHOUT sending a
// new form (the batched analogue of the sequential restore path). The native app
// keeps its rendered form in local storage across a server restart, but the
// server's in-memory batched registration is lost — this re-binds it so the app's
// batched answer resolves instead of being dropped (#1473).
type BatchButtonRestorer interface {
	// RegisterInteractiveBatch re-registers onResponse for promptID against the
	// session's durable conversation, sizing the accumulated-answers slice to
	// questionCount. It sends no frame. Returns false when the conversation has no
	// binding to register against (the caller then relies on the answer-time
	// fallback).
	RegisterInteractiveBatch(promptID string, questionCount int, onResponse func(answers []string)) bool
}

// InteractiveRemover is implemented by connections that can delete a prompt
// outright rather than edit it to a closed state (the native app). foci uses it
// wherever a prompt dies UNANSWERED — the expiry sweep, and an ask dropped as
// stale on restart — so the question simply disappears instead of rendering an
// "expired" text (#2080/#1868). Connections without it (Telegram/Discord) keep
// the edit-to-expired behaviour. Idempotent: an unknown id is a no-op.
type InteractiveRemover interface {
	RemoveInteractive(msgID string) error
}

// ApprovalRefuser is implemented by connections on platforms that cannot show
// a tool-approval prompt to a human who may approve it. Interim capability for
// Slack (#2459 A1, to be replaced by operator routing in part C): an approval
// raised by a session on such a platform must FAIL CLOSED — denied at once,
// logged, with a short notice to the requester — instead of landing in the
// requester's own conversation, where they could approve their own tool use.
// Questions the agent asks its own user (ask, AskUserQuestion) are NOT
// approvals and still post normally.
type ApprovalRefuser interface {
	// RefusesApprovals reports whether approval prompts must be denied
	// rather than shown on this connection.
	RefusesApprovals() bool
}

// capabilityOf resolves conn's optional capability interface T (nil-safe: a
// nil connection implements nothing). The one reader every capability helper
// below shares, so nil-handling and the assertion live in one place.
func capabilityOf[T any](c Connection) (T, bool) {
	var zero T
	if c == nil {
		return zero, false
	}
	t, ok := c.(T)
	return t, ok
}

// RefusesApprovals reports whether conn's platform fails approval prompts
// closed. Nil-safe: a nil connection or one without the capability never
// refuses.
func RefusesApprovals(c Connection) bool {
	r, ok := capabilityOf[ApprovalRefuser](c)
	return ok && r.RefusesApprovals()
}

// NeverDefaultProvider is optionally implemented by MessagingProviders whose
// conversations must never become an agent's default chat or receive
// agent-wide traffic (startup notices, cron, keepalive, approval prompts).
// Slack implements it (#2459): a colleague's DM is a private conversation,
// not the owner's console. The aggregating connection manager orders such
// providers last in its Primary fallback, so agent-wide sends prefer every
// other platform before they would hit (and drop on) a never-default one.
type NeverDefaultProvider interface {
	// NeverDefaultChat reports whether this provider's chats are excluded
	// from default-chat resolution.
	NeverDefaultChat() bool
}

// AgentWideDropper is implemented by connections that cannot receive
// agent-wide (session-blind) sends at all: every one is a certain drop.
// Slack's UNBOUND connection implements it (#2459 req 6: its conversations
// are never default chats, so there is nothing to address). A platform whose
// stored connection routes agent-wide sends to a default destination — the
// app's unbound conn resolving its default conversation — does NOT: an empty
// DefaultSessionKey alone says nothing about deliverability. Broadcast
// fan-outs skip droppers instead of addressing them; a drop with an error
// log is noise, not delivery.
type AgentWideDropper interface {
	// DropsAgentWideSends reports whether agent-wide sends on this
	// connection can only be dropped.
	DropsAgentWideSends() bool
}

// DropsAgentWideSends reports whether conn cannot receive agent-wide sends.
// Nil-safe: a nil connection, or one without the capability, never drops.
func DropsAgentWideSends(c Connection) bool {
	d, ok := capabilityOf[AgentWideDropper](c)
	return ok && d.DropsAgentWideSends()
}

// ReplyConfiner is implemented by connections whose sessions' reply text is
// private to the session's own conversation: the platform carries many users'
// conversations side by side with no agent-wide destination of its own (its
// conversations are never default chats), so copying one session's reply into
// any OTHER conversation — another platform's default chat included — would
// hand one user's traffic to a different audience. Slack's connections
// implement it (#2459 req 5): a PolicyBroadcast turn for a Slack session is
// delivered to that session's conversation ONLY; the cross-platform fan-out
// is skipped, not appended to. A platform without the capability keeps the
// broadcast fan-out exactly as it was.
type ReplyConfiner interface {
	// ConfinesReplies reports whether reply text produced for turns of this
	// connection's sessions is delivered to the session's own conversation
	// only.
	ConfinesReplies() bool
}

// ConfinesReplies reports whether conn's platform keeps a session's reply
// text in the session's own conversation only (see ReplyConfiner). Nil-safe:
// a nil connection, or one without the capability, never confines.
func ConfinesReplies(c Connection) bool {
	r, ok := capabilityOf[ReplyConfiner](c)
	return ok && r.ConfinesReplies()
}

// ReplyConfiningProvider is implemented by providers whose sessions confine
// replies platform-wide (Slack, #2459 req 5). The declaration sits on the
// PROVIDER, not only on its connections, because the rule must hold even
// when no live connection exists for a session: a fan-out decision that
// reads only the session's live connection would treat a confining
// session with no connection as ordinary and copy its reply to other
// platforms' chats. The aggregating connection manager keeps every
// provider's answer and serves it through SessionConfinementResolver.
type ReplyConfiningProvider interface {
	// ConfinesSessionReplies reports whether reply text for every session
	// of this platform stays in that session's own conversation.
	ConfinesSessionReplies() bool
}

// SessionConfinementResolver is implemented by connection managers that can
// answer session-reply confinement from the session's OWNING platform —
// chat_metadata, no live connection involved — so the answer survives a
// missing or offline connection. The aggregating connection manager
// implements it from its providers' ReplyConfiningProvider declarations.
type SessionConfinementResolver interface {
	// SessionPlatformConfinesReplies reports whether the platform that owns
	// sessionKey's chat confines replies. False for a chat no platform
	// claims and for a platform without the declaration.
	SessionPlatformConfinesReplies(sessionKey string) bool
}

// SessionConfinesReplies reports whether reply text for sessionKey must
// stay in that session's own conversation (#2459 req 5). One answer from
// two inputs: a live session connection declaring ReplyConfiner confines;
// when none is live, the session's OWNING platform decides through the
// manager's SessionConfinementResolver — so a confining session is never
// fanned out to other platforms' chats just because its connection is
// missing. cm is nil-safe; a manager without the resolver is answered by
// its connections alone.
func SessionConfinesReplies(cm ConnectionManager, sessionKey string) bool {
	if cm == nil {
		return false
	}
	if ConfinesReplies(cm.ForSession(sessionKey)) {
		return true
	}
	r, ok := cm.(SessionConfinementResolver)
	return ok && r.SessionPlatformConfinesReplies(sessionKey)
}

// ConnectionManager manages platform connection instances and facet pools.
type ConnectionManager interface {
	Primary(agentID string) Connection
	AllForAgent(agentID string) []Connection
	ForSession(sessionKey string) Connection
	ForSessionOrPrimary(sessionKey, agentID string) Connection
	AcquireFacet(agentID string) (Connection, bool)
	HasFacet(agentID string) bool
	StartAll(ctx context.Context)
	Wait()
}

// AgentStarter is implemented by connection managers that can start ONE
// agent's connections after StartAll has run: the agent hot-added by
// /agents new (#963). It starts only that agent's connections; one already
// running is never started again.
type AgentStarter interface {
	StartAgent(ctx context.Context, agentID string)
}

// AgentStopper is implemented by connection managers that can stop ONE
// agent's connections while every other agent's run on: the live stop of an
// agent (#2787). StopAgent returns once that agent's connections have ended.
type AgentStopper interface {
	StopAgent(agentID string)
}

// AgentRenamer is implemented by connection managers that hold durable
// per-conversation state naming an agent (the app hub's conversation
// bindings): RenameAgent re-points that state from agent old to agent new,
// rewriting each session key with rewriteKey, while neither agent runs
// (the live rename, #2787).
type AgentRenamer interface {
	RenameAgent(old, new string, rewriteKey func(string) string)
}

// PrimaryConnectNotifier is implemented by connection managers whose primary
// connection may attach after startup because it connects in the background
// (#2043). See Messaging.WhenPrimaryConnected.
type PrimaryConnectNotifier interface {
	WhenPrimaryConnected(agentID string, fn func(Connection))
}

// SetupResult holds the outputs from setting up platform connections for an agent.
//
// A non-nil result means the agent HAS a connection on this platform, though
// it may still be connecting in the background (#2043): it becomes visible to
// the ConnectionManager only once connected. Until then delivery treats the
// platform as offline — see route.ConnFor.
type SetupResult struct {
	// Platform is the provider name ("telegram", "app", ...). Filled in by
	// Messaging.SetupAgentConnection.
	Platform string

	// DefaultSessionKeyFn resolves the current default session key.
	// Returns "" if no message has been received yet.
	DefaultSessionKeyFn func() string

	// ConfigureFacetConn applies platform-specific configuration to
	// a newly acquired facet connection (handler, commands, display settings).
	// May be nil if facet is not supported.
	ConfigureFacetConn func(Connection)

	// DisplayDefaultsFn returns the platform's resolved display defaults.
	// Called lazily at query time by the /display command.
	// May be nil if the platform doesn't provide display defaults.
	DisplayDefaultsFn func() DisplaySettings
}

// MessageHandler processes user messages through an agent. Text delivery,
// tool visibility, thinking, retries, and typing lifecycle flow through the
// turnevent.Sink attached to ctx (see internal/turnevent) — callers that
// want the final text wire a BufferSink; interactive platforms wire a
// StreamingSink for per-turn rendering.
type MessageHandler interface {
	HandleMessage(ctx context.Context, sessionKey string, texts []string, attachments []Attachment) error
	TransformMessage(text string) string
	Warnings() *warnings.Queue
}

// LifecycleEvent identifies a platform lifecycle event.
type LifecycleEvent int

const (
	OnUserMessage LifecycleEvent = iota
	// Turn-boundary lifecycle (cache-warm tracking, warning flush) moved off
	// the platform onto the Agent — see Agent.SetTurnLifecycleHooks — so
	// system-injected turns fire them too. Only message-receipt events remain
	// as platform lifecycle callbacks.
)

// ToolDetailStore is the interface for platform-specific tool detail persistence.
type ToolDetailStore interface {
	ExpireAndVacuum()
	Close() error
}

// StartupDiagnosis provides formatted restart diagnostic info.
type StartupDiagnosis interface {
	FormatNotification() string
}

// MessagingProvider is a platform-specific messaging implementation (e.g. telegram).
// Providers register themselves via init() and are initialised at startup.
type MessagingProvider interface {
	Name() string
	IsConfigured(cfg *config.Config) (ok bool, reason string)
	Init(deps ProviderDeps) error
	ConnectionManager() ConnectionManager
	SetupAgentConnection(params AgentConnectionParams) *SetupResult
	SetupSharedFacet(params SharedFacetParams)
	RestoreFacetSessions(params RestoreParams)
	SetLifecycleCallback(agentID string, event LifecycleEvent, fn func())
	ToolDetailStore() ToolDetailStore       // may return nil
	AgentPreFlight(agentID string) []string // warnings for /agents new wizard
	DefaultPlatformConfig() config.PlatformConfig
	ValidateConfig(cfg config.PlatformConfig) []string
	Close() error
}

// ProviderDeps holds shared dependencies passed to providers at init time.
type ProviderDeps struct {
	Config       *config.Config
	SecretStore  *secrets.Store
	Sessions     *session.Store
	SessionIndex *session.SessionIndex
	Ctx          context.Context
	// ResolveSTT returns the transcriber for an [[stt]] id ("" = the default)
	// with the given word replacements. It resolves the live [[stt]] build at
	// every transcription (#3042), so it is never nil itself: ask
	// voice.STTConfigured whether it can transcribe now.
	ResolveSTT func(sttID string, replacements map[string]string) voice.STT

	// SpeechSources lists the voices the app may ask for by name, and SpeechTTS
	// returns one of them, with no fallback chain, for an agent (#2858). nil = no
	// read-to-me on this server.
	SpeechSources func() []voice.SpeechSource
	SpeechTTS     func(agentID, sourceID string) voice.TTS

	// ApplyLive pushes a just-edited config field into the running process
	// when the field is hot (has a live applier). Section is the REGISTRY
	// section ("agent" for per-agent overrides). Returns applied=false for
	// restart-required fields. nil = live apply unavailable.
	ApplyLive func(section, key string) (applied bool, err error)

	// Restart restarts the whole server (systemctl restart / SIGTERM), for the
	// config page's "restart server" action. nil = restart unavailable.
	Restart func() (string, error)
}

// DisplaySettings holds resolved display configuration values.
// Used for both per-session overrides and platform defaults.
// Empty strings mean "not set" / "not overridden".
type DisplaySettings struct {
	ShowToolCalls string // "off"/"preview"/"full"
	// ShowToolCallsOverride is the chat's own stored show_tool_calls
	// (session_metadata) only; "" = the chat has none. ShowToolCalls falls
	// back to the agent's resolved config value, which is not a per-chat
	// choice: the app, where only a per-chat value may override each device's
	// choice (#3478), reads this field instead (#3484).
	ShowToolCallsOverride string
	ShowThinking          string // "off"/"compact"/"true"
	StreamOutput          string // "on"/"off"
	DisplayWidth          string // e.g. "44"
}

// AgentConnectionParams holds the per-agent parameters for setting up platform connections.
// Commands and LastMsgStore are typed as any to avoid importing command (which
// imports agent, which imports platform — circular). Providers type-assert.
//
// AllowedUsers is resolved by each provider from its own config section
// (e.g. telegram reads from [[platforms]] and [[agents.platforms]]).
type AgentConnectionParams struct {
	AgentID        string
	Handler        MessageHandler
	Commands       any // *command.Registry
	CommandContext any // command.CommandContext
	LastMsgStore   any // *command.LastMessageStore
	AgentConfig    config.AgentConfig
	STT            voice.STT
	TTS            voice.TTS
	// STTStream resolves the agent's streaming STT for one hands-free voice
	// stream (#3018), read when each stream opens. nil = never streams; a
	// result with a nil STT = no streaming provider now. Only the app reads it.
	STTStream func() voice.StreamSetup
	// LiveCall prepares the agent's live voice calls (#3465); nil = the
	// agent never takes calls. Only the app reads it.
	LiveCall    *livecall.Host
	ReclaimHook func(sessionKey string)

	// DisplayOverrideFn returns per-session display overrides.
	// Empty fields mean "not overridden — use config default".
	// May be nil if per-session display overrides are not supported.
	DisplayOverrideFn func(sessionKey string) DisplaySettings

	// Resolved holds the pre-merged agent+global config.
	Resolved *config.ResolvedAgentConfig

	// ResolvedLive is the same value as Resolved, wrapped for OnChange
	// subscriptions — providers use it to rebuild config-derived handles
	// (e.g. the group-message throttle) when a live config edit lands.
	ResolvedLive *config.LiveValue[*config.ResolvedAgentConfig]
}

// SharedFacetParams holds parameters for setting up shared facet bots.
// SessionTTL is resolved by each provider from its own config section.
type SharedFacetParams struct {
	FirstHandler     MessageHandler
	FirstCommands    any // *command.Registry
	FirstAgentConfig config.AgentConfig
	AgentOrder       []string
	ReclaimHook      func(sessionKey string)
}

// RestoreParams holds parameters for restoring facet sessions after restart.
type RestoreParams struct {
	AgentOrder []string
	// Resolver returns the handler, commands, command context, and config for a given agent.
	// Used to reconfigure facet bots with the correct agent after restart.
	// handler: platform.MessageHandler, commands: any (*command.Registry),
	// commandContext: any (command.CommandContext), config: config.AgentConfig
	Resolver func(agentID string) (handler MessageHandler, commands any, commandContext any, agentCfg config.AgentConfig, ok bool)
}

// --- Setup Wizard ---

// ErrSetupBack is returned by RunSetup when the user navigated back.
var ErrSetupBack = errors.New("setup: navigated back")

// SetupWizard is optionally implemented by MessagingProvider to contribute
// interactive setup steps to `foci first-run`.
type SetupWizard interface {
	// SetupFlags returns CLI flag definitions for non-interactive mode.
	SetupFlags() []SetupFlag

	// RunSetup runs the provider's setup flow (interactive or non-interactive).
	// Returns config/secrets fragments, or ErrSetupBack if user went back.
	RunSetup(ui SetupUI, flags map[string]string, nonInteractive bool) (*WizardResult, error)
}

// SetupFlag describes a CLI flag contributed by a provider.
type SetupFlag struct {
	Name     string // CLI flag name, e.g. "bot-token"
	Usage    string // help text
	Required bool   // required in non-interactive mode
}

// WizardResult holds the outputs from a provider's setup flow.
type WizardResult struct {
	ConfigTOML string            // TOML fragment appended to foci.toml
	Secrets    map[string]string // key→value pairs to store in secrets.toml
}

// SetupUI provides console interaction primitives to providers.
type SetupUI interface {
	Prompt(prompt string, current string) (input string, back bool)
	Menu(prompt string, options []string) (index int, back bool)
	MultiSelect(prompt string, options []string) (selected []int, back bool)
	Print(text string)
}

// NamedSetupWizard pairs a provider's registry name with its SetupWizard.
type NamedSetupWizard struct {
	Name   string
	Wizard SetupWizard
}

// SetupProviders returns all registered providers that implement SetupWizard,
// sorted by provider name for deterministic ordering.
func SetupProviders() []NamedSetupWizard {
	registryMu.Lock()
	defer registryMu.Unlock()

	// Collect names for sorted iteration.
	names := make([]string, 0, len(providers))
	for name := range providers {
		names = append(names, name)
	}
	sort.Strings(names)

	var wizards []NamedSetupWizard
	for _, name := range names {
		if w, ok := providers[name].(SetupWizard); ok {
			wizards = append(wizards, NamedSetupWizard{Name: name, Wizard: w})
		}
	}
	return wizards
}

// --- Registry ---

var (
	registryMu sync.Mutex
	providers  = make(map[string]MessagingProvider)
)

// RegisterMessagingProvider registers a named messaging provider.
// Typically called from a provider package's init() function.
func RegisterMessagingProvider(name string, p MessagingProvider) {
	registryMu.Lock()
	defer registryMu.Unlock()
	providers[name] = p
}

// GetProvider returns the registered provider with the given name, or nil.
func GetProvider(name string) MessagingProvider {
	registryMu.Lock()
	defer registryMu.Unlock()
	return providers[name]
}

// InitMessaging initialises all registered providers that are configured,
// and returns a Messaging facade wrapping all active providers.
func InitMessaging(cfg *config.Config, deps ProviderDeps) (*Messaging, error) {
	registryMu.Lock()
	defer registryMu.Unlock()

	var active []MessagingProvider
	for name, p := range providers {
		if ok, reason := p.IsConfigured(cfg); !ok {
			platformLog.Infof("provider %q not configured, skipping: %s", name, reason)
			continue
		}
		if err := p.Init(deps); err != nil {
			return nil, fmt.Errorf("init provider %q: %w", name, err)
		}
		active = append(active, p)
		platformLog.Infof("provider %q initialised", name)
	}

	m := &Messaging{providers: active}
	if len(active) > 0 {
		var chatPlatformFn func(string, int64) string
		if deps.SessionIndex != nil {
			chatPlatformFn = deps.SessionIndex.PlatformForChat
		}
		var preferredPlatformFn func(string) string
		if deps.Config != nil {
			preferredPlatformFn = deps.Config.DefaultPlatformFor
		}
		var defaultSessionKeyFn func(string) string
		if deps.SessionIndex != nil {
			idx := deps.SessionIndex
			pref := preferredPlatformFn
			defaultSessionKeyFn = func(agentID string) string {
				preferred := ""
				if pref != nil {
					preferred = pref(agentID)
				}
				return idx.DefaultSessionKeyForAgentOn(agentID, preferred)
			}
		}
		m.connMgr = newAggregatingConnMgr(active, chatPlatformFn, defaultSessionKeyFn, preferredPlatformFn)
	} else {
		m.connMgr = &NoopConnectionManager{}
	}
	return m, nil
}

// --- Messaging facade ---

// Messaging wraps all active messaging providers behind a single API.
// All methods are nil-safe (noop when no providers are configured).
type Messaging struct {
	providers []MessagingProvider
	connMgr   ConnectionManager
}

func (m *Messaging) ConnectionManager() ConnectionManager {
	if m == nil {
		return &NoopConnectionManager{}
	}
	return m.connMgr
}

// ActivePlatformNames returns the names of all active messaging providers.
func (m *Messaging) ActivePlatformNames() []string {
	if m == nil {
		return nil
	}
	names := make([]string, len(m.providers))
	for i, p := range m.providers {
		names[i] = p.Name()
	}
	return names
}

func (m *Messaging) SetupAgentConnection(params AgentConnectionParams) []*SetupResult {
	if m == nil {
		return nil
	}
	var results []*SetupResult
	for _, p := range m.providers {
		if r := p.SetupAgentConnection(params); r != nil {
			r.Platform = p.Name()
			results = append(results, r)
		}
	}
	return results
}

// WhenPrimaryConnected calls fn once for each of the agent's primary
// connections, across all platforms, as soon as it is connected: immediately
// for one that already is, later for one still connecting in the background
// (#2043). A platform whose connect fails for good never calls fn. Use it for
// once-per-connection work that needs a live connection, such as the restart
// notice.
func (m *Messaging) WhenPrimaryConnected(agentID string, fn func(Connection)) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		cm := p.ConnectionManager()
		if n, ok := cm.(PrimaryConnectNotifier); ok {
			n.WhenPrimaryConnected(agentID, fn)
			continue
		}
		for _, c := range cm.AllForAgent(agentID) {
			fn(c)
		}
	}
}

func (m *Messaging) SetupSharedFacet(params SharedFacetParams) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		p.SetupSharedFacet(params)
	}
}

func (m *Messaging) RestoreFacetSessions(params RestoreParams) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		p.RestoreFacetSessions(params)
	}
}

func (m *Messaging) SetLifecycleCallback(agentID string, event LifecycleEvent, fn func()) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		p.SetLifecycleCallback(agentID, event, fn)
	}
}

// AgentPreFlight collects pre-flight warnings from all providers for a new agent.
func (m *Messaging) AgentPreFlight(agentID string) []string {
	if m == nil {
		return nil
	}
	var warnings []string
	for _, p := range m.providers {
		warnings = append(warnings, p.AgentPreFlight(agentID)...)
	}
	return warnings
}

// ToolDetailStore returns the first non-nil ToolDetailStore from providers.
func (m *Messaging) ToolDetailStore() ToolDetailStore {
	if m == nil {
		return nil
	}
	for _, p := range m.providers {
		if s := p.ToolDetailStore(); s != nil {
			return s
		}
	}
	return nil
}

func (m *Messaging) StartAll(ctx context.Context) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		p.ConnectionManager().StartAll(ctx)
	}
}

// StartAgent starts one hot-added agent's connections on every platform
// (#963): its Telegram/Discord primary and facet bots, with the same pending
// connect as StartAll, and the app roster push that shows it to connected
// devices. Call after the agent's SetupAgentConnection, once it is
// registered; every other agent's running connections are left alone.
func (m *Messaging) StartAgent(ctx context.Context, agentID string) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		if s, ok := p.ConnectionManager().(AgentStarter); ok {
			s.StartAgent(ctx, agentID)
		}
	}
}

// StopAgent stops one agent's connections on every platform (#2787): its
// bots end (and are waited for), and the app hub forgets its connection. The
// agent's durable conversation state stays. Every other agent runs on.
func (m *Messaging) StopAgent(agentID string) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		if s, ok := p.ConnectionManager().(AgentStopper); ok {
			s.StopAgent(agentID)
		}
	}
}

// RenameAgent re-points every platform's durable per-conversation state from
// agent old to agent new (#2787); see AgentRenamer.
func (m *Messaging) RenameAgent(old, new string, rewriteKey func(string) string) {
	if m == nil {
		return
	}
	for _, p := range m.providers {
		if r, ok := p.ConnectionManager().(AgentRenamer); ok {
			r.RenameAgent(old, new, rewriteKey)
		}
	}
}

func (m *Messaging) Close() error {
	if m == nil {
		return nil
	}
	var firstErr error
	for _, p := range m.providers {
		if err := p.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// --- Noop ConnectionManager ---

// NoopConnectionManager is the ConnectionManager of a provider that has no
// connections to expose (no providers configured at all, or one that stayed
// inert): every lookup is empty. Shared so a provider's inert surface reuses
// it instead of growing a private copy.
type NoopConnectionManager struct{}

func (n *NoopConnectionManager) Primary(string) Connection                     { return nil }
func (n *NoopConnectionManager) AllForAgent(string) []Connection               { return nil }
func (n *NoopConnectionManager) ForSession(string) Connection                  { return nil }
func (n *NoopConnectionManager) ForSessionOrPrimary(string, string) Connection { return nil }
func (n *NoopConnectionManager) AcquireFacet(string) (Connection, bool)        { return nil, false }
func (n *NoopConnectionManager) HasFacet(string) bool                          { return false }
func (n *NoopConnectionManager) StartAll(context.Context)                      {}
func (n *NoopConnectionManager) Wait()                                         {}
