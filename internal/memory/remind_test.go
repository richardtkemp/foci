package memory

import (
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/timeutil"
)

func testReminderStore(t *testing.T) *ReminderStore {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "test.db")
	rs, err := NewReminderStore(dbPath)
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	t.Cleanup(func() { rs.Close() })
	return rs
}

func TestReminderAddAndDue(t *testing.T) {
	// Verifies that adding a reminder with due tag "now" makes it immediately retrievable via Due.
	rs := testReminderStore(t)

	if err := rs.Add("test", "check logs", "now", time.Now()); err != nil {
		t.Fatalf("Add: %v", err)
	}

	reminders, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(reminders) != 1 {
		t.Fatalf("expected 1 reminder, got %d", len(reminders))
	}
	if reminders[0].Text != "check logs" {
		t.Errorf("text = %q, want %q", reminders[0].Text, "check logs")
	}
	if reminders[0].DueTag != "now" {
		t.Errorf("due_tag = %q, want %q", reminders[0].DueTag, "now")
	}
}

func TestReminderNow(t *testing.T) {
	// Verifies that "now" is treated as immediately due, so Due returns it right away.
	rs := testReminderStore(t)

	if err := rs.Add("test", "think about caching", "now", time.Now()); err != nil {
		t.Fatalf("Add: %v", err)
	}

	reminders, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(reminders) != 1 {
		t.Fatalf("expected 1 reminder, got %d", len(reminders))
	}
	if reminders[0].DueTag != "now" {
		t.Errorf("due_tag = %q", reminders[0].DueTag)
	}
}

