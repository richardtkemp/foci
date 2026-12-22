package memory

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/session"
	"foci/internal/sqlite"
	"foci/internal/timeutil"
)

// migrateLegacyReminderKeys rewrites reminders.session_key values from the
// legacy versioned form to the stable identity form. No-op once migrated.
func migrateLegacyReminderKeys(db *sql.DB) {
	rows, err := db.Query(`SELECT id, session_key FROM reminders WHERE session_key != ''`)
	if err != nil {
		return
	}
	type rekey struct {
		id     int64
		stable string
	}
	var rekeys []rekey
	for rows.Next() {
		var id int64
		var sk string
		if rows.Scan(&id, &sk) != nil {
			continue
		}
		if stable, ok := session.LegacyKeyToStable(sk); ok {
			rekeys = append(rekeys, rekey{id: id, stable: stable})
		}
	}
	_ = rows.Close()
	for _, rk := range rekeys {
		_, _ = db.Exec(`UPDATE reminders SET session_key = ? WHERE id = ?`, rk.stable, rk.id)
	}
}

// Reminder is a deferred thought for later.
type Reminder struct {
	ID         int64
	Text       string
	DueAt      time.Time
	DueTag     string // original tag: "tomorrow", "2h", etc.
	Created    time.Time
	SessionKey string // originating session (wake reminders only; empty for legacy rows)
}

// ErrReminderStoreClosed is the error of a read on a closed store. The
// gateway's shutdown closes the stores while app passes over every
// conversation can still be reading them; a caller tells this expected end
// apart from a real read failure with errors.Is (#3271).
var ErrReminderStoreClosed = errors.New("reminder store closed")

// ReminderStore manages deferred thoughts in SQLite.
type ReminderStore struct {
	db *sql.DB

	// closed is set by Close, so a read that fails because the store is
	// closed reports ErrReminderStoreClosed.
	closed atomic.Bool

	// firedMu guards fired: the in-process overlay of wakes whose timer has
	// fired but whose turn has not run yet (#2233). It is runtime state on top
	// of the persisted rows — deliberately not persisted, because a restart's
	// restore re-fires every pending row, so "fired and waiting" is by
	// definition empty at startup.
	firedMu sync.Mutex
	fired   map[int64]string // wake id → resolved session key

	// onChange, when set, runs after any change to the set or state of
	// pending wakes: one added, fired, un-fired or removed. Wired at gateway
	// setup so the app's per-chat reminder indicator tracks the store without
	// polling (#2600). Passive reminders do not fire it: the app never shows
	// them. Guarded by firedMu.
	onChange func()
}

// Wake states (#2233): a wake is pending until its timer fires; from firing
// until its turn runs it is held (behind background work) or fired (waiting
// to run); once the turn runs the row is dismissed. Shared by the remind
// tool's list and the app's reminder indicator (#2600).
const (
	WakeStatePending = "pending"
	WakeStateHeld    = "held"
	WakeStateFired   = "fired"
)

// SetOnChange wires the callback run after every pending-wake change (see
// the onChange field). nil unwires it.
func (rs *ReminderStore) SetOnChange(fn func()) {
	rs.firedMu.Lock()
	rs.onChange = fn
	rs.firedMu.Unlock()
}

// notifyChange runs the onChange callback, if wired, outside any lock.
func (rs *ReminderStore) notifyChange() {
	rs.firedMu.Lock()
	fn := rs.onChange
	rs.firedMu.Unlock()
	if fn != nil {
		fn()
	}
}

// WakeState classifies wake id against the fired overlay: WakeStatePending
// until its timer fires, then WakeStateHeld when held reports its session
// held behind background work, else WakeStateFired. A nil held reads every
// fired wake as WakeStateFired.
func (rs *ReminderStore) WakeState(id int64, held func(sessionKey string) bool) string {
	sk, fired := rs.FiredWake(id)
	if !fired {
		return WakeStatePending
	}
	if held != nil && held(sk) {
		return WakeStateHeld
	}
	return WakeStateFired
}

