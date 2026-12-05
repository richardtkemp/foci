package app

import (
	"database/sql"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"foci/internal/fap"
	"foci/internal/sqlite"
)

// Lock screen (#3365). An agent or a script starts a lock screen with a
// message and a duration (POST /lockscreen, `foci lockscreen start`). Every
// app device whose hello advertised featureLockScreen covers its whole UI
// with it, on every screen, until the lock ends; a device that connects
// mid-lock is sent it after its hello. The user can bypass it on one device
// after that device's owner check (fingerprint, Touch ID or the device
// credential); the other devices stay locked (ruling Q33, "That device
// only"). The lock and its event log live in their own SQLite file, so a
// lock survives a gateway restart and the caller can read what happened
// (GET /lockscreen): started, replaced, cancelled, ended, shown, bypassed.
//
// One lock at a time. A new start replaces a running lock (event "replaced"
// on the old one) and a cancel ends it early (event "cancelled"); both are
// the plain behaviour while Dick has not ruled on them (see #3365).

const (
	// featureLockScreen is the ClientHello feature of a client that renders
	// the lockscreen frame. Only such sockets are sent it: an older client
	// would log an unknown frame on every change.
	featureLockScreen = "lockScreen"

	// defaultLockScreenStoreFile is the lock and event store, relative to
	// data_dir (the app-checkboxes.db naming).
	defaultLockScreenStoreFile = "app-lockscreen.db"

	// LockScreenMaxMessageRunes bounds a lock's message.
	LockScreenMaxMessageRunes = 500
	// LockScreenMaxDuration bounds a lock's duration.
	LockScreenMaxDuration = 24 * time.Hour
	// LockScreenDefaultEvents is how many events a status read returns when
	// the caller names no number; LockScreenMaxEvents caps any number.
	LockScreenDefaultEvents = 20
	LockScreenMaxEvents     = 500

	// lockScreenEventRetention: hub start deletes events older than this.
	lockScreenEventRetention = 90 * 24 * time.Hour
)

// Server-side event kinds. "shown" and "bypassed" come from a device
// (fap.LockScreenEvent*); the rest are the server's own.
const (
	LockScreenStarted   = "started"
	LockScreenReplaced  = "replaced"
	LockScreenCancelled = "cancelled"
	LockScreenEnded     = "ended"
	LockScreenShown     = fap.LockScreenEventShown
	LockScreenBypassed  = fap.LockScreenEventBypassed
)

// ErrAppNotRunning is returned by the exported lock screen calls when the app
// provider is not running (no hub to show a lock on).
var ErrAppNotRunning = errors.New("the foci app provider is not running")

// LockScreenEventRecord is one row of the lock screen event log.
type LockScreenEventRecord struct {
	Seq    int64     `json:"seq"`
	LockID string    `json:"lock_id"`
	Kind   string    `json:"kind"`
	At     time.Time `json:"at"`
	// Device is the device's paired label (else its id) for "shown" and
	// "bypassed"; empty for the server's own events.
	Device string `json:"device,omitempty"`
	// Detail is free text: the message and source on "started", the
	// replacing lock's id on "replaced", the source on "cancelled".
	Detail string `json:"detail,omitempty"`
}

// LockScreenView is an active lock as the HTTP API reports it.
type LockScreenView struct {
	ID               string    `json:"id"`
	Message          string    `json:"message"`
	StartedAt        time.Time `json:"started_at"`
	Until            time.Time `json:"until"`
	RemainingSeconds int64     `json:"remaining_seconds"`
}

// LockScreenStartResult is the answer to a start.
type LockScreenStartResult struct {
	Lock LockScreenView `json:"lock"`
	// Replaced is the id of the lock this one replaced, empty when none ran.
	Replaced string `json:"replaced,omitempty"`
	// Devices lists the connected devices that can show a lock screen now
	// (paired label, else id). Empty means no device has it on screen yet;
	// an offline device is sent it when it next connects.
	Devices []string `json:"devices"`
}

// LockScreenStatusResult is the answer to a status read.
type LockScreenStatusResult struct {
	Lock    *LockScreenView         `json:"lock"`
	Devices []string                `json:"devices"`
	Events  []LockScreenEventRecord `json:"events"`
}