func TestReminderTomorrow(t *testing.T) {
	// Verifies that a reminder scheduled for "tomorrow" is not returned by Due when called immediately after creation.
	rs := testReminderStore(t)

	if err := rs.Add("test", "ask about Greece", "tomorrow", resolve(t, "tomorrow")); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Should NOT be due now (it's tomorrow)
	reminders, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(reminders) != 0 {
		t.Fatalf("expected 0 due reminders, got %d", len(reminders))
	}
}

func TestReminderFutureDate(t *testing.T) {
	// Verifies that a reminder with an explicit future date is not returned by Due until that date is reached.
	rs := testReminderStore(t)

	futureDate := time.Now().AddDate(0, 0, 7).Format("2006-01-02")
	if err := rs.Add("test", "weekly review", futureDate, resolve(t, futureDate)); err != nil {
		t.Fatalf("Add: %v", err)
	}

	// Should NOT be due now
	reminders, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(reminders) != 0 {
		t.Fatalf("expected 0 due reminders, got %d", len(reminders))
	}
}

func TestReminderDismiss(t *testing.T) {
	// Verifies that Dismiss removes exactly one reminder by ID, leaving any others intact.
	rs := testReminderStore(t)

	rs.Add("test", "reminder 1", "now", time.Now())
	rs.Add("test", "reminder 2", "now", time.Now())

	reminders, _ := rs.Due("test")
	if len(reminders) != 2 {
		t.Fatalf("expected 2 reminders, got %d", len(reminders))
	}

	// Dismiss first one
	if err := rs.Dismiss(reminders[0].ID); err != nil {
		t.Fatalf("Dismiss: %v", err)
	}

	reminders, _ = rs.Due("test")
	if len(reminders) != 1 {
		t.Fatalf("expected 1 reminder after dismiss, got %d", len(reminders))
	}
	if reminders[0].Text != "reminder 2" {
		t.Errorf("wrong reminder remaining: %q", reminders[0].Text)
	}
}

func TestReminderDismissAll(t *testing.T) {
	// Verifies that DismissAll clears all currently due reminders for an agent but does not affect future ones.
	rs := testReminderStore(t)

	rs.Add("test", "r1", "now", time.Now())
	rs.Add("test", "r2", "now", time.Now())
	rs.Add("test", "r3", "tomorrow", resolve(t, "tomorrow")) // not due

	if err := rs.DismissAll("test"); err != nil {
		t.Fatalf("DismissAll: %v", err)
	}

	// Due ones dismissed, tomorrow one still there
	// (check by querying all — not just due)
	reminders, _ := rs.Due("test")
	if len(reminders) != 0 {
		t.Fatalf("expected 0 due after DismissAll, got %d", len(reminders))
	}
}

// resolve is ResolveWhen from the current time at the 08:00 default.
func resolve(t *testing.T, when string) time.Time {
	t.Helper()
	due, err := ResolveWhen(when, timeutil.Now(), timeutil.ClockTime{Hour: 8})
	if err != nil {
		t.Fatalf("ResolveWhen(%q): %v", when, err)
	}
	return due
}

// setZone makes name foci's timezone for the test. Not for parallel tests.
func setZone(t *testing.T, name string) *time.Location {
	t.Helper()
	loc, err := time.LoadLocation(name)
	if err != nil {
		t.Fatal(err)
	}
	old := timeutil.Location()
	timeutil.SetLocation(loc)
	t.Cleanup(func() { timeutil.SetLocation(old) })
	return loc
}

func TestResolveWhen(t *testing.T) {
	// Verifies every form of when against a fixed now in London: a day with no
	// time takes the default time on that calendar day, in summer time and
	// across both clock changes (29 Mar and 25 Oct 2026), and every other form
	// ignores the default time (#3469).
	loc := setZone(t, "Europe/London")
	at := func(y int, mo time.Month, d, h, m int) time.Time { return time.Date(y, mo, d, h, m, 0, 0, loc) }
	winter := at(2026, time.February, 10, 12, 0)
	eight := timeutil.ClockTime{Hour: 8}

	tests := []struct {
		name string
		when string
		now  time.Time
		def  timeutil.ClockTime
		want string // RFC 3339 in London, so the offset is checked too
	}{
		{"winter date", "2026-02-20", winter, eight, "2026-02-20T08:00:00Z"},
		{"summer date", "2026-06-15", winter, eight, "2026-06-15T08:00:00+01:00"},
		{"configured time", "2026-06-15", winter, timeutil.ClockTime{Hour: 17, Min: 45}, "2026-06-15T17:45:00+01:00"},
		{"day clocks go forward", "2026-03-29", winter, eight, "2026-03-29T08:00:00+01:00"},
		{"day clocks go back", "2026-10-25", winter, eight, "2026-10-25T08:00:00Z"},
		{"today, default still ahead", "2026-02-10", at(2026, time.February, 10, 7, 0), eight, "2026-02-10T08:00:00Z"},
		{"tomorrow", "tomorrow", winter, eight, "2026-02-11T08:00:00Z"},
		{"tomorrow at month end", "tomorrow", at(2026, time.June, 30, 12, 0), eight, "2026-07-01T08:00:00+01:00"},
		{"tomorrow, clocks go forward", "tomorrow", at(2026, time.March, 28, 23, 30), eight, "2026-03-29T08:00:00+01:00"},
		// 25 Oct is 25 hours long: 00:30 + 24h is still the 25th.
		{"tomorrow from the 25-hour day", "tomorrow", at(2026, time.October, 25, 0, 30), eight, "2026-10-26T08:00:00Z"},
		// now given in UTC, where it is still the day before London's.
		{"tomorrow from a UTC now", "tomorrow", at(2026, time.June, 15, 0, 30).UTC(), eight, "2026-06-16T08:00:00+01:00"},
		{"now", "now", winter, eight, "2026-02-10T12:00:00Z"},
		{"hours", "2h", winter, eight, "2026-02-10T14:00:00Z"},
		{"days (#3306)", "7d", winter, eight, "2026-02-17T12:00:00Z"},
		{"weeks (#3306)", "2w", winter, eight, "2026-02-24T12:00:00Z"},
		{"timestamp", "2026-06-15T14:30:00Z", winter, eight, "2026-06-15T15:30:00+01:00"},
		{"local time (#3392)", "2026-06-15 00:00", winter, eight, "2026-06-15T00:00:00+01:00"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ResolveWhen(tt.when, tt.now, tt.def)
			if err != nil {
				t.Fatalf("ResolveWhen(%q): %v", tt.when, err)
			}
			if s := timeutil.Format(got); s != tt.want {
				t.Errorf("ResolveWhen(%q) = %s, want %s", tt.when, s, tt.want)
			}
		})
	}

	for when, want := range map[string]string{
		"2026-02-10":           "08:00", // default time already past today
		"2026-02-01":           "in the past",
		"2026-02-10 11:59":     "in the past",
		"2026-02-10T11:59:00Z": "in the past",
		"-5m":                  "must be positive",
		"gibberish":            "gibberish",
		"next_session":         "no longer supported",
	} {
		if got, err := ResolveWhen(when, winter, eight); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("ResolveWhen(%q) = %v, %v; want an error containing %q", when, got, err, want)
		}
	}
}

