package platform

import (
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ButtonCallback is called when an interactive message button is pressed.
// Receives the chosen button. Returns the text to replace the message with
// (empty string = no edit).
type ButtonCallback func(choice ButtonChoice) string

// expiredInteractiveText replaces an interactive message that auto-expired
// before the user responded.
const expiredInteractiveText = "⌛ This request expired."

// ConnResolver lazily resolves the live Connection for a prompt at fire time.
// Storing a resolver — rather than a Connection captured at registration — keeps
// an interactive callback correct when the connection comes and goes: a platform
// reconnect, or a restart where the callback is re-registered (from persisted
// state) before the platform connection is back up. It is re-invoked on each
// proactive edit, so a prompt that lives up to its 24h expiry never edits through
// a stale handle. A resolver may legitimately return nil (no connection yet); the
// caller treats that as "skip the proactive edit", never as a fatal error.
type ConnResolver func() Connection

// interactiveMsg stores the state for an active interactive message.
type interactiveMsg struct {
	resolve  ConnResolver // lazily resolves the connection for later proactive edits; nil = none
	msgID    string       // platform-side message ID, used by CancelInteractiveMessage / expiry
	baseText string       // prompt body without any toggled-in extra content
	buttons  []ButtonChoice
	shown    map[int]bool // btnIdx → whether its toggle content is currently revealed
	callback ButtonCallback
	onExpire func() // resolves the upstream waiter on expiry (e.g. deny to CC); nil = no-op
	created  time.Time
	// keep exempts the prompt from the expiry sweep (KeepInteractive): its
	// owner moves or withdraws it itself.
	keep bool
}

// buttonSender resolves the current connection and returns it as a ButtonSender,
// or nil when there is no live connection or it can't render buttons. Proactive
// edits (cancel/expiry) call this at fire time so they act on the connection that
// is live now, not one captured when the prompt was first registered.
func (m *interactiveMsg) buttonSender() ButtonSender {
	if m.resolve == nil {
		return nil
	}
	if c := m.resolve(); c != nil {
		if bs, ok := c.(ButtonSender); ok {
			return bs
		}
	}
	return nil
}

var (
	imMu    sync.Mutex
	imStore = make(map[string]*interactiveMsg) // promptID → msg
)

// SendInteractiveMessageWithID sends a message with buttons via the connection
// resolve returns, keyed by the caller-supplied id. When a button is pressed, cb
// is called and the message is edited with the return value. Falls back to plain
// text if the connection doesn't support ButtonSender. Callback is auto-expired
// after 24h. Returns the platform-side message id of the posted message (empty on
// the plain-text fallback), so the caller can persist it and address the message
// for later cancel/expiry edits — including after a restart.
//
// resolve is stored, not its result: later proactive edits re-invoke it so they
// act on the connection that is live then (see ConnResolver). It is called once
// here for the initial send; if it returns nil there is no connection to post
// through and an error is returned.
//
// The caller is responsible for uniqueness of id — typically a CC requestID (a
// UUID), which both ensures uniqueness and lets later CancelInteractiveMessage
// calls find the message without maintaining an extra reqID→promptID map.
//
// If id collides with an existing entry in the store, the older entry is
// overwritten silently.
//
// onExpire (may be nil) is invoked if the prompt auto-expires unanswered (see
// CleanupExpiredInteractive) — callers use it to resolve the upstream waiter,
// e.g. send a denial to CC, so an unanswered prompt doesn't orphan the turn.
//
// header is an optional title shown on connections that support it (app). It
// is ignored by Telegram/Discord. Pass "" when not applicable.
func SendInteractiveMessageWithID(resolve ConnResolver, id, header, text string, buttons []ButtonChoice, cb ButtonCallback, onExpire func()) (string, error) {
	conn := resolve()
	if conn == nil {
		return "", fmt.Errorf("no connection to present interactive message %q", id)
	}
	// Set the header before sending (app-only; Telegram/Discord don't
	// implement InteractiveHeaderSetter and ignore it). question.FormatText
	// bakes the same header into text as a bold leading line — the only way
	// Telegram/Discord (no header UI) ever show it — so a header-capable
	// connection would otherwise render it TWICE: once as the title, once as
	// the body's first line (e.g. an askgw-relayed sudo approval showing
	// "Sudo" on two consecutive lines, #1397). Strip that embedded line here,
	// once we know this connection displays the header separately; text is
	// left untouched for connections that don't (their only copy).
	if header != "" {
		if hs, ok := conn.(InteractiveHeaderSetter); ok {
			hs.SetInteractiveHeader(id, header)
			text = stripEmbeddedHeader(header, text)
		}
	}
	bs, ok := conn.(ButtonSender)
	if !ok {
		// Fallback: plain text with numbered choices.
		var lines []string
		for i, b := range buttons {
			lines = append(lines, fmt.Sprintf("%d. %s", i+1, b.Label))
		}
		return "", conn.SendText(text + "\n\n" + strings.Join(lines, "\n") + "\n\nReply with your choice.")
	}

	// Reserve the slot before sending so the callback router can find it
	// even if the response races with the send returning. msgID is
	// backfilled below once SendTextWithButtons returns it.
	imMu.Lock()
	imStore[id] = &interactiveMsg{
		resolve:  resolve,
		baseText: text,
		buttons:  buttons,
		callback: cb,
		onExpire: onExpire,
		created:  time.Now(),
	}
	imMu.Unlock()

	msgID, err := bs.SendTextWithButtons(text, imEncodeButtons(id, buttons), "im:")
	if err != nil {
		// Clean up on failure.
		imMu.Lock()
		delete(imStore, id)
		imMu.Unlock()
		return "", err
	}

	// Backfill msgID for later edits (e.g. CancelInteractiveMessage).
	imMu.Lock()
	if m, ok := imStore[id]; ok {
		m.msgID = msgID
	}
	imMu.Unlock()
	return msgID, nil
}

// stripEmbeddedHeader removes the leading bold header line that
// question.FormatText bakes into text — "**<header>**\n\n" for a single
// question, or "**<header>** (i/n)\n\n" for a sequential multi-question ask —
// when header will ALSO be shown separately (see the SetInteractiveHeader
// call site above). Only strips a line that exactly matches header, followed
// by nothing or a "(i/n)" counter, then a blank line; any other shape is left
// untouched so real content starting with "**<header>**" is never eaten.
func stripEmbeddedHeader(header, text string) string {
	prefix := "**" + header + "**"
	if !strings.HasPrefix(text, prefix) {
		return text
	}
	rest := text[len(prefix):]
	nl := strings.Index(rest, "\n\n")
	if nl < 0 {
		return text
	}
	between := rest[:nl]
	if between != "" && !isCounterSuffix(between) {
		return text
	}
	return rest[nl+2:]
}

// StripEmbeddedHeader is stripEmbeddedHeader for a surface outside this
// package that also shows header separately from text (the app's askgw
// dialog, #2707).
func StripEmbeddedHeader(header, text string) string {
	return stripEmbeddedHeader(header, text)
}

// isCounterSuffix reports whether s is a FormatText sequential-question
// counter suffix of the form " (<digits>/<digits>)".
func isCounterSuffix(s string) bool {
	if !strings.HasPrefix(s, " (") || !strings.HasSuffix(s, ")") {
		return false
	}
	num, den, ok := strings.Cut(s[2:len(s)-1], "/")
	if !ok || num == "" || den == "" {
		return false
	}
	isDigits := func(s string) bool {
		for _, r := range s {
			if r < '0' || r > '9' {
				return false
			}
		}
		return true
	}
	return isDigits(num) && isDigits(den)
}

// imEncodeButtons rewrites each button's callback Data to the routing token
// "<promptID>:<index>" (the "im:" prefix is added by the platform sender),
// preserving Label/Row/Description/Toggle so re-rendered keyboards stay
// consistent with the send path.
func imEncodeButtons(id string, buttons []ButtonChoice) []ButtonChoice {
	out := make([]ButtonChoice, len(buttons))
	for i, b := range buttons {
		out[i] = ButtonChoice{
			Label:       b.Label,
			Data:        id + ":" + strconv.Itoa(i),
			Row:         b.Row,
			Description: b.Description,
			Toggle:      b.Toggle,
		}
	}
	return out
}

// RestoreInteractiveCallback re-registers an interactive message's callback after
// a restart, binding it to buttons the platform already displays (the message and
// its inline keyboard survive on the platform's servers across a foci restart;
// only foci's in-memory routing entry was lost). id must equal the promptID the
// buttons were originally created with so their "im:<id>:<idx>" callback data
// routes back here, and buttons must be the same slice in the same order so the
// index carried by each button still resolves to the right choice.
//
// msgID is the platform-side message id, used ONLY for proactive edits
// (CancelInteractiveMessage / expiry); pass "" if unknown — click-driven edits use
// the message reference carried by the incoming callback, so routing and the
// "✅ <label>" edit both work without it. When the original msgID is persisted and
// passed here, a restored prompt is fully first-class: cancel and expiry can edit
// it too. resolve lazily provides the connection for those proactive edits and may
// be nil (edits are then skipped) or return nil at restore time (the connection
// isn't up yet) — it is re-invoked at fire time, by then the connection is live.
// created carries the original post time so the existing expiry sweep measures the
// 24h lifetime from the real start, not from the restart.
//
// If id collides with an existing entry it is overwritten (matching the
// send-path's last-writer-wins semantics).
func RestoreInteractiveCallback(id, msgID string, resolve ConnResolver, buttons []ButtonChoice, cb ButtonCallback, onExpire func(), created time.Time) {
	imMu.Lock()
	imStore[id] = &interactiveMsg{
		resolve:  resolve,
		msgID:    msgID,
		buttons:  buttons,
		callback: cb,
		onExpire: onExpire,
		created:  created,
	}
	imMu.Unlock()
}

// CancelInteractiveMessage edits the message identified by id to finalText
// (with no buttons) and removes its callback so subsequent clicks become
// no-ops. Idempotent: returns nil if id is unknown (already responded to,
// already cancelled, or never existed).
//
// Used to disable inline keyboards when an upstream event makes the prompt
// moot — for example, when CC cancels a permission request after an
// interrupt aborted the in-flight tool execution.
func CancelInteractiveMessage(id string, finalText string) error {
	imMu.Lock()
	msg, ok := imStore[id]
	if ok {
		delete(imStore, id)
	}
	imMu.Unlock()
	if !ok {
		return nil
	}
	// Racy edge: cancel arrived between reserve and msgID backfill.
	// The store entry is gone (so future clicks are no-ops), but we
	// can't edit the message because we don't have its ID yet. The
	// orphan keyboard window is bounded by SendTextWithButtons latency.
	bs := msg.buttonSender()
	if bs == nil || msg.msgID == "" {
		return nil
	}
	return bs.EditMessageText(msg.msgID, finalText)
}

// KeepInteractive exempts the prompt id from the expiry sweep
// (CleanupExpiredInteractive): it stays answerable until it is answered or
// cancelled. For a request that must never be lost, whose owner moves it on
// its own schedule (a scheduled check's approval, #3504). Reports whether id
// was found.
func KeepInteractive(id string) bool {
	imMu.Lock()
	defer imMu.Unlock()
	m, ok := imStore[id]
	if ok {
		m.keep = true
	}
	return ok
}

// HandleInteractiveCallback processes a button press for an interactive message.
// callbackData is the full callback data string (with "im:" prefix already stripped).
// Returns the edit text, the chosen button's Data, and whether the callback was found.
func HandleInteractiveCallback(callbackData string) (editText, choiceData string, ok bool) {
	// Format: "<promptID>:<buttonIndex>"
	parts := strings.SplitN(callbackData, ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	promptID := parts[0]
	btnIdx, err := strconv.Atoi(parts[1])
	if err != nil {
		return "", "", false
	}

	imMu.Lock()
	msg, found := imStore[promptID]
	if !found || btnIdx < 0 || btnIdx >= len(msg.buttons) {
		imMu.Unlock()
		return "", "", false
	}

	// Non-terminal toggle: flip the revealed state, re-render the prompt in
	// place (keeping every button), and leave the registration live so the
	// Allow/Deny buttons still resolve. The edit is performed here — the
	// caller sees editText="" and does no further edit.
	if choice := msg.buttons[btnIdx]; choice.Toggle != nil {
		if msg.shown == nil {
			msg.shown = make(map[int]bool)
		}
		shown := !msg.shown[btnIdx]
		msg.shown[btnIdx] = shown
		if shown {
			msg.buttons[btnIdx].Label = choice.Toggle.HideLabel
		} else {
			msg.buttons[btnIdx].Label = choice.Toggle.ShowLabel
		}
		body := msg.baseText
		if shown {
			body = msg.baseText + "\n\n" + choice.Toggle.ExtraBody
		}
		bs := msg.buttonSender()
		mid := msg.msgID
		reButtons := imEncodeButtons(promptID, msg.buttons)
		imMu.Unlock()
		if bs != nil && mid != "" {
			if err := bs.EditMessageWithButtons(mid, body, reButtons, "im:"); err != nil {
				interactiveLog.Warnf("toggle edit %s: %v", mid, err)
			}
		}
		return "", choice.Data, true
	}

	delete(imStore, promptID) // one-shot: remove after handling
	choice := msg.buttons[btnIdx]
	imMu.Unlock()
	edit := ""
	if msg.callback != nil {
		edit = msg.callback(choice)
	}
	return edit, choice.Data, true
}

// CleanupExpiredInteractive removes interactive message callbacks older than
// maxAge. For each expired prompt it resolves the upstream waiter via onExpire
// (e.g. a denial to CC, so a turn blocked in WaitForPermission doesn't orphan)
// and edits the message to show it expired — or, on a connection that implements
// InteractiveRemover (the app), deletes it outright. Called periodically from a
// background goroutine.
func CleanupExpiredInteractive(maxAge time.Duration) {
	cutoff := time.Now().Add(-maxAge)
	imMu.Lock()
	var expired []*interactiveMsg
	for id, msg := range imStore {
		if !msg.keep && msg.created.Before(cutoff) {
			expired = append(expired, msg)
			delete(imStore, id)
		}
	}
	imMu.Unlock()

	// Resolve and edit outside the lock: onExpire and EditMessageText may call
	// back into the platform/agent layers, and we must not hold imMu across
	// those (CancelInteractiveMessage and the callback router both take it).
	for _, msg := range expired {
		if msg.onExpire != nil {
			msg.onExpire()
		}
		bs := msg.buttonSender()
		if bs == nil || msg.msgID == "" {
			continue
		}
		// A connection that can delete the prompt does so: an expired question
		// disappears rather than lingering as "expired" (#2080/#1868).
		if r, ok := bs.(InteractiveRemover); ok {
			if err := r.RemoveInteractive(msg.msgID); err != nil {
				interactiveLog.Warnf("remove expired message %s: %v", msg.msgID, err)
			}
			continue
		}
		if err := bs.EditMessageText(msg.msgID, expiredInteractiveText); err != nil {
			interactiveLog.Warnf("edit expired message %s: %v", msg.msgID, err)
		}
	}
}