// lockScreenState is the hub's lock screen. Its zero value works: with no
// store (no data_dir, a failed open, a test hub) the lock and its events
// live in memory only.
type lockScreenState struct {
	mu    sync.Mutex
	store *lockScreenStore
	cur   *fap.LockScreenInfo
	timer *time.Timer
	// shown holds the devices that reported "shown" for cur, so a device
	// that shows it on every foreground records one row, not hundreds.
	shown map[string]bool
	// mem is the event log when there is no store.
	mem    []LockScreenEventRecord
	memSeq int64

	// sendMu serialises broadcasts so two changes racing cannot reach a
	// device out of order (the askgw sendMu idiom).
	sendMu sync.Mutex
}

// lockScreenNow is the clock; a variable so tests can move it.
var lockScreenNow = time.Now

// ValidateLockScreenStart checks a start's message and duration. Exported so
// the HTTP handler can answer 400 without a hub.
func ValidateLockScreenStart(message string, d time.Duration) error {
	if strings.TrimSpace(message) == "" {
		return errors.New("message is required")
	}
	if n := utf8.RuneCountInString(message); n > LockScreenMaxMessageRunes {
		return fmt.Errorf("message is %d characters; the limit is %d", n, LockScreenMaxMessageRunes)
	}
	if d <= 0 {
		return errors.New("duration must be positive")
	}
	if d > LockScreenMaxDuration {
		return fmt.Errorf("duration %s exceeds the %s limit", d, LockScreenMaxDuration)
	}
	return nil
}

// StartLockScreen starts a lock screen on every capable device (#3365),
// replacing any running one. source names the caller for the event log
// (e.g. an agent id); it may be empty.
func StartLockScreen(message string, d time.Duration, source string) (LockScreenStartResult, error) {
	h := currentHub()
	if h == nil {
		return LockScreenStartResult{}, ErrAppNotRunning
	}
	return h.startLockScreen(message, d, source)
}

// CancelLockScreen ends the running lock screen early on every device.
// Reports the cancelled lock's id, empty when none was running.
func CancelLockScreen(source string) (string, error) {
	h := currentHub()
	if h == nil {
		return "", ErrAppNotRunning
	}
	return h.cancelLockScreen(source), nil
}

// LockScreenStatus reports the running lock screen (nil when none), the
// capable devices connected now, and the newest events, newest first.
func LockScreenStatus(events int) (LockScreenStatusResult, error) {
	h := currentHub()
	if h == nil {
		return LockScreenStatusResult{}, ErrAppNotRunning
	}
	return h.lockScreenStatus(events), nil
}

func currentHub() *Hub {
	activeMu.RLock()
	defer activeMu.RUnlock()
	return activeHub
}

func (h *Hub) startLockScreen(message string, d time.Duration, source string) (LockScreenStartResult, error) {
	if err := ValidateLockScreenStart(message, d); err != nil {
		return LockScreenStartResult{}, err
	}
	ls := &h.lockScreen
	now := lockScreenNow()
	lock := &fap.LockScreenInfo{
		ID:        fap.NewULID(),
		Message:   message,
		StartedAt: now.UnixMilli(),
		Until:     now.Add(d).UnixMilli(),
	}
	ls.mu.Lock()
	var replaced string
	if ls.cur != nil {
		replaced = ls.cur.ID
		ls.addEventLocked(replaced, LockScreenReplaced, now, "", "by "+lock.ID)
	}
	ls.setLocked(h, lock)
	detail := message
	if source != "" {
		detail = source + ": " + message
	}
	ls.addEventLocked(lock.ID, LockScreenStarted, now, "", detail)
	ls.mu.Unlock()
	appLog.Infof("lockscreen: started %s for %s (source %q, replaced %q)", lock.ID, d, source, replaced)
	h.broadcastLockScreen()
	return LockScreenStartResult{Lock: lockScreenView(lock, now), Replaced: replaced, Devices: h.lockScreenDevices()}, nil
}

