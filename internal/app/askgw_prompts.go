package app

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"foci/internal/fap"
	"foci/internal/platform"
	"foci/internal/question"
)

// Ask-gateway prompts (#2707). A question an external App asks through
// foci's askgw (e.g. an aisudo sudo approval) belongs to no agent, so on the
// app it is not posted into any conversation: the hub holds the pending set
// and mirrors it WHOLE to every socket as fap.AskgwPrompts — on each change
// and after each hello. The app shows the first as a blocking dialog over
// whatever is on screen. The first answer from any device wins; the next
// snapshot closes the dialog on the others.

// askgwPrompt is one pending prompt: the frame the app renders, plus the
// callback that resolves it when a choice is tapped.
type askgwPrompt struct {
	frame    fap.AskgwPrompt
	onAnswer func(AppAnswer)
}

// featureAskgwPrompts is the ClientHello feature a client advertises when it
// renders askgw.prompts (#2707). Only such sockets are sent the frame: an
// older client would raise its "update needed" warning on every hello.
const featureAskgwPrompts = "askgwPrompts"

// featureAskgwValueInput is the ClientHello feature a client advertises when
// its askgw dialog renders a prompt's ValueInput step (#3090). A prompt with
// one is sent only to such sockets: an older dialog would show its choices
// and answer without the value.
const featureAskgwValueInput = "askgwValueInput"

// featureAskgwPicture is the ClientHello feature a client advertises when its
// askgw dialog shows a prompt's Picture (#3572). An older dialog would take an
// approval without the picture.
const featureAskgwPicture = "askgwPicture"

// featureSignedApproval is the ClientHello feature a client advertises when it
// shows a prompt's Statement and signs it (#3583). An older dialog would show
// buttons whose answer counts for nothing.
const featureSignedApproval = "signedApproval"

// askgwNeeds lists the features a client needs to show f.
func askgwNeeds(f fap.AskgwPrompt) []string {
	needs := []string{featureAskgwPrompts}
	if f.ValueInput != nil {
		needs = append(needs, featureAskgwValueInput)
	}
	if f.Picture != nil {
		needs = append(needs, featureAskgwPicture)
	}
	if f.Statement != "" || f.Registered != nil {
		needs = append(needs, featureSignedApproval)
	}
	return needs
}

// askgwPromptSet is the hub's pending askgw prompts, in arrival order.
type askgwPromptSet struct {
	mu    sync.Mutex
	order []string
	byID  map[string]*askgwPrompt

	// sendMu orders the snapshots on the wire: held from taking a snapshot
	// until it is queued on every socket, so a slower older snapshot can never
	// land after a newer one and resurrect a closed dialog.
	sendMu sync.Mutex
}

// put adds or replaces the prompt id. A replaced prompt keeps its place.
func (s *askgwPromptSet) put(id string, p *askgwPrompt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.byID == nil {
		s.byID = make(map[string]*askgwPrompt)
	}
	if _, ok := s.byID[id]; !ok {
		s.order = append(s.order, id)
	}
	s.byID[id] = p
}

// take removes and returns the prompt id, or nil when it is not pending. Only
// the caller that gets it non-nil may act on it (claim-under-lock).
func (s *askgwPromptSet) take(id string) *askgwPrompt {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.removeLocked(id)
}

// takeIfValid is take, but only when the answer fits the prompt: data is one
// of its choices (or its ValueInput's cancel), a value comes exactly with the
// ValueInput choice, and a signature exactly with the choice that grants a
// Statement. An answer carrying anything else must not consume the
// prompt: its owner could not resolve it and would hang until its timeout.
// known reports whether id was pending at all.
func (s *askgwPromptSet) takeIfValid(r fap.AskgwResponse) (p *askgwPrompt, known bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cur, ok := s.byID[r.PromptID]
	if !ok {
		return nil, false
	}
	if validAnswer(cur.frame, r) {
		return s.removeLocked(r.PromptID), true
	}
	return nil, true
}

// validAnswer reports whether r is an answer f can take.
func validAnswer(f fap.AskgwPrompt, r fap.AskgwResponse) bool {
	data, value := r.Data, r.Value
	if (r.Signed != nil) != (f.Statement != "" && data != question.CancelData) {
		return false
	}
	if vi := f.ValueInput; vi != nil {
		switch data {
		case vi.Choice:
			return value != ""
		case vi.CancelData:
			return value == ""
		}
	}
	if value != "" {
		return false
	}
	for _, c := range f.Choices {
		if c.Data == data {
			return true
		}
	}
	return false
}

// removeLocked deletes id and returns it (nil when absent). s.mu must be held.
func (s *askgwPromptSet) removeLocked(id string) *askgwPrompt {
	p, ok := s.byID[id]
	if !ok {
		return nil
	}
	delete(s.byID, id)
	for i, o := range s.order {
		if o == id {
			s.order = append(s.order[:i], s.order[i+1:]...)
			break
		}
	}
	return p
}

