package session

import (
	"database/sql"
	"errors"
	"fmt"
	"time"

	"foci/internal/timeutil"
)

// SaveReportedContextWindow records the context window tokens that a
// backend reported for a session on account running model (#3333 Q10). A
// newer report for the same account and model overwrites the older one.
// An empty account or model, or tokens <= 0, records nothing.
func (idx *SessionIndex) SaveReportedContextWindow(account, model string, tokens int, at time.Time) error {
	if account == "" || model == "" || tokens <= 0 {
		return nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if _, err := idx.db.Exec(
		`INSERT INTO reported_context_window (account, model, context_window, reported_at)
		 VALUES (?, ?, ?, ?)
		 ON CONFLICT (account, model) DO UPDATE SET
		   context_window = excluded.context_window, reported_at = excluded.reported_at`,
		account, model, tokens, timeutil.Format(at),
	); err != nil {
		return fmt.Errorf("reported_context_window: save %q/%q: %w", account, model, err)
	}
	return nil
}

// ReportedContextWindow returns the last context window a backend reported
// for account running model, or 0 when none is recorded.
func (idx *SessionIndex) ReportedContextWindow(account, model string) (int, error) {
	if account == "" || model == "" {
		return 0, nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var tokens int
	err := idx.db.QueryRow(
		`SELECT context_window FROM reported_context_window WHERE account = ? AND model = ?`,
		account, model,
	).Scan(&tokens)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reported_context_window: read %q/%q: %w", account, model, err)
	}
	return tokens, nil
}