func (h *Hub) cancelLockScreen(source string) string {
	ls := &h.lockScreen
	now := lockScreenNow()
	ls.mu.Lock()
	if ls.cur == nil {
		ls.mu.Unlock()
		return ""
	}
	id := ls.cur.ID
	ls.addEventLocked(id, LockScreenCancelled, now, "", source)
	ls.setLocked(h, nil)
	ls.mu.Unlock()
	appLog.Infof("lockscreen: cancelled %s (source %q)", id, source)
	h.broadcastLockScreen()
	return id
}

// expireLockScreen ends lock id at its time. A timer for a lock already
// replaced or cancelled finds another (or no) lock and does nothing.
func (h *Hub) expireLockScreen(id string) {
	ls := &h.lockScreen
	ls.mu.Lock()
	if ls.cur == nil || ls.cur.ID != id {
		ls.mu.Unlock()
		return
	}
	ls.addEventLocked(id, LockScreenEnded, lockScreenNow(), "", "")
	ls.setLocked(h, nil)
	ls.mu.Unlock()
	appLog.Infof("lockscreen: %s ended", id)
	h.broadcastLockScreen()
}

// restoreLockScreen loads the stored lock at hub start: one still running is
// re-armed (and sent to each device after its hello); one whose time passed
// while the gateway was down is recorded as ended at its end time.
func (h *Hub) restoreLockScreen() {
	ls := &h.lockScreen
	if ls.store == nil {
		return
	}
	now := lockScreenNow()
	ls.store.sweep(now.Add(-lockScreenEventRetention).UnixMilli())
	lock, err := ls.store.loadCurrent()
	if err != nil {
		appLog.Errorf("lockscreen: load stored lock: %v", err)
		return
	}
	if lock == nil {
		return
	}
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if lock.Until <= now.UnixMilli() {
		ls.addEventLocked(lock.ID, LockScreenEnded, time.UnixMilli(lock.Until), "", "ended while the gateway was down")
		ls.setLocked(h, nil)
		appLog.Infof("lockscreen: %s ended while the gateway was down", lock.ID)
		return
	}
	ls.setLocked(h, lock)
	appLog.Infof("lockscreen: restored %s, %s left", lock.ID, time.UnixMilli(lock.Until).Sub(now).Round(time.Second))
}

// setLocked makes lock the current one (nil = none): stores it, re-arms the
// end timer and resets the shown set. Caller holds ls.mu.
func (ls *lockScreenState) setLocked(h *Hub, lock *fap.LockScreenInfo) {
	if ls.timer != nil {
		ls.timer.Stop()
		ls.timer = nil
	}
	ls.cur = lock
	ls.shown = nil
	if err := ls.store.saveCurrent(lock); err != nil {
		appLog.Errorf("lockscreen: store lock: %v (it will not survive a restart)", err)
	}
	if lock == nil {
		return
	}
	id := lock.ID
	wait := time.UnixMilli(lock.Until).Sub(lockScreenNow())
	if wait < 0 {
		wait = 0
	}
	ls.timer = time.AfterFunc(wait, func() { h.expireLockScreen(id) })
}

// addEventLocked records one event. Caller holds ls.mu.
func (ls *lockScreenState) addEventLocked(lockID, kind string, at time.Time, device, detail string) {
	rec := LockScreenEventRecord{LockID: lockID, Kind: kind, At: at, Device: device, Detail: detail}
	if ls.store == nil {
		ls.memSeq++
		rec.Seq = ls.memSeq
		ls.mem = append(ls.mem, rec)
		return
	}
	if err := ls.store.addEvent(rec); err != nil {
		appLog.Errorf("lockscreen: record %s event for %s: %v", kind, lockID, err)
	}
}

// stop halts the end timer (hub close). The stored lock stays for the next
// start to restore.
func (ls *lockScreenState) stop() {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.timer != nil {
		ls.timer.Stop()
		ls.timer = nil
	}
	ls.store.Close()
}

