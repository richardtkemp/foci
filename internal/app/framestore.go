package app

import (
	"database/sql"
	"encoding/json"
	"errors"
	"sync"
	"sync/atomic"
	"time"

	"foci/internal/fap"
	"foci/internal/sqlite"
)

// frameStore is the durable, content-bearing backstop for the per-conversation
// in-memory replay buffer (convBinding.buffer). Every server→app frame is also
// persisted here verbatim as its encoded wire blob, keyed (conv_id, seq). This
// closes the eventual-consistency gap the in-memory buffer cannot: it survives a
// server restart (every update.sh deploy) and retains frames far longer than the
// in-memory depth/TTL bound, so a long-offline phone can backfill what it missed
// via reconnect replay (replayTo) and the GET /app/replay endpoint.
//
// Two properties fall out of persisting frames here:
//   - Persistent seqs. On binding (re)creation the hub seeds b.seq from MaxSeq,
//     so the per-conversation seq counter no longer resets to 0 on restart. That
//     removes the renumbering ambiguity that would otherwise make a reconnecting
//     client drop the fresh low-seq stream as stale.
//   - Byte-faithful replay. The stored value is the exact wire the live path
//     sent (fap.Encode output), so replay re-emits it unchanged.
//
// Writes are async (a single writer goroutine drains a buffered channel) to keep
// the send hot path latency-free; the in-memory buffer already guarantees
// immediate replay, so the durable write may lag a few ms. Close() drains the
// queue, so a graceful shutdown (SIGTERM — what update.sh does) loses nothing; a
// hard crash can lose only the last few in-flight frames (bounded; the offline
// push + history reconcile cover the worst case).
type frameStore struct {
	db             *sql.DB
	ttl            time.Duration
	writeCh        chan frameWrite
	done           chan struct{}
	wg             sync.WaitGroup
	lastInlineWarn atomic.Int64 // unix nanos of the last saturation warn (rate-limit)
}

// frameWrite is one pending durable append, queued FIFO to the writer.
type frameWrite struct {
	convID  string
	agentID string
	seq     int64
	wire    string
	sentMs  int64
	visible bool
	preview string
	// onStored, if set, runs once the insert has been attempted — the moment the
	// frame is part of the durable history (see Hub.closedBatch). nil = none.
	onStored func()
}

// storedFrame is one frame read back for replay/backfill.
type storedFrame struct {
	seq  int64
	wire string
}

const frameWriteQueue = 1024 // async write backlog before Append falls back to sync

