package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"foci/internal/config"
	"foci/internal/memory"
	"foci/internal/session"
	"foci/internal/timeutil"
)

// ScheduleWakeFn is a callback to schedule a wake event.
// The id is the DB row ID for cleanup when the wake fires.
// sessionKey is the originating session so the wake fires on the correct platform.
type ScheduleWakeFn func(id int64, delay time.Duration, message, sessionKey string) error

// CancelWakeFn cancels a scheduled wake by DB row ID, reporting whether a
// live timer was found. A scheduled wake lives in an in-process timer, so the
// DB row alone is not authoritative — cancelling has to go through the
// scheduler that owns the timer.
type CancelWakeFn func(id int64) bool

// SessionHeldFn reports whether a session's system input is currently held
// behind background work (wired to Agent.SystemInputHeld). The remind tool
// uses it to tell a fired wake "held behind background work" from one merely
// "waiting to run" (#2233). Nil disables the distinction (every fired wake
// reads "waiting to run").
type SessionHeldFn func(sessionKey string) bool

// RemindOption customises the remind tool at construction — optional wiring
// that would otherwise widen NewRemindTool's frozen signature.
type RemindOption func(*remindConfig)

// remindConfig is the accumulated RemindOption state.
type remindConfig struct {
	held     SessionHeldFn
	chatName ChatNameFn
	// defaultTime is the clock time of a when that names a day but no time.
	defaultTime func() timeutil.ClockTime
}

// WithSessionHeld wires the held-behind-background-work predicate the list
// and cancel paths consult for a fired wake (#2233). Nil-safe.
func WithSessionHeld(fn SessionHeldFn) RemindOption {
	return func(c *remindConfig) { c.held = fn }
}

// ChatNameFn returns the name the user sees for a session's own chat (its
// alias), or "" when it has none.
type ChatNameFn func(sessionKey string) string

// WithChatName wires the chat names the list and cancel paths show beside a
// wake's session key (#3531). Without it only the key is shown.
func WithChatName(fn ChatNameFn) RemindOption {
	return func(c *remindConfig) { c.chatName = fn }
}

// WithRemindDefaultTime wires the clock time at which a when that names a day
// but no time is due (tools.remind_default_time, #3469). fn is read per call,
// so a config edit applies to the next reminder. Without it the built-in
// default applies.
func WithRemindDefaultTime(fn func() timeutil.ClockTime) RemindOption {
	return func(c *remindConfig) { c.defaultTime = fn }
}

// Wake list/cancel states (the JSON list's "state" field, #2233): a wake is
// pending until its timer fires; from firing until its turn runs it is held
// (behind background work) or fired (waiting to run); once the turn runs the
// row is dismissed and no longer listed.
// The values live in memory so the app's reminder indicator (#2600) shares
// them.
const (
	wakeStatePending = memory.WakeStatePending
	wakeStateHeld    = memory.WakeStateHeld
	wakeStateFired   = memory.WakeStateFired
)

// wakeStateOf classifies one listed row against the store's fired overlay.
func wakeStateOf(rs *memory.ReminderStore, r memory.Reminder, held SessionHeldFn) string {
	return rs.WakeState(r.ID, held)
}