// MarkWakeFired records that wake id's timer has fired on sessionKey and its
// turn is waiting to run — the runtime overlay that lets the remind tool
// report "fired, held behind background work" / "fired, waiting to run"
// instead of a misleading "overdue" while the wake sits behind background
// work (#2233). Cleared by ClearWakeFired when the turn runs or the injection
// is refused; Dismiss clears it with the row.
func (rs *ReminderStore) MarkWakeFired(id int64, sessionKey string) {
	rs.firedMu.Lock()
	if rs.fired == nil {
		rs.fired = make(map[int64]string)
	}
	rs.fired[id] = sessionKey
	rs.firedMu.Unlock()
	rs.notifyChange()
}

// ClearWakeFired drops the fired marker for id — its turn has run, its
// injection was refused, or the wake is otherwise no longer waiting.
func (rs *ReminderStore) ClearWakeFired(id int64) {
	rs.firedMu.Lock()
	_, was := rs.fired[id]
	delete(rs.fired, id)
	rs.firedMu.Unlock()
	if was {
		rs.notifyChange()
	}
}

// FiredWake reports the session key wake id fired on and whether it is still
// waiting for its turn.
func (rs *ReminderStore) FiredWake(id int64) (sessionKey string, ok bool) {
	rs.firedMu.Lock()
	defer rs.firedMu.Unlock()
	sk, ok := rs.fired[id]
	return sk, ok
}

// NewReminderStore creates or opens the reminder store.
// Uses the same DB as the memory index if path matches.
func NewReminderStore(dbPath string) (*ReminderStore, error) {
	db, err := sqlite.OpenInit(dbPath, `CREATE TABLE IF NOT EXISTS reminders (
		id       INTEGER PRIMARY KEY AUTOINCREMENT,
		agent_id TEXT    NOT NULL DEFAULT '',
		text     TEXT    NOT NULL,
		due_at   TEXT    NOT NULL,
		due_tag  TEXT    NOT NULL,
		created  TEXT    NOT NULL
	)`)
	if err != nil {
		return nil, err
	}

	// Idempotent migration: add wake column for active wake reminders.
	_, err = db.Exec(`ALTER TABLE reminders ADD COLUMN wake INTEGER NOT NULL DEFAULT 0`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
		_ = db.Close()
		return nil, fmt.Errorf("add wake column: %w", err)
	}

	// Idempotent migration: add session_key for platform-aware wake routing.
	_, err = db.Exec(`ALTER TABLE reminders ADD COLUMN session_key TEXT NOT NULL DEFAULT ''`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column") {
		_ = db.Close()
		return nil, fmt.Errorf("add session_key column: %w", err)
	}

	// Expression index for correct cross-timezone due_at ordering.
	_, _ = db.Exec(`CREATE INDEX IF NOT EXISTS idx_reminders_due_unix ON reminders(unixepoch(due_at))`)

	// Idempotent legacy migration: re-key wake reminders that captured a
	// pre-stable-identity session key (with a version segment), so pending
	// wakes still target the right session after the key format change.
	migrateLegacyReminderKeys(db)

	return &ReminderStore{db: db}, nil
}

// Add creates a passive reminder due at dueAt (ResolveWhen's result). tag is
// the when it was set with, kept for display.
func (rs *ReminderStore) Add(agentID, text, tag string, dueAt time.Time) error {
	now := timeutil.Now()

	_, err := rs.db.Exec(
		"INSERT INTO reminders (agent_id, text, due_at, due_tag, created) VALUES (?, ?, ?, ?, ?)",
		agentID, text, timeutil.Format(dueAt), tag, timeutil.Format(now),
	)
	return err
}

// AddWake creates a wake reminder (wake=1) and returns its row ID.
// sessionKey records which session the reminder was created from so
// the wake fires on the correct platform. tag and dueAt are as for Add.
func (rs *ReminderStore) AddWake(agentID, sessionKey, text, tag string, dueAt time.Time) (int64, error) {
	now := timeutil.Now()

	result, err := rs.db.Exec(
		"INSERT INTO reminders (agent_id, text, due_at, due_tag, created, wake, session_key) VALUES (?, ?, ?, ?, ?, 1, ?)",
		agentID, text, timeutil.Format(dueAt), tag, timeutil.Format(now), sessionKey,
	)
	if err != nil {
		return 0, err
	}
	id, err := result.LastInsertId()
	if err == nil {
		rs.notifyChange()
	}
	return id, err
}