// newFrameStore opens (or creates) the durable frame DB and starts its writer.
func newFrameStore(path string, ttl time.Duration) (*frameStore, error) {
	// auto_vacuum(incremental) MUST arrive as a CONNECTION pragma, not as a
	// statement after the CREATEs: it is a file-header property settable only
	// while the database is still empty, so the old `PRAGMA auto_vacuum =
	// INCREMENTAL` that trailed this list never once took effect. Every
	// app-frames.db this code ever made was auto_vacuum=NONE, which is why the
	// hourly `PRAGMA incremental_vacuum` below reclaimed nothing and the live
	// file reached 1.47 GB holding 29 MB of frames (#1942). It is applied only
	// when the file is created: on an existing file the pragma takes the write
	// lock, so as a pool-wide DSN pragma it made every new connection's replay
	// read wait behind any writer and fail with SQLITE_BUSY (#2698).
	db, err := sqlite.OpenInitCreatePragmas(path, []string{"auto_vacuum(incremental)"},
		`CREATE TABLE IF NOT EXISTS app_frames (
			conv_id  TEXT    NOT NULL,
			seq      INTEGER NOT NULL,
			wire     TEXT    NOT NULL,
			sent_ms  INTEGER NOT NULL,
			visible  INTEGER NOT NULL DEFAULT 1,
			agent_id TEXT    NOT NULL DEFAULT '',
			preview  TEXT    NOT NULL DEFAULT '',
			PRIMARY KEY (conv_id, seq)
		)`,
		`CREATE INDEX IF NOT EXISTS idx_app_frames_sent ON app_frames(sent_ms)`,
		// Durable promptID→conversation index so a resolution can always emit a
		// resolve frame (even after a restart wipes the in-memory prompt registry),
		// making ask resolution survive replay. Row removed on resolve.
		`CREATE TABLE IF NOT EXISTS app_prompts (
			prompt_id  TEXT    NOT NULL PRIMARY KEY,
			conv_id    TEXT    NOT NULL,
			agent_id   TEXT    NOT NULL,
			created_ms INTEGER NOT NULL
		)`,
		// Per-conversation seq high-water, recorded by TrimOlderThan just before
		// it deletes rows, so MaxSeq never goes backwards when the TTL removes a
		// quiet conversation's last frame (#2197). The send path does not write
		// it: while a conversation has frames, app_frames itself is the high-water.
		// A "!cmd" chit that has not reached its final state (#2812). The row lives
		// from the running frame to the final frame being recorded, so startup can
		// close the chit of a command the restart killed.
		`CREATE TABLE IF NOT EXISTS app_shell_runs (
			run_id     TEXT    NOT NULL PRIMARY KEY,
			conv_id    TEXT    NOT NULL,
			agent_id   TEXT    NOT NULL,
			message_id TEXT    NOT NULL,
			command    TEXT    NOT NULL
		)`,
		// Each app device's last reported choice of tool-call and thinking
		// content (fap.DisplayPut, #3478): off / preview / full. Kept here so
		// it outlives the socket and a restart; a device with no row gets
		// neither. Not trimmed: one small row per device that ever reported.
		`CREATE TABLE IF NOT EXISTS app_device_display (
			device_id  TEXT NOT NULL PRIMARY KEY,
			tool_calls TEXT NOT NULL,
			thinking   TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS app_conv_seq (
			conv_id TEXT    NOT NULL PRIMARY KEY,
			max_seq INTEGER NOT NULL
		)`,
		// The facts behind one message for the app's "Message info" (#2992),
		// recorded where nothing else keeps them: an agent message's turn
		// (the ledger's id, which joins to api.db for usage and cost) and what
		// the app sink measured of it, its voice clip's synthesis, and a user
		// message's device send time, server receipt and how it reached the
		// agent (recorded where the agent decided it). NULL = not recorded.
		// Trimmed with the frames (TrimOlderThan, by created_ms).
		`CREATE TABLE IF NOT EXISTS app_message_info (
			message_id      TEXT    NOT NULL PRIMARY KEY,
			conv_id         TEXT    NOT NULL,
			role            TEXT    NOT NULL,
			turn_id         TEXT,
			trigger         TEXT,
			via             TEXT,
			effort          TEXT,
			turn_start_ms   INTEGER,
			first_output_ms INTEGER,
			turn_end_ms     INTEGER,
			tool_ms         INTEGER,
			tool_calls      INTEGER,
			voice_provider  TEXT,
			voice_ms        INTEGER,
			dispatched_ms   INTEGER,
			device_sent_ms  INTEGER,
			server_recv_ms  INTEGER,
			delivery        TEXT,
			delivery_turn   TEXT,
			delivered_ms    INTEGER,
			created_ms      INTEGER NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS idx_app_message_info_turn ON app_message_info(turn_id)`,
	)
	if err != nil {
		return nil, err
	}
	// Migrate an existing DB to carry agent_id (which conv belongs to which agent —
	// needed to rebuild bindings at startup) and preview (the visible frame's roster
	// preview, so a restart can seed the roster snapshot). Errors ignored: a
	// "duplicate column" means it is already present (the ALTER-ADD-COLUMN idiom).
	_, _ = db.Exec(`ALTER TABLE app_frames ADD COLUMN agent_id TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE app_frames ADD COLUMN preview TEXT NOT NULL DEFAULT ''`)
	// A device's separate choice for spawns (#3509); '' = its app reports none.
	_, _ = db.Exec(`ALTER TABLE app_device_display ADD COLUMN spawn_tool_calls TEXT NOT NULL DEFAULT ''`)
	_, _ = db.Exec(`ALTER TABLE app_device_display ADD COLUMN spawn_thinking TEXT NOT NULL DEFAULT ''`)
	if err := initTransientTables(db); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &frameStore{
		db:      db,
		ttl:     ttl,
		writeCh: make(chan frameWrite, frameWriteQueue),
		done:    make(chan struct{}),
	}
	// Before the writer starts and before any binding reads the store (#1064).
	if deleted, rewritten, err := s.dropStoredTransientFrames(); err != nil {
		appLog.Errorf("frame store: dropping stored transient frames (#1064): %v", err)
	} else if deleted > 0 || rewritten > 0 {
		appLog.Infof("frame store: dropped %d stored transient frame(s), kept %d conversation top seq(s) as conversation.ack (#1064)", deleted, rewritten)
	}
	if n, err := s.pruneSupersededFrames(); err != nil {
		appLog.Errorf("frame store: pruning superseded whole-state frames (#1646): %v", err)
	} else if n > 0 {
		appLog.Infof("frame store: pruned %d superseded whole-state frame(s) (#1646)", n)
	}
	s.wg.Add(1)
	go s.writer()
	return s, nil
}