func NewRemindTool(rs *memory.ReminderStore, agentID string, wakeFn ScheduleWakeFn, cancelFn CancelWakeFn, opts ...RemindOption) *Tool {
	cfg := remindConfig{defaultTime: func() timeutil.ClockTime { return config.DefaultRemindTime }}
	for _, opt := range opts {
		opt(&cfg)
	}
	return &Tool{
		Name:        "remind",
		Description: "Defer a thought for later. By default (passive) the reminder is added as context to the next message to ANY of your root chats once it is due: not at an exact time, and possibly in a different chat of yours. Use wake=true ONLY when (a) it must happen at a specific time rather than just \"later\", or (b) it must come back to THIS exact session rather than any of your chats; a wake sends this session a message to yourself at the specified time. Set list=true to show the pending wakes of ALL your chats, each marked with the chat it fires in, or cancel=<id> to cancel one.",
		ExecExport:  true,
		// #3392 (Dick 2026-12-16): --at and --message are the names callers
		// reach for first; they set when and text.
		Aliases:    map[string][]string{"when": {"at"}, "text": {"message"}},
		JSONOutput: `list: [{"id", "due_at" (RFC 3339), "text" (full), "state" ("pending" until the timer fires, then "held" while background work delays the wake or "fired" while it waits to run), "this_session" (true when it fires in the session that ran the command), "session_key" (the session it fires in; "" = your default chat), "session_name" (that chat's name, "" when it has none)}] for all your chats, [] when none pending. Otherwise one object: {"set": "reminder", "when", "text"} for a passive reminder, {"set": "wake", "id", "due_at", "text"} for wake=true, {"cancelled": id, "due_at", "text", "this_session", "session_key", "session_name"} for cancel.`,
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"text": {
					"type": "string",
					"description": "The thought or reminder text (required unless list or cancel is set)"
				},
				"when": {
					"type": "string",
					"description": "When to surface: a duration (e.g. '2h', '30m', '7d', '2w'), 'tomorrow', a date (YYYY-MM-DD), both due at the configured default time of day (remind_default_time, 08:00 unless changed) in foci's timezone, a local date and time (e.g. '2026-02-26 09:00' or '2026-02-26T09:00', in foci's timezone), or an ISO timestamp with a zone (e.g. '2026-02-26T12:00:00Z'). Required unless list or cancel is set."
				},
				"wake": {
					"type": "boolean",
					"description": "If true, wake THIS session at the specified time with a message to yourself. Use it only when the reminder needs a specific time or this exact session; otherwise leave it false (default): a passive reminder surfaces on your next message in any of your chats once due."
				},
				"list": {
					"type": "boolean",
					"description": "If true, list the pending scheduled wakes of ALL your chats, not only this one, instead of setting a reminder. Each shows its id, due time, text and the chat it fires in: this chat, or another chat by name and session key. Passive reminders are not listed."
				},
				"cancel": {
					"type": "integer",
					"description": "Cancel the pending scheduled wake with this id (from list). Stops the timer and removes the stored reminder. It also cancels a wake of another of your chats, so check in list which chat the id belongs to first."
				}
			}
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				Text   string `json:"text"`
				When   string `json:"when"`
				Wake   bool   `json:"wake"`
				List   bool   `json:"list"`
				Cancel int64  `json:"cancel"`
			}](params)
			if err != nil {
				return ToolResult{}, err
			}
			if err := refuseCrossAgentSpawnRemind(ctx); err != nil {
				return ToolResult{}, err
			}

			if p.List {
				return remindListWakes(rs, agentID, SessionKeyFromContext(ctx), cfg, WantsJSON(ctx))
			}
			if p.Cancel != 0 {
				return remindCancelWake(rs, agentID, SessionKeyFromContext(ctx), p.Cancel, cancelFn, cfg, WantsJSON(ctx))
			}

			if p.Text == "" {
				return ToolResult{}, fmt.Errorf("text is required")
			}
			if p.When == "" {
				return ToolResult{}, fmt.Errorf("when is required")
			}

			now := timeutil.Now()
			dueAt, err := memory.ResolveWhen(p.When, now, cfg.defaultTime())
			if err != nil {
				return ToolResult{}, err
			}

			if p.Wake {
				return remindWake(SessionKeyFromContext(ctx), rs, agentID, p.Text, p.When, dueAt, dueAt.Sub(now), wakeFn, WantsJSON(ctx))
			}

			if err := rs.Add(agentID, p.Text, p.When, dueAt); err != nil {
				return ToolResult{}, fmt.Errorf("add reminder: %w", err)
			}

			if WantsJSON(ctx) {
				return JSONResult(map[string]string{"set": "reminder", "when": p.When, "text": p.Text})
			}
			return TextResult(fmt.Sprintf("Reminder set for %s: %s", p.When, p.Text)), nil
		},
	}
}

