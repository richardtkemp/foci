package session

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/timeutil"
)

// migrateReportedContextWindow adds the model_window column (#3350). A row
// saved before it holds 0 there and is never read: a backend could have
// reported a window it had lowered itself (Claude Code's auto-compact
// window, 600K on the work Mac), and such a row cannot be told apart.
// "duplicate column name" on every later start is the steady state.
func migrateReportedContextWindow(db *sql.DB) {
	_, err := db.Exec(`ALTER TABLE reported_context_window ADD COLUMN model_window INTEGER NOT NULL DEFAULT 0`)
	if err != nil && !strings.Contains(err.Error(), "duplicate column name") {
		sessLog.Errorf("migrate reported_context_window: %v", err)
	}
}

// SaveReportedContextWindow records the context window tokens that a
// backend reported for a session on account running model (#3333 Q10). A
// newer report for the same account and model overwrites the older one.
// An empty account or model, or tokens <= 0, records nothing. The caller
// saves only the model's own window, never one the backend lowered (#3350).
func (idx *SessionIndex) SaveReportedContextWindow(account, model string, tokens int, at time.Time) error {
	if account == "" || model == "" || tokens <= 0 {
		return nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	if _, err := idx.db.Exec(
		`INSERT INTO reported_context_window (account, model, context_window, reported_at, model_window)
		 VALUES (?, ?, ?, ?, 1)
		 ON CONFLICT (account, model) DO UPDATE SET
		   context_window = excluded.context_window, reported_at = excluded.reported_at,
		   model_window = 1`,
		account, model, tokens, timeutil.Format(at),
	); err != nil {
		return fmt.Errorf("reported_context_window: save %q/%q: %w", account, model, err)
	}
	return nil
}

// ReportedContextWindow returns the last context window a backend reported
// for account running model, or 0 when none is recorded or the row predates
// model_window (#3350).
func (idx *SessionIndex) ReportedContextWindow(account, model string) (int, error) {
	return idx.ReportedContextWindowSince(account, model, time.Time{})
}

// ReportedContextWindowSince is ReportedContextWindow, limited to a window
// reported at or after since (#3540).
func (idx *SessionIndex) ReportedContextWindowSince(account, model string, since time.Time) (int, error) {
	if account == "" || model == "" {
		return 0, nil
	}
	idx.mu.Lock()
	defer idx.mu.Unlock()
	var tokens int
	var reportedAt string
	err := idx.db.QueryRow(
		`SELECT context_window, reported_at FROM reported_context_window
		 WHERE account = ? AND model = ? AND model_window = 1`,
		account, model,
	).Scan(&tokens, &reportedAt)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("reported_context_window: read %q/%q: %w", account, model, err)
	}
	if since.IsZero() {
		return tokens, nil
	}
	// Compared as times, not text: the stored offset changes with DST.
	at, err := time.Parse(time.RFC3339, reportedAt)
	if err != nil {
		return 0, fmt.Errorf("reported_context_window: reported_at %q/%q: %w", account, model, err)
	}
	if at.Before(since) {
		return 0, nil
	}
	return tokens, nil
}