// Append durably persists one sent frame. Non-blocking in the common case; if the
// writer is saturated it writes synchronously rather than drop (durability beats
// latency here). nil receiver is a no-op so a store-less hub (no data_dir) is safe.
func (s *frameStore) Append(convID, agentID string, seq int64, wire string, sentMs int64, visible bool, preview string) {
	s.AppendThen(convID, agentID, seq, wire, sentMs, visible, preview, nil)
}

// AppendThen is Append plus onStored, run once the frame has been written (or the
// write has failed and been logged), so a caller can act on "this frame is now in
// the durable history". A nil store runs onStored at once: there is no history to
// wait for.
func (s *frameStore) AppendThen(convID, agentID string, seq int64, wire string, sentMs int64, visible bool, preview string, onStored func()) {
	if s == nil {
		if onStored != nil {
			onStored()
		}
		return
	}
	w := frameWrite{convID: convID, agentID: agentID, seq: seq, wire: wire, sentMs: sentMs, visible: visible, preview: preview, onStored: onStored}
	select {
	case s.writeCh <- w:
	default:
		// Queue full: write inline so nothing is lost. This means a second
		// goroutine now writes concurrently with the writer — safe (pool-wide
		// busy_timeout), but a sign frames are outpacing the DB. Warn, rate-
		// limited to once/5s so a burst doesn't flood the log.
		now := time.Now().UnixNano()
		if last := s.lastInlineWarn.Load(); now-last > int64(5*time.Second) && s.lastInlineWarn.CompareAndSwap(last, now) {
			appLog.Warnf("frame store write queue saturated (cap=%d) — writing inline; frames outpacing DB drain", cap(s.writeCh))
		}
		s.insert(w)
	}
}

// writer drains the queue until Close, then flushes whatever remains.
func (s *frameStore) writer() {
	defer s.wg.Done()
	for {
		select {
		case w := <-s.writeCh:
			s.insert(w)
		case <-s.done:
			for {
				select {
				case w := <-s.writeCh:
					s.insert(w)
				default:
					return
				}
			}
		}
	}
}

// insert writes one frame. INSERT OR REPLACE keeps the latest wire for a
// (conv_id, seq) — defensive against a seq reused across an edge-case rehydrate.
func (s *frameStore) insert(w frameWrite) {
	v := 0
	if w.visible {
		v = 1
	}
	if _, err := s.db.Exec(
		`INSERT OR REPLACE INTO app_frames (conv_id, seq, wire, sent_ms, visible, agent_id, preview) VALUES (?, ?, ?, ?, ?, ?, ?)`,
		w.convID, w.seq, w.wire, w.sentMs, v, w.agentID, w.preview,
	); err != nil {
		appLog.Errorf("frame store insert (conv=%s seq=%d): %v", w.convID, w.seq, err)
	} else {
		// A whole-state frame replaces its older stored copies (#1646).
		s.supersede(w)
	}
	if w.onStored != nil {
		w.onStored()
	}
}

// restorableConv identifies a conversation to rebuild a binding for at startup.
type restorableConv struct {
	convID  string
	agentID string
}

