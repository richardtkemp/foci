package memory

import (
	"cmp"
	"database/sql"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"foci/internal/sqlite"
	"foci/internal/timeutil"
)

// TodoItem represents a single todo entry.
type TodoItem struct {
	ID          int64
	Text        string
	Status      string // "open", "started", "done", "dropped"
	Priority    string // "high", "medium", "low"
	Tags        string // comma-separated tags (e.g. "background,daily")
	CloseReason string // reason for completion (set when status="done")
	AgentID     string
	CreatedAt   time.Time
	UpdatedAt   time.Time
	CompletedAt *time.Time
	// Check is the item's scheduled check (#3505), nil when it has none.
	// While it is pending (TodoCheck.Pending) the item is hidden from the
	// open listings.
	Check *TodoCheck
}

// TodoStore persists todo items in SQLite.
type TodoStore struct {
	db          *sql.DB
	searchIndex *BleveIndex // optional bleve index for full-text search
	// checkEnded is told when a todo close or remove ended a pending check
	// (SetCheckObserver); nil = nobody listens.
	checkEnded func(agentID string, id int64, prev TodoCheck)
}

// NewTodoStore creates or opens the todo database.
func NewTodoStore(dbPath string) (*TodoStore, error) {
	db, err := sqlite.Open(dbPath)
	if err != nil {
		return nil, err
	}

	closeOnErr := func(msg string, err error) (*TodoStore, error) {
		_ = db.Close()
		return nil, fmt.Errorf("%s: %w", msg, err)
	}

	// Check if the table already exists and what schema it has.
	var tableDDL string
	err = db.QueryRow("SELECT sql FROM sqlite_master WHERE type='table' AND name='todos'").Scan(&tableDDL)
	if err != nil && err != sql.ErrNoRows {
		return closeOnErr("check table schema", err)
	}

	if err == sql.ErrNoRows {
		// Fresh database — create with composite primary key (agent_id, id).
		_, err = db.Exec(`CREATE TABLE todos (
			id           INTEGER NOT NULL,
			text         TEXT    NOT NULL,
			status       TEXT    NOT NULL DEFAULT 'open',
			priority     TEXT    NOT NULL DEFAULT 'medium',
			tags         TEXT    NOT NULL DEFAULT '',
			close_reason TEXT    NOT NULL DEFAULT '',
			agent_id     TEXT    NOT NULL,
			created_at   TEXT    NOT NULL,
			completed_at TEXT,
			updated_at   TEXT,
			PRIMARY KEY (agent_id, id)
		)`)
		if err != nil {
			return closeOnErr("create todos table", err)
		}
	} else {
		// Already new schema — ensure updated_at exists (defensive).
		if !columnExists(db, "todos", "updated_at") {
			if _, err := db.Exec("ALTER TABLE todos ADD COLUMN updated_at TEXT"); err != nil {
				return closeOnErr("add updated_at column", err)
			}
		}
	}

	// #3505: a todo's scheduled check lives in its own row.
	if err := addTodoCheckColumns(db); err != nil {
		return closeOnErr("add check columns", err)
	}

	// Migrate legacy "in_progress" status to "started".
	if _, err := db.Exec(`UPDATE todos SET status = 'started' WHERE status = 'in_progress'`); err != nil {
		return closeOnErr("migrate in_progress to started", err)
	}

	// Rewrite stored priority aliases ('med', 'Hi', ...) to their canonical
	// spelling (#2071). Done once here rather than normalising on every read
	// because priority is consumed IN SQL — the ORDER BY CASE and the
	// "priority = ?" filter — so a read-side normaliser would fix display
	// but leave sort, filter, and counts wrong unless each SQL site learned
	// the aliases too. Idempotent; unmappable values are left alone.
	if err := migratePriorityAliases(db); err != nil {
		return closeOnErr("normalise stored priorities", err)
	}

	// Expression index for correct cross-timezone timestamp ordering.
	if _, err := db.Exec(`CREATE INDEX IF NOT EXISTS idx_todos_created_unix ON todos(unixepoch(created_at))`); err != nil {
		return closeOnErr("create todos created_at expression index", err)
	}

	return &TodoStore{db: db}, nil
}