// remindWake stores a wake reminder in the DB, then schedules it in-memory.
// dur is the delay to dueAt, the same instant the store keeps.
func remindWake(sessionKey string, rs *memory.ReminderStore, agentID, text, when string, dueAt time.Time, dur time.Duration, wakeFn ScheduleWakeFn, asJSON bool) (ToolResult, error) {
	if wakeFn == nil {
		return ToolResult{}, fmt.Errorf("wake not configured")
	}

	id, err := rs.AddWake(agentID, sessionKey, text, when, dueAt)
	if err != nil {
		return ToolResult{}, fmt.Errorf("store wake: %w", err)
	}

	if err := wakeFn(id, dur, text, sessionKey); err != nil {
		// Clean up the row on schedule failure. A failed delete leaves a
		// wake that was never armed pending, so the next start fires it
		// (#3080): log it.
		if derr := rs.Dismiss(id); derr != nil {
			remindLog.Errorf("wake id=%d: dismiss after schedule failure failed — the next start of foci will fire it: %v", id, derr)
		}
		return ToolResult{}, fmt.Errorf("schedule wake: %w", err)
	}

	remindLog.Debugf("session=%s scheduled wake id=%d in %v: %q", sessionKey, id, dur, text)
	if asJSON {
		return JSONResult(struct {
			Set   string `json:"set"`
			ID    int64  `json:"id"`
			DueAt string `json:"due_at"`
			Text  string `json:"text"`
		}{"wake", id, timeutil.Format(dueAt), text})
	}
	return TextResult(fmt.Sprintf("Wake scheduled in %v (id=%d): %q", dur, id, text)), nil
}

// wakeTarget says which session a pending wake fires in, as seen from the
// session that asked (#3531). Embedded in the JSON rows of list and cancel.
type wakeTarget struct {
	This bool   `json:"this_session"`
	Key  string `json:"session_key"`
	Name string `json:"session_name"`
}

// wakeTargetOf resolves the session wake r fires in now: the one it already
// fired on, else the owner of the session that set it (WakeOwner, so a wake of
// a closed depth leaf reads as its live owner's). A legacy row with no session
// key goes to the agent's default chat and keeps an empty Key.
func wakeTargetOf(rs *memory.ReminderStore, r memory.Reminder, caller string, chatName ChatNameFn) wakeTarget {
	key, fired := rs.FiredWake(r.ID)
	if !fired && r.SessionKey != "" {
		key = WakeOwner(r.SessionKey)
	}
	if key == "" {
		return wakeTarget{}
	}
	return wakeTarget{This: key == caller, Key: key, Name: sessionLabel(key, chatName)}
}

// sessionLabel names a session in words the user would recognise: its chat's
// alias, else the depth leaf's title, else the chat it is a branch of. "" when
// none of them has a name.
func sessionLabel(key string, chatName ChatNameFn) string {
	name := func(k string) string {
		if chatName == nil {
			return ""
		}
		return chatName(k)
	}
	if n := name(key); n != "" {
		return n
	}
	if m := DepthManagerFor(key); m != nil {
		if t := m.LeafTitle(key); t != "" {
			return t
		}
	}
	sk, err := session.ParseSessionKey(key)
	if err != nil || sk.IsRoot() {
		return ""
	}
	if n := name(sk.Root().String()); n != "" {
		return "branch of " + n
	}
	return ""
}

// String is the target in the text output.
func (t wakeTarget) String() string {
	switch {
	case t.This:
		return "this chat"
	case t.Key == "":
		return "your default chat"
	case t.Name == "":
		return "another chat: " + t.Key
	}
	return fmt.Sprintf("another chat: %q (%s)", t.Name, t.Key)
}