// handleLockScreenEvent records a device's "shown" or "bypassed" for the
// running lock. An event for another lock (one that ended or was replaced)
// or of an unknown kind is logged and dropped. "shown" is recorded once per
// device per lock.
func (h *Hub) handleLockScreenEvent(client *wsClient, f fap.LockScreenEvent) {
	device := client.device()
	name := h.deviceName(device)
	ls := &h.lockScreen
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if f.Kind != LockScreenShown && f.Kind != LockScreenBypassed {
		appLog.Warnf("lockscreen: event of unknown kind %q from device=%s, ignored", f.Kind, device)
		return
	}
	if ls.cur == nil || ls.cur.ID != f.LockID {
		appLog.Infof("lockscreen: %s for lock %q from device=%s, which is not the running lock, ignored", f.Kind, f.LockID, device)
		return
	}
	if f.Kind == LockScreenShown {
		if ls.shown[device] {
			return
		}
		if ls.shown == nil {
			ls.shown = map[string]bool{}
		}
		ls.shown[device] = true
	}
	ls.addEventLocked(f.LockID, f.Kind, lockScreenNow(), name, "")
	appLog.Infof("lockscreen: %s %s on device=%s (%s)", f.LockID, f.Kind, device, name)
}

// deviceName is a device's paired label, else its id.
func (h *Hub) deviceName(device string) string {
	if l := h.devices.label(device); l != "" {
		return l
	}
	return device
}

// lockScreenFrame is the frame for the current state.
func (ls *lockScreenState) frame() fap.LockScreen {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.cur == nil {
		return fap.LockScreen{}
	}
	c := *ls.cur
	return fap.LockScreen{Lock: &c}
}

// broadcastLockScreen sends the current lock (or none) to every capable socket.
func (h *Hub) broadcastLockScreen() {
	ls := &h.lockScreen
	ls.sendMu.Lock()
	defer ls.sendMu.Unlock()
	f := ls.frame()
	for _, c := range h.snapshotClients() {
		if lockScreenCapable(c) {
			c.sendRaw(f)
		}
	}
}

// pushLockScreen sends the current lock to one just-connected socket. Sent
// even when there is none, so a device that missed the end while offline
// drops its screen.
func (h *Hub) pushLockScreen(client *wsClient) {
	if !lockScreenCapable(client) {
		return
	}
	ls := &h.lockScreen
	ls.sendMu.Lock()
	defer ls.sendMu.Unlock()
	client.sendRaw(ls.frame())
}

// lockScreenCapable reports whether c's hello advertised featureLockScreen.
func lockScreenCapable(c *wsClient) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	_, ok := c.features[featureLockScreen]
	return ok
}

// lockScreenDevices names the connected capable devices, sorted, each once.
func (h *Hub) lockScreenDevices() []string {
	seen := map[string]bool{}
	out := []string{}
	for _, c := range h.snapshotClients() {
		if !lockScreenCapable(c) {
			continue
		}
		n := h.deviceName(c.device())
		if n == "" || seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, n)
	}
	sort.Strings(out)
	return out
}

func (h *Hub) lockScreenStatus(events int) LockScreenStatusResult {
	if events <= 0 {
		events = LockScreenDefaultEvents
	}
	if events > LockScreenMaxEvents {
		events = LockScreenMaxEvents
	}
	ls := &h.lockScreen
	now := lockScreenNow()
	ls.mu.Lock()
	var view *LockScreenView
	if ls.cur != nil {
		v := lockScreenView(ls.cur, now)
		view = &v
	}
	var evs []LockScreenEventRecord
	if ls.store == nil {
		for i := len(ls.mem) - 1; i >= 0 && len(evs) < events; i-- {
			evs = append(evs, ls.mem[i])
		}
	} else {
		var err error
		if evs, err = ls.store.events(events); err != nil {
			appLog.Errorf("lockscreen: read events: %v", err)
		}
	}
	ls.mu.Unlock()
	if evs == nil {
		evs = []LockScreenEventRecord{}
	}
	return LockScreenStatusResult{Lock: view, Devices: h.lockScreenDevices(), Events: evs}
}

func lockScreenView(l *fap.LockScreenInfo, now time.Time) LockScreenView {
	until := time.UnixMilli(l.Until)
	left := int64(until.Sub(now).Seconds())
	if left < 0 {
		left = 0
	}
	return LockScreenView{
		ID:               l.ID,
		Message:          l.Message,
		StartedAt:        time.UnixMilli(l.StartedAt),
		Until:            until,
		RemainingSeconds: left,
	}
}