// Canonical todo priorities, highest first.
var todoPriorities = []string{"high", "medium", "low"}

// priorityAliases maps every accepted spelling (lower-cased, trimmed) to its
// canonical priority. Only spellings whose meaning is unambiguous belong here.
var priorityAliases = map[string]string{
	"high": "high", "hi": "high", "h": "high",
	"medium": "medium", "med": "medium", "mid": "medium", "m": "medium",
	"low": "low", "lo": "low", "l": "low",
}

// NormalizePriority maps a priority as written by a caller to its canonical
// value ("high", "medium", "low"), tolerating case, surrounding whitespace, and
// the short forms in priorityAliases. It rejects anything it cannot map, naming
// the valid values. An empty input returns "" with no error: callers treat that
// as "unset" (Add defaults it, Edit leaves the column alone).
//
// This is the single normaliser for every write path (#2071): the store's Add
// and Edit apply it, so the tool, the exec-bridge wrapper, and the /todo slash
// command all inherit it rather than each keeping a copy.
func NormalizePriority(p string) (string, error) {
	key := strings.ToLower(strings.TrimSpace(p))
	if key == "" {
		return "", nil
	}
	if canon, ok := priorityAliases[key]; ok {
		return canon, nil
	}
	return "", fmt.Errorf("invalid priority %q: valid values are %s (also accepted: hi, med, mid, lo)",
		p, strings.Join(todoPriorities, ", "))
}

// normalizePriorityFilter coerces a list/search priority filter (optionally
// "!"-negated) to canonical form so "p:med" still matches the rows the
// migration rewrote to "medium". An unmappable filter is passed through
// unchanged: it simply matches nothing, as before.
func normalizePriorityFilter(filter string) string {
	negated, val := isNegated(filter)
	canon, err := NormalizePriority(val)
	if err != nil || canon == "" {
		return filter
	}
	if negated {
		return "!" + canon
	}
	return canon
}

// migratePriorityAliases rewrites any stored priority that NormalizePriority
// maps to a different canonical value. updated_at is deliberately untouched:
// this is a spelling repair, not an edit, and bumping it would reshuffle
// --sort updated for every affected row.
func migratePriorityAliases(db *sql.DB) error {
	rows, err := db.Query(`SELECT DISTINCT priority FROM todos`)
	if err != nil {
		return err
	}
	var stored []string
	for rows.Next() {
		var p string
		if err := rows.Scan(&p); err != nil {
			_ = rows.Close()
			return err
		}
		stored = append(stored, p)
	}
	_ = rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, p := range stored {
		canon, err := NormalizePriority(p)
		if err != nil || canon == "" || canon == p {
			continue
		}
		if _, err := db.Exec(`UPDATE todos SET priority = ? WHERE priority = ?`, canon, p); err != nil {
			return err
		}
	}
	return nil
}

// columnExists checks whether a column exists in the given table.
func columnExists(db *sql.DB, table, column string) bool {
	rows, err := db.Query("PRAGMA table_info(" + table + ")")
	if err != nil {
		return false
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var cid int
		var name, ctype string
		var notnull, pk int
		var dfltValue sql.NullString
		if err := rows.Scan(&cid, &name, &ctype, &notnull, &dfltValue, &pk); err != nil {
			return false
		}
		if name == column {
			return true
		}
	}
	return false
}

// SetSearchIndex sets the bleve index used for full-text search. When set,
// Add/Edit/Remove operations update the bleve index, and Search queries it
// instead of the embedded FTS5 index.
func (s *TodoStore) SetSearchIndex(idx *BleveIndex) {
	s.searchIndex = idx
}

