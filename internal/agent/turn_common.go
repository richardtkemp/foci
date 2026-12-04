package agent

import (
	"context"
	"strings"
	"time"

	"foci/internal/platform"
)

// turnTextParts holds the common text components assembled for any turn,
// regardless of whether it's sent via the API or delegated transport.
// Nudges are NOT included — each transport handles nudge injection
// separately via TurnContract.InjectNudges.
type turnTextParts struct {
	MetaPrefix      string
	LateNote        string // input a usage hold held is delivered late (#3360)
	Reminders       string
	StateDashboard  string
	AttachmentPaths string
	UserTexts       []string // texts[0] is primary, texts[1:] are follow-ups
}

// composeTurnText assembles the common text parts for a turn. Used by both
// the traditional API path (which converts these to content blocks) and the
// delegated path (which joins them into a single prompt string).
func (a *Agent) composeTurnText(ctx context.Context, sessionKey string, turnModel string, texts []string, attachments []platform.Attachment) turnTextParts {
	// Prefer the platform receipt time so queued/steered messages render the
	// time the user actually sent them. Fall back to wall clock for
	// system-initiated turns (cron, keepalive, etc.).
	now := ReceivedAtFromContext(ctx)
	if now.IsZero() {
		now = time.Now()
	}
	sm := a.snapshotSessionMeta(sessionKey)
	trigger := TriggerFromContext(ctx)
	platName := triggerToPlatform(trigger)

	var p turnTextParts

	// The statusline template owns both the [meta] and [state] lines (#831).
	// Empty config falls back to the default template; a custom one may
	// include it with {default}. The whole rendered block goes
	// into MetaPrefix; StateDashboard stays empty (the [state] line, if any, is
	// inside the rendered template).
	p.MetaPrefix = a.renderStatusline(ctx, expandStatuslineTemplate(a.statusline(platName)), statuslineInputs{
		now:        now,
		model:      turnModel,
		platform:   platName,
		sm:         &sm,
		agent:      a,
		sessionKey: sessionKey,
	})
	p.LateNote = a.takeLateNote(sessionKey)
	p.Reminders = a.collectReminders(sessionKey)

	p.AttachmentPaths = attachmentPathNotes(attachments)

	p.UserTexts = texts
	return p
}

// attachmentPathNotes renders one "[<label> saved to: <path>]" line per
// attachment saved to disk, or "" when none was. Shared by composeTurnText
// and the mid-turn attachment steer (steerInject).
func attachmentPathNotes(attachments []platform.Attachment) string {
	var parts []string
	for _, att := range attachments {
		if att.SavedPath != "" {
			parts = append(parts, "["+labelForMIME(att.MimeType)+" saved to: "+att.SavedPath+"]")
		}
	}
	return strings.Join(parts, "\n")
}

// JoinPrompt joins all non-empty parts into a single prompt string.
// Used by the delegated path.
//
// Parts are separated by a BLANK LINE, not a single newline. On the API path
// every part is its own ContentBlock, so the structure is explicit; flat text
// has to carry that structure itself, and a lone "\n" does not — it makes the
// injected header and the human's first line indistinguishable.
//
// That is not hypothetical. The default statusline is
//
//	[meta] time={time} gap={gap} model={model} via={via}\n[state] {state}\n[ask] {ask}
//
// and an all-empty placeholder line is dropped, so with no pending ask the
// user's text landed directly beneath "[state] …". coach — whose MEMORY.md
// tells it to expect a "yesterday" line in the state block — read Dick's
// "Yesterday: social yes, drive 3, …" as part of [state] and reported the
// message as EMPTY, twice (#1627). Short, structured user messages are the
// worst case, and they are exactly what a habit-tracking agent receives.
//
// "\n\n" is already the separator this package uses everywhere else a distinct
// block is prepended to the prompt (first-run message, branch orientation, the
// nudge/user boundary — all in turn_delegated.go); the single "\n" here was the
// outlier. Cost is one newline per boundary.
func (p turnTextParts) JoinPrompt() string {
	var parts []string
	if p.MetaPrefix != "" {
		parts = append(parts, p.MetaPrefix)
	}
	if p.LateNote != "" {
		parts = append(parts, p.LateNote)
	}
	if p.Reminders != "" {
		parts = append(parts, p.Reminders)
	}
	if p.StateDashboard != "" {
		parts = append(parts, p.StateDashboard)
	}
	if p.AttachmentPaths != "" {
		parts = append(parts, p.AttachmentPaths)
	}
	if len(p.UserTexts) > 0 {
		parts = append(parts, p.UserTexts[0])
		for _, t := range p.UserTexts[1:] {
			parts = append(parts, "[follow-up] "+t)
		}
	}
	return strings.Join(parts, "\n\n")
}
