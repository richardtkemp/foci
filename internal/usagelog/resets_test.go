package usagelog

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/delegator"
)

// TestResets_StoredAndExpired: Current shows the resets of the newest report
// that carries them, whatever later reports leave out, across a reopen, and
// without those expired since.
func TestResets_StoredAndExpired(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Unix(1_800_000_000, 0)
	b := &Binding{Store: st, Backend: "codex", Account: "codex", AgentID: "a", Now: func() time.Time { return now },
		OnError: func(err error) { t.Error(err) }}
	b.Record(delegator.UsageReport{Source: "x", Resets: &delegator.UsageResets{Available: 2, Credits: []delegator.UsageReset{
		{ID: "one", ExpiresAt: now.Add(time.Hour)}, {ID: "two", ExpiresAt: now.Add(9 * time.Hour)},
	}}})
	now = now.Add(time.Minute)
	b.Record(delegator.UsageReport{Source: "x"})
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	if b.Store, err = Open(path); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = b.Store.Close() }()
	cur, _, err := b.Current()
	if err != nil || cur.Resets.Available != 2 || cur.Resets.Credits[0].ID != "one" {
		t.Fatalf("resets = %+v (%v), want both", cur.Resets, err)
	}
	now = now.Add(2 * time.Hour)
	if cur, _, _ = b.Current(); cur.Resets.Available != 1 || cur.Resets.Credits[0].ID != "two" {
		t.Fatalf("after the first expired: %+v, want only two", cur.Resets)
	}
	b.Record(delegator.UsageReport{Source: "x", Resets: &delegator.UsageResets{}})
	if cur, _, _ = b.Current(); cur.Resets.Available != 0 {
		t.Fatalf("after a report of none: %+v", cur.Resets)
	}

	for i, want := range []bool{true, false} {
		if got, err := b.ClaimResetWarning("two"); err != nil || got != want {
			t.Errorf("claim %d = %v, %v; want %v", i, got, err, want)
		}
	}
	other := *b
	other.Account = "other"
	if got, _ := other.ClaimResetWarning("two"); !got {
		t.Error("another account's warning was taken as given")
	}
}

// TestOpen_AddsResetsToAnOldHistory: a history made before #3519 opens, keeps
// its rows and stores resets.
func TestOpen_AddsResetsToAnOldHistory(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{
		`CREATE TABLE usage_reports (id INTEGER PRIMARY KEY AUTOINCREMENT, received_at INTEGER NOT NULL, backend TEXT NOT NULL, account TEXT NOT NULL, agent_id TEXT NOT NULL, source TEXT NOT NULL, payload TEXT NOT NULL DEFAULT '')`,
		`INSERT INTO usage_reports (received_at, backend, account, agent_id, source) VALUES (1, 'codex', 'codex', 'a', 'x')`,
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	_ = db.Close()
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = st.Close() }()
	at := time.Unix(1_800_000_000, 0)
	if err := st.Save(delegator.UsageReport{ReceivedAt: at, Backend: "codex", Account: "codex", AgentID: "a", Source: "x", Resets: &delegator.UsageResets{Available: 3}}); err != nil {
		t.Fatal(err)
	}
	cur, err := st.Current("codex", at)
	if err != nil || cur.Resets.Available != 3 {
		t.Errorf("resets = %+v (%v), want 3", cur.Resets, err)
	}
	if rs, err := st.Reports("codex"); err != nil || len(rs) != 2 {
		t.Errorf("reports = %d (%v), want the old one kept", len(rs), err)
	}
}