// IndexAllTodos indexes all existing todos for an agent into the bleve
// search index. Call this once after SetSearchIndex to populate the index
// with pre-existing items.
func (s *TodoStore) IndexAllTodos(agentID string) error {
	if s.searchIndex == nil {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT id, text, updated_at, created_at FROM todos WHERE agent_id = ?`, agentID,
	)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var id int64
		var text, createdAt string
		var updatedAt sql.NullString
		if err := rows.Scan(&id, &text, &updatedAt, &createdAt); err != nil {
			return err
		}
		ts := createdAt
		if updatedAt.Valid {
			ts = updatedAt.String
		}
		t, _ := time.Parse(time.RFC3339Nano, ts)
		s.searchIndex.IndexTodo(agentID, id, text, float64(t.Unix()))
	}
	return rows.Err()
}

// Add creates a new todo item and returns its per-agent ID.
// Each agent gets its own sequential ID space (1, 2, 3, ...).
func (s *TodoStore) Add(agentID, text, priority, tags string) (int64, error) {
	priority, err := NormalizePriority(priority)
	if err != nil {
		return 0, err
	}
	if priority == "" {
		priority = "medium"
	}
	now := timeutil.FormatNano(timeutil.Now())
	var nextID int64
	err = s.db.QueryRow(
		`INSERT INTO todos (id, text, status, priority, tags, agent_id, created_at, updated_at)
		 VALUES ((SELECT COALESCE(MAX(id), 0) + 1 FROM todos WHERE agent_id = ?), ?, 'open', ?, ?, ?, ?, ?)
		 RETURNING id`,
		agentID, text, priority, tags, agentID, now, now,
	).Scan(&nextID)
	if err != nil {
		return 0, err
	}
	if s.searchIndex != nil {
		t, _ := time.Parse(time.RFC3339Nano, now)
		s.searchIndex.IndexTodo(agentID, nextID, text, float64(t.Unix()))
	}
	return nextID, nil
}

// timeOrderBy orders by a stored RFC3339(Nano) timestamp column: whole seconds
// via unixepoch (which also normalises the UTC offset), then the sub-second
// fraction, then id. The fraction is NOT the column's text (#2621): RFC3339Nano
// drops trailing zeros, so ".12345Z" compares above ".123456Z" ('Z' > '6') and
// "05Z" above "05.000001Z". subsecondKey right-pads the digits to a fixed width
// so a text compare of the key is a numeric compare of the fraction.
func timeOrderBy(col, dir, idDir string) string {
	return fmt.Sprintf(` ORDER BY unixepoch(%s) %s, %s %s, id %s`, col, dir, subsecondKey(col), dir, idDir)
}

// subsecondKey is a SQL expression giving the nanosecond fraction of a stored
// timestamp as 9 digits. Stored values are "YYYY-MM-DDTHH:MM:SS" (19 chars),
// then an optional ".digits", then "Z" or "±HH:MM".
func subsecondKey(col string) string {
	return fmt.Sprintf(`CASE WHEN substr(%[1]s, 20, 1) = '.'`+
		` THEN substr(substr(%[1]s, 21, length(%[1]s) - 20 - CASE WHEN substr(%[1]s, -1) = 'Z' THEN 1 ELSE 6 END) || '000000000', 1, 9)`+
		` ELSE '000000000' END`, col)
}

// List returns todo items for an agent, optionally filtered by status, tags, and/or priority.
// sort can be "created", "updated", "closed", or "priority".
// Default direction is descending (newest/highest first); reverse=true flips it.
// limit caps the number of results (0 = no limit).
// Multiple tags use AND logic: items must match all specified tag filters.
func (s *TodoStore) List(agentID, status string, tags []string, priority, sort string, reverse bool, limit int) ([]TodoItem, error) {
	query := `SELECT ` + todoColumns + ` FROM todos WHERE agent_id = ?`
	args := []any{agentID}

	filterClause, filterArgs := buildListFilter(status, tags, priority)
	query += filterClause
	args = append(args, filterArgs...)

	// Apply sort order. Default direction is descending (newest/highest first);
	// reverse=true flips to ascending (oldest/lowest first).
	dir, idDir := "DESC", "DESC"
	if reverse {
		dir, idDir = "ASC", "ASC"
	}
	switch sort {
	case "created":
		query += timeOrderBy("created_at", dir, idDir)
	case "updated":
		query += timeOrderBy("updated_at", dir, idDir)
	case "closed":
		query += timeOrderBy("completed_at", dir, idDir)
	case "due":
		// A check's due time (#3505), soonest first by default: the order
		// they will run in. Items with no check sort last either way.
		dueDir := "ASC"
		if reverse {
			dueDir = "DESC"
		}
		query += fmt.Sprintf(` ORDER BY check_due_at = '', unixepoch(check_due_at) %s, id %s`, dueDir, dueDir)
	case "id":
		// Needed as its own case even though every arm above already tiebreaks on id:
		// without it, "id" fell through to the PRIORITY default and returned priority
		// order with id only as the tiebreak. That reads as working — within one
		// priority band the ids are ordered — and only diverges on a mixed list.
		query += fmt.Sprintf(` ORDER BY id %s`, dir)
	default: // "priority" or empty
		priOrder := `CASE priority WHEN 'high' THEN 0 WHEN 'medium' THEN 1 WHEN 'low' THEN 2 END`
		if reverse {
			priOrder = `CASE priority WHEN 'low' THEN 0 WHEN 'medium' THEN 1 WHEN 'high' THEN 2 END`
		}
		if status != "" && status != "active" {
			query += fmt.Sprintf(` ORDER BY %s, id %s`, priOrder, idDir)
		} else {
			statusOrder := `CASE status WHEN 'started' THEN 0 WHEN 'open' THEN 1 WHEN 'done' THEN 2 WHEN 'dropped' THEN 3 END`
			query += fmt.Sprintf(` ORDER BY %s, %s, id %s`, statusOrder, priOrder, idDir) //nolint:gosec // G202: every operand is a literal set above
		}
	}

	if limit > 0 {
		query += ` LIMIT ?`
		args = append(args, limit)
	}

	rows, err := s.db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	return scanTodos(rows)
}

// buildListFilter builds the status/tags/priority WHERE-clause fragment (and
// its bind args) shared by List and CountList. Keeping the two in lockstep
// through one function matters: if they drifted, CountList's total would
// answer a subtly different question than the List it's meant to describe
// (#1957 — a silently truncated result is worse than no total at all).
func buildListFilter(status string, tags []string, priority string) (string, []any) {
	var clause strings.Builder
	var args []any

	switch status {
	case "":
		// No filter — return all statuses.
	case "active":
		// Exclude terminal statuses (done, dropped), and the items a pending
		// check hides (#3505).
		clause.WriteString(` AND status NOT IN ('done', 'dropped')` + checkNotPendingSQL)
	case "closed":
		// Only terminal statuses (#2817).
		clause.WriteString(` AND status IN ('done', 'dropped')`)
	case StatusChecking:
		// Only the items a pending check hides (#3505).
		clause.WriteString(` AND status NOT IN ('done', 'dropped')` + checkPendingSQL)
	case "open", "started":
		clause.WriteString(` AND status = ?` + checkNotPendingSQL)
		args = append(args, status)
	default:
		clause.WriteString(` AND status = ?`)
		args = append(args, status)
	}
	for _, tag := range tags {
		if negated, val := isNegated(tag); negated {
			clause.WriteString(` AND (',' || tags || ',' NOT LIKE '%,' || ? || ',%')`)
			args = append(args, val)
		} else {
			clause.WriteString(` AND (',' || tags || ',' LIKE '%,' || ? || ',%')`)
			args = append(args, tag)
		}
	}
	if priority != "" {
		priority = normalizePriorityFilter(priority)
		if negated, val := isNegated(priority); negated {
			clause.WriteString(` AND priority != ?`)
			args = append(args, val)
		} else {
			clause.WriteString(` AND priority = ?`)
			args = append(args, priority)
		}
	}
	return clause.String(), args
}

// CountList returns the total number of todos matching the same status/tags/
// priority filters as List, ignoring sort and limit. Callers use it to tell
// a truncated result from a complete one (#1957): List alone returns a
// capped slice that is byte-for-byte identical whether or not more rows
// exist beyond the limit.
func (s *TodoStore) CountList(agentID, status string, tags []string, priority string) (int, error) {
	query := `SELECT COUNT(*) FROM todos WHERE agent_id = ?`
	args := []any{agentID}
	filterClause, filterArgs := buildListFilter(status, tags, priority)
	query += filterClause
	args = append(args, filterArgs...)

	var count int
	if err := s.db.QueryRow(query, args...).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// CountOpenByTag counts open todos with the given tag for an agent.
func (s *TodoStore) CountOpenByTag(agentID, tag string) (int, error) {
	var count int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM todos WHERE agent_id = ? AND status = 'open' AND (',' || tags || ',' LIKE '%,' || ? || ',%')`+checkNotPendingSQL,
		agentID, tag,
	).Scan(&count)
	return count, err
}

