// Package fap implements the Foci App Protocol (FAP v1) wire layer on the
// server side — the Go mirror of the Android client's pure-Kotlin `:protocol`
// module (github.com/richardtkemp/foci-android).
//
// Every WebSocket text frame is exactly one JSON object: an Envelope wrapping a
// type-specific payload in `d`, selected by the envelope `t`. This file defines
// the envelope, the shared models, and every concrete frame payload for both
// directions (server->app, app->server). codec.go does encode/decode.
//
// The wire contract is authoritative in foci-android/docs/01-wire-protocol.md
// and MUST stay byte-compatible with the Kotlin types in that repo's
// protocol/ module. When you change a frame here, change it there too.
package fap

import (
	"crypto/rand"
	"encoding/json"
	"strings"
	"time"

	"foci/internal/signed"
)

// ProtocolVersion is the FAP major version this server speaks.
const ProtocolVersion = 1

// Subprotocol is the WebSocket subprotocol token negotiated on the /app/ws
// handshake (wire §1: Sec-WebSocket-Protocol: fap.v1).
const Subprotocol = "fap.v1"

// Frame type strings — the canonical `t` envelope values (wire-protocol §4/§5).
// One source of truth, mirroring Kotlin FrameType.
const (
	// server -> app
	TypeHello           = "hello"
	TypeTurnStart       = "turn.start"
	TypeTextDelta       = "text.delta"
	TypeTextEnd         = "text.end"
	TypeMessage         = "message"
	TypeNotification    = "notification"
	TypeActivity        = "activity"
	TypeCacheExpiry     = "cacheExpiry"
	TypeMedia           = "media"
	TypeInteractive     = "interactive"
	TypeInteractiveEdit = "interactive.edit"
	// TypeInteractiveProgressEdit syncs a batched ask's accumulated answers to the
	// other attached clients (Done=true when resolved, so they close the form).
	TypeInteractiveProgressEdit = "interactive.progressEdit"
	// TypeInteractiveRemove deletes a prompt from the app outright — an ask that
	// expired or is no longer registered disappears rather than rendering an
	// "expired" state (#2080/#1868).
	TypeInteractiveRemove = "interactive.remove"
	TypeWizardStep        = "wizard.step"
	TypeWizardEnd         = "wizard.end"
	TypeSubagentStart     = "subagent.start"
	TypeSubagentText      = "subagent.text"
	TypeSubagentEnd       = "subagent.end"
	TypeSubagentPrompt    = "subagent.prompt"
	TypeExternalPrompt    = "external.prompt"
	TypeMeta              = "meta"
	TypeCommands          = "commands"
	// TypePalette defines one command palette by id (#3403), sent once per
	// socket and referred to by AgentInfo/ConversationInfo/Commands paletteId.
	// Sent only to a client that advertised the "paletteRefs" feature.
	TypePalette    = "palette"
	TypeError      = "error"
	TypePong       = "pong"
	TypeTranscript = "transcript"
	TypeToolInvoke = "tool.invoke"
	// TypeConversationForeground (server->app) asks ONE device — the one that
	// requested it (e.g. via /facet) — to foreground a conversation. Existence
	// and open-set sync to all devices; focus stays device-local, so this is
	// sent only to the requesting socket.
	TypeConversationForeground = "conversation.foreground"
	// TypeConversationAck (server->app) is the "bare ack frame" §3 of the wire
	// protocol always said MAY be sent "if there's nothing else to say" — until
	// #1988, nothing ever sent one. Acks normally piggyback on the next
	// server->app frame for a conversation (convBinding.send stamps the
	// client's own inbound high-water as that frame's envelope `ack`), which
	// silently assumed every accepted inbound frame is eventually followed by
	// SOME outbound frame. A conversation can go quiet right after an inbound
	// frame (e.g. an archive: the server sends no more frames for an archived
	// conversation), stranding that ack forever — the client's durable outbox
	// entry then resends on every reconnect. This frame is the fallback: sent
	// directly to the originating client after dispatchInbound has processed
	// ANY conversation-scoped inbound frame (a new frame after its handler
	// runs; a recognized dup at once), so the client always learns its frame
	// landed.
	TypeConversationAck = "conversation.ack"
	// TypeMessageConsumed (server->app) says the agent's backend confirmed it
	// consumed one of the user's messages — the user's ✓✓ (#2050). Only
	// backends that can confirm consumption send it (claude-code today), so a
	// client must never wait for it: without it a message stays at ✓ ("the
	// server has it").
	TypeMessageConsumed = "message.consumed"
	// TypeMessageEdit (server->app) rewrites the text of an agent message the
	// server sent earlier, in place (#2384): same row, same position, no
	// unread bump, no push, no "edited" marker.
	TypeMessageEdit = "message.edit"
	// TypeDepthFeed (server->app) carries the WHOLE depth-mode tree of a root
	// conversation (#2588), re-sent on every change. Durable and seq'd like
	// any conversation frame, so a reconnecting device replays the latest.
	TypeDepthFeed = "depth.feed"
	// TypeReminders (server->app) carries the WHOLE list of a conversation's
	// pending wake reminders (#2600), re-sent on every change; an empty list
	// clears the indicator. Snapshot half: ConversationInfo.Reminders.
	TypeReminders = "reminders"
	// TypeWaitingOnOther (server->app) says whether a conversation's agent is
	// waiting on something other than the user (#3112), re-sent on every
	// change. Snapshot half: ConversationInfo.WaitingOnOther.
	TypeWaitingOnOther = "waitingOnOther"
	// TypePromptSuggestion carries the agent backend's prediction of what the
	// user will type next (#2916). The app shows it until the conversation moves on.
	TypePromptSuggestion = "prompt.suggestion"
	// TypeAskgwPrompts (server->app) carries the WHOLE list of pending askgw
	// prompts (#2707): questions an external App (e.g. aisudo) asks the human
	// through foci's ask-gateway. Not tied to any agent or conversation; the
	// app shows the first as a blocking dialog over whatever is on screen.
	// Re-sent to every socket on each change and after each hello, so an empty
	// list clears a device's stale dialog.
	TypeAskgwPrompts = "askgw.prompts"
	// TypeLockScreen (server->app) carries the lock screen an agent or a
	// script started (#3365), or none. Not tied to any agent or conversation:
	// the app covers every screen with it until it ends or the user bypasses
	// it on that device. Re-sent to every capable socket on each change and
	// after each hello, so a device that connects mid-lock shows it too.
	TypeLockScreen = "lockscreen"
	// TypeToolCall (server->app) is one tool call of a turn as transcript
	// content (#999): sent when the call starts (State "running") and again,
	// same ToolCallID, when it completes (State "done") — the client upserts by
	// ToolCallID. Durable and seq'd like a message. Sent only while the
	// session's resolved show_tool_calls is preview or full, and only to a
	// client that advertised the "toolCalls" ClientHello feature; any other
	// client gets a conversation.ack at the same seq instead (see
	// app.convBinding.sendThen), so a pre-#999 build never meets the type.
	TypeToolCall = "tool.call"
	// TypeThinking (server->app) is one thinking block of a turn as transcript
	// content (#3478): sent once when the block ends, in seq order with the
	// turn's tool.call and text frames. Durable and seq'd like tool.call, and
	// gated the same way: only to a client that advertised the "thinking"
	// ClientHello feature and whose device chose preview or full for thinking
	// (DisplayPut) or whose chat has a show_thinking override; any other client
	// gets a conversation.ack at the same seq instead.
	TypeThinking = "thinking"

	// app -> server
	TypeCommand                = "command"
	TypeShellCancel            = "shell.cancel"
	TypeInteractiveResponse    = "interactive.response"
	TypeInteractiveProgress    = "interactive.progress"
	TypeWizardResponse         = "wizard.response"
	TypeConversationOpen       = "conversation.open"
	TypeConversationList       = "conversation.list"
	TypeConversationRename     = "conversation.rename"
	TypeConversationSetDefault = "conversation.setDefault"
	TypeConversationArchive    = "conversation.archive"
	TypeConversationOpenSet    = "conversation.openSet"
	TypeConversationOpenSync   = "conversation.openSync"
	TypeRead                   = "read"
	TypePing                   = "ping"
	TypeToolResult             = "tool.result"
	TypeSettingPut             = "setting.put"
	TypeSettingsSnapshot       = "settings.snapshot"
	TypeConfigGet              = "config.get"
	TypeConfigPut              = "config.put"
	TypeConfigUnset            = "config.unset"
	TypeConfigSchema           = "config.schema"
	TypeReadSync               = "read.sync"
	// TypeDraftPut (app->server) mirrors a conversation's unsent composer text;
	// TypeDraftSync (server->app) fans it to the user's other devices.
	TypeDraftPut  = "draft.put"
	TypeDraftSync = "draft.sync"
	// TypePinPut (app->server) toggles ONE message's pin; TypePinSync
	// (server->app) carries the conversation's WHOLE resulting pinned set. The
	// asymmetry is deliberate: the app knows only the message it just toggled,
	// while a receiver that was offline needs the absolute set, not a delta it
	// missed the base for. One frame therefore serves both live fan-out and the
	// post-hello replay. MESSAGE pin only — the roster's CONVERSATION pin is a
	// separate scalar mirror (TypeConvPinPut/TypeConvPinSync below, #2313).
	TypePinPut  = "pin.put"
	TypePinSync = "pin.sync"
	// TypePinsList (app->server, payload-less) asks for every pinned message
	// across all of the user's app chats (#2670); TypePinsAll (server->app) is
	// the answer, sent to the asking socket only. The server answers from its
	// own stores, so the list covers chats this device never synced.
	TypePinsList = "pins.list"
	TypePinsAll  = "pins.all"
	// TypePinSummarize (app->server) asks for a short summary of one message,
	// to prefill the pin label dialog (#2956); TypePinSummary (server->app) is
	// the answer, sent to the asking socket only. Socket-level, not
	// conversation-reliability-scoped: a lost request just leaves the dialog
	// as it was without the feature.
	TypePinSummarize = "pin.summarize"
	TypePinSummary   = "pin.summary"
	// TypeSubagentSummarize (app->server) asks, while the app's Stop view is
	// open, for a summary of what each listed subagent is doing now (#2960);
	// TypeSubagentSummary (server->app) is one entry's answer, sent to the
	// asking socket only. Socket-level, like the pin summary pair.
	TypeSubagentSummarize = "subagent.summarize"
	TypeSubagentSummary   = "subagent.summary"
	// TypeMessageInfoGet (app->server) asks for the facts behind one message
	// for the app's "Message info" (#2992); TypeMessageInfo (server->app) is
	// the answer, sent to the asking socket only. Socket-level, like the pin
	// summary pair.
	TypeMessageInfoGet = "message.info.get"
	TypeMessageInfo    = "message.info"
	// TypeUsageAccountGet (app->server) asks which of its agent's logins a
	// conversation is on, for the app's Usage dialog; TypeUsageAccount
	// (server->app) is the answer, sent to the asking socket only.
	TypeUsageAccountGet = "usage.account.get"
	TypeUsageAccount    = "usage.account"
	// TypeSectionsGet (app->server) asks for a conversation's table of
	// contents, the sections the fast model found as the chat went (#2993);
	// TypeSections (server->app) is the answer, sent to the asking socket
	// only, and is also pushed to every socket, with no requestId, when a
	// run changes a chat's sections (#3010).
	TypeSectionsGet = "sections.get"
	TypeSections    = "sections"
	// TypeScrollPut (app->server) mirrors where the user left a conversation
	// (#2144); TypeScrollSync (server->app) fans it to the user's other devices
	// and is replayed after a hello, exactly like the draft pair.
	TypeScrollPut  = "scroll.put"
	TypeScrollSync = "scroll.sync"
	// TypeConvPinPut (app->server) mirrors the roster's CONVERSATION pin
	// (#2313) — the pin that sorts a chat to the top of the roster and exempts
	// it from auto-archive; TypeConvPinSync (server->app) fans it to the user's
	// other devices and is replayed after a hello, exactly like the scroll
	// pair. CONVERSATION pin, not the message pin above (TypePinPut/
	// TypePinSync): one boolean per conversation, not a set of messages.
	TypeConvPinPut  = "convpin.put"
	TypeConvPinSync = "convpin.sync"
	// TypeCheckboxPut (app->server) mirrors one document's WHOLE markdown
	// checkbox tick state (#1360) — which line indexes are checked.
	// TypeCheckboxSync (server->app) fans it to the user's other devices and
	// is replayed after a hello, exactly like the scroll pair. The document
	// is named by the attachment's blob id: a global id, not scoped to a
	// conversation, so the same document ticks the same on every device.
	TypeCheckboxPut  = "checkbox.put"
	TypeCheckboxSync = "checkbox.sync"
	// The connect snapshots (server->app, #3408): after a hello, each
	// per-conversation sync kind goes as ONE frame listing every conversation
	// it covers (the items are the kind's own sync frame bodies), not one frame
	// per conversation. Sent only to a client that advertised the
	// "syncSnapshots" feature; any other client keeps the per-conversation
	// replay. Live single-conversation changes still go as the .sync frames.
	TypeReadSnapshot    = "read.snapshot"
	TypeDraftSnapshot   = "draft.snapshot"
	TypeScrollSnapshot  = "scroll.snapshot"
	TypePinSnapshot     = "pin.snapshot"
	TypeConvPinSnapshot = "convpin.snapshot"
	// TypeViewingPut (app->server) reports the one conversation the device has
	// on screen right now, or none (#2202); TypeViewingSync (server->app) tells
	// each device which conversations its user's OTHER devices are viewing, so
	// it stays silent for them. The server also skips the offline wake push for
	// a conversation any device is viewing.
	TypeViewingPut  = "viewing.put"
	TypeViewingSync = "viewing.sync"
	// TypeVoiceModePut (app->server) reports the conversations this device has
	// in persistent voice mode (#3047): every agent message delivered to one of
	// them is spoken as a voiceMode clip, not only the reply to a voice turn.
	TypeVoiceModePut = "voicemode.put"
	// TypeDisplayPut (app->server) reports this device's choice of tool-call
	// and thinking content (#3478): off, preview or full for each. Sent only
	// to a server whose hello advertised the "deviceDisplay" feature.
	TypeDisplayPut = "display.put"
	// TypeTyping is the app->server "user is typing" signal (ClientTyping). It is
	// distinct from the server->app agent activity indicator, which is now the
	// unified Activity frame (TypeActivity) with an "typing" ActivityKind.
	TypeTyping = "typing"
	// TypeServerRestart (app->server) asks the server to restart itself (the same
	// path as the /restart command). Payload-less; gated on the configEdit
	// capability. See Hub.handleServerRestart.
	TypeServerRestart = "server.restart"
	// TypeDepthAck (app->server) is the feed's Ack on one leaf (#2588): "I have
	// nothing to add; report now". TypeDepthDismiss drops a leaf without a
	// report. Both are idempotent; the server answers with the next depth.feed.
	TypeDepthAck     = "depth.ack"
	TypeDepthDismiss = "depth.dismiss"
	// TypeAskgwResponse (app->server) answers one askgw prompt (#2707): the
	// tapped choice's Data, echoed verbatim. Socket-level (no conversation),
	// fire-and-forget; the server answers with the next askgw.prompts.
	TypeAskgwResponse = "askgw.response"
	// TypeLockScreenEvent (app->server) reports what a device did with a lock
	// screen (#3365): it showed it, or the user bypassed it there after the
	// device's owner check. Fire-and-forget; the server records it.
	TypeLockScreenEvent = "lockscreen.event"
)

// ActivityKind enumerates the server->app agent activity states carried by the
// unified Activity frame. The server resolves the concurrently-true inputs to a
// single kind by this precedence (highest first):
//
//	subagents > waiting > retrying > tool > thinking > warming > typing > idle
//
// The zero value is the empty string; treat it as ActivityKindIdle. Mirrors the
// Kotlin ActivityKind enum in the :protocol module.
type ActivityKind string

