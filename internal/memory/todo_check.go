package memory

// Todo checks (#3505): a todo can carry a scheduled check, a list of shell
// commands foci runs at a set time with no model. The check is an attribute
// of the todo (Dick, 2026-12-21: "Checks are now an attribute of todos"), so
// it lives in the todo's own row, in the check_* columns. The engine that
// runs it is internal/checks.
//
// While the check is pending (waiting for the user's approval, or armed) the
// todo is hidden from the open listings: list's active/open/started, the open
// count, the background count. A green run closes the todo with the output as
// its close reason; a red or failed run leaves it open, so it shows again.

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"foci/internal/timeutil"
)

// Check states. approval and scheduled are pending: the check has not run,
// and the todo is hidden. The rest are what became of it; the commands stay,
// so the check can be armed again with a new due time.
const (
	CheckStateApproval  = "approval"  // waiting for the user's approval
	CheckStateScheduled = "scheduled" // armed: runs at its due time
	CheckStateGreen     = "green"     // ran, every command exited 0; the todo was closed
	CheckStateRed       = "red"       // ran, a command exited non-zero
	CheckStateFailed    = "failed"    // ran, a command could not run to its end, or was refused
	CheckStateDenied    = "denied"    // the user denied its approval request
	CheckStateCancelled = "cancelled" // the todo was closed or removed before it ran
)

// StatusChecking is the list/search status filter for the todos a pending
// check hides.
const StatusChecking = "checking"

// checkPendingSQL and checkNotPendingSQL are the WHERE fragments for "a
// pending check hides this item" and its negation.
const (
	checkPendingSQL    = ` AND check_state IN ('` + CheckStateApproval + `', '` + CheckStateScheduled + `')`
	checkNotPendingSQL = ` AND check_state NOT IN ('` + CheckStateApproval + `', '` + CheckStateScheduled + `')`
)

// TodoCheck is a todo's scheduled check.
type TodoCheck struct {
	State    string
	DueAt    time.Time
	Commands []string // run in order, every one, whatever the others exit with
	// Script is the path of a script run after Commands ("" = none), and
	// ScriptHash the SHA-256 (hex) of its content when it was set: a script
	// whose content differs at run time is refused.
	Script     string
	ScriptHash string
	Timeout    time.Duration // per command
	// Session is the owning session: the one that last set the check. Its
	// chat gets a denial notice, and the approval request when the app-wide
	// dialog cannot show it.
	Session string
	// Approved is set when the user approved exactly these commands (and
	// script hash); an approved check runs them without the rules being
	// asked again. Changing the commands or the script clears it.
	Approved bool
	// ApprovalTarget is the session whose chat shows the approval request
	// now, or checks.InAppDialog, ApprovalAskedAt when it was posted there, ApprovalMsgID the
	// platform message id of the prompt (for a restart's restore), and
	// ApprovalWhy which commands no rule allows.
	ApprovalTarget  string
	ApprovalAskedAt time.Time
	ApprovalMsgID   string
	ApprovalWhy     string
	// Report is the brief of a red or failed run while it has not yet been
	// delivered, and ReportSession the chat it went (or goes) to.
	Report        string
	ReportSession string
	RanAt         time.Time
}

// Pending reports whether c has not run yet (approval or scheduled): the
// state that hides its todo. A nil check is not pending.
func (c *TodoCheck) Pending() bool {
	return c != nil && (c.State == CheckStateApproval || c.State == CheckStateScheduled)
}

// SameRun reports whether c and o run the same thing: the same commands and
// the same script content. An approval covers exactly that.
func (c *TodoCheck) SameRun(o *TodoCheck) bool {
	return c != nil && o != nil && slices.Equal(c.Commands, o.Commands) && c.Script == o.Script && c.ScriptHash == o.ScriptHash
}

// todoCheckColumns are the check_* columns, added to an existing todos table.
var todoCheckColumns = []struct{ name, ddl string }{
	{"check_state", "TEXT NOT NULL DEFAULT ''"},
	{"check_due_at", "TEXT NOT NULL DEFAULT ''"},
	{"check_commands", "TEXT NOT NULL DEFAULT ''"},
	{"check_script", "TEXT NOT NULL DEFAULT ''"},
	{"check_script_hash", "TEXT NOT NULL DEFAULT ''"},
	{"check_timeout_secs", "INTEGER NOT NULL DEFAULT 0"},
	{"check_session", "TEXT NOT NULL DEFAULT ''"},
	{"check_approved", "INTEGER NOT NULL DEFAULT 0"},
	{"check_approval_target", "TEXT NOT NULL DEFAULT ''"},
	{"check_approval_asked_at", "TEXT NOT NULL DEFAULT ''"},
	{"check_approval_msg_id", "TEXT NOT NULL DEFAULT ''"},
	{"check_approval_why", "TEXT NOT NULL DEFAULT ''"},
	{"check_report", "TEXT NOT NULL DEFAULT ''"},
	{"check_report_session", "TEXT NOT NULL DEFAULT ''"},
	{"check_ran_at", "TEXT NOT NULL DEFAULT ''"},
}

