package memory

// Scheduled checks (#3504): a check runs a list of shell commands at a set
// time with no model. The rows live in the reminders database, beside the
// wakes they are scheduled like, and survive a restart: a check due while
// foci was down runs at the next start. The engine that runs them is
// internal/checks.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"foci/internal/timeutil"
)

// Check states. A check waits for the user's approval (CheckStateApproval)
// when a command of it is outside the agent's permission rules; it is armed
// (CheckStateScheduled) once approved or when no approval was needed; once
// it has run red or failed it holds its report until the report's turn has
// run (CheckStateReporting). A green check, a delivered report and a
// cancelled or denied check are deleted.
const (
	CheckStateApproval  = "approval"
	CheckStateScheduled = "scheduled"
	CheckStateReporting = "reporting"
)

// Check is one stored scheduled check.
type Check struct {
	ID         int64
	AgentID    string
	SessionKey string // the owning session: the one that created the check
	Title      string
	Why        string   // the PR, ruling or reason the check confirms
	Commands   []string // run in order, every one, whatever the others exit with
	// Script is the path of a script run after Commands ("" = none), and
	// ScriptHash the SHA-256 (hex) of its content when the check was
	// created: a script whose content differs at run time is refused.
	Script     string
	ScriptHash string
	TodoID     int64         // a foci todo closed when the check goes green (0 = none)
	Timeout    time.Duration // per command
	DueAt      time.Time
	Created    time.Time
	State      string
	// Approved is set when the user approved the check's commands; an
	// approved check runs them without the agent's rules being asked again.
	Approved bool
	// ApprovalTarget is the session whose chat shows the approval request
	// now, ApprovalAskedAt when it was posted there and ApprovalMsgID the
	// platform message id of the prompt (for a restart's restore).
	ApprovalTarget  string
	ApprovalAskedAt time.Time
	ApprovalMsgID   string
	// ApprovalWhy says why the user is asked (which command no rule allows).
	ApprovalWhy string
	// Report is the brief a red or failed check opens its chat with, and
	// ReportSession the session it goes to (CheckStateReporting only).
	Report        string
	ReportSession string
}

// ErrCheckNotFound is the error for a check id the agent does not have.
var ErrCheckNotFound = errors.New("no such check")

// CheckStore persists scheduled checks in the reminders database.
type CheckStore struct {
	db *sql.DB
}

// checkColumns is the column list every read selects, in scanCheck's order.
const checkColumns = `id, agent_id, session_key, title, why, commands, script, script_hash, todo_id,
	timeout_secs, due_at, created, state, approved, approval_target, approval_asked_at,
	approval_msg_id, approval_why, report, report_session`

// NewCheckStore opens the checks table in rs's database, creating it when
// missing.
func NewCheckStore(rs *ReminderStore) (*CheckStore, error) {
	if rs == nil {
		return nil, errors.New("no reminder store")
	}
	_, err := rs.db.Exec(`CREATE TABLE IF NOT EXISTS checks (
		id                INTEGER PRIMARY KEY AUTOINCREMENT,
		agent_id          TEXT    NOT NULL,
		session_key       TEXT    NOT NULL DEFAULT '',
		title             TEXT    NOT NULL,
		why               TEXT    NOT NULL DEFAULT '',
		commands          TEXT    NOT NULL DEFAULT '[]',
		script            TEXT    NOT NULL DEFAULT '',
		script_hash       TEXT    NOT NULL DEFAULT '',
		todo_id           INTEGER NOT NULL DEFAULT 0,
		timeout_secs      INTEGER NOT NULL DEFAULT 0,
		due_at            TEXT    NOT NULL,
		created           TEXT    NOT NULL,
		state             TEXT    NOT NULL,
		approved          INTEGER NOT NULL DEFAULT 0,
		approval_target   TEXT    NOT NULL DEFAULT '',
		approval_asked_at TEXT    NOT NULL DEFAULT '',
		approval_msg_id   TEXT    NOT NULL DEFAULT '',
		approval_why      TEXT    NOT NULL DEFAULT '',
		report            TEXT    NOT NULL DEFAULT '',
		report_session    TEXT    NOT NULL DEFAULT ''
	)`)
	if err != nil {
		return nil, fmt.Errorf("create checks table: %w", err)
	}
	return &CheckStore{db: rs.db}, nil
}