const (
	// ActivityKindIdle: no turn in flight and nothing session-scoped pending.
	ActivityKindIdle ActivityKind = "idle"
	// ActivityKindTyping: the model is streaming visible text.
	ActivityKindTyping ActivityKind = "typing"
	// ActivityKindThinking: the model is mid extended-thinking.
	ActivityKindThinking ActivityKind = "thinking"
	// ActivityKindWarming: turn started, no output token yet.
	ActivityKindWarming ActivityKind = "warming"
	// ActivityKindTool: a tool is running (detail carries the tool name; for a
	// shell call, what it runs instead, e.g. "List todos" — toolformat.ActivityLabel).
	ActivityKindTool ActivityKind = "tool"
	// ActivityKindSubagents: one or more CC subagents (Agent-tool spawns) are
	// running (detail carries their descriptions).
	ActivityKindSubagents ActivityKind = "subagents"
	// ActivityKindWaiting: this conversation dispatched a send_to_session and is
	// waiting on another foci agent's reply (detail carries the target agent id).
	ActivityKindWaiting ActivityKind = "waiting"
	// ActivityKindRetrying: Claude Code is waiting to retry a failed API call
	// of the main thread (an api_retry event, #2260). Detail is plain text built
	// once per retry, e.g. "API overloaded (529), retry 3, next try in 2m". It
	// clears when the turn produces output, a tool event, or ends. An app that
	// does not know the kind shows its default caption.
	ActivityKindRetrying ActivityKind = "retrying"
)

// WebSocket close codes (wire-protocol §7).
const (
	CloseNormal        = 1000
	CloseAuthRequired  = 4401
	CloseForbidden     = 4403
	CloseIdleTimeout   = 4408
	CloseReplaced      = 4409
	CloseRateLimited   = 4429
	CloseServerError   = 1011
	CloseServerRestart = 1012
)

// Envelope is the on-the-wire wrapper around every FAP frame (wire-protocol §1).
// Optional reliability fields are omitted when zero; the peer fills defaults.
type Envelope struct {
	T   string          `json:"t"`
	ID  string          `json:"id"`
	Seq int64           `json:"seq,omitempty"`
	Ack int64           `json:"ack,omitempty"`
	TS  string          `json:"ts,omitempty"`
	V   int             `json:"v,omitempty"`
	D   json.RawMessage `json:"d,omitempty"`
}

// --- Shared models (mirror Kotlin Models.kt) ---

// Caps is the server capability set advertised in `hello`.
type Caps struct {
	Versions []int    `json:"versions"`
	Push     []string `json:"push,omitempty"`
	Features []string `json:"features,omitempty"`
	Host     string   `json:"host,omitempty"` // public host the app reconnects to (§2.1/§6)
	// Speech lists the voices POST /app/speech can use (#2858): names only, never
	// a key. Absent on a server without that endpoint or with no usable voice.
	Speech []SpeechSource `json:"speech,omitempty"`
}

// SpeechSource names one server voice. Kind is "api" or "edge". MaxChars is the
// voice's maximum text length in characters; absent means no limit.
type SpeechSource struct {
	ID       string `json:"id"`
	Kind     string `json:"kind"`
	MaxChars int    `json:"maxChars,omitempty"`
}

// CommandInfo is one slash command advertised to the app for its command
// palette. It mirrors the subset of command.Command the app needs to render a
// "/" autocomplete entry and invoke it: Name (echoed back verbatim in a
// Command frame), the one-line Description, and an optional grouping Category.
//
// Only commands available to the recipient are sent (#898): in AgentInfo, those
// the agent as a whole can run; in a Commands frame, those this session can run
// in its current state. The server is authoritative for these strings; the app
// must render what it receives rather than hardcoding its own copies.
//
// Aliases (#3370) are the command's other names, which dispatch also accepts
// ("clear" for "reset"). The app treats a dot form of an alias (".clear") as a
// command, as it does the dot form of Name; it does not list an alias as its
// own palette entry. Omitted when the command has none; an older app ignores it.
type CommandInfo struct {
	Name        string   `json:"name"`
	Description string   `json:"description,omitempty"`
	Category    string   `json:"category,omitempty"`
	Aliases     []string `json:"aliases,omitempty"`
}

// AgentInfo is one agent the credential may talk to, with its roster.
type AgentInfo struct {
	ID            string             `json:"id"`
	Name          string             `json:"name"`
	Avatar        string             `json:"avatar,omitempty"`    // emoji fallback (e.g. "🥔")
	AvatarURL     string             `json:"avatarUrl,omitempty"` // path to fetch the avatar image (e.g. "/app/avatar/clutch"); empty if none
	AvatarVer     string             `json:"avatarVer,omitempty"` // image fingerprint (mtime+size); changes when the file changes, drives client cache invalidation
	Conversations []ConversationInfo `json:"conversations,omitempty"`
	Commands      []CommandInfo      `json:"commands,omitempty"` // the agent's slash-command palette (agent-level available); app renders these rather than hardcoding
	// PaletteID points to the agent's default palette (#3403): the palette most
	// of its conversations have, defined by a Palette frame. A conversation
	// with no PaletteID of its own uses it. A Palette frame defining it is sent
	// only to a client that advertised "paletteRefs"; an older app ignores it.
	PaletteID string `json:"paletteId,omitempty"`
	// Usage is the agent's plan allowance as last read (#3151), for the app's
	// new-conversation picker. Nil when the agent's backend has no usage
	// source (opencode, API agents) or no reading is held yet. Agents on one
	// account (one Claude Code login) carry the same figures.
	Usage *AgentUsage `json:"usage,omitempty"`
}

// AgentUsage is an agent's plan allowance: one entry per time window of its
// account that has a figure for the current period (#3151). For an agent on
// two or more logins (#3186), Windows is the login a new conversation would
// start on now (the pick), and Accounts lists every login (#3253); an app
// that does not read Accounts shows the pick alone.
type AgentUsage struct {
	Windows  []UsageWindow  `json:"windows"`
	Accounts []AccountUsage `json:"accounts,omitempty"`
	// OverPace is true while the agent uses its 7d allowance too fast (#3267:
	// account.Pool.OverPace, the mean pace of its logins). The app shows its
	// accent colours red while the open chat's agent has it. Omitted when the
	// agent is not over pace, when no pace is known, and by an older server.
	OverPace bool `json:"overPace,omitempty"`
	// Resets are the account's banked usage resets that can be used now, for
	// a backend that can use one (codex, #3519); the app redeems one with the
	// command "usage_reset use <id>". Omitted when the account holds none.
	Resets *UsageResets `json:"resets,omitempty"`
	// ManageURL is the provider's page where the user manages the plan's
	// usage and its resets (Claude, #3519). Omitted when there is none.
	ManageURL string `json:"manageUrl,omitempty"`
}

// UsageResets are the banked usage resets an account holds (#3519). Available
// can be more than len(Items): the backend may name only some, or none.
// Items come soonest expiry first.
type UsageResets struct {
	Available int          `json:"available"`
	Items     []UsageReset `json:"items,omitempty"`
}

// UsageReset is one banked reset. ExpiresMs is unix ms, 0 = not known.
type UsageReset struct {
	ID        string `json:"id"`
	ExpiresMs int64  `json:"expiresMs,omitempty"`
}

// AccountUsage is one login's allowance, for an agent on two or more logins
// (#3253). Accounts come in the agent's configured order. Name names the
// login for a person (its email once known; "" when it has none). Picked is
// true on the login a new conversation would start on now. Windows is as in
// AgentUsage, and empty when the login has no current figure. ID identifies
// the login: UsageAccount.AccountID names one by it.
type AccountUsage struct {
	ID      string        `json:"id,omitempty"`
	Name    string        `json:"name,omitempty"`
	Picked  bool          `json:"picked,omitempty"`
	Windows []UsageWindow `json:"windows"`
}

// UsageWindow is one allowance window. Label is short, for display ("5h",
// "7d", "7d opus", "premium 5h"); LengthMs is the window's length; UsedPct is
// the percent of it used (0-100, rounded); ResetsMs is when it resets (unix
// ms, 0 = unknown); AsOfMs is when the figure was received (unix ms).
// LimitReached is true when the backend said the limit is reached.
type UsageWindow struct {
	Label        string `json:"label"`
	LengthMs     int64  `json:"lengthMs,omitempty"`
	UsedPct      int    `json:"usedPct"`
	ResetsMs     int64  `json:"resetsMs,omitempty"`
	AsOfMs       int64  `json:"asOfMs,omitempty"`
	LimitReached bool   `json:"limitReached,omitempty"`
}

// UsageNotice is a usage warning's account windows when it was raised
// (#3249). Windows are as in AgentUsage, shortest first; a window whose limit
// is reached but which has no percent figure has UsedPct 100. Warned is the
// Label of the window the warning is about ("" when not known); the app shows
// that window's reset.
type UsageNotice struct {
	Windows []UsageWindow `json:"windows"`
	Warned  string        `json:"warned,omitempty"`
}

// ConversationInfo is a conversation (<-> a foci session key) within an agent.
type ConversationInfo struct {
	ID         string `json:"id"`
	SessionKey string `json:"sessionKey"`
	Title      string `json:"title,omitempty"`
	LastSeq    int64  `json:"lastSeq,omitempty"`
	Unread     int    `json:"unread,omitempty"`
	// IsDefault marks this conversation as the agent's default chat for the app
	// platform (used by keepalive/cron routing; rendered as the golden pin in the
	// app). Server-authoritative; set via ConversationSetDefault.
	IsDefault bool `json:"isDefault,omitempty"`
	// Archived marks this conversation as hidden from the roster. Reversible —
	// the server retains replay frames, the binding, and the session, so unarchive
	// restores full history. Server-authoritative; set via ConversationArchive.
	// Surfaced here so the roster reconcile is the app's source of truth and a
	// freshly-paired device learns the archived state without a local column to
	// seed from.
	Archived bool `json:"archived,omitempty"`
	// PaletteID points to this conversation's command palette (#3403), set
	// only when it differs from its agent's default (AgentInfo.PaletteID).
	PaletteID string `json:"paletteId,omitempty"`
	// Activity is the roster snapshot of this conversation's resolved agent
	// activity kind (one of the ActivityKind values, as a string). It is the
	// snapshot half of the unified Activity frame, which carries live changes.
	// "idle" (or empty) means nothing is in flight.
	Activity string `json:"activity,omitempty"`
	// ActivityDetail carries the kind-specific detail for Activity: the tool name
	// (kind=tool), the running-subagent descriptions (kind=subagents), the target
	// agent id (kind=waiting), the retry text (kind=retrying), else empty.
	ActivityDetail string `json:"activityDetail,omitempty"`
	// ActivityAgentKind, ActivityAgentDetail, ActivityAgentCommand,
	// ActivityAgentShell, ActivityAgentStartedMs and Subagents are the snapshot
	// halves of the Activity frame's AgentKind, AgentDetail, AgentCommand,
	// AgentShell, AgentStartedMs and Subagents
	// (#2138, #2140).
	ActivityAgentKind      string            `json:"activityAgentKind,omitempty"`
	ActivityAgentDetail    string            `json:"activityAgentDetail,omitempty"`
	ActivityAgentCommand   string            `json:"activityAgentCommand,omitempty"`
	ActivityAgentShell     bool              `json:"activityAgentShell,omitempty"`
	ActivityAgentStartedMs int64             `json:"activityAgentStartedMs,omitempty"`
	Subagents              []RunningSubagent `json:"subagents,omitempty"`
	// UsageResetMs and UsageWaitIDs are the snapshot halves of the Activity
	// frame's fields of the same names (#3146).
	UsageResetMs int64    `json:"usageResetMs,omitempty"`
	UsageWaitIDs []string `json:"usageWaitIds,omitempty"`
	// LastActivityTs and LastPreview seed the roster row (last-active time + last
	// message preview) so a freshly-paired device renders them without opening each
	// chat to backfill. LastActivityTs is unix ms of the last visible frame.
	LastActivityTs int64  `json:"lastActivityTs,omitempty"`
	LastPreview    string `json:"lastPreview,omitempty"`
	// CacheExpiryMs is the roster snapshot of the CacheExpiry frame — the unix ms
	// after which the prompt cache is cold. 0 = no cache to lose (never warmed,
	// or reset), which the client renders WARM; a session known to have had a
	// cache whose touch is lost reports a positive PAST value (COLD), never 0
	// (#2061). Reseeds a reconnecting client.
	CacheExpiryMs int64 `json:"cacheExpiryMs,omitempty"`
	// Reminders is the roster snapshot of the Reminders frame: the pending
	// wake reminders set from this conversation's session (#2600). Reseeds a
	// reconnecting client; absent = none.
	Reminders []PendingReminder `json:"reminders,omitempty"`
	// DepthRootID is set on a depth-mode leaf's own conversation (#2611): the
	// conversation of the tree's root. Such a conversation is not listed in the
	// roster; the root's depth view shows it. Empty on every ordinary chat.
	DepthRootID string `json:"depthRootId,omitempty"`
	// WaitingOnOther is the roster snapshot of the WaitingOnOther frame
	// (#3112): true while the agent waits on something other than the user
	// (a turn, subagent, spawn, awaited agent, young background command or
	// async result, a wake due soon, a usage-held message, or a working depth
	// leaf), false while it waits for the user. Always sent, never omitted,
	// so a client can tell a false value from a server that predates it.
	WaitingOnOther bool `json:"waitingOnOther"`
	// Meta is the roster snapshot of the Meta frame (#1064): the last meta the
	// conversation was sent, its keys without conversationId. Omitted when it
	// never had one. Meta frames are transient (never replayed), so this is how
	// a device that missed one learns it.
	Meta *ConversationMeta `json:"meta,omitempty"`
	// PromptSuggestion is the roster snapshot of the PromptSuggestion frame
	// (#1064), always present: "" means no suggestion. A missing key tells the
	// app it talks to an older server, which still replays the frame.
	PromptSuggestion string `json:"promptSuggestion"`
}

// ConversationMeta is a Meta frame's payload without its conversationId: the
// value ConversationInfo.Meta carries (#1064).
type ConversationMeta struct {
	Model                 string   `json:"model,omitempty"`
	PrevCostUsd           *float64 `json:"prevCostUsd,omitempty"`
	Tokens                *Tokens  `json:"tokens,omitempty"`
	Gap                   string   `json:"gap,omitempty"`
	CompactionLimitTokens int64    `json:"compactionLimitTokens,omitempty"`
}

// Tokens is the token accounting carried by `meta`.
type Tokens struct {
	In  int64 `json:"in"`
	Out int64 `json:"out"`
	CR  int64 `json:"cR"`
	CW  int64 `json:"cW"`
}

// ClientInfo is the client identity sent in the client `hello`.
type ClientInfo struct {
	App      string `json:"app"`
	OS       string `json:"os"`
	Version  string `json:"version"`
	DeviceID string `json:"deviceId"`
}

// ResumePoint is a per-conversation resume high-water sent in client `hello`.
//
// This is the one wire field multiplied by the conversation count, so its size IS
// the protocol's handshake budget: at ~65 bytes an entry, a 163-conversation device
// sent an ~11KB hello, which a 1492-MTU path with broken PMTUD silently black-holed
// (#1728/#1737). The app therefore sends a BOUNDED selection — open tabs plus the
// most recent — and reconciles the rest over `GET /app/history` and
// `GET /app/replay`. Do not add a field here without spending it against that
// budget; the server-side consequences of a SHORT resume list are handled in
// Hub.resumeConversations, not by asking the client for more.
//
// It carried an `open` flag until #1737, seeding a per-connection server open-set
// that turned out to be written and never read (#1742) — the persisted open-set,
// kept in sync by `conversation.openSet`, is the one keepalive warms from. An older
// client still sending `open` is harmless: encoding/json ignores unknown fields.
type ResumePoint struct {
	ConversationID string `json:"conversationId"`
	Ack            int64  `json:"ack"`
}