// todoColumns is the column list every todo read selects, in scanTodo's
// order.
const todoColumns = `id, text, status, priority, tags, close_reason, agent_id, created_at, updated_at, completed_at,
	check_state, check_due_at, check_commands, check_script, check_script_hash, check_timeout_secs, check_session,
	check_approved, check_approval_target, check_approval_asked_at, check_approval_msg_id, check_approval_why,
	check_report, check_report_session, check_ran_at`

// addTodoCheckColumns adds the check_* columns a todos table lacks.
func addTodoCheckColumns(db *sql.DB) error {
	for _, c := range todoCheckColumns {
		if columnExists(db, "todos", c.name) {
			continue
		}
		if _, err := db.Exec("ALTER TABLE todos ADD COLUMN " + c.name + " " + c.ddl); err != nil {
			return fmt.Errorf("%s: %w", c.name, err)
		}
	}
	_, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_todos_check_state ON todos(agent_id, check_state)`)
	return err
}

type rowScanner interface{ Scan(dest ...any) error }

// scanTodo reads one row selected with todoColumns.
func scanTodo(r rowScanner) (*TodoItem, error) {
	var item TodoItem
	var createdAt string
	var updatedAt, completedAt sql.NullString
	var c TodoCheck
	var due, cmds, asked, ran string
	var timeoutSecs int64
	var approved int
	if err := r.Scan(&item.ID, &item.Text, &item.Status, &item.Priority, &item.Tags, &item.CloseReason, &item.AgentID,
		&createdAt, &updatedAt, &completedAt,
		&c.State, &due, &cmds, &c.Script, &c.ScriptHash, &timeoutSecs, &c.Session,
		&approved, &c.ApprovalTarget, &asked, &c.ApprovalMsgID, &c.ApprovalWhy,
		&c.Report, &c.ReportSession, &ran); err != nil {
		return nil, err
	}
	item.CreatedAt, _ = time.Parse(time.RFC3339Nano, createdAt)
	if updatedAt.Valid {
		item.UpdatedAt, _ = time.Parse(time.RFC3339Nano, updatedAt.String)
	}
	if completedAt.Valid {
		t, _ := time.Parse(time.RFC3339Nano, completedAt.String)
		item.CompletedAt = &t
	}
	if c.State != "" {
		if cmds != "" {
			if err := json.Unmarshal([]byte(cmds), &c.Commands); err != nil {
				return nil, fmt.Errorf("todo #%d: check commands: %w", item.ID, err)
			}
		}
		c.DueAt = parseCheckTime(due)
		c.ApprovalAskedAt = parseCheckTime(asked)
		c.RanAt = parseCheckTime(ran)
		c.Timeout = time.Duration(timeoutSecs) * time.Second
		c.Approved = approved != 0
		item.Check = &c
	}
	return &item, nil
}

func parseCheckTime(s string) time.Time {
	if s == "" {
		return time.Time{}
	}
	t, _ := time.Parse(time.RFC3339Nano, s)
	return t
}

func formatCheckTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return timeutil.FormatNano(t)
}

// SetCheckObserver sets fn, told when a todo close (done, dropped) or remove
// ended a pending check, with the check as it was. The check engine uses it
// to stop the check's timer and take its approval request down.
func (s *TodoStore) SetCheckObserver(fn func(agentID string, id int64, prev TodoCheck)) {
	s.checkEnded = fn
}

// pendingCheck returns todo id's check when it is pending, else nil.
func (s *TodoStore) pendingCheck(agentID string, id int64) *TodoCheck {
	item, err := s.Get(agentID, id)
	if err != nil || !item.Check.Pending() {
		return nil
	}
	return item.Check
}

func (s *TodoStore) notifyCheckEnded(agentID string, id int64, prev *TodoCheck) {
	if prev != nil && s.checkEnded != nil {
		s.checkEnded(agentID, id, *prev)
	}
}

// SetCheck stores c as todo id's check, replacing any it had. It does not
// touch the todo's text, status or updated_at.
func (s *TodoStore) SetCheck(agentID string, id int64, c TodoCheck) error {
	var cmds []byte
	if len(c.Commands) > 0 {
		var err error
		if cmds, err = json.Marshal(c.Commands); err != nil {
			return err
		}
	}
	return s.updateCheck(agentID, id, `UPDATE todos SET check_state = ?, check_due_at = ?, check_commands = ?, check_script = ?,
		check_script_hash = ?, check_timeout_secs = ?, check_session = ?, check_approved = ?, check_approval_target = ?,
		check_approval_asked_at = ?, check_approval_msg_id = ?, check_approval_why = ?, check_report = ?,
		check_report_session = ?, check_ran_at = ? WHERE agent_id = ? AND id = ?`,
		c.State, formatCheckTime(c.DueAt), string(cmds), c.Script, c.ScriptHash, int64(c.Timeout/time.Second), c.Session,
		boolInt(c.Approved), c.ApprovalTarget, formatCheckTime(c.ApprovalAskedAt), c.ApprovalMsgID, c.ApprovalWhy,
		c.Report, c.ReportSession, formatCheckTime(c.RanAt), agentID, id)
}

// ClearCheck removes todo id's check.
func (s *TodoStore) ClearCheck(agentID string, id int64) error {
	return s.SetCheck(agentID, id, TodoCheck{})
}

// SetCheckApprovalPrompt records where todo id's approval request is shown
// now. Only a check still waiting for approval is changed.
func (s *TodoStore) SetCheckApprovalPrompt(agentID string, id int64, target string, askedAt time.Time, msgID string) error {
	return s.updateCheck(agentID, id, `UPDATE todos SET check_approval_target = ?, check_approval_asked_at = ?, check_approval_msg_id = ?
		WHERE agent_id = ? AND id = ? AND check_state = ?`,
		target, formatCheckTime(askedAt), msgID, agentID, id, CheckStateApproval)
}

// ApproveCheck marks todo id's check approved and arms it.
func (s *TodoStore) ApproveCheck(agentID string, id int64) error {
	return s.updateCheck(agentID, id, `UPDATE todos SET check_approved = 1, check_state = ?, check_approval_target = '',
		check_approval_msg_id = '' WHERE agent_id = ? AND id = ? AND check_state = ?`,
		CheckStateScheduled, agentID, id, CheckStateApproval)
}

// DenyCheck records that the user denied todo id's check: it will not run,
// and the todo shows in the open listings again.
func (s *TodoStore) DenyCheck(agentID string, id int64) error {
	return s.updateCheck(agentID, id, `UPDATE todos SET check_state = ?, check_approval_target = '', check_approval_msg_id = ''
		WHERE agent_id = ? AND id = ? AND check_state = ?`,
		CheckStateDenied, agentID, id, CheckStateApproval)
}

// CheckGreen closes todo id as done with reason (the run's evidence) and
// marks its check green, in one write. Only an armed check is changed: a
// todo closed or a check changed while it ran is left alone
// (ErrCheckChanged).
func (s *TodoStore) CheckGreen(agentID string, id int64, ranAt time.Time, reason string) error {
	now := timeutil.FormatNano(timeutil.Now())
	return s.updateCheck(agentID, id, `UPDATE todos SET status = 'done', completed_at = ?, updated_at = ?, close_reason = ?,
		check_state = ?, check_ran_at = ? WHERE agent_id = ? AND id = ? AND check_state = ? AND status NOT IN ('done', 'dropped')`,
		now, now, reason, CheckStateGreen, formatCheckTime(ranAt), agentID, id, CheckStateScheduled)
}

// CheckRan records a red or failed run of todo id's check and the report to
// deliver to session. The todo stays open, so it shows again. Only an armed
// check is changed (ErrCheckChanged otherwise).
func (s *TodoStore) CheckRan(agentID string, id int64, state string, ranAt time.Time, session, report string) error {
	if state != CheckStateRed && state != CheckStateFailed {
		return fmt.Errorf("check ran: state %q is not red or failed", state)
	}
	return s.updateCheck(agentID, id, `UPDATE todos SET check_state = ?, check_ran_at = ?, check_report_session = ?, check_report = ?
		WHERE agent_id = ? AND id = ? AND check_state = ? AND status NOT IN ('done', 'dropped')`,
		state, formatCheckTime(ranAt), session, report, agentID, id, CheckStateScheduled)
}

// CheckReported records that todo id's report was delivered.
func (s *TodoStore) CheckReported(agentID string, id int64) error {
	return s.updateCheck(agentID, id, `UPDATE todos SET check_report = '' WHERE agent_id = ? AND id = ?`, agentID, id)
}

// ListChecks returns agentID's todos whose check needs the engine: pending
// (approval or scheduled), or ran with a report not yet delivered. Soonest
// due first.
func (s *TodoStore) ListChecks(agentID string) ([]TodoItem, error) {
	rows, err := s.db.Query(`SELECT `+todoColumns+` FROM todos WHERE agent_id = ?
		AND (check_state IN (?, ?) OR (check_state IN (?, ?) AND check_report != ''))
		ORDER BY unixepoch(check_due_at), id`, //nolint:gosec // G202: constant column list
		agentID, CheckStateApproval, CheckStateScheduled, CheckStateRed, CheckStateFailed)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanTodos(rows)
}

// ErrCheckChanged is the error for a check write whose precondition no
// longer holds: the todo is gone, or its check is not in the state the
// write expects (it was changed, cancelled or answered meanwhile).
var ErrCheckChanged = errors.New("todo or its check changed")

// updateCheck runs a check UPDATE; no row changed is ErrCheckChanged.
func (s *TodoStore) updateCheck(agentID string, id int64, query string, args ...any) error {
	res, err := s.db.Exec(query, args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return fmt.Errorf("todo #%d (agent %s): %w", id, agentID, ErrCheckChanged)
	}
	return nil
}

func boolInt(b bool) int {
	if b {
		return 1
	}
	return 0
}