// snapshot is the frame listing every pending prompt, oldest first. Prompts
// is never nil: an empty list is the "close any dialog" signal. A prompt that
// can says no to is left out (a client that cannot show all of it).
func (s *askgwPromptSet) snapshot(can func(needs []string) bool) fap.AskgwPrompts {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]fap.AskgwPrompt, 0, len(s.order))
	for _, id := range s.order {
		f := s.byID[id].frame
		if !can(askgwNeeds(f)) {
			continue
		}
		out = append(out, f)
	}
	return fap.AskgwPrompts{Prompts: out}
}

// presentAskgw makes id a pending prompt on every device and wakes the
// offline ones. onChoice receives the tapped choice's Data, once. It refuses
// (false, nothing registered) when no device could show the prompt — see
// askgwReachable — so the caller posts it to the agent chat instead: an askgw
// question (a sudo approval) must never be invisible.
//
// host is the host the ask came from (#2800), which the dialog shows; empty
// when unknown.
// source is the App that asked (askgw frame Source, #3156); it rides on the
// frame for the desktop owner check. Empty when unknown.
// noWait drops the app's wait before it takes a choice (fap.AskgwPrompt.NoWait).
func (h *Hub) presentAskgw(id, header, text, host, source string, noWait bool, buttons []platform.ButtonChoice, onChoice func(data string)) bool {
	if !h.askgwReachable([]string{featureAskgwPrompts}) {
		if h.tokens.askgwSeenSinceStart() {
			appLog.Infof("askgw: no device can show prompt %s (none connected or push-wakeable with %s), falling back to the agent chat", id, featureAskgwPrompts)
		} else {
			appLog.Infof("askgw: no device can show prompt %s (no device has advertised %s since this gateway started, in a hello or in the saved push registry), falling back to the agent chat", id, featureAskgwPrompts)
		}
		return false
	}
	h.putAskgw(fap.AskgwPrompt{PromptID: id, Header: header, Text: text, Host: host, Source: source, NoWait: noWait, Choices: askgwChoices(buttons)},
		func(a AppAnswer) {
			if onChoice != nil {
				onChoice(a.Data)
			}
		})
	return true
}

// askgwChoices turns buttons into dialog choices.
func askgwChoices(buttons []platform.ButtonChoice) []fap.Choice {
	choices := make([]fap.Choice, 0, len(buttons))
	for _, b := range buttons {
		if b.Toggle != nil {
			continue // a non-terminal toggle has no meaning in a one-shot dialog
		}
		choices = append(choices, fap.Choice{Label: b.Label, Data: b.Data, Row: b.Row, Description: b.Description})
	}
	return choices
}

// putAskgw registers f as pending, sends the new set and wakes the offline
// devices that can show it.
func (h *Hub) putAskgw(f fap.AskgwPrompt, onAnswer func(AppAnswer)) {
	h.askgw.put(f.PromptID, &askgwPrompt{frame: f, onAnswer: onAnswer})
	h.broadcastAskgw()
	if h.pusher != nil {
		h.pusher.notifyAskgw(f.PromptID, askgwPreview(f.Header, f.Text), h.connectedDeviceIDs(), askgwNeeds(f))
	}
}

// presentAppPrompt shows an app-only prompt (#3090: an agent's secret
// request) in the same app-wide dialog as askgw prompts. Unlike presentAskgw
// there is no chat fallback: it returns an error naming why no device can
// show it, and registers nothing. Only devices that can show all of it (its
// value step, its picture) count.
func (h *Hub) presentAppPrompt(p AppPrompt) error {
	f := fap.AskgwPrompt{PromptID: p.ID, Header: p.Header, Text: p.Text, Warning: p.Warning, NoWait: p.NoWait,
		Choices: askgwChoices(p.Buttons), ValueInput: p.Value, Statement: p.Statement, Registered: p.Registered}
	if p.Picture != nil {
		f.Picture = &fap.AskgwPicture{Width: p.Picture.Width, Height: p.Picture.Height}
	}
	if needs := askgwNeeds(f); !h.askgwReachable(needs) {
		if slices.Contains(needs, featureSignedApproval) {
			return errors.New("no device can show the request: it needs a version of the foci app that signs approvals. The user has to update the foci app on the phone or the Mac, open it once, and try again")
		}
		return fmt.Errorf("no foci app device can show it: none is connected or push-wakeable with an app build that advertises %s (update the app, or open it if it has not connected since the gateway started)", needs[len(needs)-1])
	}
	if p.Picture != nil {
		blob, err := h.blobs.putBytes(p.Picture.JPEG, "image", "picture.jpg", "image/jpeg")
		if err != nil {
			return fmt.Errorf("store the picture: %w", err)
		}
		f.Picture.BlobID = blob.id
	}
	h.putAskgw(f, p.OnAnswer)
	return nil
}

// askgwReachable reports whether at least one device can show a prompt with
// these needs (askgwNeeds) now or when woken: a live socket whose hello
// advertised them, or (push configured) an offline device with a push token
// whose latest hello did. Only old-build devices, or none at all, means false.
func (h *Hub) askgwReachable(needs []string) bool {
	for _, c := range h.snapshotClients() {
		if c.advertised(needs) {
			return true
		}
	}
	return h.pusher != nil && len(h.tokens.askgwTargetsExcluding(needs, h.connectedDeviceIDs())) > 0
}