// AttachmentRef references an already-uploaded blob on an outbound message.
type AttachmentRef struct {
	BlobID string `json:"blobId"`
	Kind   string `json:"kind"`
	MIME   string `json:"mime"`
	Name   string `json:"name,omitempty"`
}

// Media kinds: internal labels for blob storage and for selecting the Telegram
// send-method (sendPhoto/sendDocument/sendVoice/…). These are NOT part of the app
// wire protocol — the Media frame carries only `mime`, and app clients derive
// presentation from that. Kind is a delivery-sink concern, not a content type.
const (
	MediaPhoto     = "photo"
	MediaDocument  = "document"
	MediaVoice     = "voice"
	MediaAudio     = "audio"
	MediaVideo     = "video"
	MediaAnimation = "animation"
)

// Choice is one button on an interactive prompt (permission / ask / plan
// approval). Maps 1:1 onto platform.ButtonChoice. Data is opaque to the app —
// it echoes it back verbatim in InteractiveResponse.data; foci routes on it.
type Choice struct {
	Label string `json:"label"`
	Data  string `json:"data"`
	Row   int    `json:"row,omitempty"`
	// Description is an optional sub-label for an ask option (mirrors
	// AskUserQuestion's per-option description). Batched-app prompts only; the
	// app renders it under the choice. Empty for permission/plan-approval buttons.
	Description string `json:"description,omitempty"`
}

// Question is one question within a BATCHED interactive prompt (app only). When
// Interactive.Questions is non-empty the app renders every question as a single
// form and returns one answer per question, positionally, in
// InteractiveResponse.Answers. Text is the RAW question (the app renders its own
// layout — header, counter, option buttons — rather than receiving pre-rendered
// markdown). Header is an optional bold title. Choices carry "qa:<index>" data
// (positional answers, so no per-prompt routing token) and NO Cancel button (the
// app's full-screen form has its own Cancel). Empty Choices ⇒ typed-answer-only.
// Quiz, when set, marks a QUIZ question (#1316) whose answer the app hides until
// the user reveals it — the frame carries everything (question, options, answer,
// explanation) in one go and the reveal is purely client-side.
// MultiSelect (#2308) asks the app to render the choices as CHECKBOXES (plus
// optional typed text) instead of single-pick buttons; the answer slot then
// carries "qa:m:<i>,<j>,...[;<typed text>]" — 0-based choice indexes, and
// everything after the first ";" verbatim. An app that ignores the key sends an
// ordinary single answer, which the server accepts and flags as a single-pick
// fallback. omitempty: a single-select question's frame is byte-identical to
// before.
type Question struct {
	Text        string   `json:"text"`
	Header      string   `json:"header,omitempty"`
	Choices     []Choice `json:"choices,omitempty"`
	Quiz        *Quiz    `json:"quiz,omitempty"`
	MultiSelect bool     `json:"multiSelect,omitempty"`
}

// Quiz is the quiz data of one batched question (#1316): what the app hides
// until the user reveals it. Field-for-field mirror of question.Quiz (fap is
// stdlib-only by design — see the package doc), mapped like Choices already
// is. Wire contract for the client:
//   - "correct" — 0-based indexes into Question.Choices (the array the agent
//     authored; NOT the 1-based numbers the UI displays);
//   - "answer" — the model answer, present only when Choices is empty
//     (free-recall question);
//   - "explanation" — optional, shown on reveal.
//
// Every key is omitempty, so a non-quiz question's frame is byte-identical to
// pre-#1316, and a decoder that ignores unknown keys — the protocol's standing
// rule; additive optional fields are how frames version (Choice.Description,
// SubagentStart.RunIndex #1355) — keeps working. Quiz data reaches ONLY this
// frame: chat transports and the plain-text fallback never include it in a
// prompt (they reveal in a separate post-answer message instead).
type Quiz struct {
	Correct     []int  `json:"correct,omitempty"`     // 0-based indexes into Question.Choices
	ModelAnswer string `json:"answer,omitempty"`      // only when Choices is empty (free recall)
	Explanation string `json:"explanation,omitempty"` // shown on reveal
}

// --- Server -> App frame payloads (mirror Kotlin Frames.kt) ---

// ServerFrame is implemented by every server->app payload. Type returns the
// envelope `t` value used when encoding.
type ServerFrame interface {
	Type() string
}

// HelloServer is the server greeting: capabilities + the agent roster.
type HelloServer struct {
	Version int         `json:"version"`
	Caps    Caps        `json:"caps"`
	Agents  []AgentInfo `json:"agents,omitempty"`
}

func (HelloServer) Type() string { return TypeHello }

// TurnStart opens a streaming agent turn.
type TurnStart struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
}

func (TurnStart) Type() string { return TypeTurnStart }

// TextDelta is one incremental chunk of streamed agent text.
type TextDelta struct {
	ConversationID string `json:"conversationId"`
	TurnID         string `json:"turnId"`
	Text           string `json:"text"`
}

func (TextDelta) Type() string { return TypeTextDelta }

// TextEnd finalizes a streamed turn, naming the resulting message.
type TextEnd struct {
	ConversationID string  `json:"conversationId"`
	TurnID         string  `json:"turnId"`
	MessageID      string  `json:"messageId"`
	FinalText      *string `json:"finalText,omitempty"`
	// VoiceUnavailable is set when this bubble should have carried a
	// voice-mode clip (a trigger=="voice" turn with TTS configured, #1439) but
	// synthesis failed, so the reply went out text-only (#1809). It is a short,
	// user-facing reason ("rate limited for another 4h45m36s", "TTS provider
	// error") — never a raw provider body. The client renders it as a muted
	// "audio unavailable" marker on the bubble. Omitted on every other frame.
	VoiceUnavailable string `json:"voiceUnavailable,omitempty"`
	// RunnableWords: see ServerMessage.RunnableWords (#3209), for FinalText.
	RunnableWords []string `json:"runnableWords,omitempty"`
}

func (TextEnd) Type() string { return TypeTextEnd }

// ServerMessage is a complete (non-streamed) message row.
type ServerMessage struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Role           string `json:"role"`
	Text           string `json:"text"`
	// VoiceUnavailable: see TextEnd.VoiceUnavailable (#1809) — the same marker
	// for an agent reply that did not stream.
	VoiceUnavailable string `json:"voiceUnavailable,omitempty"`
	// Attachments are the blob refs a user-role echo's message carried, in the
	// order the sender attached them (#2161), so the user's OTHER devices can
	// show each file as a placeholder and fetch it on demand from
	// GET /app/blob/<id>. Only set on Role "user"; omitted when empty, so an
	// older client never sees it.
	Attachments []AttachmentRef `json:"attachments,omitempty"`
	// Urgent marks a system-role message (Role "system") the user must see
	// whatever their settings: it marks the chat unread, moves it up the
	// list and pushes (#3180). Every other system message is ambient: it
	// lands in the transcript, but does none of those unless the user turned
	// on "Notify for system messages". Only the sign-in link sets it (Dick,
	// 2026-11-19). Meaningless on other roles. Omitted when false, so an app
	// that predates it treats the message as before.
	Urgent bool `json:"urgent,omitempty"`
	// RunnableWords are the first command words of Text's code blocks that
	// could start a "!" command for the conversation's agent when the server
	// sent the message (#3209). The app draws a code block's run button when
	// the block's own first word (it reads it the same way) is in the list:
	// the server decides, the app no longer asks. Omitted when empty: no
	// block gets a button (an older server, a message with no code block, a
	// role or agent with no "!" support).
	RunnableWords []string `json:"runnableWords,omitempty"`
	// CallID marks a line of a live voice call's transcript (#3465,
	// docs/LIVE-CALL.md): Role "user" is the caller's words, "assistant" the
	// voice agent's, and the id is the call's (the call socket's ready
	// message carries the same one), so the app can show the lines as one
	// call. Omitted on every other message; an app that predates it shows
	// the lines as plain messages.
	CallID string `json:"callId,omitempty"`
}

func (ServerMessage) Type() string { return TypeMessage }

// ExternalPrompt surfaces a prompt the agent received as its own client-side
// entry — a user-side "chit" the app renders on the user edge, click-to-reveal
// the raw Text. Without it the app sees only the agent's response, never what
// drove the turn. Two senders reuse the frame: an external HTTP /send prompt
// (foci send CLI / raw API; Text is the verbatim prompt, no wrapper) and an
// agent-to-agent message (send_to_session, #1286). The latter names its sender
// through FromAgent/FromSession, and a message from one of the receiving
// session's own named children also sets FromChild (#2836); a foci send prompt sets none, so its wire bytes are
// unchanged.
type ExternalPrompt struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Text           string `json:"text"`
	// FromAgent is the SENDING agent's id — empty for a foci send prompt.
	FromAgent string `json:"fromAgent,omitempty"`
	// FromSession is the SENDING session's key — empty for a foci send prompt.
	FromSession string `json:"fromSession,omitempty"`
	// FromChild is the sender's name when it is a child of the receiving
	// session (a spawn's name, a depth leaf's title, #2836): the app then
	// labels the chit "from <FromChild>" instead of the agent and session.
	// Empty otherwise.
	FromChild string `json:"fromChild,omitempty"`
}

func (ExternalPrompt) Type() string { return TypeExternalPrompt }

// Notification is a system-styled notice (Direct bypasses turn buffering).
type Notification struct {
	ConversationID string `json:"conversationId"`
	// MessageID is the notification's stable application-level id. Re-sending a
	// notification with the same MessageID replaces it in place on the client
	// (the compaction ⏳→✅ edit), so it occupies one row, not two.
	MessageID string `json:"messageId,omitempty"`
	Text      string `json:"text"`
	Level     string `json:"level,omitempty"`
	// DetailBlobID, when set, references a blob (GET /app/blob/<id>) holding a
	// larger supplementary payload for this notification (e.g. a compaction
	// summary) — the client renders the notification as a tappable chit that
	// fetches and shows the blob on tap.
	DetailBlobID string `json:"detailBlobId,omitempty"`
	// SkillURL, when set, marks a "Loaded skill" chip the app can open (#2392):
	// the relative URL ("/app/skill/<agentId>?path=<url-escaped absolute
	// path>") of the skill markdown file the agent read. A GET with the device
	// token (same auth as /app/blob) returns the file AS IT IS ON DISK AT
	// REQUEST TIME — the whole file, frontmatter included, as
	// text/markdown; charset=utf-8 — not a snapshot from when the chip was
	// sent. Answers: 200 the file; 404 the path is refused (not a .md file
	// under one of that agent's skill roots — the same answer whether or not
	// the file exists); 410 the file is gone; 500 server error; and the
	// shared device-auth answers (401 no token, 403 bad token, 429 locked out).
	// Additive and optional: an app that predates it ignores the key and shows
	// the chip's Text as before; a chip with no SkillURL (older server, or a
	// SKILL.md read outside every skill root) has nothing to open.
	SkillURL string `json:"skillUrl,omitempty"`
	// Shell, when set, marks this notification as a "!cmd" shell chit (#2812). The
	// row keeps MessageID (the user's message id, so the chit takes that message's
	// place) from the running frame to the final one. Additive and optional: an
	// app that predates it ignores the key and shows Text, which holds the command
	// and its readable result.
	Shell *ShellCommand `json:"shell,omitempty"`
	// Urgent marks a notification the user must see whatever their settings:
	// it marks the chat unread, moves it up the list and pushes (#3180). Every
	// other notification is ambient: it lands in the transcript but does none
	// of those unless the user turned on "Notify for system messages" (the
	// synced app setting notify_for_system_messages). Only the sign-in expiry
	// notice sets it (Dick, 2026-11-19). Omitted when false, so an app that
	// predates it treats the notification as before.
	Urgent bool `json:"urgent,omitempty"`
	// Usage, when set, marks a usage or rate-limit warning (#3249): the app
	// shows it as a one-line pill (the agent's avatar, a mini ring per window,
	// the warned window's reset) instead of Text. Text stays the whole notice,
	// for an app that predates it, a copy, and the preview.
	Usage *UsageNotice `json:"usage,omitempty"`
	// Ambient marks a notification that is a trace in the transcript, not news,
	// even with "Notify for system messages" on (a shell chit, a "Loaded skill"
	// line): it is stored, replayed and rendered like any other, but the server
	// does not treat it as user-facing activity (no offline push, no
	// conversation-list preview). Server-side only (never on the wire): it is
	// read by pushPreview at send time, and the stored visible flag carries it
	// after.
	Ambient bool `json:"-"`
}

func (Notification) Type() string { return TypeNotification }

// Activity is the unified agent-activity indicator: the server resolves the
// per-turn state (warming/thinking/tool/typing, and retrying while Claude Code
// waits to retry an API call) and the two session-scoped states (subagents
// running, waiting on another agent) to a single Kind by the ActivityKind
// precedence, and emits one Activity frame on every resolved change. Detail
// carries the kind-specific payload: the tool name (kind=tool), the
// running-subagent descriptions (kind=subagents), the target agent id
// (kind=waiting), the retry text (kind=retrying), else empty. This REPLACES the former Typing/Thinking/Warming/
// Tool frames. App-only.
//
// Kind/Detail flatten everything to one line, so while subagents run the
// agent's own activity is hidden. The optional fields keep the two apart
// (#2138): AgentKind/AgentDetail are the agent's OWN resolved activity
// (waiting > retrying > tool > thinking > warming > typing, never "subagents"; empty =
// idle), AgentCommand is the running tool call's full command, AgentShell says
// that call is a shell command /stop commands can stop on its own (#2140),
// AgentStartedMs is when that own activity began, unix ms (the tool call, or the
// phase, the retry state or the wait; 0 = unknown, #2913), and
// Subagents lists every running subagent and background command. A client that
// ignores them still gets the flattened Kind/Detail.
type Activity struct {
	ConversationID string            `json:"conversationId"`
	Kind           string            `json:"kind"`
	Detail         string            `json:"detail,omitempty"`
	AgentKind      string            `json:"agentKind,omitempty"`
	AgentDetail    string            `json:"agentDetail,omitempty"`
	AgentCommand   string            `json:"agentCommand,omitempty"`
	AgentShell     bool              `json:"agentShell,omitempty"`
	AgentStartedMs int64             `json:"agentStartedMs,omitempty"`
	Subagents      []RunningSubagent `json:"subagents,omitempty"`
	// UsageResetMs is set while the agent's turn or one of its spawns waits
	// for the account's usage reset (a rate-limit retry, HTTP 429): when the
	// next try is due, unix ms (the latest of them) (#3146). Such a wait is not
	// activity (Dick, 2026-11-16: "show no activity when waiting for a usage
	// reset"): it does not set Kind, and a waiting spawn is left out of
	// Subagents. The app shows "waiting for usage reset ~HH:MM" in the chat's
	// activity place instead. UsageWaitIDs are the waiting spawns' ids.
	//
	// Work the usage hold holds counts the same way (#3256): a spawn the
	// hold paused is in UsageWaitIDs, not Subagents, and the hold's lift
	// time (when known) and that of input the hold holds on the session
	// count toward UsageResetMs. A paused spawn with no known lift time is in
	// UsageWaitIDs with no UsageResetMs. The roster shows a held icon for a
	// conversation with no activity and a wait.
	UsageResetMs int64    `json:"usageResetMs,omitempty"`
	UsageWaitIDs []string `json:"usageWaitIds,omitempty"`
}