// PendingWakes returns all wake reminders for the given agent, ordered by due time.
func (rs *ReminderStore) PendingWakes(agentID string) ([]Reminder, error) {
	if rs.closed.Load() {
		return nil, ErrReminderStoreClosed
	}
	rows, err := rs.db.Query(
		"SELECT id, text, due_at, due_tag, created, session_key FROM reminders WHERE agent_id = ? AND wake = 1 ORDER BY unixepoch(due_at)",
		agentID,
	)
	if err != nil {
		if rs.closed.Load() {
			return nil, ErrReminderStoreClosed // Close raced the query
		}
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var reminders []Reminder
	for rows.Next() {
		var r Reminder
		var dueAt, created string
		if err := rows.Scan(&r.ID, &r.Text, &dueAt, &r.DueTag, &created, &r.SessionKey); err != nil {
			return nil, err
		}
		r.DueAt, _ = time.Parse(time.RFC3339, dueAt)
		r.Created, _ = time.Parse(time.RFC3339, created)
		reminders = append(reminders, r)
	}
	return reminders, rows.Err()
}

// Due returns all passive reminders for the given agent that are due (due_at <= now).
// Wake reminders are excluded — they fire via their own timer.
func (rs *ReminderStore) Due(agentID string) ([]Reminder, error) {
	now := timeutil.Format(timeutil.Now())

	rows, err := rs.db.Query(
		"SELECT id, text, due_at, due_tag, created FROM reminders WHERE agent_id = ? AND unixepoch(due_at) <= unixepoch(?) AND wake = 0 ORDER BY unixepoch(due_at)",
		agentID, now,
	)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var reminders []Reminder
	for rows.Next() {
		var r Reminder
		var dueAt, created string
		if err := rows.Scan(&r.ID, &r.Text, &dueAt, &r.DueTag, &created); err != nil {
			return nil, err
		}
		r.DueAt, _ = time.Parse(time.RFC3339, dueAt)
		r.Created, _ = time.Parse(time.RFC3339, created)
		reminders = append(reminders, r)
	}
	return reminders, rows.Err()
}

// RescheduleWake moves wake id's due time to dueAt and clears its fired
// marker: the wake is pending again, and a restart before dueAt re-arms it
// for dueAt (#3355). A missing row is an error.
func (rs *ReminderStore) RescheduleWake(id int64, dueAt time.Time) error {
	rs.firedMu.Lock()
	delete(rs.fired, id)
	rs.firedMu.Unlock()
	res, err := rs.db.Exec("UPDATE reminders SET due_at = ? WHERE id = ? AND wake = 1", timeutil.Format(dueAt), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("no wake reminder with id %d", id)
	}
	rs.notifyChange()
	return nil
}

// Dismiss removes a reminder by ID. A wake's fired marker goes with the row —
// its turn ran (the wake path dismisses on completion) or it was cancelled.
func (rs *ReminderStore) Dismiss(id int64) error {
	rs.firedMu.Lock()
	delete(rs.fired, id)
	rs.firedMu.Unlock()
	res, err := rs.db.Exec("DELETE FROM reminders WHERE id = ?", id)
	if err == nil {
		if n, _ := res.RowsAffected(); n > 0 {
			rs.notifyChange()
		}
	}
	return err
}

// DismissAll removes all due passive reminders for the given agent.
// Wake reminders are excluded — they are dismissed explicitly by ID when they fire.
// The fired overlay is left untouched: it only ever holds wake ids (#2233), and
// those rows survive this call, so wiping the overlay would make a fired wake
// held behind background work read as "overdue" again the moment any passive
// reminder surfaces (a turn calling DismissAll).
func (rs *ReminderStore) DismissAll(agentID string) error {
	now := timeutil.Format(timeutil.Now())
	_, err := rs.db.Exec("DELETE FROM reminders WHERE agent_id = ? AND unixepoch(due_at) <= unixepoch(?) AND wake = 0", agentID, now)
	return err
}

// Close closes the underlying database.
func (rs *ReminderStore) Close() error {
	rs.closed.Store(true)
	return rs.db.Close()
}

// ParseDuration parses a relative delay: any Go duration ("30m", "2h"), plus
// "Nd" (N*24h) and "Nw" (N*7*24h) (#3306). N may be fractional or negative,
// as in time.ParseDuration. Days are fixed 24h spans, like the other forms, so
// a "7d" across a clock change lands an hour off the wall clock. Mixed forms
// ("1d2h") are not accepted: use "26h".
func ParseDuration(s string) (time.Duration, error) {
	if d, err := time.ParseDuration(s); err == nil {
		return d, nil
	}
	if len(s) < 2 {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	var unit time.Duration
	switch s[len(s)-1] {
	case 'd':
		unit = 24 * time.Hour
	case 'w':
		unit = 7 * 24 * time.Hour
	default:
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	n, err := strconv.ParseFloat(s[:len(s)-1], 64)
	if err != nil || math.IsNaN(n) || math.IsInf(n, 0) || math.Abs(n) > float64(math.MaxInt64/unit) {
		return 0, fmt.Errorf("invalid duration %q", s)
	}
	return time.Duration(n * float64(unit)), nil
}

// localDateTimeLayouts are the zone-less date-and-time forms a reminder's
// when accepts (#3392, Dick 2026-12-16: "YYYY-MM-DDTHH:MM and 'YYYY-MM-DD
// HH:MM' as the agent's local time"). The seconds forms are the same
// instants written out in full.
var localDateTimeLayouts = []string{
	"2006-01-02T15:04",
	"2006-01-02 15:04",
	"2006-01-02T15:04:05",
	"2006-01-02 15:04:05",
}

// ParseLocalDateTime parses a date and time without a zone in foci's
// configured timezone (timeutil.Location, the one timezone foci has). ok is
// false for any other form, including one that carries a zone.
func ParseLocalDateTime(s string) (time.Time, bool) {
	for _, layout := range localDateTimeLayouts {
		if t, err := time.ParseInLocation(layout, s, timeutil.Location()); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

// ResolveWhen converts a reminder's when to the instant it is due. It is the
// only reader of when: a wake's timer and the stored due_at both come from its
// one result, so they cannot differ (#3469). now anchors the relative forms.
//
//   - "now" → now
//   - a duration (ParseDuration) → now + duration
//   - an RFC 3339 timestamp → that instant
//   - YYYY-MM-DD HH:MM or YYYY-MM-DDTHH:MM → that local time (#3392)
//   - YYYY-MM-DD, or "tomorrow" → that day at defaultTime, local (#3469)
//
// Local is foci's timezone (timeutil.Location). A when that lies before now,
// or that none of these forms match, is an error.
func ResolveWhen(when string, now time.Time, defaultTime timeutil.ClockTime) (time.Time, error) {
	if d, err := ParseDuration(when); err == nil {
		if d < 0 {
			return time.Time{}, errors.New("delay must be positive")
		}
		return now.Add(d), nil
	}
	if t, err := time.Parse(time.RFC3339, when); err == nil {
		if t.Before(now) {
			return time.Time{}, errors.New("timestamp is in the past")
		}
		return t, nil
	}
	if t, ok := ParseLocalDateTime(when); ok {
		if t.Before(now) {
			return time.Time{}, errors.New("time is in the past")
		}
		return t, nil
	}
	// Only the calendar day is read here, so the parse's zone is irrelevant.
	if d, err := time.Parse("2006-01-02", when); err == nil {
		t := defaultTime.On(d.Year(), d.Month(), d.Day(), timeutil.Location())
		if t.Before(now) {
			return time.Time{}, fmt.Errorf("date is in the past: with no time given, %s means %s %s; add a time (YYYY-MM-DD HH:MM) for later that day", when, when, defaultTime)
		}
		return t, nil
	}

	switch when {
	case "now":
		return now, nil
	case "tomorrow":
		// Calendar arithmetic, not +24h: a day is 23 or 25 hours long when
		// the clocks change.
		today := now.In(timeutil.Location())
		return defaultTime.On(today.Year(), today.Month(), today.Day()+1, timeutil.Location()), nil
	case "next_keepalive", "next_heartbeat", "next_session":
		// Removed (Dick 2026-10-28): all three meant "due now" and surfaced on the
		// next message to any root chat, not at a keepalive or a new session.
		return time.Time{}, fmt.Errorf("when %q is no longer supported: use a duration (e.g. '30m', '7d'), 'tomorrow', a date (YYYY-MM-DD) or an ISO timestamp", when)
	}
	return time.Time{}, fmt.Errorf("cannot parse when %q: use a duration (e.g. '30m', '7d'), 'tomorrow', a date (YYYY-MM-DD), a local date and time (YYYY-MM-DD HH:MM) or an ISO timestamp", when)
}