// Add stores c and returns its id. c.ID and c.Created are ignored.
func (s *CheckStore) Add(c Check) (int64, error) {
	cmds, err := json.Marshal(c.Commands)
	if err != nil {
		return 0, err
	}
	res, err := s.db.Exec(`INSERT INTO checks (agent_id, session_key, title, why, commands, script, script_hash,
		todo_id, timeout_secs, due_at, created, state, approved, approval_why)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		c.AgentID, c.SessionKey, c.Title, c.Why, string(cmds), c.Script, c.ScriptHash,
		c.TodoID, int64(c.Timeout/time.Second), timeutil.Format(c.DueAt), timeutil.Format(timeutil.Now()),
		c.State, boolInt(c.Approved), c.ApprovalWhy)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Get returns agentID's check id, or ErrCheckNotFound.
func (s *CheckStore) Get(agentID string, id int64) (Check, error) {
	row := s.db.QueryRow(`SELECT `+checkColumns+` FROM checks WHERE agent_id = ? AND id = ?`, agentID, id) //nolint:gosec // G202: constant column list
	c, err := scanCheck(row)
	if errors.Is(err, sql.ErrNoRows) {
		return Check{}, ErrCheckNotFound
	}
	return c, err
}

// List returns agentID's checks, soonest due first.
func (s *CheckStore) List(agentID string) ([]Check, error) {
	rows, err := s.db.Query(`SELECT `+checkColumns+` FROM checks WHERE agent_id = ? ORDER BY unixepoch(due_at), id`, agentID) //nolint:gosec // G202: constant column list
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Check
	for rows.Next() {
		c, err := scanCheck(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// SetApprovalPrompt records where check id's approval request is shown now.
func (s *CheckStore) SetApprovalPrompt(id int64, target string, askedAt time.Time, msgID string) error {
	return s.update(id, `UPDATE checks SET approval_target = ?, approval_asked_at = ?, approval_msg_id = ? WHERE id = ?`,
		target, timeutil.Format(askedAt), msgID, id)
}

// Approve marks check id approved and arms it (CheckStateScheduled).
func (s *CheckStore) Approve(id int64) error {
	return s.update(id, `UPDATE checks SET approved = 1, state = ?, approval_target = '', approval_msg_id = '' WHERE id = ? AND state = ?`,
		CheckStateScheduled, id, CheckStateApproval)
}

// SetReporting stores check id's report and the session it goes to.
func (s *CheckStore) SetReporting(id int64, session, report string) error {
	return s.update(id, `UPDATE checks SET state = ?, report = ?, report_session = ? WHERE id = ?`,
		CheckStateReporting, report, session, id)
}

// Delete removes check id; deleted reports whether a row was removed.
func (s *CheckStore) Delete(id int64) (deleted bool, err error) {
	res, err := s.db.Exec(`DELETE FROM checks WHERE id = ?`, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// update runs an UPDATE for check id; a missing row is ErrCheckNotFound.
func (s *CheckStore) update(id int64, query string, args ...any) error {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("check %d: %w", id, ErrCheckNotFound)
	}
	return nil
}

type rowScanner interface{ Scan(dest ...any) error }

func scanCheck(r rowScanner) (Check, error) {
	var c Check
	var cmds, due, created, asked string
	var timeoutSecs int64
	var approved int
	if err := r.Scan(&c.ID, &c.AgentID, &c.SessionKey, &c.Title, &c.Why, &cmds, &c.Script, &c.ScriptHash, &c.TodoID,
		&timeoutSecs, &due, &created, &c.State, &approved, &c.ApprovalTarget, &asked,
		&c.ApprovalMsgID, &c.ApprovalWhy, &c.Report, &c.ReportSession); err != nil {
		return Check{}, err
	}
	if err := json.Unmarshal([]byte(cmds), &c.Commands); err != nil {
		return Check{}, fmt.Errorf("check %d: commands: %w", c.ID, err)
	}
	c.Timeout = time.Duration(timeoutSecs) * time.Second
	c.DueAt, _ = time.Parse(time.RFC3339, due)
	c.Created, _ = time.Parse(time.RFC3339, created)
	if asked != "" {
		c.ApprovalAskedAt, _ = time.Parse(time.RFC3339, asked)
	}
	c.Approved = approved != 0
	return c, nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