// RunningSubagent is one running subagent (or background command) in an
// Activity frame or roster snapshot (#2138).
type RunningSubagent struct {
	// ID is the subagent's group key (its Agent tool_use id): the app's
	// subagent chit is "subagent:<ID>", which is how a tap opens its view.
	ID string `json:"id"`
	// Description is the entry's label: an Agent-tool subagent's own
	// description, or, for a foci spawn (SubagentType "spawn"), the spawn's
	// name (#2721; "(unnamed spawn)" for one started before names).
	Description string `json:"description,omitempty"`
	// Kind is "agent" (an Agent-tool subagent) or "command" (a background
	// shell command, which has no subagent view).
	Kind string `json:"kind,omitempty"`
	// Model is the model the subagent runs on: the requested alias until its
	// transcript names the real model id. Empty = unknown (inherits).
	Model        string `json:"model,omitempty"`
	SubagentType string `json:"subagentType,omitempty"`
	// Command is a background command's full command line (kind=command).
	Command   string `json:"command,omitempty"`
	StartedMs int64  `json:"startedMs,omitempty"`
	// RetryUntilMs, set only on a foci spawn's entry, is when its backend's
	// next try of a failed API call is due (unix ms): the spawn is waiting,
	// not thinking (#3146). RetryStatus is that call's HTTP status (0 =
	// none). Both are 0 when not waiting. A spawn waiting on a 429 (the usage
	// reset) is never listed: it is in Activity.UsageWaitIDs instead.
	RetryUntilMs int64 `json:"retryUntilMs,omitempty"`
	RetryStatus  int   `json:"retryStatus,omitempty"`
	// Queued, set only on a foci spawn's entry, says its run has not
	// started: it waits for a free spawn slot ([tools]
	// max_concurrent_spawns). The app shows it as queued, not running
	// (#3250). False once the run starts.
	Queued bool `json:"queued,omitempty"`
}

func (Activity) Type() string { return TypeActivity }

// CacheExpiry carries the wall-clock time (unix ms) at which this conversation's
// Anthropic prompt cache goes cold if untouched — the session's last cache-touch
// plus the model's cache TTL. Ephemeral and server-authoritative: emitted once
// per completed turn (a turn refreshes the cache), the client derives warm/cold
// by comparing ExpiryMs to now, so it needs no knowledge of the TTL. App-only.
type CacheExpiry struct {
	ConversationID string `json:"conversationId"`
	ExpiryMs       int64  `json:"expiryMs"`
}

func (CacheExpiry) Type() string { return TypeCacheExpiry }

// PromptSuggestion is the agent backend's prediction of the user's next prompt
// (#2916). The app offers Text as one tap to send. It stays valid until the
// conversation's next visible reply or the user's next input, so a replay in order
// is correct. An empty Text takes the suggestion down: the server sends that when
// the user's input reaches the backend (#2924). A silent background turn sends
// nothing that clears it.
type PromptSuggestion struct {
	ConversationID string `json:"conversationId"`
	Text           string `json:"text"`
}

func (PromptSuggestion) Type() string { return TypePromptSuggestion }

// PendingReminder is one pending wake reminder (foci_remind wake=true) set
// from a conversation's session (#2600). Passive reminders are never sent:
// they belong to the agent, not to a chat (Dick, 2026-10-28).
type PendingReminder struct {
	ID      int64  `json:"id"`
	Text    string `json:"text"`
	DueAtMs int64  `json:"dueAtMs"`
	// State is "pending" until the timer fires, then "held" while background
	// work delays the wake or "fired" while it waits to run.
	State string `json:"state"`
}

// Reminders carries the WHOLE list of a conversation's pending wake reminders
// (#2600), ordered by due time; re-sent whenever it changes (one set, fired,
// cancelled or run). An empty list means none. App-only.
type Reminders struct {
	ConversationID string            `json:"conversationId"`
	Reminders      []PendingReminder `json:"reminders"`
}

func (Reminders) Type() string { return TypeReminders }

// WaitingOnOther carries one conversation's waiting-on-something-else value
// (#3112), sent whenever it changes, including a change that comes only from
// time passing (a background command or async result ageing past the stay-busy
// threshold, a wake coming within it). false means the agent is waiting for
// the user. The Activity frame is unaffected: this is the stay-busy rule, not
// what the app shows. App-only.
type WaitingOnOther struct {
	ConversationID string `json:"conversationId"`
	WaitingOnOther bool   `json:"waitingOnOther"`
}

func (WaitingOnOther) Type() string { return TypeWaitingOnOther }

// AskgwPrompt is one pending ask-gateway question (#2707). PromptID is the
// server's routing key, echoed in AskgwResponse. Header is a short title
// (e.g. "Sudo"), Text the markdown body, Choices the buttons; each choice's
// Data is opaque to the app and echoed verbatim.
type AskgwPrompt struct {
	PromptID string `json:"promptId"`
	Header   string `json:"header,omitempty"`
	Text     string `json:"text"`
	// Host is the host the ask came from (#2800): foci takes it from the
	// connection (this host's name for the Unix socket; the peer's reverse-DNS
	// name, else its bare IP, for HTTP), never from the request body. The
	// dialog shows it. Absent when unknown.
	Host string `json:"host,omitempty"`
	// Source is the App that sent the askgw ask, as its frame names itself
	// (askgw AskFrame.Source, e.g. "aisudo"). The desktop app asks for Touch
	// ID before a granting choice on an "aisudo" prompt (#3156, Q100).
	// Self-declared, not authenticated. Absent when the App sent none, and on
	// app-only prompts (secrets, #3090). An older client ignores it.
	Source string `json:"source,omitempty"`
	// Warning, when set, is shown in large red type above Text, so the user
	// sees at a glance what kind of operation this is (#3092: every secrets
	// dialog). An older client ignores it. Absent on askgw prompts.
	Warning string `json:"warning,omitempty"`
	// NoWait drops the app's 3 s wait before the dialog takes a choice
	// (#3156). Dick 2026-12-28: keep the wait "only for agent deletion/rename,
	// and sudo". Absent means wait, so an older server's prompts and any
	// prompt that does not ask keep it; an older client always waits.
	NoWait  bool     `json:"noWait,omitempty"`
	Choices []Choice `json:"choices"`
	// ValueInput, when set, asks the user to type a value after one choice
	// (#3090: an agent-requested secret). Only clients whose hello advertised
	// "askgwValueInput" are sent such a prompt. Absent on every other prompt.
	ValueInput *ValueInput `json:"valueInput,omitempty"`
	// Picture, when set, is shown under Text (#3572: the shop's page with the
	// total). Only clients whose hello advertised "askgwPicture" are sent such
	// a prompt: without the picture the user would approve something unseen.
	Picture *AskgwPicture `json:"picture,omitempty"`
	// Statement, when set, is what the user decides on (#3583): a JSON text by
	// the process that guards something, for the device to show and to sign. The
	// dialog is built from it alone, not from Header, Text and Choices, because
	// an agent could have changed those. Only clients whose hello advertised
	// "signedApproval" are sent such a prompt. AskgwResponse.Signed answers it.
	Statement string `json:"statement,omitempty"`
	// Registered goes with the dialog that ends a device's registration (#3583).
	Registered *AskgwRegistered `json:"registered,omitempty"`
}

// AskgwRegistered proves to the device that answered the statement StatementID
// that the other end knows the password too. The device says "registered" only
// if Confirm (base64) is right.
type AskgwRegistered struct {
	StatementID string `json:"statementId"`
	Confirm     string `json:"confirm"`
}

