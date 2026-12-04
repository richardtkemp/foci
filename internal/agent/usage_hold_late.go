package agent

import (
	"fmt"
	"time"
)

// Late delivery after a usage hold (#3360).
//
// A usage hold can hold a session's input for a day (seen 3-4 Dec 2026 on
// the work Mac: a depth leaf's send_to_spawner messages and [SPAWN RESULT]s
// waited 26 h for the lift). When that input finally runs, the session's
// model must know it is old: a spawn's "suite done, slot released" from
// yesterday is not news about now. Dick 2026-12-04 20:10 (Q29, "Wait, but
// notify"): the held session is told, when its held messages are delivered,
// that they were sent while its account was on a usage hold and are being
// delivered late.
//
// How:
//   - Envelope.usageHeldAt is stamped the first time the usage hold holds an
//     input (a user message parkUsageHeld parks, an injection the hold
//     parks, or one a release walk keeps because the hold holds it). It is
//     stored with the held record (usageHeldRecord.HeldAt), so a restart
//     keeps it.
//   - When such input runs (runInject, releaseUsageHeld) the worker leaves
//     a one-shot note for the session (setLateNote); composeTurnText takes
//     it into the turn's foci header (turnTextParts.LateNote), above the
//     blank line, where no client shows it. A held SkipHolds message that
//     folds into a running turn after the lift carries the note in its own
//     text (steerPeerInject).
//   - A bare /lb is the human releasing their own messages, so its release
//     gets no note.

// stampUsageHeld records that the usage hold holds env now, the first time
// it does.
func stampUsageHeld(env *Envelope) {
	if env.usageHeldAt.IsZero() {
		env.usageHeldAt = time.Now()
	}
}

// stampIfUsageHeld stamps env when the usage hold, rather than background
// work or a sibling, is what holds it now.
func (a *Agent) stampIfUsageHeld(env *Envelope) {
	if env.Inject == nil {
		return
	}
	held := false
	if userInject(env.Inject) {
		held = a.userInjectHeld(*env)
	} else {
		held = a.usageHoldsTrigger(env.SessionKey, env.Inject.Trigger, env.Inject.HoldPermit)
	}
	if held {
		stampUsageHeld(env)
	}
}

// usageHeldSince is when the usage hold first held env, zero when it never
// did. A copy restored after a restart that the hold has not parked again
// (it lifted meanwhile) has it only in its stored record, which is read
// here; call it before the record is forgotten.
func (a *Agent) usageHeldSince(env Envelope) time.Time {
	if !env.usageHeldAt.IsZero() || env.usageHeldID == "" || a.SessionIndex == nil {
		return env.usageHeldAt
	}
	a.usageHold.storeMu.Lock()
	defer a.usageHold.storeMu.Unlock()
	for _, rec := range a.loadUsageHeldLocked(env.SessionKey) {
		if rec.ID == env.usageHeldID {
			return rec.HeldAt
		}
	}
	return time.Time{}
}

// lateDeliveryNote is the note a session's model reads above input the
// usage hold held from since and that runs now (n messages; 1 for an
// injection, which runs as its own turn).
func (a *Agent) lateDeliveryNote(sk string, since time.Time, n int, now time.Time) string {
	acct := a.AccountFor(sk).WithName("this session's account")
	at, late := since.Local().Format("Mon 2 Jan 15:04"), formatLateness(now.Sub(since))
	if n == 1 {
		return fmt.Sprintf("[delivered late] The message below reached this session at %s, while %s was on a usage hold, "+
			"and waited for the hold to lift. It is delivered now, %s late. "+
			"What it reports or asks for may be out of date: check the current state before you act on it.", at, acct, late)
	}
	return fmt.Sprintf("[delivered late] The %d messages below reached this session from %s on, while %s was on a usage hold, "+
		"and waited for the hold to lift. They are delivered now, the first %s late. "+
		"What they report or ask for may be out of date: check the current state before you act on it.", n, at, acct, late)
}

// formatLateness renders how long input waited: "26h 19m", "4m", "under a
// minute".
func formatLateness(d time.Duration) string {
	d = d.Round(time.Minute)
	switch {
	case d < time.Minute:
		return "under a minute"
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	h := int(d.Hours())
	m := int(d.Minutes()) - h*60
	if m == 0 {
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

// setLateNote leaves note for the next turn composed on sk; the returned
// function clears it if no turn took it.
func (a *Agent) setLateNote(sk, note string) func() {
	a.usageHold.lateNotes.Store(sk, note)
	return func() { a.usageHold.lateNotes.CompareAndDelete(sk, note) }
}

// takeLateNote takes the note setLateNote left for sk, "" when none.
func (a *Agent) takeLateNote(sk string) string {
	v, ok := a.usageHold.lateNotes.LoadAndDelete(sk)
	if !ok {
		return ""
	}
	return v.(string)
}

// lateNoteForBatch is the note for a released set of held user messages:
// counted without the hidden resume lines, dated from the earliest. "" when
// none of them was held by the hold (a resume line alone).
func (a *Agent) lateNoteForBatch(sk string, held []Envelope, now time.Time) string {
	var since time.Time
	n := 0
	for _, env := range held {
		if env.usageResume || env.restartResume {
			continue
		}
		at := a.usageHeldSince(env)
		if at.IsZero() {
			continue
		}
		n++
		if since.IsZero() || at.Before(since) {
			since = at
		}
	}
	if n == 0 {
		return ""
	}
	return a.lateDeliveryNote(sk, since, n, now)
}
