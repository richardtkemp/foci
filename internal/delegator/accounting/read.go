package accounting

import (
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"

	"foci/internal/modelinfo"
)

// CallRow is one call as the cost views price it: what /cost, /cache, /last
// and /status read, from api.db or, with none, from api.jsonl (ReadJSONL).
type CallRow struct {
	ID                       int64
	BilledAt                 time.Time
	Backend, Provider, Model string
	Session, AgentID, TurnID string
	// Actor is "" for the session's own thread, else the subagent.
	Actor           string
	Kind, CostBasis string
	// CostUSD is call_costs.cost_usd: nil when a billed class is unpriced.
	CostUSD *float64
	// Classes is the call's counts and, on the counts basis, each class's
	// cost (call_class_costs). A recorded-basis call keeps its counts for
	// forensics, but they carry no cost: its figure was never split by class.
	Classes map[modelinfo.Class]ClassCost
	// Fill is the context the call left (Booking.Fill).
	Fill    int
	Purpose string
}

// ClassCost is one class of one call: its count and, where priced, its cost.
type ClassCost struct {
	Count   int
	CostUSD *float64
}

// Cost is the call's cost, 0 when unpriced; Priced says which.
func (r CallRow) Cost() float64 {
	if r.CostUSD == nil {
		return 0
	}
	return *r.CostUSD
}

// Priced reports whether the views could price the call.
func (r CallRow) Priced() bool { return r.CostUSD != nil }

// Subagent reports whether a subagent, not the session's own thread, made
// the call.
func (r CallRow) Subagent() bool { return r.Actor != "" }

// Counted reports whether the row is a call of its own. A legacy subagent
// share is not: a pre-ledger turn that spawned three subagents was one row
// per subagent beside its parent row, and counting four would inflate every
// "N calls" figure (#1880 phase C). Its cost still counts.
func (r CallRow) Counted() bool { return !(r.Kind == KindLegacy && r.Actor != "") }

// Count sums the call's counts over classes.
func (r CallRow) Count(classes ...modelinfo.Class) int {
	n := 0
	for _, c := range classes {
		n += r.Classes[c].Count
	}
	return n
}

// Calls reads every call billed at or after since, in billing order.
func (l *Ledger) Calls(since time.Time) ([]CallRow, error) {
	rows, err := l.db.Query(`SELECT c.id, c.billed_at, c.backend, c.provider, c.model, c.session,
			COALESCE(c.agent_id, ''), COALESCE(c.turn_id, ''), c.actor, c.kind, c.cost_basis, cc.cost_usd,
			COALESCE(t.purpose, ''),
			COALESCE(t.legacy_input, 0) + COALESCE(t.legacy_cache_read, 0) + COALESCE(t.legacy_cache_write, 0)
		FROM api_calls c
		JOIN call_costs cc ON cc.id = c.id
		LEFT JOIN turns t ON t.turn_id = c.turn_id
		WHERE c.billed_at >= ?
		ORDER BY c.billed_at, c.id`, formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("ledger: read calls: %w", err)
	}
	var out []CallRow
	index := map[int64]int{}
	for rows.Next() {
		var r CallRow
		var billed string
		var cost sql.NullFloat64
		var legacyFill int
		if err := rows.Scan(&r.ID, &billed, &r.Backend, &r.Provider, &r.Model, &r.Session,
			&r.AgentID, &r.TurnID, &r.Actor, &r.Kind, &r.CostBasis, &cost, &r.Purpose, &legacyFill); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ledger: scan call: %w", err)
		}
		if r.BilledAt, err = time.Parse(timeLayout, billed); err != nil {
			_ = rows.Close()
			return nil, fmt.Errorf("ledger: call %d billed_at %q: %w", r.ID, billed, err)
		}
		if cost.Valid {
			v := cost.Float64
			r.CostUSD = &v
		}
		// A legacy call's counts are turn totals, not a context size: its
		// parent row's fill is the copy on its turn (R4).
		if r.Kind == KindLegacy && r.Actor == "" {
			r.Fill = legacyFill
		}
		r.Classes = map[modelinfo.Class]ClassCost{}
		index[r.ID] = len(out)
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, fmt.Errorf("ledger: read calls: %w", err)
	}
	_ = rows.Close()

	cls, err := l.db.Query(`SELECT x.call_id, x.class, x.count, x.cost_usd
		FROM call_class_costs x JOIN api_calls c ON c.id = x.call_id
		WHERE c.billed_at >= ?`, formatTime(since))
	if err != nil {
		return nil, fmt.Errorf("ledger: read call classes: %w", err)
	}
	defer func() { _ = cls.Close() }()
	for cls.Next() {
		var id int64
		var class string
		var n int
		var cost sql.NullFloat64
		if err := cls.Scan(&id, &class, &n, &cost); err != nil {
			return nil, fmt.Errorf("ledger: scan call class: %w", err)
		}
		i, ok := index[id]
		if !ok {
			continue // booked between the two reads
		}
		r := &out[i]
		cc := ClassCost{Count: n}
		if cost.Valid && r.CostBasis != CostBasisRecorded {
			v := cost.Float64
			cc.CostUSD = &v
		}
		r.Classes[modelinfo.Class(class)] = cc
		if r.Kind != KindLegacy && modelinfo.InContext(modelinfo.Class(class)) {
			r.Fill += n
		}
	}
	return out, cls.Err()
}