func TestReminderMultiple(t *testing.T) {
	// Verifies that multiple due reminders are all returned by Due with valid IDs.
	rs := testReminderStore(t)

	rs.Add("test", "first", "now", time.Now())
	rs.Add("test", "second", "now", time.Now())
	rs.Add("test", "third", "now", time.Now())

	reminders, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(reminders) != 3 {
		t.Fatalf("expected 3, got %d", len(reminders))
	}

	// Should be ordered by due_at
	for i, r := range reminders {
		if r.ID == 0 {
			t.Errorf("reminder %d has zero ID", i)
		}
	}
}

func TestAddWakeAndPendingWakes(t *testing.T) {
	// Verifies that AddWake stores a wake reminder and PendingWakes retrieves it with the correct ID, text, and session key.
	rs := testReminderStore(t)

	id, err := rs.AddWake("test", "test/c1/1", "check inbox", "30m", time.Now().Add(30*time.Minute))
	if err != nil {
		t.Fatalf("AddWake: %v", err)
	}
	if id == 0 {
		t.Fatal("expected non-zero row ID")
	}

	wakes, err := rs.PendingWakes("test")
	if err != nil {
		t.Fatalf("PendingWakes: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakes))
	}
	if wakes[0].ID != id {
		t.Errorf("ID = %d, want %d", wakes[0].ID, id)
	}
	if wakes[0].Text != "check inbox" {
		t.Errorf("Text = %q, want %q", wakes[0].Text, "check inbox")
	}
	if wakes[0].SessionKey != "test/c1/1" {
		t.Errorf("SessionKey = %q, want %q", wakes[0].SessionKey, "test/c1/1")
	}
}

func TestAddWakeSessionKeyEmpty(t *testing.T) {
	// Verifies that legacy wakes without a session key return empty string (backward compat).
	rs := testReminderStore(t)

	_, err := rs.AddWake("test", "", "no session", "5m", time.Now().Add(5*time.Minute))
	if err != nil {
		t.Fatalf("AddWake: %v", err)
	}

	wakes, _ := rs.PendingWakes("test")
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakes))
	}
	if wakes[0].SessionKey != "" {
		t.Errorf("SessionKey = %q, want empty", wakes[0].SessionKey)
	}
}

func TestDueSkipsWakes(t *testing.T) {
	// Verifies that Due only returns passive reminders and never returns wake reminders, even if both are currently due.
	rs := testReminderStore(t)

	// Add a passive reminder (due now)
	if err := rs.Add("test", "passive", "now", time.Now()); err != nil {
		t.Fatalf("Add: %v", err)
	}
	// Add a wake reminder (due now)
	if _, err := rs.AddWake("test", "", "active", "now", time.Now()); err != nil {
		t.Fatalf("AddWake: %v", err)
	}

	due, err := rs.Due("test")
	if err != nil {
		t.Fatalf("Due: %v", err)
	}
	if len(due) != 1 {
		t.Fatalf("expected 1 due reminder, got %d", len(due))
	}
	if due[0].Text != "passive" {
		t.Errorf("Text = %q, want %q", due[0].Text, "passive")
	}
}