// AskgwPicture is a prompt's picture: a blob (GET /app/blob/<id>), which is
// gone once the prompt is answered or closed. Width and Height are its pixels.
type AskgwPicture struct {
	BlobID string `json:"blobId"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

// ValueInput is an AskgwPrompt's typed-value step (#3090). Tapping the choice
// whose Data is Choice does not answer at once: the dialog shows a masked
// text field labelled Label, with a submit button and a cancel button. Submit
// answers with Data = Choice and the typed text in AskgwResponse.Value; cancel
// answers with Data = CancelData and no value. The client must not store,
// log or echo the typed text anywhere but that one frame.
type ValueInput struct {
	Choice     string `json:"choice"`
	Label      string `json:"label"`
	CancelData string `json:"cancelData"`
}

// AskgwPrompts carries the WHOLE list of pending askgw prompts, oldest first
// (#2707). Never conversation-scoped: the questions come from outside every
// agent. An empty list means none pending — a device showing a dialog for a
// prompt no longer listed closes it (answered elsewhere, cancelled, timed out).
type AskgwPrompts struct {
	Prompts []AskgwPrompt `json:"prompts"`
}

func (AskgwPrompts) Type() string { return TypeAskgwPrompts }

// LockScreenInfo is one active lock screen (#3365). ID names it in the app's
// LockScreenEvent. StartedAt and Until are Unix milliseconds on the server's
// clock; the app hides the screen once its own clock passes Until, and the
// server sends a LockScreen with no Lock when it ends.
type LockScreenInfo struct {
	ID        string `json:"id"`
	Message   string `json:"message"`
	StartedAt int64  `json:"startedAt"`
	Until     int64  `json:"until"`
}

// LockScreen carries the active lock screen, or none (Lock nil, #3365). Sent
// only to sockets whose hello advertised "lockScreen".
type LockScreen struct {
	Lock *LockScreenInfo `json:"lock"`
}

func (LockScreen) Type() string { return TypeLockScreen }

// Media references an out-of-band blob the app fetches via GET /app/blob/<id>.
// The bytes never travel over the WebSocket — only this reference does.
type Media struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	BlobID         string `json:"blobId"`
	MIME           string `json:"mime"`
	Name           string `json:"name,omitempty"`
	Caption        string `json:"caption,omitempty"`
	Size           int64  `json:"size,omitempty"`
	W              *int   `json:"w,omitempty"`
	H              *int   `json:"h,omitempty"`
	DurationMs     *int64 `json:"durationMs,omitempty"`
	// VoiceMode marks this attachment as the server-synthesized TTS reading of
	// the SAME turn's reply text (#1439) — sent for a trigger=="voice" turn
	// (the user spoke rather than typed) when a TTS provider is configured. It
	// has its own MessageID and arrives immediately after the text frame it
	// reads aloud (fap.Message or fap.TextEnd), whose messageId it carries in
	// TextMessageID. Contract for
	// the client (P3, #1440): VoiceMode==true identifies audio the client should
	// auto-play (voice-in → voice-out), as opposed to any other voice/audio
	// attachment (e.g. an explicit send_to_chat send_as="voice" note, or a
	// user-sent voice message) which is NOT tagged and plays only on tap.
	// Omitted (false) for every other Media frame.
	VoiceMode bool `json:"voiceMode,omitempty"`
	// TextMessageID is, on a VoiceMode clip, the messageId of the text message
	// it reads aloud (#2985): the client draws the clip inside that message's
	// bubble instead of as a message of its own. Empty when the clip has no
	// delivered text message to belong to (and on every other Media frame);
	// a client then draws it as its own row, as before.
	TextMessageID string `json:"textMessageId,omitempty"`
	// TTSRate is, on audio the server synthesized, the speech rate it applied
	// to the clip ([voice] tts_rate times the voice's own rate, as the voice
	// actually applied it) (#3366). The app's playback-speed control shows the
	// EFFECTIVE speed: it plays the clip at the chosen speed divided by this
	// rate, so a 1.5 clip at no client speed-up reads "1.5x". Omitted (0) when
	// the server applied no rate (rate 1) and on audio it did not synthesize
	// (a file, a user's recording); the client then takes the clip as 1.0.
	TTSRate float64 `json:"ttsRate,omitempty"`
}

func (Media) Type() string { return TypeMedia }

// Interactive presents a prompt with buttons (permission / ask / plan approval).
// The app renders choices, and on tap echoes the chosen Choice.Data back in an
// InteractiveResponse. ExpiresAt (RFC3339) is advisory for the app's UI; foci
// owns the authoritative 24h expiry.
type Interactive struct {
	ConversationID string   `json:"conversationId"`
	PromptID       string   `json:"promptId"`
	Text           string   `json:"text"`
	Choices        []Choice `json:"choices,omitempty"`
	ExpiresAt      string   `json:"expiresAt,omitempty"`
	// Header is an optional title shown above the prompt text in the
	// ask dialog and banner. For batched asks, use Question.header per
	// question instead. For single/permission prompts, this carries the
	// short description (e.g. "Write to file").
	Header string `json:"header,omitempty"`
	// Questions, when non-empty, makes this a BATCHED prompt: the app renders all
	// questions as one form and replies with one InteractiveResponse carrying an
	// answer per question in Answers (positional). Only sent to clients that
	// advertised the "interactiveBatch" feature in their ClientHello; Text/Choices
	// stay empty in that case. Legacy/uncapable clients never receive this field.
	Questions []Question `json:"questions,omitempty"`
}

func (Interactive) Type() string { return TypeInteractive }

// InteractiveEdit replaces a live prompt's text and buttons — used to show the
// resolution ("✅ Approved"), advance a multi-question ask, or disable a
// cancelled/expired prompt (empty Choices = buttons removed).
type InteractiveEdit struct {
	ConversationID string   `json:"conversationId"`
	PromptID       string   `json:"promptId"`
	Text           string   `json:"text"`
	Choices        []Choice `json:"choices,omitempty"`
}

func (InteractiveEdit) Type() string { return TypeInteractiveEdit }

// InteractiveProgressEdit carries a batched ask's accumulated answers out to the
// OTHER attached clients so a form can be part-answered on one device and
// finished on another. Answers is positional (empty entry = still unanswered).
// Done=true means the ask resolved — clients close the form.
type InteractiveProgressEdit struct {
	ConversationID string   `json:"conversationId"`
	PromptID       string   `json:"promptId"`
	Answers        []string `json:"answers"`
	Done           bool     `json:"done,omitempty"`
}

func (InteractiveProgressEdit) Type() string { return TypeInteractiveProgressEdit }

// InteractiveRemove tells every client to delete a prompt — no resolved marker,
// no "expired" text, no toast. Sent when foci expires a prompt nobody answered,
// and when an answer arrives for a prompt foci no longer has registered (that
// answer is delivered to the agent as a late answer; the prompt itself goes).
// Dick's 2026-09-28 ruling on #2080/#1868: a dead question disappears.
type InteractiveRemove struct {
	ConversationID string `json:"conversationId"`
	PromptID       string `json:"promptId"`
}

func (InteractiveRemove) Type() string { return TypeInteractiveRemove }

// SubagentStart marks a subagent (Task/Agent tool) run beginning, so the app can
// create a collapsed "Agent started" entry that its text blocks attach to. GroupKey
// is the parent tool_use id; Label the agent's description (for a foci spawn, its
// name, #2721; its prompt comes as Prompt). From the PreToolUse hook
// — the app creates a run's entry ONLY on this frame, so a broken hook (no start)
// means text with no group renders inline, never a "never finishes" run.
type SubagentStart struct {
	ConversationID string `json:"conversationId"`
	GroupKey       string `json:"groupKey"`
	Label          string `json:"label,omitempty"`
	// RunIndex is 1 for the initial Agent spawn, 2+ for a SendMessage reactivation
	// of the SAME subagent (GroupKey is stable across runs). Prompt is the main
	// agent's instruction for THIS run (Agent prompt for run 1, SendMessage message
	// for reactivations). Both additive-optional (#1355) — older clients that only
	// read GroupKey/Label see the reactivation as another start and degrade cleanly.
	RunIndex int    `json:"runIndex,omitempty"`
	Prompt   string `json:"prompt,omitempty"`
}

func (SubagentStart) Type() string { return TypeSubagentStart }

// SubagentText carries one progress block from a subagent run, attached to its
// SubagentStart by GroupKey. Text is raw (no blockquote — that's a tg/discord
// presentation choice applied in the renderer, not here).
type SubagentText struct {
	ConversationID string `json:"conversationId"`
	GroupKey       string `json:"groupKey"`
	Text           string `json:"text"`
	RunIndex       int    `json:"runIndex,omitempty"` // which run produced this block (#1355); omitted (→client default 1) for run 1
}

func (SubagentText) Type() string { return TypeSubagentText }

// SubagentEnd marks a subagent run complete (its Agent tool_use resolved), so the
// app flips the run's "started" entry to "completed". Precise per-run signal from
// the PostToolUse hook's OnToolEnd for the Agent tool.
type SubagentEnd struct {
	ConversationID string `json:"conversationId"`
	GroupKey       string `json:"groupKey"`
	// RunIndex identifies which run ended (a reactivated subagent ends once per
	// run). Additive-optional (#1355).
	RunIndex int `json:"runIndex,omitempty"`
}

func (SubagentEnd) Type() string { return TypeSubagentEnd }

// ShellCommand is the chit data of a "!cmd" notification (#2812). State is
// "running" until the final frame ("exited", "timed_out", "cancelled" or
// "failed"; the values of usercmd.State*). The notification's Text holds the
// command and, under the size limit, the whole output; over the limit, only its
// start, and OutputBlobID names the whole saved output (GET /app/blob/<id>,
// fetched only when the user opens the view). Command is secret-scrubbed.
type ShellCommand struct {
	RunID        string `json:"runId"`
	State        string `json:"state"`
	Command      string `json:"command"`
	ExitCode     *int   `json:"exitCode,omitempty"` // set for state "exited"
	OutputBlobID string `json:"outputBlobId,omitempty"`
	OutputBytes  int64  `json:"outputBytes,omitempty"` // set with OutputBlobID
}

// ToolCall states (ToolCall.State).
const (
	ToolCallRunning = "running"
	ToolCallDone    = "done"
)

// ToolCall is one tool call of a turn, as transcript content (#999). See
// TypeToolCall. A call is sent twice: at its start (State "running", Args
// set) and at its completion (State "done", Result and IsError set; Args is
// NOT repeated — the client merges the completion into the start's card). The
// two share ToolCallID, which is unique per call (a ULID the server mints, NOT
// the backend's tool-use id, so two turns that reuse an id such as "call_1"
// never merge), so overlapping calls pair unambiguously. A completion whose
// start this server never sent gets a fresh ToolCallID and stands alone.
//
// Args (the call's raw JSON arguments) and Result are bounded
// (app.toolCallArgsMax / toolCallResultMax bytes, cut on a rune boundary,
// never mid-UTF-8). ArgsTruncated / ResultTruncated say a cut happened, and
// ArgsBytes / ResultBytes then give the uncut size. Both are secret-redacted
// before they are bounded. A truncated Args is no longer valid JSON.
//
// ResultNotReported (#3188) is set on a completion whose output the backend
// did not report (turnevent.ToolResult.OutputNotReported): Result is then
// absent because nothing was passed, and the client should say "output not
// reported" rather than show an empty result. A tool that really printed
// nothing has an absent Result and no ResultNotReported.
//
// Mode is the receiving device's tool-call choice ("preview" or "full") at
// the turn's start (DisplayPut, #3478), or the chat's per-chat
// show_tool_calls override when it has one, with the Telegram meaning:
// preview = the client may replace the card once the reply arrives; full = the
// card is kept. The server only labels it; rendering is the client's.
//
// Audience is server-internal and never reaches a client: see
// DisplayAudience.
//
// GroupKey, when set, says the call is a spawn's, not the turn's own (#3509):
// it belongs in the view of the spawn whose SubagentStart has that GroupKey
// and RunIndex, and its Mode comes from the device's spawn choice. Sent only
// to a client that also advertised "spawnContent"; any other gets the ack.
type ToolCall struct {
	ConversationID  string `json:"conversationId"`
	GroupKey        string `json:"groupKey,omitempty"`
	RunIndex        int    `json:"runIndex,omitempty"`
	ToolCallID      string `json:"toolCallId"`
	Name            string `json:"name"`
	State           string `json:"state"` // ToolCallRunning | ToolCallDone
	Mode            string `json:"mode"`  // "preview" | "full"
	Args            string `json:"args,omitempty"`
	ArgsTruncated   bool   `json:"argsTruncated,omitempty"`
	ArgsBytes       int    `json:"argsBytes,omitempty"` // uncut size, set only when ArgsTruncated
	Result          string `json:"result,omitempty"`
	ResultTruncated bool   `json:"resultTruncated,omitempty"`
	ResultBytes     int    `json:"resultBytes,omitempty"` // uncut size, set only when ResultTruncated
	IsError         bool   `json:"isError,omitempty"`
	// ResultNotReported: the backend did not report this call's output (#3188).
	ResultNotReported bool `json:"resultNotReported,omitempty"`
	// Audience: server-internal, see DisplayAudience.
	Audience *DisplayAudience `json:"audience,omitempty"`
}

func (ToolCall) Type() string { return TypeToolCall }

// Device display choices (DisplayPut, ToolCall.Mode, Thinking.Mode, #3478).
const (
	DisplayOff     = "off"
	DisplayPreview = "preview"
	DisplayFull    = "full"
)

// DisplayAudience says which devices a tool.call or thinking frame is for,
// and in which mode (#3478). It is SERVER-INTERNAL: the server stores it in
// the canonical frame (the replay buffer and the durable store), and every
// path that hands the frame to a device (live fan-out, resume replay, GET
// /app/replay) replaces it with that device's own view, which never carries
// an Audience: the frame with Mode set to the device's mode, or a
// conversation.ack at the same seq when the device gets nothing.
//
// It is fixed when the turn starts, so a device's later change of setting
// never adds or removes content of an earlier turn. All, when set, is the
// mode for every device (the chat's per-chat override); otherwise Devices
// maps a device id to its mode, and a device not in it gets nothing.
type DisplayAudience struct {
	All     string            `json:"all,omitempty"`
	Devices map[string]string `json:"devices,omitempty"`
}

// ModeFor returns the mode deviceID gets from a, or "" for nothing.
func (a *DisplayAudience) ModeFor(deviceID string) string {
	if a == nil {
		return ""
	}
	if a.All != "" {
		return a.All
	}
	if deviceID == "" {
		return ""
	}
	return a.Devices[deviceID]
}

// Thinking is one thinking block of a turn, as transcript content (#3478).
// See TypeThinking. Consecutive thinking with no text or tool call between is
// one block. ThinkingID is a server-minted ULID; the client upserts by it, so
// a later server may re-send a block (same id, longer text) while it is still
// being written.
//
// Text is secret-redacted exactly as tool-call args and results are, then
// bounded (app.thinkingTextMax bytes, cut on a rune boundary). TextTruncated
// says a cut happened, and TextBytes then gives the uncut size.
//
// Mode has ToolCall.Mode's meaning, for the device's thinking choice (or the
// chat's per-chat show_thinking override: compact and true both mean full).
//
// GroupKey and RunIndex mean what they mean on ToolCall (#3509).
type Thinking struct {
	ConversationID string `json:"conversationId"`
	GroupKey       string `json:"groupKey,omitempty"`
	RunIndex       int    `json:"runIndex,omitempty"`
	ThinkingID     string `json:"thinkingId"`
	Mode           string `json:"mode"` // "preview" | "full"
	Text           string `json:"text,omitempty"`
	TextTruncated  bool   `json:"textTruncated,omitempty"`
	TextBytes      int    `json:"textBytes,omitempty"` // uncut size, set only when TextTruncated
	// Audience: server-internal, see DisplayAudience.
	Audience *DisplayAudience `json:"audience,omitempty"`
}

func (Thinking) Type() string { return TypeThinking }

// SubagentPrompt carries a SendMessage follow-up sent to a subagent that is
// STILL RUNNING (#1419) — no new run begins (CC never refires task_started for
// this case), so this attaches to the ALREADY-OPEN run identified by GroupKey +
// RunIndex (same values as its SubagentStart/Text), rather than opening a new
// chit the way a reactivation's SubagentStart does.
type SubagentPrompt struct {
	ConversationID string `json:"conversationId"`
	GroupKey       string `json:"groupKey"`
	Prompt         string `json:"prompt"`
	RunIndex       int    `json:"runIndex,omitempty"`
}

func (SubagentPrompt) Type() string { return TypeSubagentPrompt }

// WizardStep presents the current step of an active command wizard (wire §12).
// Only sent to clients that advertised the "wizard" feature in their
// ClientHello. WizardID is stable across the wizard's life; StepID is minted
// per step and must be echoed back in WizardResponse (staleness guard). Each
// new step — including a validation re-ask — is a fresh WizardStep with the
// same WizardID; the app replaces the step in place. Step reuses the batched-
// ask Question shape: empty Choices ⇒ free-text step, and no Cancel choice is
// sent (the app's wizard screen has its own Cancel). ExpiresAt (RFC3339) is
// advisory for the app's UI.
type WizardStep struct {
	ConversationID string           `json:"conversationId"`
	WizardID       string           `json:"wizardId"`
	StepID         string           `json:"stepId"`
	Title          string           `json:"title,omitempty"`
	Step           Question         `json:"step"`
	Media          *WizardStepMedia `json:"media,omitempty"`
	ExpiresAt      string           `json:"expiresAt,omitempty"`
}

// WizardStepMedia references a blob accompanying a wizard step (e.g. the
// /android pairing QR from a WizardDocProvider). The app fetches the bytes via
// blob GET (§9) and renders them inline in the wizard screen, above the step.
type WizardStepMedia struct {
	BlobID string `json:"blobId"`
	MIME   string `json:"mime"`
	Name   string `json:"name,omitempty"`
}

func (WizardStep) Type() string { return TypeWizardStep }

// Wizard end statuses (WizardEnd.Status).
const (
	WizardDone      = "done"
	WizardCancelled = "cancelled"
	WizardExpired   = "expired"
)

// WizardEnd terminates a wizard on the app: Status is "done", "cancelled" or
// "expired"; Text is the terminal summary (may be empty for expired).
type WizardEnd struct {
	ConversationID string `json:"conversationId"`
	WizardID       string `json:"wizardId"`
	Status         string `json:"status"`
	Text           string `json:"text,omitempty"`
}

func (WizardEnd) Type() string { return TypeWizardEnd }

// Transcript returns a voice note's STT text to the app for editing before send
// (the TranscribeOnly path) rather than routing it to the agent.
type Transcript struct {
	ConversationID string `json:"conversationId"`
	Text           string `json:"text"`
}

func (Transcript) Type() string { return TypeTranscript }

// Meta carries the user-facing status chips (model, cost, tokens, gap).
type Meta struct {
	ConversationID string   `json:"conversationId"`
	Model          string   `json:"model,omitempty"`
	PrevCostUsd    *float64 `json:"prevCostUsd,omitempty"`
	Tokens         *Tokens  `json:"tokens,omitempty"`
	Gap            string   `json:"gap,omitempty"`
	// CompactionLimitTokens is the token count at which this session's next
	// turn auto-compacts (agent.Agent.CompactionLimitTokens) — the top of the
	// app's live context-usage bar. 0/omitted = unknown or auto-compaction
	// disabled; the app should not render the bar in that case. Current usage
	// is NOT a separate field — the app derives it from Tokens (In+CR+CW),
	// same as the /context command.
	CompactionLimitTokens int64 `json:"compactionLimitTokens,omitempty"`
}

func (Meta) Type() string { return TypeMeta }

// Commands is a per-conversation command palette: the subset of the agent's
// slash commands that are visible given the session's current state (model
// capabilities, backend type). The app uses this list to populate its "/"
// autocomplete. Pushed after the initial roster and whenever the model
// changes (re-evaluating capability-gated commands like /effort, /thinking).
//
// To a client that advertised "paletteRefs" (#3403) the frame is a pointer
// instead: PaletteID names a palette a Palette frame defined on this socket
// (sent before it), and Commands is empty.
type Commands struct {
	ConversationID string        `json:"conversationId"`
	Commands       []CommandInfo `json:"commands"`
	PaletteID      string        `json:"paletteId,omitempty"`
}

func (Commands) Type() string { return TypeCommands }

// Palette defines a command palette once (#3403). ID is a fingerprint of the
// content, so equal palettes share one id; AgentInfo.PaletteID,
// ConversationInfo.PaletteID and Commands.PaletteID point to it. Not
// conversation-scoped (no seq), and sent once per socket per id, only to a
// client that advertised the "paletteRefs" feature.
type Palette struct {
	ID       string        `json:"id"`
	Commands []CommandInfo `json:"commands"`
}

func (Palette) Type() string { return TypePalette }

// ErrorFrame reports a server-side error.
type ErrorFrame struct {
	ConversationID string `json:"conversationId,omitempty"`
	Code           string `json:"code"`
	Message        string `json:"message"`
	Retryable      bool   `json:"retryable,omitempty"`
}

func (ErrorFrame) Type() string { return TypeError }

// Pong is the payload-less keepalive reply.
type Pong struct{}

func (Pong) Type() string { return TypePong }

// ToolInvoke asks the connected device to run a tool it hosts (e.g. the
// `app/android` tool backed by Tasker). NOT conversation-scoped — encoded with
// seq=0/ack=0 and bypasses the reliability layer entirely. The server re-issues
// on reconnect if it still needs a result.
//
// The device replies with one or more ToolResult frames carrying the same
// InvocationID: an immediate status="pending" if the work doesn't finish in
// the server's sync window, then a follow-up status="completed" (or "error")
// when it actually does. The server correlates by InvocationID.
type ToolInvoke struct {
	InvocationID string          `json:"invocationId"`
	Tool         string          `json:"tool"`           // device-side handler name (v1: "android")
	Action       string          `json:"action"`         // handler verb (e.g. "list", "perform")
	Args         json.RawMessage `json:"args,omitempty"` // handler-specific JSON; omitted → empty object
}

func (ToolInvoke) Type() string { return TypeToolInvoke }

// ConversationAck is a payload-only-carries-the-conversationId frame whose
// entire purpose is to be a vehicle for the envelope `ack` field (see
// TypeConversationAck's doc). It carries no content of its own — the client
// applies the piggybacked ack the same way it does for any other frame, then
// otherwise ignores this type (forward-compat: an older client that doesn't
// recognize it still decodes the envelope and applies the ack from the raw
// JSON's conversationId, exactly like any other unknown frame — but it also
// raises the client's one-per-type "unknown frame" warning, so ship the
// client that knows this type before the server that sends it).
type ConversationAck struct {
	ConversationID string `json:"conversationId"`
}

func (ConversationAck) Type() string { return TypeConversationAck }

// MessageConsumed marks the user message MessageID (the client-minted envelope
// id of its ClientMessage, which the user-role echo also carries) as consumed
// by the agent's backend. Durable and seq'd like any conversation frame, so a
// device that was offline still learns it on replay.
type MessageConsumed struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
}

func (MessageConsumed) Type() string { return TypeMessageConsumed }

// MessageEdit replaces the text of the agent-role message MessageID (a
// ServerMessage the server sent) in place. It is the updatable-message
// counterpart of InteractiveEdit, for plain messages rather than prompts
// (#2384): the row keeps its position and timestamp, no unread or push
// fires, and no "edited" marker shows. User messages are never edited. An id
// the client does not have is a no-op. Durable and seq'd, so a replay applies
// it after the message it edits.
type MessageEdit struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Text           string `json:"text"`
	// RunnableWords: see ServerMessage.RunnableWords (#3209), for the new
	// Text; it replaces the list the message had.
	RunnableWords []string `json:"runnableWords,omitempty"`
}

func (MessageEdit) Type() string { return TypeMessageEdit }

// --- App -> Server frame payloads (mirror Kotlin ClientFrame) ---

// ClientHello is the app greeting: identity, resume points, push token.
type ClientHello struct {
	Client    ClientInfo    `json:"client"`
	Resume    []ResumePoint `json:"resume,omitempty"`
	PushToken string        `json:"pushToken,omitempty"`
	// Features are the optional client capabilities the app supports, mirroring
	// the server's Caps.Features. "interactiveBatch" ⇒ the app can render a
	// batched multi-question prompt and return all answers at once; absent ⇒ the
	// server keeps presenting questions one at a time (back-compat). Any unknown
	// feature is ignored.
	Features []string `json:"features,omitempty"`
}

// ClientMessage is a user message from the app.
type ClientMessage struct {
	ConversationID string `json:"conversationId"`
	// AgentID names the agent that owns ConversationID. The turn is self-
	// describing: the server binds + routes by it rather than any socket-wide
	// "current agent" (one socket multiplexes every agent's conversations). For a
	// warm conversation the binding stays authoritative; AgentID seeds a cold one.
	AgentID     string          `json:"agentId,omitempty"`
	Text        string          `json:"text"`
	Attachments []AttachmentRef `json:"attachments,omitempty"`
	ReplyTo     string          `json:"replyTo,omitempty"`
	// Steer is the sender's per-message steer/queue choice: "steer" folds the
	// message into an in-flight turn even when the agent's steer_mode is off;
	// "queue" waits for the in-flight turn to complete and runs a fresh turn
	// (and is never consumed as plan feedback or an ask answer). Empty means
	// "use the agent's steer_mode config". Unknown values are treated as empty.
	Steer string `json:"steer,omitempty"`
	// TranscribeOnly requests that a voice attachment be transcribed and the
	// text returned to the app (as a Transcript frame) for the user to edit
	// before sending, instead of being routed to the agent as a turn. Ignored
	// when there is no voice attachment.
	TranscribeOnly bool `json:"transcribeOnly,omitempty"`
	// Voice marks Text as spoken: a transcript of the app's hands-free voice
	// input (/app/stt/stream, #3018). The turn is tagged voice like a
	// transcribed voice note (low effort, a spoken reply in voice mode), and
	// the text is never a "!cmd", a command or a message transform.
	Voice bool `json:"voice,omitempty"`
}

// Command is a slash-command invocation from the app. AgentID names the owning
// agent (as on ClientMessage) so command dispatch needs no socket-wide focus.
type Command struct {
	ConversationID string `json:"conversationId"`
	AgentID        string `json:"agentId,omitempty"`
	Name           string `json:"name"`
	Args           string `json:"args,omitempty"`
	// QuotedText is the full text of the message that the first quote in Args
	// was taken from (#3359). Only /facet and /fork read it: the new chat
	// shows it above the first message, for display only. The agent never
	// receives it (it already holds that message in context).
	QuotedText string `json:"quotedText,omitempty"`
}

// ShellCancel asks the server to kill a running "!cmd" shell command (#2812).
// Unknown or finished runs are ignored: the chit's final state comes in its own
// notification either way.
type ShellCancel struct {
	ConversationID string `json:"conversationId"`
	RunID          string `json:"runId"`
}

func (ShellCancel) Type() string { return TypeShellCancel }

// InteractiveResponse is a button tap / typed answer to a prompt. For a single
// question the answer is in Data. For a BATCHED prompt (server sent
// Interactive.Questions) the app instead fills Answers with one entry per
// question, in the same order — each the chosen Choice.Data ("qa:<index>") or a
// typed string. Data stays empty for batched replies; Answers stays empty for
// single ones, so the server routes on which is set.
type InteractiveResponse struct {
	ConversationID string   `json:"conversationId"`
	PromptID       string   `json:"promptId"`
	Data           string   `json:"data,omitempty"`
	Answers        []string `json:"answers,omitempty"`
}

// InteractiveProgress reports one answered question of a batched ask as the user
// fills it in, so the server accumulates the answer set and mirrors it to the
// other clients. Index is the question's position; Answer the chosen
// Choice.Data ("qa:<index>") or typed string.
type InteractiveProgress struct {
	ConversationID string `json:"conversationId"`
	PromptID       string `json:"promptId"`
	Index          int    `json:"index"`
	Answer         string `json:"answer"`
}

func (InteractiveProgress) Type() string { return TypeInteractiveProgress }

// WizardResponse answers the current step of an active wizard. Data is the
// chosen Choice.Data ("qa:<index>"), the "qa:cancel" sentinel, or free typed
// text (verbatim). StepID must match the last-emitted WizardStep or the
// response is dropped as stale.
type WizardResponse struct {
	ConversationID string `json:"conversationId"`
	WizardID       string `json:"wizardId"`
	StepID         string `json:"stepId"`
	Data           string `json:"data,omitempty"`
}

// ConversationOpen creates/opens a conversation for an agent.
type ConversationOpen struct {
	AgentID    string `json:"agentId"`
	SessionKey string `json:"sessionKey,omitempty"`
	// ConversationID, when set, is a client-assigned id the server adopts instead
	// of minting its own — lets the app create + open a conversation locally and
	// instantly. Idempotent: reopening an id that already has a binding reuses it.
	ConversationID string `json:"conversationId,omitempty"`
}

// ClientTyping signals the user is typing.
type ClientTyping struct {
	ConversationID string `json:"conversationId"`
	On             bool   `json:"on"`
}

// Read marks a message read (drives unread counts / ack).
type Read struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
}

// ReadSync mirrors a conversation's read watermark to a user's other devices
// (server->client). Sent to the other clients when one device reads (a Read
// frame), and replayed per-conversation after a hello so a device that was
// offline during the read catches up. The client advances its read line
// monotonically, so a stale/backward watermark is a safe no-op.
type ReadSync struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
}

func (ReadSync) Type() string { return TypeReadSync }

// DraftPut mirrors a conversation's unsent composer text to the server
// (app->server). The app sends it on a "leave" event — the user swipes away
// from the chat, backgrounds the app, or the screen goes off — NOT per
// keystroke. The server is a dumb store: it persists Text under the chat's
// "draft" metadata key and rebroadcasts a DraftSync to the user's other
// devices. Empty Text is a valid clear (the composer was emptied / sent).
// Fire-and-forget like SettingPut — not conversation-reliability-scoped.
type DraftPut struct {
	ConversationID string `json:"conversationId"`
	Text           string `json:"text"`
}

// DraftSync mirrors a conversation's draft to a user's other devices
// (server->client). Sent when one device puts a draft (a DraftPut frame), and
// replayed per-conversation after a hello so a device offline during the edit
// catches up. Last-write-wins; the client suppresses it while actively typing
// in that chat (so it never clobbers in-progress input).
type DraftSync struct {
	ConversationID string `json:"conversationId"`
	Text           string `json:"text"`
}

func (DraftSync) Type() string { return TypeDraftSync }

// PinPut toggles one message's pinned flag for the whole account (app->server).
// The app sends it when the user taps Pin/Unpin on a bubble; Pinned carries the
// NEW state, so the frame is idempotent and a re-delivery cannot flip the pin
// back. The server is a dumb store: it folds the change into the chat's "pins"
// metadata set and rebroadcasts a PinSync to the user's other devices.
// Fire-and-forget like DraftPut — not conversation-reliability-scoped (see
// inboundConvID), so there is no ack to fold.
//
// Label (#2670) is the optional text the user gave the pin when they made it.
// It is read only on the unpinned->pinned transition: a label is set once, at
// pin time, and a PinPut for a message that is already pinned does not change
// it. An old app omits the field, which pins with no label.
type PinPut struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Pinned         bool   `json:"pinned"`
	Label          string `json:"label,omitempty"`
}

// PinSync mirrors a conversation's COMPLETE pinned-message set to a user's other
// devices (server->client). Sent when one device pins or unpins (a PinPut), and
// replayed per-conversation after a hello so a device offline during the change
// catches up — the replay is the half that matters, because the reported bug was
// a Mac that was not connected when the pin happened (#1882).
//
// Absolute, not a delta: the receiver sets pinned=true for exactly MessageIDs
// and false for every other message in the conversation. That makes it
// idempotent and order-independent, and lets one frame serve both paths. An
// empty MessageIDs is a valid "nothing is pinned here" and MUST be applied (it
// is how an unpin reaches a device that was offline for it).
//
// Labels (#2670) maps a pinned message's id to its label, for the labelled
// pins in MessageIDs only; a pin with no label has no entry. Absolute like
// MessageIDs: a receiver sets each pinned message's label from this map and
// clears the label of every message that is not in it. Omitted when no pin in
// the conversation has a label, so an old app never sees it.
type PinSync struct {
	ConversationID string            `json:"conversationId"`
	MessageIDs     []string          `json:"messageIds"`
	Labels         map[string]string `json:"labels,omitempty"`
}

func (PinSync) Type() string { return TypePinSync }

// PinsList asks the server for every pinned message across all of the user's
// app chats, for all agents (app->server, payload-less, #2670). The server
// answers the asking socket with one PinsAll. Not conversation-scoped.
type PinsList struct{}

// PinnedMessage is one pin in a PinsAll answer. Snippet is a short preview of
// the message text and SentMs is when the message was sent (unix ms). The
// server leaves out a pin whose message it can find nowhere, so neither field
// is ever blank on the wire.
type PinnedMessage struct {
	MessageID string `json:"messageId"`
	Label     string `json:"label,omitempty"`
	Snippet   string `json:"snippet"`
	SentMs    int64  `json:"sentMs"`
}

// PinGroup is one chat's pins in a PinsAll answer, newest message first.
// Title is the chat's server-side alias, empty for an unnamed chat (the app
// then uses its own name for the conversation).
type PinGroup struct {
	ConversationID string          `json:"conversationId"`
	AgentID        string          `json:"agentId"`
	Title          string          `json:"title,omitempty"`
	Pins           []PinnedMessage `json:"pins"`
}

// PinsAll answers a PinsList (server->client, #2670): every pinned message in
// every app chat the server holds, grouped by chat. Groups are ordered by
// their newest pinned message, newest first; a chat with no pins is absent.
// Conversations is never null (an empty list means nothing is pinned).
type PinsAll struct {
	Conversations []PinGroup `json:"conversations"`
}

func (PinsAll) Type() string { return TypePinsAll }

// PinSummarize asks the server for a short summary of one message, made by a
// small fast model (app->server, #2956). The app sends it when the pin label
// dialog opens and fills the label field with the answer. Text is the
// message's own text, sent by the app so the server need not find it; the
// server truncates it before the model call. RequestID is the app's own id
// for this ask and comes back on the answer. Socket-level and
// fire-and-forget: the server answers the asking socket with one PinSummary.
type PinSummarize struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	Text           string `json:"text"`
}

// PinSummary answers a PinSummarize (server->client, #2956). Summary is the
// model's summary, cleaned to one line; it is empty when the feature is off or
// the model call failed, so the app stops waiting and keeps its default.
type PinSummary struct {
	RequestID string `json:"requestId"`
	MessageID string `json:"messageId"`
	Summary   string `json:"summary,omitempty"`
}

func (PinSummary) Type() string { return TypePinSummary }

// SubagentSummarize asks for a summary of at most six words of what each
// running subagent or spawn in IDs is doing now (app->server, #2960). The app
// sends it only while its Stop view is open, and again every few seconds while
// it stays open. IDs are RunningSubagent ids of ConversationID's Activity. The
// server answers each id with a SubagentSummary when it has a summary: its
// last one when the entry's activity has not changed since, a new one
// otherwise (at most one model call per entry every 10 s). An id with no
// recorded activity, or whose summary failed, gets no answer.
type SubagentSummarize struct {
	ConversationID string   `json:"conversationId"`
	IDs            []string `json:"ids"`
}

// SubagentSummary is one subagent's current-step summary (server->client,
// #2960), at most six words, sent to the socket that asked.
type SubagentSummary struct {
	ConversationID string `json:"conversationId"`
	ID             string `json:"id"`
	Summary        string `json:"summary"`
}

func (SubagentSummary) Type() string { return TypeSubagentSummary }

// MessageInfoGet asks for what the server knows about how one message was made
// and delivered (app->server, #2992), for the app's "Message info". Answered by
// one MessageInfo carrying the same RequestID, on the asking socket.
type MessageInfoGet struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
}

// MessageInfo answers a MessageInfoGet (server->app, #2992). Every figure is
// optional: an absent one was not recorded (an old message, a backend that
// does not report it, no cost ledger), and the app says so rather than show a
// guess or a 0. Times are unix milliseconds.
type MessageInfo struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId"`
	// SessionKey is the conversation's session.
	SessionKey string `json:"sessionKey,omitempty"`
	// ServerSentMs is when the server first sent the message's frame: an
	// agent message's delivery, a user message's echo (just after receipt).
	ServerSentMs int64 `json:"serverSentMs,omitempty"`
	// Turn is the agent turn that produced an agent message.
	Turn *MessageTurnInfo `json:"turn,omitempty"`
	// Voice is the voice-mode clip read aloud with an agent message.
	Voice *MessageVoiceInfo `json:"voice,omitempty"`
	// User is a user message's delivery.
	User *MessageUserInfo `json:"user,omitempty"`
	// Note says why the server has nothing at all, in words for the user
	// ("not recorded: sent before message info existed"). Empty otherwise.
	Note string `json:"note,omitempty"`
}