// ParseTodoID reads tok as a todo id: one or more ASCII digits and nothing
// else — the ONE id grammar the word-oriented todo surfaces share (every
// /todo verb, get and edit included, and `foci todo done` call it; the
// agent todo tool takes JSON int64 ids and never tokenises). "+14",
// "-14" and "0x1f" are not ids, and neither is a digits-only token too
// large for int64, so a signed or decorated word can never name another
// ticket.
func ParseTodoID(tok string) (int64, bool) {
	for i := 0; i < len(tok); i++ {
		if tok[i] < '0' || tok[i] > '9' {
			return 0, false
		}
	}
	id, err := strconv.ParseInt(tok, 10, 64)
	if err != nil {
		return 0, false
	}
	return id, true
}

// TodoNotFoundError reports that no todo with ID exists for the agent asked
// about — including an id that exists for a different agent, since ids are
// per agent. Typed so HTTP callers can answer 404 via errors.As; the message
// is the exact text every caller of Transition has always formatted.
type TodoNotFoundError struct {
	ID int64
}

func (e *TodoNotFoundError) Error() string {
	return fmt.Sprintf("todo #%d not found", e.ID)
}

// RequireCloseReason refuses closing a todo (status "done" or "dropped") with
// an empty reason — the rule the agent todo tool has always enforced — and
// allows everything else. One function for both writers of close_reason: the
// tool's todoTransition and the gateway's POST /todo/done, so they refuse
// identically.
func RequireCloseReason(status, reason string) error {
	if (status == "done" || status == "dropped") && reason == "" {
		return fmt.Errorf("reason is required when transitioning to %s (e.g. 'implemented in abc1234', 'no longer relevant')", status)
	}
	return nil
}