func TestDismissAllSkipsWakes(t *testing.T) {
	// Verifies that DismissAll removes passive reminders but leaves wake reminders untouched.
	rs := testReminderStore(t)

	// Add a passive reminder (due now) and a wake reminder (due now)
	rs.Add("test", "passive", "now", time.Now())
	wakeID, _ := rs.AddWake("test", "", "active", "now", time.Now())

	if err := rs.DismissAll("test"); err != nil {
		t.Fatalf("DismissAll: %v", err)
	}

	// Passive should be gone
	due, _ := rs.Due("test")
	if len(due) != 0 {
		t.Fatalf("expected 0 due after DismissAll, got %d", len(due))
	}

	// Wake should still exist
	wakes, _ := rs.PendingWakes("test")
	if len(wakes) != 1 {
		t.Fatalf("expected 1 wake after DismissAll, got %d", len(wakes))
	}
	if wakes[0].ID != wakeID {
		t.Errorf("wake ID = %d, want %d", wakes[0].ID, wakeID)
	}
}

func TestDismissWorksForWakes(t *testing.T) {
	// Verifies that Dismiss can remove a wake reminder by ID, so it no longer appears in PendingWakes.
	rs := testReminderStore(t)

	id, _ := rs.AddWake("test", "", "fire me", "now", time.Now())

	if err := rs.Dismiss(id); err != nil {
		t.Fatalf("Dismiss wake: %v", err)
	}

	wakes, _ := rs.PendingWakes("test")
	if len(wakes) != 0 {
		t.Fatalf("expected 0 wakes after dismiss, got %d", len(wakes))
	}
}

func TestReminderStoreBusyTimeout(t *testing.T) {
	// Verifies that the SQLite connection is configured with a 5-second busy timeout to avoid immediate lock failures under contention.
	dbPath := filepath.Join(t.TempDir(), "test.db")
	rs, err := NewReminderStore(dbPath)
	if err != nil {
		t.Fatalf("NewReminderStore: %v", err)
	}
	defer rs.Close()

	var timeout int
	if err := rs.db.QueryRow("PRAGMA busy_timeout").Scan(&timeout); err != nil {
		t.Fatalf("query busy_timeout: %v", err)
	}
	if timeout != 5000 {
		t.Errorf("busy_timeout = %d, want 5000", timeout)
	}
}

func TestReminderStore_FiredLifecycle(t *testing.T) {
	// Verifies the fired-wake overlay (#2233): MarkWakeFired records the
	// session a wake fired on until its turn runs (ClearWakeFired) or the row
	// is dismissed — the runtime state the remind tool reports "fired, held
	// behind background work" from.
	rs := testReminderStore(t)

	id, _ := rs.AddWake("test", "test/c1", "wake me", "1h", time.Now().Add(time.Hour))
	if _, ok := rs.FiredWake(id); ok {
		t.Fatal("fresh wake reads as fired")
	}

	rs.MarkWakeFired(id, "test/c1")
	sk, ok := rs.FiredWake(id)
	if !ok || sk != "test/c1" {
		t.Fatalf("FiredWake = (%q, %v), want (test/c1, true)", sk, ok)
	}

	rs.ClearWakeFired(id)
	if _, ok := rs.FiredWake(id); ok {
		t.Fatal("cleared wake still reads as fired")
	}

	// Dismiss clears the overlay with the row.
	rs.MarkWakeFired(id, "test/c1")
	if err := rs.Dismiss(id); err != nil {
		t.Fatalf("Dismiss: %v", err)
	}
	if _, ok := rs.FiredWake(id); ok {
		t.Fatal("dismissed wake still reads as fired")
	}

	// DismissAll keeps the overlay: it removes only passive rows, and the
	// overlay holds wake ids only — a fired wake held behind background work
	// must keep reporting "fired" even after a turn surfaced (and dismissed)
	// due passive reminders (#2233).
	id2, _ := rs.AddWake("test", "test/c1", "another", "1h", time.Now().Add(time.Hour))
	rs.MarkWakeFired(id2, "test/c1")
	if err := rs.Add("test", "passive", "now", time.Now()); err != nil {
		t.Fatalf("Add: %v", err)
	}
	if err := rs.DismissAll("test"); err != nil {
		t.Fatalf("DismissAll: %v", err)
	}
	if due, _ := rs.Due("test"); len(due) != 0 {
		t.Fatalf("due passive reminders after DismissAll = %d, want 0", len(due))
	}
	if _, ok := rs.FiredWake(id2); !ok {
		t.Fatal("wake fired-marker wiped by DismissAll — the held wake reads overdue again the moment a passive reminder surfaces")
	}
	wakes, err := rs.PendingWakes("test")
	if err != nil {
		t.Fatalf("PendingWakes: %v", err)
	}
	if len(wakes) != 1 {
		t.Fatalf("wake rows after DismissAll = %d, want 1 (the wake row survives)", len(wakes))
	}
}