func (MessageInfo) Type() string { return TypeMessageInfo }

// UsageAccountGet asks which login a conversation is on (app->server), when
// the user opens the Usage dialog of an agent on two or more. Answered by one
// UsageAccount carrying the same RequestID, on the asking socket.
type UsageAccountGet struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
}

// UsageAccount answers a UsageAccountGet (server->app). AccountID is the
// AccountUsage.ID of the conversation's login, omitted when it is on none yet
// (nothing was sent in it) or that is not known.
type UsageAccount struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
	AccountID      string `json:"accountId,omitempty"`
}

func (UsageAccount) Type() string { return TypeUsageAccount }

// SectionsGet asks for one conversation's sections (app->server, #2993), for
// the chat's Contents view. Answered by one Sections carrying the same
// RequestID, on the asking socket.
type SectionsGet struct {
	RequestID      string `json:"requestId"`
	ConversationID string `json:"conversationId"`
}

// ChatSection is one section of a conversation (#2993): where it starts and
// its title. Only titled sections are sent.
type ChatSection struct {
	// MessageID is the section's first message, the one the app jumps to.
	MessageID string `json:"messageId"`
	Title     string `json:"title"`
	// StartMs is when that message was sent (unix ms).
	StartMs int64 `json:"startMs"`
}

// Sections answers a SectionsGet (server->app, #2993): the conversation's
// sections, oldest first. Empty when none has been found yet, the chat began
// before the feature, or the feature is off. The server also pushes one to
// every socket when a run titles, retitles or adds a section (#3010); a push
// has an empty RequestID and always the chat's full list.
type Sections struct {
	// RequestID is the SectionsGet's; "" on a push.
	RequestID      string        `json:"requestId"`
	ConversationID string        `json:"conversationId"`
	Sections       []ChatSection `json:"sections"`
}

func (Sections) Type() string { return TypeSections }

