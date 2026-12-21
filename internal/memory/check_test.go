package memory

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newTestCheckStore(t *testing.T) *CheckStore {
	t.Helper()
	rs, err := NewReminderStore(filepath.Join(t.TempDir(), "reminders.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = rs.Close() })
	cs, err := NewCheckStore(rs)
	if err != nil {
		t.Fatal(err)
	}
	return cs
}

// TestCheckStoreLifecycle walks a check through the store: stored waiting
// for approval, its prompt recorded, approved, reporting, deleted.
func TestCheckStoreLifecycle(t *testing.T) {
	cs := newTestCheckStore(t)
	due := time.Date(2030, 1, 2, 9, 0, 0, 0, time.UTC)
	id, err := cs.Add(Check{
		AgentID: "a", SessionKey: "a/c1", Title: "deploy live", Why: "PR #9",
		Commands: []string{"true", "test -f /x"}, Script: "/s.sh", ScriptHash: "abc",
		TodoID: 7, Timeout: 90 * time.Second, DueAt: due, State: CheckStateApproval, ApprovalWhy: "no rule",
	})
	if err != nil {
		t.Fatal(err)
	}
	c, err := cs.Get("a", id)
	if err != nil {
		t.Fatal(err)
	}
	if c.Title != "deploy live" || len(c.Commands) != 2 || c.Commands[1] != "test -f /x" || c.Script != "/s.sh" ||
		c.ScriptHash != "abc" || c.TodoID != 7 || c.Timeout != 90*time.Second || !c.DueAt.Equal(due) ||
		c.State != CheckStateApproval || c.Approved || c.ApprovalWhy != "no rule" || c.Created.IsZero() {
		t.Fatalf("round trip lost a field: %+v", c)
	}
	if _, err := cs.Get("other", id); !errors.Is(err, ErrCheckNotFound) {
		t.Fatalf("another agent's Get = %v, want ErrCheckNotFound", err)
	}

	asked := time.Date(2030, 1, 1, 8, 0, 0, 0, time.UTC)
	if err := cs.SetApprovalPrompt(id, "a/c1", asked, "m1"); err != nil {
		t.Fatal(err)
	}
	c, _ = cs.Get("a", id)
	if c.ApprovalTarget != "a/c1" || c.ApprovalMsgID != "m1" || !c.ApprovalAskedAt.Equal(asked) {
		t.Fatalf("approval prompt not recorded: %+v", c)
	}

	if err := cs.Approve(id); err != nil {
		t.Fatal(err)
	}
	c, _ = cs.Get("a", id)
	if c.State != CheckStateScheduled || !c.Approved || c.ApprovalTarget != "" {
		t.Fatalf("approve: %+v", c)
	}
	if err := cs.Approve(id); err == nil {
		t.Fatal("a second Approve of an armed check should fail (it is not waiting)")
	}

	if err := cs.SetReporting(id, "a/ix", "brief"); err != nil {
		t.Fatal(err)
	}
	all, err := cs.List("a")
	if err != nil || len(all) != 1 || all[0].State != CheckStateReporting || all[0].Report != "brief" || all[0].ReportSession != "a/ix" {
		t.Fatalf("list after reporting: %+v %v", all, err)
	}

	if ok, err := cs.Delete(id); err != nil || !ok {
		t.Fatalf("delete = %v %v", ok, err)
	}
	if ok, _ := cs.Delete(id); ok {
		t.Fatal("second delete reported a row")
	}
	if err := cs.SetReporting(id, "x", "y"); !errors.Is(err, ErrCheckNotFound) {
		t.Fatalf("update of a deleted check = %v, want ErrCheckNotFound", err)
	}
}

// TestCheckStoreListOrder lists soonest due first, per agent.
func TestCheckStoreListOrder(t *testing.T) {
	cs := newTestCheckStore(t)
	base := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	for i, h := range []int{5, 1, 3} {
		if _, err := cs.Add(Check{AgentID: "a", Title: string(rune('x' + i)), DueAt: base.Add(time.Duration(h) * time.Hour), State: CheckStateScheduled}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := cs.Add(Check{AgentID: "b", Title: "other", DueAt: base, State: CheckStateScheduled}); err != nil {
		t.Fatal(err)
	}
	all, err := cs.List("a")
	if err != nil {
		t.Fatal(err)
	}
	if len(all) != 3 || all[0].Title != "y" || all[1].Title != "z" || all[2].Title != "x" {
		t.Fatalf("order: %+v", all)
	}
}