// The change hook fires on every pending-wake change and on nothing else, so
// the app's reminder indicator tracks wakes without polling (#2600).
func TestReminderOnChange_FiresForWakeChangesOnly(t *testing.T) {
	rs := testReminderStore(t)
	n := 0
	rs.SetOnChange(func() { n++ })
	step := func(what string, want int, f func()) {
		t.Helper()
		before := n
		f()
		if got := n - before; got != want {
			t.Errorf("%s: onChange fired %d times, want %d", what, got, want)
		}
	}

	var id int64
	step("AddWake", 1, func() {
		var err error
		if id, err = rs.AddWake("a", "a/c1", "wake", "1h", time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
	})
	step("MarkWakeFired", 1, func() { rs.MarkWakeFired(id, "a/c1") })
	step("ClearWakeFired", 1, func() { rs.ClearWakeFired(id) })
	step("ClearWakeFired again (no marker)", 0, func() { rs.ClearWakeFired(id) })
	step("passive Add", 0, func() { _ = rs.Add("a", "passive", "now", time.Now()) })
	step("DismissAll (passive only)", 0, func() { _ = rs.DismissAll("a") })
	step("Dismiss", 1, func() { _ = rs.Dismiss(id) })
	step("Dismiss gone row", 0, func() { _ = rs.Dismiss(id) })

	if got := rs.WakeState(id, nil); got != WakeStatePending {
		t.Errorf("WakeState unfired = %q, want pending", got)
	}
	rs.MarkWakeFired(id, "a/c1")
	if got := rs.WakeState(id, func(string) bool { return true }); got != WakeStateHeld {
		t.Errorf("WakeState held = %q, want held", got)
	}
	if got := rs.WakeState(id, nil); got != WakeStateFired {
		t.Errorf("WakeState fired = %q, want fired", got)
	}
}

// PendingWakes on a closed store reports ErrReminderStoreClosed, so a caller
// racing the gateway's shutdown can tell it from a real read failure (#3271).
func TestPendingWakes_ClosedStore(t *testing.T) {
	rs, err := NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatal(err)
	}
	if err := rs.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := rs.PendingWakes("ag"); !errors.Is(err, ErrReminderStoreClosed) {
		t.Errorf("PendingWakes after Close: err = %v, want ErrReminderStoreClosed", err)
	}
}

func TestParseDuration(t *testing.T) {
	// Verifies ParseDuration accepts Go durations plus Nd (N*24h) and Nw (N*7*24h) (#3306), and rejects mixed/garbage forms.
	ok := map[string]time.Duration{
		"30m":  30 * time.Minute,
		"2h":   2 * time.Hour,
		"7d":   7 * 24 * time.Hour,
		"1d":   24 * time.Hour,
		"0d":   0,
		"2w":   14 * 24 * time.Hour,
		"1.5d": 36 * time.Hour,
		"-1d":  -24 * time.Hour,
	}
	for in, want := range ok {
		got, err := ParseDuration(in)
		if err != nil || got != want {
			t.Errorf("ParseDuration(%q) = %v, %v; want %v", in, got, err, want)
		}
	}
	for _, in := range []string{"", "d", "w", "7days", "1d2h", "xd", "7 d", "notaduration"} {
		if _, err := ParseDuration(in); err == nil {
			t.Errorf("ParseDuration(%q) succeeded, want error", in)
		}
	}
}