// Complete marks a todo item as done with the given reason.
func (s *TodoStore) Complete(agentID string, id int64, reason string) error {
	return s.Transition(agentID, id, "done", reason)
}

// Transition changes a todo item's status. For "done" and "dropped", sets
// completed_at and close_reason, and cancels a pending check (#3505: the
// check confirmed something about this todo; closed, it has nothing left to
// confirm). For "open", clears them.
func (s *TodoStore) Transition(agentID string, id int64, status, reason string) error {
	now := timeutil.FormatNano(timeutil.Now())
	var res sql.Result
	var err error
	var prev *TodoCheck
	switch status {
	case "open", "started":
		res, err = s.db.Exec(
			`UPDATE todos SET status = ?, completed_at = NULL, updated_at = ?, close_reason = '' WHERE id = ? AND agent_id = ?`,
			status, now, id, agentID,
		)
	case "done", "dropped":
		prev = s.pendingCheck(agentID, id)
		res, err = s.db.Exec(
			`UPDATE todos SET status = ?, completed_at = ?, updated_at = ?, close_reason = ?,
			 check_state = CASE WHEN check_state IN ('`+CheckStateApproval+`', '`+CheckStateScheduled+`') THEN '`+CheckStateCancelled+`' ELSE check_state END
			 WHERE id = ? AND agent_id = ?`,
			status, now, now, reason, id, agentID,
		)
	default:
		return fmt.Errorf("invalid status: %s", status)
	}
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return err
	}
	if n == 0 {
		return &TodoNotFoundError{ID: id}
	}
	s.notifyCheckEnded(agentID, id, prev)
	return nil
}