// CallCost is when one call was billed and what it cost; USD is nil when a
// billed class is unpriced.
type CallCost struct {
	BilledAt time.Time
	USD      *float64
}

// BackendCosts lists the calls of backend billed in (from, to], in billing
// order: the spend a login's usage pace is worked out from (#3269).
func (l *Ledger) BackendCosts(backend string, from, to time.Time) ([]CallCost, error) {
	rows, err := l.db.Query(`SELECT billed_at, cost_usd FROM call_costs
		WHERE backend = ? AND billed_at > ? AND billed_at <= ?
		ORDER BY billed_at, id`, backend, formatTime(from), formatTime(to))
	if err != nil {
		return nil, fmt.Errorf("ledger: read %s costs: %w", backend, err)
	}
	return scanCallCosts(rows, backend)
}

// scanCallCosts reads rows of (billed_at, cost_usd); what names the rows'
// source in an error.
func scanCallCosts(rows *sql.Rows, what string) ([]CallCost, error) {
	defer func() { _ = rows.Close() }()
	var out []CallCost
	for rows.Next() {
		var (
			c      CallCost
			billed string
		)
		if err := rows.Scan(&billed, &c.USD); err != nil {
			return nil, fmt.Errorf("ledger: scan %s cost: %w", what, err)
		}
		var err error
		if c.BilledAt, err = time.Parse(timeLayout, billed); err != nil {
			return nil, fmt.Errorf("ledger: %s call billed_at %q: %w", what, billed, err)
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// FolderCosts lists the calls billed in (from, to] whose session file is in
// dir, in billing order: the spend of the Claude Code login whose config
// folder is dir (#3291). A call names its transcript, and a transcript is in
// the folder of the login it ran on, so a session that moved to another
// login has its later calls in that login's folder. A call with no session
// file (a derived compaction or overhead row) is in no folder.
func (l *Ledger) FolderCosts(dir string, from, to time.Time) ([]CallCost, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	rows, err := l.db.Query(`SELECT billed_at, cost_usd FROM call_costs
		WHERE id IN (SELECT id FROM api_calls
			WHERE billed_at > ? AND billed_at <= ? AND substr(session_file, 1, ?) = ?)
		ORDER BY billed_at, id`, formatTime(from), formatTime(to), len(prefix), prefix)
	if err != nil {
		return nil, fmt.Errorf("ledger: read the costs in %s: %w", dir, err)
	}
	return scanCallCosts(rows, dir)
}

// SessionHour is one session's calls in one clock hour (UTC): the session
// key, the hour's start and when its last call in the hour was billed.
type SessionHour struct {
	Session string
	Hour    time.Time
	Last    time.Time
}

// FolderSessionHours lists, per session and clock hour, the calls billed in
// (from, to] whose session file is in dir (FolderCosts' rule), ordered by
// hour then session: which sessions ran on the Claude Code login whose
// config folder is dir, and when (#3362: the load each session puts on its
// login in the account pick).
func (l *Ledger) FolderSessionHours(dir string, from, to time.Time) ([]SessionHour, error) {
	prefix := strings.TrimSuffix(dir, "/") + "/"
	rows, err := l.db.Query(`SELECT session, substr(billed_at, 1, 13) AS hour, MAX(billed_at)
		FROM api_calls
		WHERE billed_at > ? AND billed_at <= ? AND substr(session_file, 1, ?) = ?
		GROUP BY session, hour
		ORDER BY hour, session`, formatTime(from), formatTime(to), len(prefix), prefix)
	if err != nil {
		return nil, fmt.Errorf("ledger: read the sessions in %s: %w", dir, err)
	}
	defer func() { _ = rows.Close() }()
	var out []SessionHour
	for rows.Next() {
		var (
			s          SessionHour
			hour, last string
		)
		if err := rows.Scan(&s.Session, &hour, &last); err != nil {
			return nil, fmt.Errorf("ledger: scan a session hour in %s: %w", dir, err)
		}
		if s.Hour, err = time.Parse("2006-01-02T15", hour); err != nil {
			return nil, fmt.Errorf("ledger: session hour %q in %s: %w", hour, dir, err)
		}
		if s.Last, err = time.Parse(timeLayout, last); err != nil {
			return nil, fmt.Errorf("ledger: session call billed_at %q in %s: %w", last, dir, err)
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// SessionStats is one session's totals, for /status and /context.
type SessionStats struct {
	// TurnCount counts the session's own turns: not compactions, nor the
	// system turns a helper call (summary, spawn) is booked on.
	TurnCount int
	// TotalCalls counts calls (CallRow.Counted); TotalCost sums the priced
	// ones and UnpricedCalls counts the rest.
	TotalCalls    int
	TotalCost     float64
	UnpricedCalls int
	CreatedAt     time.Time
	LastActivity  time.Time
	// ContextTokens is the context fill of the session's latest turn that
	// had any (turn_costs.context_fill).
	ContextTokens int
}

// SessionStats reads one session's totals.
func (l *Ledger) SessionStats(session string) (*SessionStats, error) {
	var st SessionStats
	var first, last sql.NullString
	if err := l.db.QueryRow(`SELECT
			COUNT(*) - SUM(kind = 'legacy' AND actor <> ''),
			TOTAL(cost_usd), SUM(cost_usd IS NULL), MIN(billed_at), MAX(billed_at)
		FROM call_costs WHERE session = ?`, session).
		Scan(nullInt{&st.TotalCalls}, &st.TotalCost, nullInt{&st.UnpricedCalls}, &first, &last); err != nil {
		return nil, fmt.Errorf("ledger: session stats: %w", err)
	}
	st.CreatedAt, _ = time.Parse(timeLayout, first.String)
	st.LastActivity, _ = time.Parse(timeLayout, last.String)
	if err := l.db.QueryRow(`SELECT COUNT(*) FROM turns
		WHERE session = ? AND source NOT IN ('compaction', 'system')`, session).Scan(&st.TurnCount); err != nil {
		return nil, fmt.Errorf("ledger: session turns: %w", err)
	}
	// Synthetic turns (no inference, model "<synthetic>") leave no fill;
	// skipping them keeps one from hiding the real size of the session.
	var fill sql.NullInt64
	if err := l.db.QueryRow(`SELECT context_fill FROM turn_costs
		WHERE session = ? AND source NOT IN ('compaction', 'system') AND context_fill > 0
		ORDER BY started_at DESC LIMIT 1`, session).Scan(&fill); err != nil && err != sql.ErrNoRows {
		return nil, fmt.Errorf("ledger: session context: %w", err)
	}
	st.ContextTokens = int(fill.Int64)
	return &st, nil
}

// CurrentContextFill is the session's context fill as SessionStats reports
// it, but only while it still describes the context: 0 (unknown) when a
// compaction is booked after the latest fill. A compaction turn leaves no
// fill of its own, so SessionStats keeps reporting the pre-compaction size
// until the next real turn; a caller that ACTS on the size (quiet-hours
// compaction, #2218/#2235) must not read that stale figure as current.
func (l *Ledger) CurrentContextFill(session string) (int, error) {
	var fill sql.NullInt64
	err := l.db.QueryRow(`SELECT f.context_fill FROM turn_costs f
		WHERE f.session = ? AND f.source NOT IN ('compaction', 'system') AND f.context_fill > 0
		  AND NOT EXISTS (SELECT 1 FROM turn_costs c
			WHERE c.session = f.session AND c.source = 'compaction' AND c.started_at > f.started_at)
		ORDER BY f.started_at DESC LIMIT 1`, session).Scan(&fill)
	if err != nil && err != sql.ErrNoRows {
		return 0, fmt.Errorf("ledger: current context fill: %w", err)
	}
	return int(fill.Int64), nil
}

// LatestCallFill is the session's context fill as of its latest call: the
// in-context tokens of its newest main-thread conversation call (no actor,
// kind call, not on a compaction or system turn), by billed_at. It is 0
// (unknown) when no such call is booked, or when a compaction is booked after
// that call: a compaction call (ccstream, the direct API) or a compaction turn
// (codex books one with no call, #2825) billed or started later.
//
// Unlike CurrentContextFill it is per call, not per turn: a call a turn makes
// after a compaction that ran inside that turn (a spawn's compaction before
// its prompt, #3333) is a fresh fill, though its turn started before the
// compaction. Every backend and the API transport book here, so it reads the
// same for all of them, and it survives a restart.
func (l *Ledger) LatestCallFill(session string) (int, error) {
	var id int64
	var billed string
	err := l.db.QueryRow(`SELECT c.id, c.billed_at FROM api_calls c
		LEFT JOIN turns t ON t.turn_id = c.turn_id
		WHERE c.session = ? AND c.actor = '' AND c.kind = 'call'
		  AND COALESCE(t.source, '') NOT IN ('compaction', 'system')
		ORDER BY c.billed_at DESC, c.id DESC LIMIT 1`, session).Scan(&id, &billed)
	if err == sql.ErrNoRows {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("ledger: latest call fill: %w", err)
	}
	var compacted bool
	if err := l.db.QueryRow(`SELECT
		EXISTS (SELECT 1 FROM api_calls WHERE session = ? AND kind = 'compaction' AND billed_at > ?)
		OR EXISTS (SELECT 1 FROM turns WHERE session = ? AND source = 'compaction' AND started_at > ?)`,
		session, billed, session, billed).Scan(&compacted); err != nil {
		return 0, fmt.Errorf("ledger: latest call fill: compaction check: %w", err)
	}
	if compacted {
		return 0, nil
	}
	var fill sql.NullInt64
	if err := l.db.QueryRow(`SELECT SUM(k.count) FROM call_tokens k
		JOIN token_classes tc ON tc.class = k.class
		WHERE tc.in_context AND k.call_id = ?`, id).Scan(&fill); err != nil {
		return 0, fmt.Errorf("ledger: latest call fill: tokens: %w", err)
	}
	return int(fill.Int64), nil
}

// LastTurnID is the session's newest conversation turn, or "": the durable
// counterpart of telemetry.LastTurnID for a session whose last turn predates
// this process. A turn the migration minted for a pre-#1695 row that named
// none ("legacy:<id>") was never traced, so it is not an answer.
func (l *Ledger) LastTurnID(session string) (string, error) {
	var id string
	err := l.db.QueryRow(`SELECT turn_id FROM turns
		WHERE session = ? AND source NOT IN ('compaction', 'system') AND turn_id NOT LIKE 'legacy:%'
		ORDER BY started_at DESC LIMIT 1`, session).Scan(&id)
	if err == sql.ErrNoRows {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("ledger: last turn: %w", err)
	}
	return id, nil
}

// nullInt scans a nullable integer aggregate (SUM over no rows is NULL) as 0.
type nullInt struct{ p *int }

func (n nullInt) Scan(v any) error {
	var x sql.NullInt64
	if err := x.Scan(v); err != nil {
		return err
	}
	*n.p = int(x.Int64)
	return nil
}

// LastModel returns the model session's own thread last ran on, for a
// conversation nothing else remembers it of (#3508), or "" when there is none
// to hold it to: it made no call, or it was compacted after its last one.
//
// A model the backend fell back to by itself after a refusal is not the
// session's: the model that refused is returned. The refusal row names both
// (ccbook's bookRefusal); it is booked late, so it never counts as the last
// call itself.
func (l *Ledger) LastModel(backend, session string) (string, error) {
	var model, kind, source string
	err := l.db.QueryRow(`SELECT c.model, c.kind, COALESCE(t.source, '')
		FROM api_calls c LEFT JOIN turns t ON t.turn_id = c.turn_id
		WHERE c.session = ? AND c.backend = ? AND c.actor = ''
		  AND c.kind IN (?, ?, ?) AND c.model <> '' AND c.model NOT LIKE '<%'
		  AND json_extract(c.detail, '$.fallback_model') IS NULL
		ORDER BY c.billed_at DESC, c.id DESC LIMIT 1`,
		session, backend, KindCall, KindCompaction, KindLegacy).Scan(&model, &kind, &source)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return "", nil
	case err != nil:
		return "", err
	case kind == KindCompaction || source == SourceCompaction:
		return "", nil
	}
	for seen := map[string]bool{}; !seen[model]; {
		seen[model] = true
		var refused string
		err := l.db.QueryRow(`SELECT model FROM api_calls
			WHERE session = ? AND backend = ? AND actor = '' AND json_extract(detail, '$.fallback_model') = ?
			ORDER BY billed_at DESC, id DESC LIMIT 1`, session, backend, model).Scan(&refused)
		if errors.Is(err, sql.ErrNoRows) {
			break
		}
		if err != nil {
			return "", err
		}
		model = refused
	}
	return model, nil
}