// closeAskgw withdraws id (cancelled, timed out). Reports whether it was
// pending; only then does every device hear the new set.
func (h *Hub) closeAskgw(id string) bool {
	p := h.askgw.take(id)
	if p == nil {
		return false
	}
	h.dropPicture(p)
	h.broadcastAskgw()
	return true
}

// dropPicture deletes the picture of a prompt that is over.
func (h *Hub) dropPicture(p *askgwPrompt) {
	if p.frame.Picture != nil {
		h.blobs.remove(p.frame.Picture.BlobID)
	}
}

// handleAskgwResponse resolves the prompt a device answered. An answer for a
// prompt no longer pending (answered on another device, cancelled, timed out)
// or carrying an unknown choice is dropped, and the sender gets the current
// set so its stale dialog closes.
func (h *Hub) handleAskgwResponse(client *wsClient, f fap.AskgwResponse) {
	p, known := h.askgw.takeIfValid(f)
	device := client.device()
	if p == nil {
		if known {
			// Never log f.Value: it is a secret typed in a value step.
			appLog.Warnf("askgw: response for prompt %s from device=%s carries an answer it cannot take (choice %q, value given: %t), ignored", f.PromptID, device, f.Data, f.Value != "")
		} else {
			appLog.Infof("askgw: response for prompt %s from device=%s no longer pending, ignored", f.PromptID, device)
		}
		h.pushAskgw(client)
		return
	}
	h.dropPicture(p)
	logAskgwAnswer(device, client.ip, f, p.frame.NoWait)
	// The callback may present the ask's next question (a new prompt id)
	// synchronously; the broadcast after it carries both changes at once.
	if p.onAnswer != nil {
		p.onAnswer(AppAnswer{Data: f.Data, Value: f.Value, Signed: f.Signed})
	}
	h.broadcastAskgw()
}

// broadcastAskgw sends the current pending set to every capable socket.
func (h *Hub) broadcastAskgw() {
	h.askgw.sendMu.Lock()
	defer h.askgw.sendMu.Unlock()
	for _, c := range h.snapshotClients() {
		if askgwCapable(c) {
			c.sendRaw(h.askgw.snapshot(c.advertised))
		}
	}
}

// pushAskgw sends the pending set to one socket: a just-connected one, or one
// whose answer was stale. Sent even when empty, so a device that missed a
// close while offline drops its dialog.
func (h *Hub) pushAskgw(client *wsClient) {
	if !askgwCapable(client) {
		return
	}
	h.askgw.sendMu.Lock()
	defer h.askgw.sendMu.Unlock()
	client.sendRaw(h.askgw.snapshot(client.advertised))
}

// askgwCapable reports whether c's hello advertised featureAskgwPrompts.
func askgwCapable(c *wsClient) bool { return c.advertised([]string{featureAskgwPrompts}) }

// advertised reports whether c's hello advertised every one of features.
func (c *wsClient) advertised(features []string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, f := range features {
		if _, ok := c.features[f]; !ok {
			return false
		}
	}
	return true
}

// askgwPreviewMax bounds the wake push's preview, in runes.
const askgwPreviewMax = 140

// askgwPreview is the one-line notification text for a prompt: its header
// and the body's whitespace-collapsed text, truncated.
func askgwPreview(header, text string) string {
	s := strings.Join(strings.Fields(text), " ")
	if header != "" {
		s = header + ": " + s
	}
	if r := []rune(s); len(r) > askgwPreviewMax {
		s = string(r[:askgwPreviewMax-1]) + "…"
	}
	return s
}

// askgwMinFocusedMs is the shortest focus time a current app reports with an
// answer to a prompt that keeps the wait: its dialog takes no choice until it has held window focus this long
// (#3156, the app's ASKGW_ARM_DELAY_MS).
const askgwMinFocusedMs = 3000

// logAskgwAnswer records which device answered an askgw prompt, from where, and
// how (#3156): the answer arrived as an askgw.response frame, which only the
// app's dialog sends on a tapped choice, with the time the dialog had held
// focus. A sudo approval nobody remembers making is traced from this line.
// An answer reporting less focus than the app's arm delay is logged at WARN:
// the app's guard did not hold (a noWait prompt has no such guard). Never logs f.Value (a secret).
func logAskgwAnswer(device, ip string, f fap.AskgwResponse, noWait bool) {
	if f.FocusedMs == nil {
		appLog.Infof("askgw: prompt %s answered by device=%s ip=%s action=dialog-choice choice=%q focused=unknown (app build predates #3156)", f.PromptID, device, ip, f.Data)
		return
	}
	if !noWait && *f.FocusedMs < askgwMinFocusedMs {
		appLog.Warnf("askgw: prompt %s answered by device=%s ip=%s action=dialog-choice choice=%q focused=%dms, under the app's %dms arm delay", f.PromptID, device, ip, f.Data, *f.FocusedMs, askgwMinFocusedMs)
		return
	}
	appLog.Infof("askgw: prompt %s answered by device=%s ip=%s action=dialog-choice choice=%q focused=%dms", f.PromptID, device, ip, f.Data, *f.FocusedMs)
}