// Remove deletes a todo item, and with it any check it has.
func (s *TodoStore) Remove(agentID string, id int64) error {
	prev := s.pendingCheck(agentID, id)
	res, err := s.db.Exec(`DELETE FROM todos WHERE id = ? AND agent_id = ?`, id, agentID)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return fmt.Errorf("todo #%d not found", id)
	}
	if s.searchIndex != nil {
		s.searchIndex.RemoveTodo(agentID, id)
	}
	s.notifyCheckEnded(agentID, id, prev)
	return nil
}

// Edit updates fields on an existing todo item. Only non-empty text and priority
// are applied. Tags are updated only when setTags is true (allowing clearing to "").
// Returns the updated item.
// Edit updates an item's fields. Empty text/priority leave those columns
// untouched; tags are set only when setTags is true (so "" can clear them).
// When appendText is true and text is non-empty, text is appended to the
// existing value (newline-joined) instead of replacing it; the concatenation
// happens in SQL so it's atomic against concurrent edits. appendText has no
// effect when text is empty.
func (s *TodoStore) Edit(agentID string, id int64, text, priority, tags string, setTags, appendText bool) (*TodoItem, error) {
	priority, err := NormalizePriority(priority)
	if err != nil {
		return nil, err
	}
	var setClauses []string
	var args []any

	if text != "" {
		if appendText {
			// Atomic append: newline-join only when existing text is non-empty,
			// so an empty/NULL item gets the text with no leading separator.
			setClauses = append(setClauses, "text = CASE WHEN COALESCE(text, '') = '' THEN ? ELSE text || ? END")
			args = append(args, text, "\n"+text)
		} else {
			setClauses = append(setClauses, "text = ?")
			args = append(args, text)
		}
	}
	if priority != "" {
		setClauses = append(setClauses, "priority = ?")
		args = append(args, priority)
	}
	if setTags {
		setClauses = append(setClauses, "tags = ?")
		args = append(args, tags)
	}

	if len(setClauses) == 0 {
		return nil, fmt.Errorf("nothing to update")
	}

	now := timeutil.FormatNano(timeutil.Now())
	setClauses = append(setClauses, "updated_at = ?")
	args = append(args, now)

	// #nosec G202 - setClauses contains only hard-coded column names, not user input
	query := "UPDATE todos SET " + strings.Join(setClauses, ", ") + " WHERE id = ? AND agent_id = ?"
	args = append(args, id, agentID)

	res, err := s.db.Exec(query, args...)
	if err != nil {
		return nil, err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return nil, fmt.Errorf("todo #%d not found", id)
	}

	// Re-read the updated row.
	row := s.db.QueryRow(`SELECT `+todoColumns+` FROM todos WHERE id = ? AND agent_id = ?`, id, agentID) //nolint:gosec // G202: constant column list
	item, err := scanTodo(row)
	if err != nil {
		return nil, fmt.Errorf("re-read after edit: %w", err)
	}
	if s.searchIndex != nil {
		s.searchIndex.IndexTodo(agentID, id, item.Text, float64(item.UpdatedAt.Unix()))
	}
	return item, nil
}

// Get returns a single todo item by ID.
func (s *TodoStore) Get(agentID string, id int64) (*TodoItem, error) {
	row := s.db.QueryRow(`SELECT `+todoColumns+` FROM todos WHERE id = ? AND agent_id = ?`, id, agentID) //nolint:gosec // G202: constant column list
	item, err := scanTodo(row)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, fmt.Errorf("todo #%d not found", id)
		}
		return nil, err
	}
	return item, nil
}

