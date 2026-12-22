package usagelog

import (
	"database/sql"
	"encoding/json"
	"fmt"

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
// carried any.
func (s *Store) newestResets(account string) (*delegator.UsageResets, error) {
	var raw string
	err := s.db.QueryRow(`SELECT resets FROM usage_reports WHERE account = ? AND resets IS NOT NULL ORDER BY received_at DESC, id DESC LIMIT 1`, account).Scan(&raw)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("usagelog: resets: %w", err)
	}
	var r delegator.UsageResets
	if err := json.Unmarshal([]byte(raw), &r); err != nil {
		return nil, fmt.Errorf("usagelog: resets: %w", err)
	}
	return &r, nil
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