// remindListWakes renders this agent's pending scheduled wakes, soonest due
// first. The list covers every chat of the agent, so each wake names the chat
// it fires in (#3531). A wake whose timer has fired but whose turn has not run reads as
// "fired" — held behind background work when held says so, otherwise waiting
// to run — never as "overdue" (#2233); the JSON list carries the same
// classification in each row's "state".
func remindListWakes(rs *memory.ReminderStore, agentID, caller string, cfg remindConfig, asJSON bool) (ToolResult, error) {
	pending, err := rs.PendingWakes(agentID)
	if err != nil {
		return ToolResult{}, fmt.Errorf("list wakes: %w", err)
	}
	if asJSON {
		type wake struct {
			ID    int64  `json:"id"`
			DueAt string `json:"due_at"`
			Text  string `json:"text"`
			State string `json:"state"`
			wakeTarget
		}
		out := make([]wake, 0, len(pending))
		for _, r := range pending {
			out = append(out, wake{r.ID, r.DueAt.Format(time.RFC3339), r.Text, wakeStateOf(rs, r, cfg.held), wakeTargetOf(rs, r, caller, cfg.chatName)})
		}
		return JSONResult(out)
	}
	if len(pending) == 0 {
		return TextResult("No pending wakes."), nil
	}

	targets := make([]wakeTarget, len(pending))
	here := 0
	for i, r := range pending {
		targets[i] = wakeTargetOf(rs, r, caller, cfg.chatName)
		if targets[i].This {
			here++
		}
	}

	var b strings.Builder
	fmt.Fprintf(&b, "%d pending wake(s) in all your chats: %d in this chat, %d elsewhere\n", len(pending), here, len(pending)-here)
	now := time.Now()
	for i, r := range pending {
		var when string
		switch wakeStateOf(rs, r, cfg.held) {
		case wakeStateHeld:
			when = "fired, held behind background work"
		case wakeStateFired:
			when = "fired, waiting to run"
		default:
			until := r.DueAt.Sub(now).Round(time.Second)
			when = fmt.Sprintf("in %v", until)
			if until < 0 {
				when = "overdue"
			}
		}
		fmt.Fprintf(&b, "  id=%d  due %s (%s)  [%s]  %q\n",
			r.ID, r.DueAt.Format(time.RFC3339), when, targets[i], truncateWakeText(r.Text))
	}
	return TextResult(strings.TrimRight(b.String(), "\n")), nil
}

// remindCancelWake stops a pending wake's timer and removes its stored row.
// The id must belong to this agent — PendingWakes is agent-scoped, so an id
// from another agent reads as not found rather than cancelling across agents.
// A wake of another chat of the same agent IS cancelled; the reply names that
// chat (#3531).
// A wake that already fired is NOT cancellable (#2036 claim rule): the error
// says it fired and whether it is held behind background work (it will run
// when that work ends) or merely waiting to run (#2233).
func remindCancelWake(rs *memory.ReminderStore, agentID, caller string, id int64, cancelFn CancelWakeFn, cfg remindConfig, asJSON bool) (ToolResult, error) {
	if cancelFn == nil {
		return ToolResult{}, fmt.Errorf("wake not configured")
	}

	pending, err := rs.PendingWakes(agentID)
	if err != nil {
		return ToolResult{}, fmt.Errorf("look up wake: %w", err)
	}
	var target *memory.Reminder
	for i := range pending {
		if pending[i].ID == id {
			target = &pending[i]
			break
		}
	}
	if target == nil {
		return ToolResult{}, fmt.Errorf("no pending wake with id %d", id)
	}

	// Read before the cancel: the fired overlay goes with the row.
	where := wakeTargetOf(rs, *target, caller, cfg.chatName)

	// The timer owns the DB row: cancelling it makes the scheduler dismiss the
	// row itself. Deleting here as well would race that cleanup for no gain.
	if !cancelFn(id) {
		// One classifier for list and cancel alike (wakeStateOf), so the
		// fired/held wording of the two paths cannot drift (#2233).
		switch wakeStateOf(rs, *target, cfg.held) {
		case wakeStateHeld:
			return ToolResult{}, fmt.Errorf("wake id %d has fired and is held behind background work; it will run when that work ends", id)
		case wakeStateFired:
			return ToolResult{}, fmt.Errorf("wake id %d has fired and is waiting to run", id)
		}
		return ToolResult{}, fmt.Errorf("wake id %d is stored but has no live timer — it may have already fired", id)
	}

	remindLog.Debugf("cancelled wake id=%d for agent %s", id, agentID)
	if asJSON {
		return JSONResult(struct {
			Cancelled int64  `json:"cancelled"`
			DueAt     string `json:"due_at"`
			Text      string `json:"text"`
			wakeTarget
		}{id, target.DueAt.Format(time.RFC3339), target.Text, where})
	}
	return TextResult(fmt.Sprintf("Cancelled wake id=%d of %s (was due %s): %q",
		id, where, target.DueAt.Format(time.RFC3339), truncateWakeText(target.Text))), nil
}

// truncateWakeText shortens reminder text so a list stays scannable; wake
// prompts are routinely multi-paragraph.
func truncateWakeText(s string) string {
	s = strings.TrimSpace(strings.ReplaceAll(s, "\n", " "))
	const max = 70
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}