// TodoSearchOpts controls filtering, sorting, and limiting of search results.
type TodoSearchOpts struct {
	Status   string   // "open", "started", "done", "dropped", "active" (excludes done/dropped), "closed" (done or dropped), "" (no filter)
	Sort     string   // "relevance" (default), "created", "updated", "closed", "priority"
	Reverse  bool     // reverse sort direction (default false = descending/highest first)
	Limit    int      // max results (0 = default 10)
	Tags     []string // filter by tags (AND logic, comma-separated containment; "!tag" negates)
	Priority string   // filter by exact priority ("high", "medium", "low")
}

// Search returns todo items matching the query using full-text search
// with porter stemming (e.g. "running" matches "run"). Results are ranked
// by relevance, with a secondary sort by status and priority for ties.
// Requires a bleve search index (set via SetSearchIndex).
func (s *TodoStore) Search(agentID, query string, opts *TodoSearchOpts) ([]TodoItem, error) {
	if opts == nil {
		opts = &TodoSearchOpts{}
	}
	if s.searchIndex == nil {
		return nil, fmt.Errorf("todo search requires a search index (call SetSearchIndex)")
	}
	return s.searchBleve(agentID, query, opts)
}

// searchBleve queries the bleve index for matching todos, then loads
// full items from SQLite in the relevance order bleve returned.
// Status filtering is applied post-load since bleve doesn't index status.
func (s *TodoStore) searchBleve(agentID, query string, opts *TodoSearchOpts) ([]TodoItem, error) {
	// Request extra results when filtering by status to compensate for post-filter loss.
	bleveLimit := opts.Limit
	if bleveLimit <= 0 {
		bleveLimit = 10
	}
	// For sorts bleve can't do (priority, closed), or when post-filtering,
	// overfetch and post-sort.
	needsPostSort := opts.Sort == "priority" || opts.Sort == "closed"
	needsPostFilter := opts.Status != "" || len(opts.Tags) > 0 || opts.Priority != ""
	if needsPostFilter || needsPostSort {
		bleveLimit *= 5
		if bleveLimit < 50 {
			bleveLimit = 50
		}
	}

	// Translate sort+reverse into bleve sort order.
	bleveSort := opts.Sort
	if opts.Reverse && (bleveSort == "created" || bleveSort == "updated") {
		bleveSort = bleveSort + "_asc"
	}
	// For sorts bleve can't handle, fetch by relevance and post-sort.
	if needsPostSort {
		bleveSort = "relevance"
	}

	hits, err := s.searchIndex.SearchTodos(agentID, query, bleveSort, bleveLimit)
	if err != nil {
		return nil, err
	}
	if len(hits) == 0 {
		return nil, nil
	}

	// Load full items from SQLite by ID, maintaining bleve's order.
	// Filter by status, tag, and priority during load.
	items := make([]TodoItem, 0, len(hits))
	exact := map[int64]bool{} // exact-phrase hits (#2816) stay ahead of a post-sort
	for _, hit := range hits {
		item, err := s.Get(agentID, hit.TodoID)
		if err != nil {
			continue // deleted between search and load
		}
		if !matchesStatusFilter(item, opts.Status) {
			continue
		}
		if !matchesTagFilters(item.Tags, opts.Tags) {
			continue
		}
		if !matchesPriorityFilter(item.Priority, opts.Priority) {
			continue
		}
		items = append(items, *item)
		if hit.Exact {
			exact[item.ID] = true
		}
	}

	// Post-sort for sort orders bleve can't handle, within each tier: the
	// exact-phrase hits stay first.
	if needsPostSort {
		sortTodoItems(items, opts.Sort, opts.Reverse)
		sort.SliceStable(items, func(i, j int) bool {
			return exact[items[i].ID] && !exact[items[j].ID]
		})
	}

	// Apply limit.
	limit := opts.Limit
	if limit <= 0 {
		limit = 10
	}
	if len(items) > limit {
		items = items[:limit]
	}
	return items, nil
}

// isNegated checks whether a filter value has a "!" prefix indicating negation.
// Returns the negation flag and the bare value.
func isNegated(v string) (bool, string) {
	if strings.HasPrefix(v, "!") {
		return true, v[1:]
	}
	return false, v
}

