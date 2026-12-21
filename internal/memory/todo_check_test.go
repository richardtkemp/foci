package memory

// Tests for #3505: a todo's scheduled check, stored in the todo's row.

import (
	"errors"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/sqlite"
)

// TestTodoCheckColumnsMigrate: a todos table from before #3505 gains the
// check columns on open, and its rows have no check.
func TestTodoCheckColumnsMigrate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "todo.db")
	db, err := sqlite.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE todos (
		id INTEGER NOT NULL, text TEXT NOT NULL, status TEXT NOT NULL DEFAULT 'open',
		priority TEXT NOT NULL DEFAULT 'medium', tags TEXT NOT NULL DEFAULT '', close_reason TEXT NOT NULL DEFAULT '',
		agent_id TEXT NOT NULL, created_at TEXT NOT NULL, completed_at TEXT, updated_at TEXT,
		PRIMARY KEY (agent_id, id))`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO todos (id, text, agent_id, created_at) VALUES (1, 'old', 'a', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatal(err)
	}
	_ = db.Close()
	s, err := NewTodoStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	item, err := s.Get("a", 1)
	if err != nil || item.Check != nil {
		t.Fatalf("old row: %+v %v", item, err)
	}
	if err := s.SetCheck("a", 1, TodoCheck{State: CheckStateScheduled, DueAt: time.Now().Add(time.Hour), Commands: []string{"x"}}); err != nil {
		t.Fatal(err)
	}
}

// TestTodoCheckRoundTrip: every check field survives a write and a read.
func TestTodoCheckRoundTrip(t *testing.T) {
	s := newTestTodoStore(t)
	id, _ := s.Add("a", "t", "", "")
	due := time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)
	want := TodoCheck{State: CheckStateApproval, DueAt: due, Commands: []string{"a b", "c"}, Script: "/s.sh", ScriptHash: "h",
		Timeout: 90 * time.Second, Session: "a/c1", ApprovalTarget: "a/c1", ApprovalAskedAt: due, ApprovalMsgID: "m", ApprovalWhy: "why"}
	if err := s.SetCheck("a", id, want); err != nil {
		t.Fatal(err)
	}
	item, _ := s.Get("a", id)
	got := item.Check
	if got == nil || got.State != want.State || !got.DueAt.Equal(due) || len(got.Commands) != 2 || got.Commands[0] != "a b" ||
		got.Script != "/s.sh" || got.ScriptHash != "h" || got.Timeout != want.Timeout || got.Session != "a/c1" ||
		got.ApprovalTarget != "a/c1" || !got.ApprovalAskedAt.Equal(due) || got.ApprovalMsgID != "m" || got.ApprovalWhy != "why" {
		t.Fatalf("read back %+v", got)
	}
	if err := s.ClearCheck("a", id); err != nil {
		t.Fatal(err)
	}
	if item, _ := s.Get("a", id); item.Check != nil {
		t.Fatalf("cleared check still read: %+v", item.Check)
	}
}

// TestPendingCheckHidesFromOpenListings: a pending check hides its todo from
// active, open, started, the open-by-tag count and an active search filter;
// checking and all show it; a check that ran does not hide it.
func TestPendingCheckHidesFromOpenListings(t *testing.T) {
	s := newTestTodoStore(t)
	plain, _ := s.Add("a", "plain", "", "background")
	hidden, _ := s.Add("a", "hidden", "", "background")
	ran, _ := s.Add("a", "ran", "", "background")
	if err := s.SetCheck("a", hidden, TodoCheck{State: CheckStateScheduled, DueAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if err := s.SetCheck("a", ran, TodoCheck{State: CheckStateRed, DueAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	ids := func(status string) map[int64]bool {
		items, err := s.List("a", status, nil, "", "", false, 0)
		if err != nil {
			t.Fatal(err)
		}
		m := map[int64]bool{}
		for _, it := range items {
			m[it.ID] = true
		}
		return m
	}
	for _, st := range []string{"active", "open"} {
		if got := ids(st); got[hidden] || !got[plain] || !got[ran] {
			t.Errorf("%s = %v", st, got)
		}
	}
	if got := ids(StatusChecking); len(got) != 1 || !got[hidden] {
		t.Errorf("checking = %v", got)
	}
	if got := ids(""); len(got) != 3 {
		t.Errorf("all = %v", got)
	}
	if n, _ := s.CountOpenByTag("a", "background"); n != 2 {
		t.Errorf("CountOpenByTag = %d, want 2", n)
	}
	if n, _ := s.CountList("a", "open", nil, ""); n != 2 {
		t.Errorf("CountList open = %d, want 2", n)
	}
	item, _ := s.Get("a", hidden)
	if matchesStatusFilter(item, "active") || !matchesStatusFilter(item, StatusChecking) || !matchesStatusFilter(item, "") {
		t.Error("search status filter disagrees with the list filter")
	}
}

// TestCloseCancelsPendingCheck: closing or removing a todo cancels a
// pending check and tells the observer; a check that already ran is left
// as it is and the observer is not told.
func TestCloseCancelsPendingCheck(t *testing.T) {
	s := newTestTodoStore(t)
	var told []int64
	s.SetCheckObserver(func(agentID string, id int64, prev TodoCheck) {
		if agentID != "a" || prev.State != CheckStateScheduled {
			t.Errorf("observer got %s %d %+v", agentID, id, prev)
		}
		told = append(told, id)
	})
	pending, _ := s.Add("a", "p", "", "")
	ran, _ := s.Add("a", "r", "", "")
	removed, _ := s.Add("a", "x", "", "")
	_ = s.SetCheck("a", pending, TodoCheck{State: CheckStateScheduled})
	_ = s.SetCheck("a", ran, TodoCheck{State: CheckStateRed})
	_ = s.SetCheck("a", removed, TodoCheck{State: CheckStateScheduled})
	if err := s.Transition("a", pending, "done", "by hand"); err != nil {
		t.Fatal(err)
	}
	if err := s.Transition("a", ran, "dropped", "moot"); err != nil {
		t.Fatal(err)
	}
	if err := s.Remove("a", removed); err != nil {
		t.Fatal(err)
	}
	if item, _ := s.Get("a", pending); item.Check.State != CheckStateCancelled {
		t.Errorf("pending → %s, want cancelled", item.Check.State)
	}
	if item, _ := s.Get("a", ran); item.Check.State != CheckStateRed {
		t.Errorf("ran → %s, want red kept", item.Check.State)
	}
	if len(told) != 2 || told[0] != pending || told[1] != removed {
		t.Errorf("observer told %v, want [%d %d]", told, pending, removed)
	}
}

// TestCheckRunWritesAreGuarded: a run's result is recorded only on an armed
// check of an open todo, so a todo closed or a check changed while it ran
// is left alone.
func TestCheckRunWritesAreGuarded(t *testing.T) {
	s := newTestTodoStore(t)
	id, _ := s.Add("a", "t", "", "")
	_ = s.SetCheck("a", id, TodoCheck{State: CheckStateScheduled})
	if err := s.CheckGreen("a", id, time.Now(), "evidence"); err != nil {
		t.Fatal(err)
	}
	item, _ := s.Get("a", id)
	if item.Status != "done" || item.CloseReason != "evidence" || item.Check.State != CheckStateGreen || item.Check.RanAt.IsZero() {
		t.Fatalf("after green: %+v %+v", item, item.Check)
	}
	if err := s.CheckGreen("a", id, time.Now(), "again"); !errors.Is(err, ErrCheckChanged) {
		t.Fatalf("second green = %v", err)
	}
	other, _ := s.Add("a", "o", "", "")
	_ = s.SetCheck("a", other, TodoCheck{State: CheckStateScheduled})
	_ = s.Transition("a", other, "done", "closed meanwhile")
	if err := s.CheckRan("a", other, CheckStateRed, time.Now(), "a/i", "brief"); !errors.Is(err, ErrCheckChanged) {
		t.Fatalf("red on a closed todo = %v", err)
	}
	if err := s.CheckRan("a", other, CheckStateGreen, time.Now(), "", ""); err == nil {
		t.Fatal("CheckRan accepted green")
	}
}

// TestSortByDue: --sort due lists the soonest check first, items without a
// check last.
func TestSortByDue(t *testing.T) {
	s := newTestTodoStore(t)
	none, _ := s.Add("a", "none", "", "")
	late, _ := s.Add("a", "late", "", "")
	soon, _ := s.Add("a", "soon", "", "")
	_ = s.SetCheck("a", late, TodoCheck{State: CheckStateRed, DueAt: time.Now().Add(2 * time.Hour)})
	_ = s.SetCheck("a", soon, TodoCheck{State: CheckStateRed, DueAt: time.Now().Add(time.Hour)})
	items, err := s.List("a", "", nil, "", "due", false, 0)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 3 || items[0].ID != soon || items[1].ID != late || items[2].ID != none {
		t.Fatalf("order %d %d %d", items[0].ID, items[1].ID, items[2].ID)
	}
}