// MessageTurnInfo is one agent turn's facts. Figures from the cost ledger
// (tokens, cost, calls, context fill, stop reason, times) are absent when the
// ledger holds no row for the turn; figures the app sink measured (tool calls,
// first output, generation and tool time) are absent when the turn predates
// them. A turn that produced several messages reports the same figures for
// each: Messages says how many.
type MessageTurnInfo struct {
	TurnID string `json:"turnId"`
	// Messages is how many messages this turn delivered to the conversation.
	Messages  int    `json:"messages,omitempty"`
	StartedMs int64  `json:"startedMs,omitempty"`
	EndedMs   int64  `json:"endedMs,omitempty"`
	Running   bool   `json:"running,omitempty"`
	Backend   string `json:"backend,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	// Trigger is what started the turn (foci's trigger name); Via is the
	// [meta] via the model saw for it (app, cron, wake, agent, ...).
	Trigger    string `json:"trigger,omitempty"`
	Via        string `json:"via,omitempty"`
	StopReason string `json:"stopReason,omitempty"`
	// Tokens are the session thread's own tokens by ledger class (input,
	// output, cache_read, cache_write_5m, ...); SubagentTokens its subagents'.
	Tokens         map[string]int64 `json:"tokens,omitempty"`
	SubagentTokens map[string]int64 `json:"subagentTokens,omitempty"`
	Calls          *int64           `json:"calls,omitempty"`
	SubagentCalls  *int64           `json:"subagentCalls,omitempty"`
	ToolCalls      *int64           `json:"toolCalls,omitempty"`
	// CostUsd sums the turn's priced calls (subagents included,
	// SubagentCostUsd of it); UnpricedCalls had no price and are left out.
	CostUsd         *float64 `json:"costUsd,omitempty"`
	SubagentCostUsd *float64 `json:"subagentCostUsd,omitempty"`
	UnpricedCalls   int64    `json:"unpricedCalls,omitempty"`
	// ContextTokens is the context's size after the turn (the /context
	// derivation: the last own call's in-context tokens).
	ContextTokens *int64 `json:"contextTokens,omitempty"`
	// Compactions ran in or because of the turn; CompactionCostUsd is their
	// spend when booked on a compaction turn of their own (not in CostUsd).
	Compactions       *int64   `json:"compactions,omitempty"`
	CompactionCostUsd *float64 `json:"compactionCostUsd,omitempty"`
	// The model's clock starts when the turn's input went to it: after the
	// session turn lock (API) or when it was written to the backend
	// (delegated). WaitMs is the time from the turn's start to that moment
	// (the lock, a running turn or a busy backend). FirstOutputMs is from
	// that moment to the first output (text, thinking or a tool call);
	// GenerationMs from that moment to the end, minus ToolMs, the time its
	// tools ran: the model's time, for tokens/s. All absent when the
	// dispatch moment was not recorded (an adopted autonomous run).
	WaitMs        *int64 `json:"waitMs,omitempty"`
	FirstOutputMs *int64 `json:"firstOutputMs,omitempty"`
	GenerationMs  *int64 `json:"generationMs,omitempty"`
	ToolMs        *int64 `json:"toolMs,omitempty"`
	// Spawns are the spawns recorded against the turn when they started.
	// SpawnsRecorded says the list is a record (empty = none started); false
	// means spawns were not recorded for this turn.
	Spawns         []MessageSpawnInfo `json:"spawns,omitempty"`
	SpawnsRecorded bool               `json:"spawnsRecorded,omitempty"`
}

// MessageSpawnInfo is one spawn a turn started, with its spend so far.
// SessionKey is its own session, when it has one. CostUsd is set when its
// spend was booked apart (its own session or turn); InTurnCost when it was
// booked on the turn itself, so it is in the turn's CostUsd; neither when
// where it went was not recorded.
type MessageSpawnInfo struct {
	SpawnID       string   `json:"spawnId"`
	Name          string   `json:"name,omitempty"`
	Mode          string   `json:"mode,omitempty"`
	SessionKey    string   `json:"sessionKey,omitempty"`
	StartedMs     int64    `json:"startedMs,omitempty"`
	CostUsd       *float64 `json:"costUsd,omitempty"`
	UnpricedCalls int64    `json:"unpricedCalls,omitempty"`
	InTurnCost    bool     `json:"inTurnCost,omitempty"`
}

// MessageVoiceInfo is a voice-mode clip's synthesis. Provider is the [[tts]]
// id that spoke; empty when the server could not tell (a single voice).
type MessageVoiceInfo struct {
	Provider    string `json:"provider,omitempty"`
	SynthesisMs int64  `json:"synthesisMs,omitempty"`
}

// MessageUserInfo is a user message's delivery. DeviceSentMs is the sending
// device's own clock; the others are the server's. Delivery is what the agent
// recorded when it decided how the message reached it: "started" (it began a
// turn), "queued" (a turn was running, so it waited, then began one, or is
// still waiting), "joined" (it went into the running turn as its follow-up or
// answered its prompt), "steered" (it was steered into the running turn) or
// "plan_feedback" (it rejected the running turn's plan); empty when not
// recorded. TurnID is the turn it started, joined or was steered into;
// DeliveredMs when that was decided. AgentReceivedMs is the backend's own
// consumption ack, from backends that send one.
type MessageUserInfo struct {
	DeviceSentMs     int64  `json:"deviceSentMs,omitempty"`
	ServerReceivedMs int64  `json:"serverReceivedMs,omitempty"`
	AgentReceivedMs  int64  `json:"agentReceivedMs,omitempty"`
	Delivery         string `json:"delivery,omitempty"`
	TurnID           string `json:"turnId,omitempty"`
	DeliveredMs      int64  `json:"deliveredMs,omitempty"`
}

// ScrollPut mirrors where the user left a conversation's scroll view to the
// server (app->server, #2144). Sent on the same "leave" event as DraftPut, and
// only when the position changed since the value the device last agreed with
// the server. The position is device-portable on purpose: MessageID names the
// message at the top of the viewport (a list index or pixel offset means
// nothing on a device with a different width, density or collapse state), and
// Following says the user left tailing the newest message, in which case
// MessageID is ignored. The server is a dumb store: it persists the position
// under the chat's "scroll" metadata key and rebroadcasts a ScrollSync.
// Fire-and-forget like DraftPut — not conversation-reliability-scoped.
type ScrollPut struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId,omitempty"`
	Following      bool   `json:"following"`
}

// ScrollSync mirrors a conversation's last-left scroll position to a user's
// other devices (server->client). Sent when one device puts a position (a
// ScrollPut), and replayed per-conversation after a hello so a device offline
// during the move catches up. Last-write-wins on the server, like DraftSync;
// the client never moves a chat the user is looking at — it applies the value
// to chats that are off screen, and on leaving an on-screen chat only if the
// user did not scroll it themselves in the meantime.
type ScrollSync struct {
	ConversationID string `json:"conversationId"`
	MessageID      string `json:"messageId,omitempty"`
	Following      bool   `json:"following"`
}

func (ScrollSync) Type() string { return TypeScrollSync }

// ConvPinPut mirrors the roster's CONVERSATION pin — the pin that sorts a chat
// to the top of the roster and exempts it from auto-archive — to the server
// (app->server, #2313). Pinned carries the NEW state, so the frame is
// idempotent and a re-delivery cannot flip the pin back. Not the message pin
// (PinPut above, #1882): one boolean per conversation, not a per-message set.
// The server is a dumb store: it persists the flag under the chat's
// "conv_pinned" metadata key and rebroadcasts a ConvPinSync. Fire-and-forget
// like DraftPut — not conversation-reliability-scoped (see inboundConvID), so
// there is no ack to fold.
type ConvPinPut struct {
	ConversationID string `json:"conversationId"`
	Pinned         bool   `json:"pinned"`
}

// ConvPinSync mirrors a conversation's roster pin to a user's other devices
// (server->client, #2313). Sent when one device pins or unpins (a ConvPinPut),
// and replayed per-conversation after a hello so a device offline during the
// change catches up. Both Pinned values are replayed: an unpin is a real
// event that must reach a device that was offline for it.
type ConvPinSync struct {
	ConversationID string `json:"conversationId"`
	Pinned         bool   `json:"pinned"`
}

func (ConvPinSync) Type() string { return TypeConvPinSync }

// CheckboxPut mirrors one document's whole markdown checkbox tick state to the
// server (app->server, #1360): which line indexes are checked. DocumentID is
// the attachment's blob id — a global id, NOT scoped to a conversation, so the
// same document is the same checkbox state wherever it appears. The app sends
// it when the user ticks or unticks a rendered checkbox (a shopping or task
// list). Lines is the COMPLETE set of checked line indexes, not a delta: an
// empty Lines is a valid clear. The server is a dumb store: a put replaces any
// stored state (last-write-wins by arrival) and rebroadcasts a CheckboxSync.
// Fire-and-forget like DraftPut — not conversation-reliability-scoped (see
// inboundConvID). Non-integer entries fail the decode itself (Lines is []int,
// so the frame is dropped at the wire layer); a decoded put breaking the
// handler's limits (key charset/length, line range, count) is dropped there.
type CheckboxPut struct {
	DocumentID string `json:"documentId"`
	Lines      []int  `json:"lines"`
}

// CheckboxSync mirrors a document's checkbox tick state to a user's other
// devices (server->client, #1360). Sent when one device puts a state (a
// CheckboxPut), and replayed per-document after a hello so a device that was
// offline while the user ticked catches up. Absolute, not a delta: the receiver
// applies exactly Lines, so one frame serves both the fan-out and the replay
// and the receiver never needs a base it might have missed. An empty Lines is
// a valid "nothing is checked" and MUST be applied when the frame arrives —
// with one asymmetry a client must know: a clear reaches only the devices
// online at that moment. The server deletes a cleared document rather than
// storing an empty state, so the post-hello replay sends nothing for it: a
// device that was offline for the clear keeps its previous ticks until the
// next put on that document, and absence from the replay never means
// "cleared" (the replay is bounded besides).
type CheckboxSync struct {
	DocumentID string `json:"documentId"`
	Lines      []int  `json:"lines"`
}

func (CheckboxSync) Type() string { return TypeCheckboxSync }

// ReadSnapshot is the connect replay of every covered conversation's read
// watermark in one frame (#3408), for a "syncSnapshots" client. Each item
// means exactly what the same ReadSync would.
type ReadSnapshot struct {
	Items []ReadSync `json:"items"`
}

func (ReadSnapshot) Type() string { return TypeReadSnapshot }

// DraftSnapshot is the connect replay of every covered conversation's draft
// in one frame (#3408). An item with empty Text is a clear, as in DraftSync.
type DraftSnapshot struct {
	Items []DraftSync `json:"items"`
}

func (DraftSnapshot) Type() string { return TypeDraftSnapshot }

// ScrollSnapshot is the connect replay of every covered conversation's
// stored scroll position in one frame (#3408).
type ScrollSnapshot struct {
	Items []ScrollSync `json:"items"`
}

func (ScrollSnapshot) Type() string { return TypeScrollSnapshot }

// PinSnapshot is the connect replay of every covered conversation's whole
// pinned-message set in one frame (#3408). Each item is absolute, as in
// PinSync; a conversation absent from it has never had its set written.
type PinSnapshot struct {
	Items []PinSync `json:"items"`
}

func (PinSnapshot) Type() string { return TypePinSnapshot }

// ConvPinSnapshot is the connect replay of every covered conversation's
// roster pin in one frame (#3408), as ConvPinSync items.
type ConvPinSnapshot struct {
	Items []ConvPinSync `json:"items"`
}

func (ConvPinSnapshot) Type() string { return TypeConvPinSnapshot }

// ViewingPut reports the conversation this device is showing the user right now
// (app->server, #2202): the app is in the foreground (Android) or its window is
// focused (desktop), and this is the focused chat. An empty ConversationID means
// none (backgrounded, unfocused, or no chat open). Sent on every change and after
// each hello; the server holds it per socket and forgets it when the socket
// closes. Fire-and-forget, not conversation-reliability-scoped.
type ViewingPut struct {
	ConversationID string `json:"conversationId,omitempty"`
}

// VoiceModePut reports the conversations this device has in persistent voice
// mode (app->server, #3047): the user tapped the voice-mode button left of the
// composer and has not left it. A full replace: an empty list means none. While
// any live socket names a conversation, every agent message the server
// delivers to it carries a voiceMode clip (the #1439 per-bubble TTS path),
// not only the replies to voice turns. Sent on every change and after each
// hello; the server holds it per socket and forgets it when the socket closes.
// Fire-and-forget, not conversation-reliability-scoped.
type VoiceModePut struct {
	ConversationIDs []string `json:"conversationIds,omitempty"`
}

// DisplayPut reports this device's choice of tool-call and thinking content
// (app->server, #3478): DisplayOff, DisplayPreview or DisplayFull for each. A
// full replace; a missing or unknown value is off. The server keeps the last
// report per device (the hello's DeviceID) across disconnects and restarts,
// and applies it from the device's next turn. A device that never reported
// gets neither. Sent after each hello and on each change, only to a server
// that advertised the "deviceDisplay" feature. Fire-and-forget, not
// conversation-scoped.
//
// SpawnToolCalls and SpawnThinking are the device's separate choice for the
// content of spawns (#3509), applied to each spawn run that starts after it.
type DisplayPut struct {
	ToolCalls      string `json:"toolCalls,omitempty"`
	Thinking       string `json:"thinking,omitempty"`
	SpawnToolCalls string `json:"spawnToolCalls,omitempty"`
	SpawnThinking  string `json:"spawnThinking,omitempty"`
}

// AskgwResponse answers one askgw prompt (app->server, #2707). Data is the
// tapped AskgwPrompt choice's Data, verbatim. An answer for a prompt the
// server no longer holds is ignored; the next AskgwPrompts corrects the app.
type AskgwResponse struct {
	PromptID string `json:"promptId"`
	Data     string `json:"data"`
	// Value is the text typed in a ValueInput step (#3090), sent only with
	// Data = ValueInput.Choice. It is a secret: never log or store it.
	Value string `json:"value,omitempty"`
	// FocusedMs is how long the app's dialog window had held focus, without
	// a break, when the choice was tapped (#3156). The app takes no choice
	// before it has held focus for 3s; nil from builds older than that.
	FocusedMs *int64 `json:"focusedMs,omitempty"`
	// Signed is the answer to AskgwPrompt.Statement (#3583), set with the choice
	// that grants. foci passes it on and cannot make one.
	Signed *signed.Answer `json:"signed,omitempty"`
}

// Kinds of LockScreenEvent (#3365).
const (
	// LockScreenEventShown: the device put the lock screen on its display.
	LockScreenEventShown = "shown"
	// LockScreenEventBypassed: the user passed the device's owner check
	// (fingerprint, Touch ID or the device credential) and the lock screen
	// is gone on that device only.
	LockScreenEventBypassed = "bypassed"
)

// LockScreenEvent reports what a device did with the lock screen LockID
// (app->server, #3365). Kind is one of the LockScreenEvent* constants; the
// server records an unknown kind as nothing.
type LockScreenEvent struct {
	LockID string `json:"lockId"`
	Kind   string `json:"kind"`
}

// ViewingSync lists the conversations the user's OTHER devices are viewing
// (server->client, #2202). Full replace, sent to every socket whenever any
// device's ViewingPut changes or a viewing socket closes, and after a hello. A
// device does not alert for a conversation in the list: the user is reading it
// elsewhere, and that device's read would cancel the alert a moment later.
type ViewingSync struct {
	ConversationIDs []string `json:"conversationIds"`
}

func (ViewingSync) Type() string { return TypeViewingSync }

// ConversationRename sets (or clears, when Title is empty) a user-friendly alias
// for a conversation. Persisted server-side; echoed back in ConversationInfo.Title.
//
// A Title already held by another chat of the agent is refused with an
// "alias_taken" error frame. With Claim set (#2709) the rename instead takes the
// name: each chat that held it is renamed to "<Title> <its last activity>"
// (" (old)" when it has none) in the same write, and the roster echo carries both.
type ConversationRename struct {
	ConversationID string `json:"conversationId"`
	Title          string `json:"title"`
	Claim          bool   `json:"claim,omitempty"`
}

// ConversationSetDefault sets (IsDefault=true) or clears (IsDefault=false) this
// conversation as the agent's default chat for the app platform. Persisted
// server-side via SessionIndex.SetDefaultChat/ClearDefaultChat; the updated
// roster (with ConversationInfo.IsDefault) is echoed back. Setting a new default
// clears any previous one for the platform (enforced by SetDefaultChat).
type ConversationSetDefault struct {
	ConversationID string `json:"conversationId"`
	IsDefault      bool   `json:"isDefault"`
}

