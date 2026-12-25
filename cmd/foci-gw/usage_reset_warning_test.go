package main

import (
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/usagelog"
)

func resetHistory(t *testing.T, now *time.Time) *usagelog.Binding {
	t.Helper()
	st, err := usagelog.Open(filepath.Join(t.TempDir(), usagelog.FileName))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return &usagelog.Binding{Store: st, Backend: "codex", Account: "codex", AgentID: "a", Now: func() time.Time { return *now }}
}

// TestDueResetWarnings: one warning per reset, only once its expiry is within
// the limit, and none when it is off.
func TestDueResetWarnings(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := resetHistory(t, &now)
	h.Record(delegator.UsageReport{Source: "x", Resets: &delegator.UsageResets{Available: 3, Credits: []delegator.UsageReset{
		{ID: "a", ExpiresAt: now.Add(50 * time.Hour)}, {ID: "b", ExpiresAt: now.Add(100 * time.Hour)}, {ID: "c"},
	}}})
	const limit = 48 * time.Hour
	if n := dueResetWarnings(h, "Codex", limit, 0); len(n) != 0 {
		t.Fatalf("too early: %q", n)
	}
	now = now.Add(3 * time.Hour)
	if n := dueResetWarnings(h, "Codex", 0, 0); len(n) != 0 {
		t.Fatalf("off: %q", n)
	}
	n := dueResetWarnings(h, "Codex", limit, 0)
	if len(n) != 1 || !strings.Contains(n[0], "Codex usage reset expires in 1d 23h") {
		t.Fatalf("warnings = %q, want one for a", n)
	}
	if n := dueResetWarnings(h, "Codex", limit, 0); len(n) != 0 {
		t.Fatalf("repeated: %q", n)
	}
}

// TestAppUsage_Resets: the app gets the resets with their expiry, also when
// the account has no window figure, and nothing when it holds none.
func TestAppUsage_Resets(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	h := resetHistory(t, &now)
	read := appUsageFromBinding(h)
	h.Record(delegator.UsageReport{Source: "x", Resets: &delegator.UsageResets{Available: 1, Credits: []delegator.UsageReset{{ID: "a", ExpiresAt: now.Add(time.Hour)}}}})
	u := read()
	if u == nil || u.Windows == nil || u.Resets == nil || u.Resets.Available != 1 || u.Resets.Items[0].ExpiresMs != now.Add(time.Hour).UnixMilli() {
		t.Fatalf("usage = %+v, want one reset and a non-nil window list", u)
	}
	now = now.Add(2 * time.Hour)
	if u := read(); u != nil {
		t.Fatalf("after it expired: %+v, want nothing", u)
	}
}