// lockScreenStore is the durable half: the current lock (one row at most)
// and the event log. All methods are nil-receiver-safe.
type lockScreenStore struct {
	db *sql.DB
}

func newLockScreenStore(path string) (*lockScreenStore, error) {
	db, err := sqlite.OpenInit(path,
		`CREATE TABLE IF NOT EXISTS lockscreen_current (
			k          INTEGER NOT NULL PRIMARY KEY CHECK (k = 1),
			lock_id    TEXT    NOT NULL,
			message    TEXT    NOT NULL,
			started_ms INTEGER NOT NULL,
			until_ms   INTEGER NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS lockscreen_events (
			seq     INTEGER PRIMARY KEY AUTOINCREMENT,
			lock_id TEXT    NOT NULL,
			kind    TEXT    NOT NULL,
			at_ms   INTEGER NOT NULL,
			device  TEXT    NOT NULL DEFAULT '',
			detail  TEXT    NOT NULL DEFAULT ''
		)`,
		`CREATE INDEX IF NOT EXISTS idx_lockscreen_events_at ON lockscreen_events(at_ms)`,
	)
	if err != nil {
		return nil, err
	}
	return &lockScreenStore{db: db}, nil
}

func (s *lockScreenStore) loadCurrent() (*fap.LockScreenInfo, error) {
	if s == nil {
		return nil, nil
	}
	var l fap.LockScreenInfo
	err := s.db.QueryRow(`SELECT lock_id, message, started_ms, until_ms FROM lockscreen_current WHERE k = 1`).
		Scan(&l.ID, &l.Message, &l.StartedAt, &l.Until)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &l, nil
}

// saveCurrent stores lock as the current one; nil deletes it.
func (s *lockScreenStore) saveCurrent(l *fap.LockScreenInfo) error {
	if s == nil {
		return nil
	}
	if l == nil {
		_, err := s.db.Exec(`DELETE FROM lockscreen_current`)
		return err
	}
	_, err := s.db.Exec(
		`INSERT OR REPLACE INTO lockscreen_current (k, lock_id, message, started_ms, until_ms) VALUES (1, ?, ?, ?, ?)`,
		l.ID, l.Message, l.StartedAt, l.Until,
	)
	return err
}

func (s *lockScreenStore) addEvent(e LockScreenEventRecord) error {
	if s == nil {
		return nil
	}
	_, err := s.db.Exec(
		`INSERT INTO lockscreen_events (lock_id, kind, at_ms, device, detail) VALUES (?, ?, ?, ?, ?)`,
		e.LockID, e.Kind, e.At.UnixMilli(), e.Device, e.Detail,
	)
	return err
}

// events returns the newest limit events, newest first.
func (s *lockScreenStore) events(limit int) ([]LockScreenEventRecord, error) {
	if s == nil {
		return nil, nil
	}
	rows, err := s.db.Query(
		`SELECT seq, lock_id, kind, at_ms, device, detail FROM lockscreen_events ORDER BY seq DESC LIMIT ?`, limit)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []LockScreenEventRecord
	for rows.Next() {
		var e LockScreenEventRecord
		var at int64
		if err := rows.Scan(&e.Seq, &e.LockID, &e.Kind, &at, &e.Device, &e.Detail); err != nil {
			return out, err
		}
		e.At = time.UnixMilli(at)
		out = append(out, e)
	}
	return out, rows.Err()
}

// sweep deletes events recorded before beforeMs.
func (s *lockScreenStore) sweep(beforeMs int64) {
	if s == nil {
		return
	}
	res, err := s.db.Exec(`DELETE FROM lockscreen_events WHERE at_ms < ?`, beforeMs)
	if err != nil {
		appLog.Errorf("lockscreen: sweep old events: %v", err)
		return
	}
	if n, _ := res.RowsAffected(); n > 0 {
		appLog.Infof("lockscreen: swept %d event(s) older than %s", n, lockScreenEventRetention)
	}
}

func (s *lockScreenStore) Close() {
	if s == nil || s.db == nil {
		return
	}
	_ = s.db.Close()
}