// ConversationArchive sets or clears the archived flag on a conversation.
// Reversible — the server does NOT purge replay frames, drop the binding, or
// flip session status; it only persists the flag (keyed by agent+platform+chatID
// in chat_metadata, alongside is_default) and pushes back an updated roster so
// every device reconciles. Archived conversations stay live: inbound frames
// still flow, history is retained, and unarchive is a real server action
// (Archived=false) rather than a local re-show. See docs/WIRING.md → app
// binding restore.
type ConversationArchive struct {
	ConversationID string `json:"conversationId"`
	// Archived is true to archive (hide from roster), false to unarchive.
	Archived bool `json:"archived"`
}

// ConversationOpenSet carries the app's full current open-set (the conversations
// it has open in its pager). Idempotent replace of the server's per-connection
// open-set; sent whenever the app's open chats change.
type ConversationOpenSet struct {
	ConversationIDs []string `json:"conversationIds"`
}

// ConversationOpenSync mirrors the user's open-set to their OTHER devices
// (server->client). Sent when one device sends a ConversationOpenSet, and
// replayed after a hello (from the persisted "open_chats" system-state key) so a
// device offline during the change catches up. Idempotent full replace,
// last-write-wins; the receiving client reconciles its open tabs to match (opens
// the missing, closes the extra) and suppresses re-broadcasting the applied set.
// Focus/selection is NOT carried — that stays device-local.
type ConversationOpenSync struct {
	ConversationIDs []string `json:"conversationIds"`
}

func (ConversationOpenSync) Type() string { return TypeConversationOpenSync }

// ConversationForeground asks the receiving device to foreground (select/open)
// one conversation (server->client). Unlike ConversationOpenSync it is sent to a
// single socket — the one that requested it — because focus is device-local.
type ConversationForeground struct {
	ConversationID string `json:"conversationId"`
}

func (ConversationForeground) Type() string { return TypeConversationForeground }

// SettingPut mirrors one synced app-preference to the server (client->server).
// The server is a dumb store: it persists Key=Value under the global app-settings
// bag and rebroadcasts the full SettingsSnapshot to every settings-capable client.
// The client owns which keys are synced (its whitelist); the server never
// interprets a value.
type SettingPut struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// SettingsSnapshot is the full synced-preferences bag (server->client), pushed
// after the hello and re-broadcast on every change — the settings analogue of the
// roster push. Last-write-wins across devices.
type SettingsSnapshot struct {
	Settings map[string]string `json:"settings"`
}

func (SettingsSnapshot) Type() string { return TypeSettingsSnapshot }

// ConfigGet asks for the server's editable-config schema + values (wire §13).
// Payload-less; the reply is a ConfigSchema to the requesting client.
type ConfigGet struct{}

// ConfigPut sets one server-config key in foci.toml (wire §13). Scope "" is
// the global section; an agent id targets that agent's [[agents]] block.
// Value is the raw string the user typed — the server validates + quotes.
//
// For a mapObject section descriptor (type "mapObject": models, endpoints),
// the frame shape is instead an ENTRY edit, global scope only:
//
//	ConfigPut{Section: "models", Key: "<entry name>",
//	          Value: `{"model": "anthropic/claude-...", "cache_ttl": "5m"}`}
//
// Key is the entry's name (a bare TOML key: letters, digits, _, -); Value is
// a JSON object mapping sub-field keys (the descriptor's Fields) to
// display-form strings. The put creates the entry or merges into it —
// sub-fields it does not mention stay as written. A models create must set
// "model" non-empty. Refused with an error reply (and nothing written):
// names that aren't bare TOML keys, unknown sub-fields, values that do not
// fit their type, entries the file holds as inline/dotted tables rather than
// a [models.<name>] table, and any edit whose result would stop the server
// from starting.
type ConfigPut struct {
	Scope   string `json:"scope,omitempty"`
	Section string `json:"section"`
	Key     string `json:"key"`
	Value   string `json:"value"`
}

// ConfigUnset removes one explicitly-set server-config key (wire §13),
// reverting it to the inherited/default value. For a mapObject section
// (models, endpoints), the key instead addresses an ENTRY, global scope
// only: "<entry>" deletes the whole entry including its [S.<entry>.*]
// sub-tables, and "<entry>.<sub>" removes that one sub-field from the entry.
// Same refusals as the mapObject ConfigPut.
type ConfigUnset struct {
	Scope   string `json:"scope,omitempty"`
	Section string `json:"section"`
	Key     string `json:"key"`
}

// ServerRestart (app->server) requests a full server restart. Payload-less; the
// server runs the same restart path as the /restart command.
type ServerRestart struct{}

// ConfigSchema is the server's editable-config description (wire §13): every
// registry field plus one ConfigScope per editing surface (global first, then
// one per agent). Sent to the requester after ConfigGet, broadcast to every
// configEdit client after a successful edit; Error set (requester-only) on a
// failed edit, with values unchanged.
type ConfigSchema struct {
	Fields []ConfigFieldDesc `json:"fields"`
	Scopes []ConfigScope     `json:"scopes"`
	Error  string            `json:"error,omitempty"`
}

func (ConfigSchema) Type() string { return TypeConfigSchema }

// ConfigFieldDesc is one editable server-config field: its TOML address,
// wire type name ("string"/"int"/"float"/"bool"/"duration"), description,
// built-in default, and constraints.
type ConfigFieldDesc struct {
	Section     string   `json:"section"`
	Key         string   `json:"key"`
	ValueType   string   `json:"type"`
	Description string   `json:"description,omitempty"`
	Default     string   `json:"default,omitempty"`
	Min         *float64 `json:"min,omitempty"`
	Max         *float64 `json:"max,omitempty"`
	Choices     []string `json:"choices,omitempty"`
	// NeedsRestart: a change to this field only takes effect after a full
	// server restart (the value is captured at startup, not read live).
	NeedsRestart bool `json:"needsRestart"`
	// GlobalKey, on section=="agent" fields only, is the "section.key" address of
	// the GLOBAL field this per-agent field overrides (e.g. "agent_loop.max_tool_loops"
	// for "loop.max_tool_loops"). Empty = per-agent only, no global counterpart.
	GlobalKey string `json:"globalKey,omitempty"`
	// Fields, on type=="object[]" and type=="mapObject" descriptors, describes
	// the sub-fields of one entry: each array-of-tables element for object[]
	// (e.g. find/replace for message_transforms; the section's current entries
	// are a JSON array-of-objects at the scope's Values[section]), each named
	// entry for mapObject (e.g. model/context for models; the entries are a
	// JSON object-of-objects at Values[section]). Each carries its own
	// Key/ValueType/Description; see ConfigPut for the mapObject frame shape.
	// An object[] sub-field of type "map" ([[tts]] replacements, #2946) is a
	// string->string table: a JSON object inside its entry, both ways.
	Fields []ConfigFieldDesc `json:"fields,omitempty"`
}

// ConfigScope is one editing surface: the global config (ID "") or one
// agent's overrides. Values maps "section.key" → the effective value at the
// scope; Explicit lists the keys literally present in foci.toml there.
type ConfigScope struct {
	ID       string            `json:"id"`
	Label    string            `json:"label,omitempty"`
	Values   map[string]string `json:"values"`
	Explicit []string          `json:"explicit"`
}

// ConversationList re-requests the roster (payload-less).
type ConversationList struct{}

// Ping is the payload-less keepalive (payload-less).
type Ping struct{}

// ToolResult is the device's reply to a ToolInvoke. Carries the matching
// InvocationID so the server can correlate. Status is one of:
//   - "completed": the work finished; Output holds the JSON payload.
//   - "pending":   the work is still running after the server's sync window;
//     a later "completed"/"error" frame with the same id will follow.
//   - "error":     the work failed; Error is a short human-readable message.
//
// Fire-and-forget on the wire — NOT conversation-scoped, NOT retried. If the
// socket drops between invoke and result, the server-side tool call simply
// times out (the Tasker task may still finish on-device; its result is dropped).
type ToolResult struct {
	InvocationID string          `json:"invocationId"`
	Status       string          `json:"status"`
	Output       json.RawMessage `json:"output,omitempty"`
	Error        string          `json:"error,omitempty"`
}

// ToolResult.Status values. "pending" is a NON-terminal keepalive: the device
// emits it when a task overruns its own sync window, and a later "completed"/
// "error" frame with the same InvocationID follows. "completed"/"error" are
// terminal — the InvokeTool waiter returns on those.
const (
	ToolStatusCompleted = "completed"
	ToolStatusPending   = "pending"
	ToolStatusError     = "error"
)

// --- ULID (mirror Kotlin Ulid.kt) ---

const crockford = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

// NewULID generates a Crockford-base32 ULID: 48-bit millisecond timestamp +
// 80 bits of randomness, 26 chars, lexicographically sortable. Unique per
// sender stream, used for dedup and cross-frame references. The byte→symbol
// mapping is the canonical oklog/ulid layout (timestamp: 10 chars from the
// 48-bit ms; entropy: 16 chars from 10 random bytes), reproduced inline so the
// package stays dependency-free.
func NewULID() string {
	ms := uint64(time.Now().UnixMilli()) //nolint:gosec // unix-ms is always non-negative
	var r [10]byte
	_, _ = rand.Read(r[:])

	var out [26]byte
	// Timestamp: 48 bits → out[0:10] (top char carries only 3 significant bits).
	out[0] = crockford[(ms>>45)&0x1f]
	out[1] = crockford[(ms>>40)&0x1f]
	out[2] = crockford[(ms>>35)&0x1f]
	out[3] = crockford[(ms>>30)&0x1f]
	out[4] = crockford[(ms>>25)&0x1f]
	out[5] = crockford[(ms>>20)&0x1f]
	out[6] = crockford[(ms>>15)&0x1f]
	out[7] = crockford[(ms>>10)&0x1f]
	out[8] = crockford[(ms>>5)&0x1f]
	out[9] = crockford[ms&0x1f]
	// Entropy: 80 bits (r[0:10]) → out[10:26].
	out[10] = crockford[(r[0]&248)>>3]
	out[11] = crockford[((r[0]&7)<<2)|((r[1]&192)>>6)]
	out[12] = crockford[(r[1]&62)>>1]
	out[13] = crockford[((r[1]&1)<<4)|((r[2]&240)>>4)]
	out[14] = crockford[((r[2]&15)<<1)|((r[3]&128)>>7)]
	out[15] = crockford[(r[3]&124)>>2]
	out[16] = crockford[((r[3]&3)<<3)|((r[4]&224)>>5)]
	out[17] = crockford[r[4]&31]
	out[18] = crockford[(r[5]&248)>>3]
	out[19] = crockford[((r[5]&7)<<2)|((r[6]&192)>>6)]
	out[20] = crockford[(r[6]&62)>>1]
	out[21] = crockford[((r[6]&1)<<4)|((r[7]&240)>>4)]
	out[22] = crockford[((r[7]&15)<<1)|((r[8]&128)>>7)]
	out[23] = crockford[(r[8]&124)>>2]
	out[24] = crockford[((r[8]&3)<<3)|((r[9]&224)>>5)]
	out[25] = crockford[r[9]&31]
	return string(out[:])
}

// crockfordValue reverse-maps a byte to its 5-bit Crockford value, or -1 if
// it's not one of the 32 symbols NewULID emits (no case-folding / I-L-O
// aliasing — we only ever need to decode our own output).
func crockfordValue(c byte) int {
	i := strings.IndexByte(crockford, c)
	return i // strings.IndexByte already returns -1 on no match
}

// ULIDTime recovers the embedded millisecond timestamp from a ULID minted by
// NewULID (48-bit ms timestamp packed into the first 10 Crockford chars, high
// bits first). Returns false if id isn't a well-formed 26-char ULID over the
// Crockford alphabet — callers must treat that as "not a ULID", not guess a
// time.
func ULIDTime(id string) (time.Time, bool) {
	if len(id) != 26 {
		return time.Time{}, false
	}
	var ms uint64
	for i := 0; i < 10; i++ {
		v := crockfordValue(id[i])
		if v < 0 {
			return time.Time{}, false
		}
		ms = ms<<5 | uint64(v)
	}
	// Entropy half must also be valid Crockford, or this isn't one of ours.
	for i := 10; i < 26; i++ {
		if crockfordValue(id[i]) < 0 {
			return time.Time{}, false
		}
	}
	// ms is built from 10 Crockford 5-bit chunks, so it's capped at 2^50-1
	// regardless of input -- always well inside int64 range.
	return time.UnixMilli(int64(ms)), true //nolint:gosec // bounded to 50 bits, see above
}

// --- Depth mode (#2588) ---

// Depth-mode node states, as carried by DepthNode.State and DepthFeed.RootState.
const (
	DepthStateActive    = "active"    // a leaf the user may talk to
	DepthStateFanned    = "fanned"    // waiting on its own children; frozen in the client
	DepthStateReported  = "reported"  // reported once to its parent
	DepthStateDismissed = "dismissed" // dropped by the user
	DepthStateSide      = "side"      // done, then reopened: an isolated thread outside the tree
	DepthStateLost      = "lost"      // its branch could not be resumed after a restart
	DepthStateDropped   = "dropped"   // ended by a reset of the root
)

// DepthNode is one node of a depth-mode tree in a DepthFeed.
type DepthNode struct {
	LeafID string `json:"leafId"`
	// ConversationID is the leaf's own conversation (#2611): every leaf is a
	// real app conversation, hidden from the roster (ConversationInfo.DepthRootID)
	// and shown by the root's depth view. Empty for a node whose conversation is
	// not minted yet.
	ConversationID string `json:"conversationId,omitempty"`
	// ParentLeafID is the leaf this node was fanned out from; empty for a child
	// of the root conversation itself.
	ParentLeafID string `json:"parentLeafId,omitempty"`
	Title        string `json:"title"`
	Level        int    `json:"level"`
	State        string `json:"state"`
	// WaitingForUser: an active node with no turn running, so it is waiting on
	// the user (it asked something, or wants an answer).
	WaitingForUser bool `json:"waitingForUser,omitempty"`
	// AckPending: the user acknowledged it and its report has not landed yet
	// ("wrapping up…").
	AckPending bool `json:"ackPending,omitempty"`
	// LastLine is the node's latest message to the user, in full.
	LastLine string `json:"lastLine,omitempty"`
	// ReportPreview is the start of the node's report, once done.
	ReportPreview string `json:"reportPreview,omitempty"`
	// CostText is the node's spend so far, e.g. "$0.31"; empty = unknown.
	CostText  string `json:"costText,omitempty"`
	UpdatedMs int64  `json:"updatedMs,omitempty"`
}

// DepthFeed is the whole depth-mode tree of the root conversation
// ConversationID (#2588). RootState is the root's own state ("fanned" while
// any fan-out of it is open, else "active"). Nodes lists every node at every
// level, flat; an empty list means there is no tree.
type DepthFeed struct {
	ConversationID string      `json:"conversationId"`
	RootState      string      `json:"rootState"`
	Nodes          []DepthNode `json:"nodes"`
}

func (DepthFeed) Type() string { return TypeDepthFeed }

// DepthAck is the feed's Ack on leaf LeafID of conversation ConversationID.
type DepthAck struct {
	ConversationID string `json:"conversationId"`
	LeafID         string `json:"leafId"`
}

// DepthDismiss is the feed's Dismiss on leaf LeafID of conversation
// ConversationID; on a node that fanned out it dismisses its unreported
// descendants too.
type DepthDismiss struct {
	ConversationID string `json:"conversationId"`
	LeafID         string `json:"leafId"`
}