// RestorableConvs returns the conversations that should have their bindings
// rebuilt at startup: those with at least one VISIBLE frame (a real message, not
// transient typing) and a known agent_id. Archive is now flag-based (not
// frame-purging), so archived conversations are present here too and get
// restored — their archived state is surfaced separately via the roster
// (agentRoster reads is_archived from chat_metadata). Legacy rows with an
// empty agent_id (pre-migration) are skipped: their binding can't be rebuilt
// without the agent, and they recover lazily on the app's next open.
func (s *frameStore) RestorableConvs() []restorableConv {
	if s == nil {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT DISTINCT conv_id, agent_id FROM app_frames WHERE visible = 1 AND agent_id <> ''`,
	)
	if err != nil {
		appLog.Errorf("frame store RestorableConvs: %v", err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []restorableConv
	for rows.Next() {
		var c restorableConv
		if err := rows.Scan(&c.convID, &c.agentID); err != nil {
			appLog.Errorf("frame store RestorableConvs scan: %v", err)
			return out
		}
		out = append(out, c)
	}
	return out
}

// MaxSeq returns the highest seq a conversation has ever persisted (0 if none):
// the larger of its newest stored frame and the high-water TrimOlderThan recorded
// before deleting its frames, so a conversation whose every frame aged out does
// not restart at seq 1 (#2197). Used to rehydrate b.seq on binding creation so
// seqs survive a restart. Safe to call
// at binding creation: the prior process drained its writes on shutdown, and a
// new process issues no sends for the conversation before the binding exists.
func (s *frameStore) MaxSeq(convID string) int64 {
	if s == nil {
		return 0
	}
	var seq sql.NullInt64
	if err := s.db.QueryRow(
		`SELECT MAX(m) FROM (
			SELECT MAX(seq) AS m FROM app_frames WHERE conv_id = ?1
			UNION ALL
			SELECT max_seq FROM app_conv_seq WHERE conv_id = ?1
		)`, convID).Scan(&seq); err != nil {
		appLog.Errorf("frame store MaxSeq (conv=%s): %v", convID, err)
		return 0
	}
	if seq.Valid {
		return seq.Int64
	}
	return 0
}

// LastVisible returns the newest user-visible frame's roster preview and send
// time (ms) for convID — used to seed the roster's last-activity snapshot after a
// restart. ok is false when the conversation has no stored visible frame.
func (s *frameStore) LastVisible(convID string) (preview string, sentMs int64, ok bool) {
	if s == nil {
		return "", 0, false
	}
	err := s.db.QueryRow(
		`SELECT preview, sent_ms FROM app_frames WHERE conv_id = ? AND visible = 1 ORDER BY seq DESC LIMIT 1`,
		convID,
	).Scan(&preview, &sentMs)
	if err != nil {
		return "", 0, false
	}
	return preview, sentMs, true
}

// LastVisibleMessageID returns the message id of convID's newest stored VISIBLE
// frame that carries one — the id a read frame names for "read to the newest
// message", which is how the auto-close sweep (#1243) tells read from unread.
// Only message-carrying frames (message/textEnd/media/notification-with-id)
// have a messageId field, so the instr prefilter skips interactive and control
// frames without decoding them; a frame whose id does not survive decoding
// counts as none rather than guessed-at. ok is false when no such frame is
// stored (a nil store included); a DB read failure is returned as err so a
// caller can fail safe instead of judging the chat unread.
func (s *frameStore) LastVisibleMessageID(convID string) (id string, ok bool, err error) {
	if s == nil {
		return "", false, nil
	}
	var wire string
	err = s.db.QueryRow(
		`SELECT wire FROM app_frames WHERE conv_id = ? AND visible = 1 AND instr(wire, '"messageId":"') > 0 ORDER BY seq DESC LIMIT 1`,
		convID,
	).Scan(&wire)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	var env fap.Envelope
	if json.Unmarshal([]byte(wire), &env) != nil {
		return "", false, nil
	}
	var d struct {
		MessageID string `json:"messageId"`
	}
	if json.Unmarshal(env.D, &d) != nil || d.MessageID == "" {
		return "", false, nil
	}
	return d.MessageID, true, nil
}

// messagePreview is what the frame store knows about one message: the roster
// preview of its frame (a short text snippet) and when it was first sent.
type messagePreview struct {
	Snippet string
	SentMs  int64
}

// MessagePreviews finds the stored visible frames of the messages in ids
// within convID, for the All pins view (#2670). SentMs is the time of the
// message's FIRST frame; Snippet is the preview of its LAST one, so a message
// re-sent in place (a notification's edit) shows its current text. A message
// with no stored visible frame (never sent here, or trimmed by the TTL) is
// absent from the result. A nil store, empty ids or a read error give nil.
//
// With one id the query is narrowed by an instr() needle on its id, so the
// pin-time lookup does not decode the whole conversation.
func (s *frameStore) MessagePreviews(convID string, ids map[string]struct{}) map[string]messagePreview {
	if s == nil || len(ids) == 0 {
		return nil
	}
	needle := `"messageId":"`
	if len(ids) == 1 {
		for id := range ids {
			needle += id + `"`
		}
	}
	rows, err := s.db.Query(
		`SELECT wire, preview, sent_ms FROM app_frames
		 WHERE conv_id = ? AND visible = 1 AND preview <> '' AND instr(wire, ?) > 0
		 ORDER BY seq ASC`,
		convID, needle,
	)
	if err != nil {
		appLog.Warnf("frame store: message previews %s: %v", convID, err)
		return nil
	}
	defer rows.Close() //nolint:errcheck
	out := make(map[string]messagePreview)
	for rows.Next() {
		var wire, preview string
		var sentMs int64
		if err := rows.Scan(&wire, &preview, &sentMs); err != nil {
			appLog.Warnf("frame store: message previews %s: scan: %v", convID, err)
			return nil
		}
		var env fap.Envelope
		if json.Unmarshal([]byte(wire), &env) != nil {
			continue
		}
		var d struct {
			MessageID string `json:"messageId"`
		}
		if json.Unmarshal(env.D, &d) != nil {
			continue
		}
		if _, want := ids[d.MessageID]; !want {
			continue
		}
		p, seen := out[d.MessageID]
		if !seen {
			p.SentMs = sentMs
		}
		p.Snippet = preview
		out[d.MessageID] = p
	}
	if err := rows.Err(); err != nil {
		appLog.Warnf("frame store: message previews %s: %v", convID, err)
		return nil
	}
	return out
}

// Range returns up to limit frames with seq > fromSeq, in ascending seq order —
// the backfill source for replayTo and GET /app/replay.
func (s *frameStore) Range(convID string, fromSeq int64, limit int) []storedFrame {
	if s == nil {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT seq, wire FROM app_frames WHERE conv_id = ? AND seq > ? ORDER BY seq ASC LIMIT ?`,
		convID, fromSeq, limit,
	)
	if err != nil {
		appLog.Errorf("frame store Range (conv=%s from=%d): %v", convID, fromSeq, err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []storedFrame
	for rows.Next() {
		var f storedFrame
		if err := rows.Scan(&f.seq, &f.wire); err != nil {
			appLog.Errorf("frame store Range scan: %v", err)
			return out
		}
		out = append(out, f)
	}
	return out
}

// promptFrame is one stored frame that mentions a prompt.
type promptFrame struct {
	seq    int64
	wire   string
	sentMs int64
}

// PromptFrames returns every stored frame in convID whose wire contains needle
// (the caller passes `"promptId":"<id>"`), in seq order. It is the durable record
// of a prompt the ask layer has forgotten — what was asked and how it ended — read
// only when an answer arrives for a dead prompt (#2080), so the substring scan is
// off every hot path. instr, not LIKE: an id's `_` would be a LIKE wildcard.
func (s *frameStore) PromptFrames(convID, needle string) []promptFrame {
	if s == nil {
		return nil
	}
	rows, err := s.db.Query(
		`SELECT seq, wire, sent_ms FROM app_frames WHERE conv_id = ? AND instr(wire, ?) > 0 ORDER BY seq ASC`,
		convID, needle)
	if err != nil {
		appLog.Errorf("frame store PromptFrames (conv=%s): %v", convID, err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []promptFrame
	for rows.Next() {
		var f promptFrame
		if rows.Scan(&f.seq, &f.wire, &f.sentMs) == nil {
			out = append(out, f)
		}
	}
	return out
}

// PutPrompt records a live app prompt's conversation so a resolution can find it
// even after a restart wipes the in-memory registry. createdMs bounds cleanup.
func (s *frameStore) PutPrompt(promptID, convID, agentID string, createdMs int64) {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(
		`INSERT OR REPLACE INTO app_prompts (prompt_id, conv_id, agent_id, created_ms) VALUES (?, ?, ?, ?)`,
		promptID, convID, agentID, createdMs,
	); err != nil {
		appLog.Errorf("frame store PutPrompt (prompt=%s): %v", promptID, err)
	}
}

// PromptConv returns the conversation + agent a still-open prompt belongs to.
func (s *frameStore) PromptConv(promptID string) (convID, agentID string, ok bool) {
	if s == nil {
		return "", "", false
	}
	if err := s.db.QueryRow(
		`SELECT conv_id, agent_id FROM app_prompts WHERE prompt_id = ?`, promptID,
	).Scan(&convID, &agentID); err != nil {
		return "", "", false
	}
	return convID, agentID, true
}

// DeletePrompt drops a resolved prompt from the index.
func (s *frameStore) DeletePrompt(promptID string) {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(`DELETE FROM app_prompts WHERE prompt_id = ?`, promptID); err != nil {
		appLog.Errorf("frame store DeletePrompt (prompt=%s): %v", promptID, err)
	}
}

// shellRunRow is one open row of app_shell_runs.
type shellRunRow struct{ runID, convID, agentID, messageID, command string }

// AddShellRun records a command whose chit is running.
func (s *frameStore) AddShellRun(r shellRunRow) {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(`INSERT OR REPLACE INTO app_shell_runs (run_id, conv_id, agent_id, message_id, command) VALUES (?, ?, ?, ?, ?)`,
		r.runID, r.convID, r.agentID, r.messageID, r.command); err != nil {
		appLog.Errorf("frame store AddShellRun (run=%s): %v", r.runID, err)
	}
}

// DeleteShellRun drops a command whose final frame is recorded.
func (s *frameStore) DeleteShellRun(runID string) {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(`DELETE FROM app_shell_runs WHERE run_id = ?`, runID); err != nil {
		appLog.Errorf("frame store DeleteShellRun (run=%s): %v", runID, err)
	}
}

// OpenShellRuns lists commands with no recorded final frame.
func (s *frameStore) OpenShellRuns() []shellRunRow {
	if s == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT run_id, conv_id, agent_id, message_id, command FROM app_shell_runs`)
	if err != nil {
		appLog.Errorf("frame store OpenShellRuns: %v", err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	var out []shellRunRow
	for rows.Next() {
		var r shellRunRow
		if err := rows.Scan(&r.runID, &r.convID, &r.agentID, &r.messageID, &r.command); err != nil {
			appLog.Errorf("frame store OpenShellRuns scan: %v", err)
			continue
		}
		out = append(out, r)
	}
	return out
}

// legacyAsk is a stored interactive prompt that predates durable resolution
// tracking and still needs a synthesized resolve.
type legacyAsk struct {
	promptID string
	convID   string
	agentID  string
	text     string
}

// NeedsLegacyAskSweep reports whether the one-time legacy-ask sweep has yet to
// run (gated by the DB's user_version).
func (s *frameStore) NeedsLegacyAskSweep() bool {
	if s == nil {
		return false
	}
	var uv int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&uv); err != nil {
		return false
	}
	return uv < 1
}

// OrphanedResolvedAsks returns the promptIDs, in one conversation, of asks that
// are closed (answered or cancelled) but carry no durable resolve frame — so on a
// cold replay their open `interactive` frame would resurrect as a live prompt.
// The set is `open − resolvedByEdit − stillOpen`:
//   - resolvedByEdit: an `interactive.edit` for the prompt is also stored, so its
//     own resolution replays and closes it — leave it alone.
//   - stillOpen: the prompt still has an app_prompts row, deleted only on resolve,
//     so its presence means the ask is genuinely open — preserve it.
//
// What remains is asks whose row was deleted on resolve (answer/cancel) with no
// stored edit frame — resolved on another platform, or post-dating the one-time
// legacy sweep. The caller substitutes these on replay so they render closed.
func (s *frameStore) OrphanedResolvedAsks(convID string) map[string]struct{} {
	if s == nil {
		return nil
	}
	// LIKE-prefilter to interactive/interactive.edit envelopes so a conversation
	// with thousands of message frames only parses its handful of ask frames.
	rows, err := s.db.Query(
		`SELECT wire FROM app_frames WHERE conv_id = ? AND wire LIKE '%"t":"interactive%'`, convID)
	if err != nil {
		appLog.Errorf("frame store OrphanedResolvedAsks scan (conv=%s): %v", convID, err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	open := map[string]struct{}{}
	resolvedByEdit := map[string]struct{}{}
	for rows.Next() {
		var wire string
		if rows.Scan(&wire) != nil {
			continue
		}
		var env fap.Envelope
		if json.Unmarshal([]byte(wire), &env) != nil {
			continue
		}
		var p struct {
			PromptID string `json:"promptId"`
		}
		_ = json.Unmarshal(env.D, &p)
		if p.PromptID == "" {
			continue
		}
		switch env.T {
		case fap.TypeInteractiveEdit, fap.TypeInteractiveRemove:
			// A stored remove replays after the ask and deletes it — same as an edit.
			resolvedByEdit[p.PromptID] = struct{}{}
		case fap.TypeInteractive:
			open[p.PromptID] = struct{}{}
		}
	}
	if len(open) == 0 {
		return nil
	}
	stillOpen := map[string]struct{}{}
	if prows, err := s.db.Query(`SELECT prompt_id FROM app_prompts WHERE conv_id = ?`, convID); err == nil {
		for prows.Next() {
			var id string
			if prows.Scan(&id) == nil {
				stillOpen[id] = struct{}{}
			}
		}
		_ = prows.Close()
	}
	out := map[string]struct{}{}
	for id := range open {
		if _, resolved := resolvedByEdit[id]; resolved {
			continue
		}
		if _, isOpen := stillOpen[id]; isOpen {
			continue
		}
		out[id] = struct{}{}
	}
	return out
}

// LegacyOpenAsks returns interactive prompts stored before durable resolution
// tracking existed and never resolved: an `interactive` frame with no matching
// `interactive.edit` and no app_prompts row (that index is populated only from
// this version on, so its presence marks a current-generation ask to leave
// alone). The caller gates this on NeedsLegacyAskSweep and commits with
// MarkLegacyAsksSwept once the resolves are synthesized.
func (s *frameStore) LegacyOpenAsks() []legacyAsk {
	if s == nil {
		return nil
	}
	rows, err := s.db.Query(`SELECT conv_id, agent_id, wire FROM app_frames`)
	if err != nil {
		appLog.Errorf("frame store LegacyOpenAsks scan: %v", err)
		return nil
	}
	defer func() { _ = rows.Close() }()
	resolved := map[string]bool{}
	indexed := map[string]bool{}
	seen := map[string]bool{}
	var asks []legacyAsk
	for rows.Next() {
		var convID, agentID, wire string
		if err := rows.Scan(&convID, &agentID, &wire); err != nil {
			continue
		}
		var env fap.Envelope
		if json.Unmarshal([]byte(wire), &env) != nil {
			continue
		}
		var p struct {
			PromptID string `json:"promptId"`
			Text     string `json:"text"`
		}
		_ = json.Unmarshal(env.D, &p)
		if p.PromptID == "" {
			continue
		}
		switch env.T {
		case fap.TypeInteractiveEdit, fap.TypeInteractiveRemove:
			resolved[p.PromptID] = true
		case fap.TypeInteractive:
			asks = append(asks, legacyAsk{p.PromptID, convID, agentID, p.Text})
		}
	}
	if prows, err := s.db.Query(`SELECT prompt_id FROM app_prompts`); err == nil {
		for prows.Next() {
			var id string
			if prows.Scan(&id) == nil {
				indexed[id] = true
			}
		}
		_ = prows.Close()
	}
	out := make([]legacyAsk, 0)
	for _, a := range asks {
		if resolved[a.promptID] || indexed[a.promptID] || seen[a.promptID] {
			continue
		}
		seen[a.promptID] = true
		out = append(out, a)
	}
	return out
}

// MarkLegacyAsksSwept records that the one-time legacy-ask sweep has run.
func (s *frameStore) MarkLegacyAsksSwept() {
	if s == nil {
		return
	}
	if _, err := s.db.Exec(`PRAGMA user_version = 1`); err != nil {
		appLog.Errorf("frame store MarkLegacyAsksSwept: %v", err)
	}
}

// TrimOlderThan deletes frames older than cutoffMs and returns the rows removed.
// In the same transaction, and before deleting, it records each affected
// conversation's seq high-water in app_conv_seq: the trim may remove a quiet
// conversation's every frame, and MaxSeq must not then fall back to 0 (#2197).
// Any future delete of app_frames rows must do the same.
func (s *frameStore) TrimOlderThan(cutoffMs int64) int64 {
	if s == nil {
		return 0
	}
	tx, err := s.db.Begin()
	if err != nil {
		appLog.Errorf("frame store trim: begin: %v", err)
		return 0
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.Exec(
		`INSERT INTO app_conv_seq (conv_id, max_seq)
			SELECT conv_id, MAX(seq) FROM app_frames
			WHERE conv_id IN (SELECT DISTINCT conv_id FROM app_frames WHERE sent_ms < ?)
			GROUP BY conv_id
		ON CONFLICT (conv_id) DO UPDATE SET max_seq = MAX(max_seq, excluded.max_seq)`,
		cutoffMs,
	); err != nil {
		appLog.Errorf("frame store trim: record seq high-water: %v", err)
		return 0
	}
	res, err := tx.Exec(`DELETE FROM app_frames WHERE sent_ms < ?`, cutoffMs)
	if err != nil {
		appLog.Errorf("frame store trim: %v", err)
		return 0
	}
	if err := tx.Commit(); err != nil {
		appLog.Errorf("frame store trim: commit: %v", err)
		return 0
	}
	_, _ = s.db.Exec(`DELETE FROM app_prompts WHERE created_ms < ?`, cutoffMs)
	_, _ = s.db.Exec(`DELETE FROM app_message_info WHERE created_ms < ?`, cutoffMs)
	n, _ := res.RowsAffected()
	if n > 0 {
		// Reclaim freed pages incrementally (auto_vacuum=INCREMENTAL).
		_, _ = s.db.Exec(`PRAGMA incremental_vacuum`)
	}
	return n
}

// janitor periodically trims frames past the TTL until ctx is cancelled.
func (s *frameStore) janitor(done <-chan struct{}) {
	if s == nil || s.ttl <= 0 {
		return
	}
	ticker := time.NewTicker(time.Hour)
	defer ticker.Stop()
	for {
		select {
		case <-done:
			return
		case <-ticker.C:
			cutoff := time.Now().Add(-s.ttl).UnixMilli()
			if n := s.TrimOlderThan(cutoff); n > 0 {
				appLog.Infof("frame store: trimmed %d frame(s) older than %s", n, s.ttl)
			}
		}
	}
}

// Close stops the writer, flushes pending writes, and closes the DB.
func (s *frameStore) Close() {
	if s == nil {
		return
	}
	close(s.done)
	s.wg.Wait()
	if err := s.db.Close(); err != nil {
		appLog.Errorf("frame store close: %v", err)
	}
}

// InitReplayStore creates (or migrates) the durable replay store's schema at
// path and closes it — the exact schema the hub opens. For tools that build a
// data dir offline, such as the agent-rename command's tests.
func InitReplayStore(path string) error {
	s, err := newFrameStore(path, defaultReplayStoreTTL)
	if err != nil {
		return err
	}
	s.Close()
	return nil
}

// chatMessageWhere selects the stored frames that are chat messages for the
// automatic chat name (#2962): a whole message row from the user or the agent,
// or the end of a streamed agent reply. System notices, media, notifications
// and every streaming or control frame are left out. It must select the same
// frames autoNameCounts accepts on the live path.
const chatMessageWhere = `conv_id = ? AND seq > ? AND visible = 1
	AND json_extract(wire, '$.t') IN ('` + fap.TypeMessage + `', '` + fap.TypeTextEnd + `')
	AND coalesce(json_extract(wire, '$.d.role'), '') <> 'system'`

// CountMessagesAfter returns how many chat messages (chatMessageWhere) convID
// holds with seq > afterSeq, counting no further than limit. A nil store or a
// read error gives 0.
func (s *frameStore) CountMessagesAfter(convID string, afterSeq int64, limit int) int {
	if s == nil || limit <= 0 {
		return 0
	}
	var n int
	err := s.db.QueryRow(
		`SELECT COUNT(*) FROM (SELECT 1 FROM app_frames WHERE `+chatMessageWhere+` ORDER BY seq ASC LIMIT ?)`,
		convID, afterSeq, limit,
	).Scan(&n)
	if err != nil {
		appLog.Warnf("frame store: count messages %s: %v", convID, err)
		return 0
	}
	return n
}

// chatMessage is one chat message read back for the automatic chat name
// (#2962) and the chat sections (#2993).
type chatMessage struct {
	seq    int64
	id     string // the message id the app keys its row by
	sentMs int64
	user   bool // false = the agent
	text   string
}

// LastMessagesAfter returns the newest limit chat messages (chatMessageWhere)
// of convID with seq > afterSeq, oldest first. A nil store or a read error
// gives nil.
func (s *frameStore) LastMessagesAfter(convID string, afterSeq int64, limit int) []chatMessage {
	out := s.readChatMessages(convID, afterSeq, limit, true)
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	return out
}

// FirstMessagesAfter returns the oldest limit chat messages (chatMessageWhere)
// of convID with seq > afterSeq, oldest first. A nil store or a read error
// gives nil.
func (s *frameStore) FirstMessagesAfter(convID string, afterSeq int64, limit int) []chatMessage {
	return s.readChatMessages(convID, afterSeq, limit, false)
}

const (
	chatMessagesOldestFirst = `SELECT seq, sent_ms, wire FROM app_frames WHERE ` + chatMessageWhere + ` ORDER BY seq ASC LIMIT ?`
	chatMessagesNewestFirst = `SELECT seq, sent_ms, wire FROM app_frames WHERE ` + chatMessageWhere + ` ORDER BY seq DESC LIMIT ?`
)

// readChatMessages reads up to limit chat messages of convID with seq >
// afterSeq, oldest first, or newest first when newest is set.
func (s *frameStore) readChatMessages(convID string, afterSeq int64, limit int, newest bool) []chatMessage {
	if s == nil || limit <= 0 {
		return nil
	}
	query := chatMessagesOldestFirst
	if newest {
		query = chatMessagesNewestFirst
	}
	rows, err := s.db.Query(query, convID, afterSeq, limit)
	if err != nil {
		appLog.Warnf("frame store: read messages %s: %v", convID, err)
		return nil
	}
	defer rows.Close() //nolint:errcheck
	var out []chatMessage
	for rows.Next() {
		var seq, sentMs int64
		var wire string
		if err := rows.Scan(&seq, &sentMs, &wire); err != nil {
			appLog.Warnf("frame store: read messages %s: scan: %v", convID, err)
			return nil
		}
		var env fap.Envelope
		if json.Unmarshal([]byte(wire), &env) != nil {
			continue
		}
		var d struct {
			MessageID string  `json:"messageId"`
			Role      string  `json:"role"`
			Text      string  `json:"text"`
			FinalText *string `json:"finalText"`
		}
		if json.Unmarshal(env.D, &d) != nil {
			continue
		}
		m := chatMessage{seq: seq, id: d.MessageID, sentMs: sentMs, user: env.T == fap.TypeMessage && d.Role == "user", text: d.Text}
		if env.T == fap.TypeTextEnd && d.FinalText != nil {
			m.text = *d.FinalText
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		appLog.Warnf("frame store: read messages %s: %v", convID, err)
		return nil
	}
	return out
}
