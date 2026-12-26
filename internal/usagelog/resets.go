package usagelog

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"foci/internal/delegator"
)

// The account's banked usage resets in the history (#3519): each report's own
// (usage_reports.resets, NULL = the report says nothing about them), and the
// expiry warnings already given.

// addResets adds them to a history made before #3519. The index holds only
// the reports that carry resets, so the newest is found at once among the
// many that do not.
func addResets(db *sql.DB) error {
	var n int
	if err := db.QueryRow(`SELECT COUNT(*) FROM pragma_table_info('usage_reports') WHERE name = 'resets'`).Scan(&n); err != nil {
		return fmt.Errorf("usagelog: columns: %w", err)
	}
	stmts := []string{
		`CREATE INDEX IF NOT EXISTS usage_reports_resets ON usage_reports(account, received_at) WHERE resets IS NOT NULL`,
		`CREATE TABLE IF NOT EXISTS usage_reset_warnings (
			account   TEXT NOT NULL,
			reset_id  TEXT NOT NULL,
			warned_at INTEGER NOT NULL, -- Unix nanoseconds
			PRIMARY KEY (account, reset_id)
		)`,
	}
	if n == 0 {
		stmts = append([]string{`ALTER TABLE usage_reports ADD COLUMN resets TEXT`}, stmts...)
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			return fmt.Errorf("usagelog: add resets: %w", err)
		}
	}
	return nil
}

// resetsColumn is r as usage_reports.resets stores it; nil (NULL) for none
// reported.
func resetsColumn(r *delegator.UsageResets) (any, error) {
	if r == nil {
		return nil, nil
	}
	b, err := json.Marshal(r)
	if err != nil {
		return nil, fmt.Errorf("usagelog: resets: %w", err)
	}
	return string(b), nil
}

// newestResets is account's newest reported resets; nil when no report
// carried any. codex now and then reports only how many there are ("credits":
// null, 1 read in 100) with no id or expiry. Such a report keeps the names of
// the last one that had them, or a reset near its expiry would look like one
// with none and go unused (#3530, 2026-12-26).
func (s *Store) newestResets(account string) (*delegator.UsageResets, error) {
	r, at, err := s.resetsReport(account, `resets IS NOT NULL`)
	if err != nil || r == nil || r.Available == 0 || len(r.Credits) > 0 {
		return r, err
	}
	named, _, err := s.resetsReport(account, `resets IS NOT NULL AND json_array_length(resets, '$.credits') > 0`)
	if err != nil || named == nil {
		return r, err
	}
	known := named.At(at).Credits // soonest first
	if gone := len(known) - r.Available; gone > 0 {
		known = known[gone:] // the soonest are used first
	}
	r.Credits = known
	return r, nil
}

// resetsReport is the resets of account's newest report that matches where,
// and when it was received; nil when there is none.
func (s *Store) resetsReport(account, where string) (*delegator.UsageResets, time.Time, error) {
	var (
		raw string
		at  int64
	)
	err := s.db.QueryRow(`SELECT resets, received_at FROM usage_reports WHERE account = ? AND `+where+` ORDER BY received_at DESC, id DESC LIMIT 1`, account).Scan(&raw, &at)
	if err == sql.ErrNoRows {
		return nil, time.Time{}, nil
	}
	if err != nil {
		return nil, time.Time{}, fmt.Errorf("usagelog: resets: %w", err)
	}
	var r delegator.UsageResets
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, time.Time{}, fmt.Errorf("usagelog: resets: %w", err)
	}
	return &r, time.Unix(0, at), nil
}

// ClaimResetWarning records that the expiry warning of the account's reset id
// is given, and reports whether this call is the first: the account's agents
// share one warning, and a restart does not repeat it.
func (b *Binding) ClaimResetWarning(id string) (bool, error) {
	if b == nil || b.Store == nil {
		return false, nil
	}
	res, err := b.Store.db.Exec(`INSERT OR IGNORE INTO usage_reset_warnings (account, reset_id, warned_at) VALUES (?, ?, ?)`, b.Account, id, b.now().UnixNano())
	if err != nil {
		return false, fmt.Errorf("usagelog: reset warning: %w", err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