// matchesTagFilters checks whether a todo's comma-separated tags satisfy all
// filter tags (AND logic). Each filter may be "!"-prefixed to negate.
func matchesTagFilters(tags string, filters []string) bool {
	for _, filter := range filters {
		negated, val := isNegated(filter)
		found := false
		for _, t := range strings.Split(tags, ",") {
			if strings.TrimSpace(t) == val {
				found = true
				break
			}
		}
		if found == negated {
			return false // positive filter not found, or negated filter found
		}
	}
	return true
}

// matchesPriorityFilter checks whether a todo's priority matches the filter.
// A "!"-prefixed filter negates: the item must NOT have this priority.
func matchesPriorityFilter(priority, filter string) bool {
	if filter == "" {
		return true
	}
	negated, val := isNegated(normalizePriorityFilter(filter))
	if negated {
		return priority != val
	}
	return priority == val
}

// matchesStatusFilter checks whether a todo passes the status filter, by the
// same rules as buildListFilter (a pending check hides an item from active,
// open and started, #3505).
func matchesStatusFilter(item *TodoItem, filter string) bool {
	status := item.Status
	closed := status == "done" || status == "dropped"
	pending := item.Check.Pending()
	switch filter {
	case "":
		return true
	case "active":
		return !closed && !pending
	case "closed":
		return closed
	case StatusChecking:
		return !closed && pending
	case "open", "started":
		return status == filter && !pending
	default:
		return status == filter
	}
}

// sortTodoItems sorts items in-place by the given sort field and direction.
// Default direction is descending (newest/highest first); reverse=true flips it.
// It must agree with the SQL order in List: equal keys tiebreak on id in the
// same direction, and "highest" priority means high (#2622). Without the id
// tiebreak the comparator returned true for both (i,j) and (j,i) on a tie,
// so equal timestamps came back in an order that depended on the input.
func sortTodoItems(items []TodoItem, sortField string, reverse bool) {
	sort.Slice(items, func(i, j int) bool {
		a, b := items[i], items[j]
		var c int // ascending comparison of a against b
		switch sortField {
		case "created":
			c = a.CreatedAt.Compare(b.CreatedAt)
		case "updated":
			c = a.UpdatedAt.Compare(b.UpdatedAt)
		case "closed":
			switch {
			case a.CompletedAt == nil && b.CompletedAt == nil:
			case a.CompletedAt == nil:
				c = -1 // nil sorts before non-nil
			case b.CompletedAt == nil:
				c = 1
			default:
				c = a.CompletedAt.Compare(*b.CompletedAt)
			}
		case "priority":
			// priorityOrd ranks high as 0, so high is the largest value here.
			c = cmp.Compare(priorityOrd(b.Priority), priorityOrd(a.Priority))
		}
		if c == 0 {
			c = cmp.Compare(a.ID, b.ID)
		}
		if !reverse {
			return c > 0
		}
		return c < 0
	})
}

// priorityOrd returns a numeric rank for priority (high=0, medium=1, low=2).
func priorityOrd(p string) int {
	switch p {
	case "high":
		return 0
	case "medium":
		return 1
	case "low":
		return 2
	default:
		return 3
	}
}

// Close closes the underlying database.
func (s *TodoStore) Close() error {
	return s.db.Close()
}

func scanTodos(rows *sql.Rows) ([]TodoItem, error) {
	var items []TodoItem
	for rows.Next() {
		item, err := scanTodo(rows)
		if err != nil {
			return nil, err
		}
		items = append(items, *item)
	}
	return items, rows.Err()
}

// FormatTags returns a display string for tags, or empty if none.
func FormatTags(tags string) string {
	if tags == "" {
		return ""
	}
	var parts []string
	for _, t := range strings.Split(tags, ",") {
		t = strings.TrimSpace(t)
		if t != "" {
			parts = append(parts, t)
		}
	}
	if len(parts) == 0 {
		return ""
	}
	return " {" + strings.Join(parts, ",") + "}"
}
