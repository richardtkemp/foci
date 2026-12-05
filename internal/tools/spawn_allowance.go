package tools

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"strings"
	"sync"
	"time"

	"foci/internal/account"
	"foci/internal/delegator"
)

// The allowance check on every spawn (#2662, Dick 2026-10-30): before a spawn
// starts, foci reads the plan allowance of the backend the spawn runs on (the
// target agent's, for a spawn as another agent). When any window has less
// than the reserve left (tools.spawn_reserve_percent, default 10), the spawn
// does not start and the caller is told which window, how much is left and
// when it resets, and that use_reserve (--use-reserve) runs it anyway. A
// backend with no usage source runs; so does a spawn whose usage read failed
// or has not come back yet, and its result says the allowance was not checked.
//
// The read must not make spawns slow: Claude Code's get_usage was measured at
// 25-58 s a call (2026-10-30, 4 samples). So reads are cached per usage
// account (UsageCache) and refreshed on a schedule (Dick 2026-10-30 12:06:
// "every 10 minutes with large fuzzing, 4-14 minutes"): each account is read
// once per interval, each interval drawn at random from 4-14 minutes, so a
// spawn's check normally finds a reading under usageFresh old and costs a map
// lookup. A reading up to usageStale old is still used while a new read runs;
// with none, the check waits at most usageWait and otherwise lets the spawn
// run unchecked.
//
// The account (account.Account, #3104, #3186): the sessions on one login
// share ONE cache entry and one scheduled read, not one throwaway CC process
// each, and sessions on different logins have different entries, whichever
// registered first. codex has one login for all its agents, so they share
// one entry; its read is the first registered agent's app-server state.

// defaultSpawnReservePercent is the reserve when the config gives none.
const defaultSpawnReservePercent = 10

const (
	// usageEveryMin/Max bound one scheduled interval (uniform in between).
	usageEveryMin = 4 * time.Minute
	usageEveryMax = 14 * time.Minute
	// usageFirstMin/Max bound the delay before an account's first scheduled
	// read: soon after start, so the first spawns are checked, but not all
	// accounts in the same instant.
	usageFirstMin = 10 * time.Second
	usageFirstMax = 60 * time.Second
	// usageFresh covers the longest interval plus one slow read, so with
	// the schedule running a reading is always fresh.
	usageFresh = 20 * time.Minute
	usageStale = 60 * time.Minute
	// usageRetry: after a failed read, a spawn starts no new read for this
	// long (the schedule still reads at its next tick).
	usageRetry = 2 * time.Minute
	usageWait  = 3 * time.Second
	// usageReadTimeout bounds one read (Claude Code's own bound is 90 s;
	// codex reads its process's state).
	usageReadTimeout = 100 * time.Second
)

// UsageRead is one answer of a UsageReader.
type UsageRead struct {
	Info *delegator.UsageInfo
	Err  error
	// Age is how old Info is (zero for a reading made for this call).
	Age time.Duration
	// Pending: no reading is available yet; one is running.
	Pending bool
}

// usageAskerKey is the context key for the session a spawn allowance check
// asks for, when it differs from ctx's session key (withUsageAsker).
type usageAskerKey struct{}

// withUsageAsker records sessionKey as the session asking for a usage read,
// for the read's log line (#3299). The spawn tool sets it before it moves a
// cross-agent check's session key to the target's cross-agent root, so the
// line names the caller's session, not the root.
func withUsageAsker(ctx context.Context, sessionKey string) context.Context {
	return context.WithValue(ctx, usageAskerKey{}, sessionKey)
}

// usageAskerFrom is the session asking for a usage read: the one
// withUsageAsker recorded, else ctx's session key ("" when neither is set).
func usageAskerFrom(ctx context.Context) string {
	if s, ok := ctx.Value(usageAskerKey{}).(string); ok && s != "" {
		return s
	}
	return SessionKeyFromContext(ctx)
}

// UsageReader returns the current allowance reading of one agent's backend.
type UsageReader func(ctx context.Context) UsageRead

// AccountUsageReader is an agent's spawn allowance reader (SpawnDeps.Usage)
// over the readers of its accounts: it reads the account the spawn runs on.
// That is the account its usage-hold gate approved (SpawnAccountFrom: a
// spawn on a session of its own, #3292, a spawn as this agent from another
// agent included, #3297), else the account of ctx's session in accountFor
// (the agent's pool): the spawner's for a clone, which runs on its spawner's
// account, and the agent's cross-agent root for a spawn as this agent from
// another agent whose agent picks no account (#3296), whose ctx the spawn
// tool puts on that root. A session on no account of the agent reads
// an error, and the spawn runs with its allowance unchecked.
func AccountUsageReader(accountFor func(sessionKey string) *account.Account, readers map[*account.Account]UsageReader) UsageReader {
	return func(ctx context.Context) UsageRead {
		acct := SpawnAccountFrom(ctx)
		if acct == nil && accountFor != nil {
			acct = accountFor(SessionKeyFromContext(ctx))
		}
		read := readers[acct]
		if read == nil {
			return UsageRead{Err: errors.New("the asking session is on no account of this agent")}
		}
		return read(ctx)
	}
}

// UsageRecorder stores one successful usage read in the usage history
// (#3103): source is delegator.UsageSourceScheduled for a scheduled read,
// delegator.UsageSourceSpawn for one a spawn's check started.
type UsageRecorder func(info *delegator.UsageInfo, source string)

// UsageCache caches usage reads per account key and, once started, refreshes
// each registered key on its own randomised schedule.
type UsageCache struct {
	mu       sync.Mutex
	entries  map[string]*usageEntry
	now      func() time.Time
	wait     time.Duration
	interval func() time.Duration // next scheduled interval
	first    func() time.Duration // delay before a key's first scheduled read
	after    func(time.Duration) <-chan time.Time
	runCtx   context.Context // non-nil once Start ran: scheduling is on
}

type usageEntry struct {
	query     func(context.Context) (*delegator.UsageInfo, error)
	enabled   func() bool // the schedule reads only while true; nil = always
	scheduled bool        // its schedule loop runs
	// record stores each successful read in the usage history with its
	// source (#3103); nil = not stored.
	record UsageRecorder
	// listeners hear each successful read too, one per agent of the account
	// (OnRead, #3144); a later subscription of one id replaces its first.
	listeners map[string]UsageRecorder

	info   *delegator.UsageInfo // last good reading
	infoAt time.Time            // when info was read; zero = never
	err    error                // the last read's error, while it is the latest read
	errAt  time.Time
	// running is non-nil while a read runs; closed when it ends.
	running chan struct{}
}

// NewUsageCache returns an empty cache on the wall clock, not scheduling.
func NewUsageCache() *UsageCache {
	return &UsageCache{
		entries:  map[string]*usageEntry{},
		now:      time.Now,
		wait:     usageWait,
		interval: func() time.Duration { return randBetween(usageEveryMin, usageEveryMax) },
		first:    func() time.Duration { return randBetween(usageFirstMin, usageFirstMax) },
		after:    time.After,
	}
}

func randBetween(lo, hi time.Duration) time.Duration {
	return lo + time.Duration(rand.Int64N(int64(hi-lo)+1)) //nolint:gosec // G404: schedule jitter, not a secret
}

// spawnUsage is the process-wide cache the gateway's spawn deps read through.
var spawnUsage = NewUsageCache()

// StartSpawnUsageRefresh turns on the scheduled usage reads of every account
// a spawn can check (registered by SpawnUsageReader, before or after this
// call), until ctx ends. The gateway calls it once at startup; tests that
// build spawn deps never do, so they start no usage reads.
func StartSpawnUsageRefresh(ctx context.Context) { spawnUsage.Start(ctx) }

// SpawnUsageReader is the UsageReader of account (an account.Account.Key):
// query through the process-wide cache, keyed by the account. The query
// reads with target (a launch env on the account, and the registering
// agent's id and binary), and every registrant of one account reads the same
// login, so the first registration's query serves them all. enabled gates
// the scheduled reads of that account (the first registration's is kept).
// Nil query = nil reader (no usage source). record, when given, stores each
// successful read of the account in the usage history (#3103); like the
// query, the first registration's is kept.
func SpawnUsageReader(account string, target delegator.UsageTarget, query delegator.UsageQuery, enabled func() bool, record ...UsageRecorder) UsageReader {
	if query == nil {
		return nil
	}
	return spawnUsage.Register(account, func(ctx context.Context) (*delegator.UsageInfo, error) {
		return query(ctx, target)
	}, enabled, record...)
}

// OnSpawnUsageRead subscribes agentID to every successful read of account
// (keyed as SpawnUsageReader keys it), scheduled or started by a spawn's
// check (#3144: the usage alerts). Every agent with the account subscribes
// for itself, so each hears the account's one read. fn runs on the reading
// goroutine before the read counts as ended: it must not block.
func OnSpawnUsageRead(account, agentID string, fn UsageRecorder) {
	spawnUsage.OnRead(account, agentID, fn)
}

// OnRead subscribes fn, as id, to every successful read of key (before or
// after key's query is registered). A second subscription of id replaces the
// first; nil fn removes it.
func (c *UsageCache) OnRead(key, id string, fn UsageRecorder) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entry(key)
	if fn == nil {
		delete(e.listeners, id)
		return
	}
	if e.listeners == nil {
		e.listeners = map[string]UsageRecorder{}
	}
	e.listeners[id] = fn
}

// Register records key's query (the first registration wins: every
// registrant of one key reads the same account) and returns its reader. Once
// the cache is started, key's schedule runs. record (the first given is
// used) stores each successful read with its source.
func (c *UsageCache) Register(key string, query func(context.Context) (*delegator.UsageInfo, error), enabled func() bool, record ...UsageRecorder) UsageReader {
	c.mu.Lock()
	e := c.entry(key)
	if e.query == nil {
		e.query, e.enabled = query, enabled
		if len(record) > 0 {
			e.record = record[0]
		}
	}
	if c.runCtx != nil && !e.scheduled {
		e.scheduled = true
		go c.schedule(c.runCtx, key, e)
	}
	c.mu.Unlock()
	return func(ctx context.Context) UsageRead { return c.read(ctx, key) }
}

// Start turns scheduling on: every registered key, and every key registered
// later, is read on its own schedule until ctx ends. A second call is a no-op.
func (c *UsageCache) Start(ctx context.Context) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.runCtx != nil {
		return
	}
	c.runCtx = ctx
	for key, e := range c.entries {
		if e.query != nil && !e.scheduled {
			e.scheduled = true
			go c.schedule(ctx, key, e)
		}
	}
}

// schedule reads key after a short first delay and then once per interval.
// A tick while a read already runs (one a spawn started) adds no second one.
func (c *UsageCache) schedule(ctx context.Context, key string, e *usageEntry) {
	wait := c.first()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.after(wait):
		}
		if e.enabled == nil || e.enabled() {
			c.mu.Lock()
			running := c.startRefreshLocked(key, e, delegator.UsageSourceScheduled, "")
			c.mu.Unlock()
			select {
			case <-running:
			case <-ctx.Done():
				return
			}
		}
		wait = c.interval()
	}
}

func (c *UsageCache) entry(key string) *usageEntry {
	e := c.entries[key]
	if e == nil {
		e = &usageEntry{}
		c.entries[key] = e
	}
	return e
}

func (c *UsageCache) read(ctx context.Context, key string) UsageRead {
	c.mu.Lock()
	e := c.entry(key)
	now := c.now()
	age := now.Sub(e.infoAt)
	if !e.infoAt.IsZero() && age < usageFresh {
		r := UsageRead{Info: e.info, Age: age}
		c.mu.Unlock()
		return r
	}
	// No fresh reading. A read that failed lately is not retried on every
	// spawn (each Claude Code read is a process for up to a minute).
	recentErr := e.err != nil && now.Sub(e.errAt) < usageRetry
	running := e.running
	if running == nil && !recentErr && e.query != nil {
		running = c.startRefreshLocked(key, e, delegator.UsageSourceSpawn, usageAskerFrom(ctx))
	}
	switch {
	case !e.infoAt.IsZero() && age < usageStale:
		// Use the older reading while the new one runs.
		r := UsageRead{Info: e.info, Age: age}
		c.mu.Unlock()
		return r
	case e.err != nil && running == nil:
		r := UsageRead{Err: e.err}
		c.mu.Unlock()
		return r
	case running == nil:
		c.mu.Unlock()
		return UsageRead{Err: fmt.Errorf("no usage source registered")}
	}
	c.mu.Unlock()

	timer := time.NewTimer(c.wait)
	defer timer.Stop()
	select {
	case <-running:
		c.mu.Lock()
		defer c.mu.Unlock()
		if e.err != nil {
			return UsageRead{Err: e.err}
		}
		return UsageRead{Info: e.info, Age: c.now().Sub(e.infoAt)}
	case <-timer.C:
	case <-ctx.Done():
	}
	return UsageRead{Pending: true}
}

// startRefreshLocked starts one read of key unless one runs, and returns the
// channel closed when the running read ends. source names who started it,
// for the usage history and the log line; asker is the session whose spawn
// check started it ("" for a scheduled read), for the log line only (#3299).
// When several checks wait on one read, only the one that started it is
// named. c.mu must be held.
func (c *UsageCache) startRefreshLocked(key string, e *usageEntry, source, asker string) chan struct{} {
	if e.running != nil {
		return e.running
	}
	done := make(chan struct{})
	e.running = done
	go c.refresh(key, e, done, source, asker)
	return done
}

func (c *UsageCache) refresh(key string, e *usageEntry, done chan struct{}, source, asker string) {
	ctx, cancel := context.WithTimeout(context.Background(), usageReadTimeout)
	defer cancel()
	start := time.Now()
	info, err := e.query(ctx)
	who := ""
	if asker != "" {
		who = " asker=" + asker
	}
	spawnLog.Infof("usage read for %s took %s (source=%s%s err=%v)", key, time.Since(start).Round(time.Millisecond), source, who, err)
	if err == nil && e.record != nil {
		e.record(info, source) // a failed read stores nothing
	}
	c.mu.Lock()
	var listeners []UsageRecorder
	if err != nil {
		e.err, e.errAt = err, c.now()
	} else {
		e.info, e.infoAt, e.err = info, c.now(), nil
		for _, fn := range e.listeners {
			listeners = append(listeners, fn)
		}
	}
	e.running = nil
	c.mu.Unlock()
	for _, fn := range listeners {
		fn(info, source)
	}
	close(done)
}

// lowWindow is one allowance window under the reserve.
type lowWindow struct {
	Name     string // e.g. "5-hour", "weekly", "premium 7d"
	Left     int    // percent left
	ResetsAt time.Time
}

// lowWindows lists the windows of info with less than reserve percent left
// at now. A window the backend did not report (Claude Code: no reset time and
// no use) is skipped. So is a window whose reset time is at or before now
// (#3109): the reading predates the reset (a cached one can be up to
// usageStale old), so the window it shows is already over and says nothing
// about the new one, which starts empty.
func lowWindows(info *delegator.UsageInfo, reserve int, now time.Time) []lowWindow {
	if info == nil {
		return nil
	}
	var out []lowWindow
	check := func(name string, used int, resets time.Time) {
		if used == 0 && resets.IsZero() {
			return // not reported
		}
		if !resets.IsZero() && !resets.After(now) {
			return // reset since the reading
		}
		if left := 100 - used; left < reserve {
			out = append(out, lowWindow{Name: name, Left: max(left, 0), ResetsAt: resets})
		}
	}
	if a := info.Allowance; a != nil {
		for _, b := range a.Buckets {
			for _, w := range b.Windows {
				name := w.Label
				if b.Name != "" {
					name = b.Name + " " + w.Label
				}
				check(name, w.Percent, w.ResetsAt)
			}
		}
		return out
	}
	check("5-hour", info.FiveHour.Percent, info.FiveHour.ResetsAt)
	check("weekly", info.SevenDay.Percent, info.SevenDay.ResetsAt)
	return out
}

// errLowAllowance is the refusal of a spawn whose backend is low.
func errLowAllowance(agentID, backend string, low []lowWindow, reserve int) error {
	parts := make([]string, 0, len(low))
	for _, w := range low {
		p := fmt.Sprintf("the %s window has %d%% left", w.Name, w.Left)
		if !w.ResetsAt.IsZero() {
			p += " (resets " + w.ResetsAt.Local().Format("Mon 15:04 MST") + ")"
		}
		parts = append(parts, p)
	}
	if backend == "" {
		backend = "backend"
	}
	return fmt.Errorf("spawn not started: %s's %s allowance is running low: %s, under the %d%% reserve. To run it anyway, call spawn again with use_reserve=true (--use-reserve)",
		agentID, backend, strings.Join(parts, "; "), reserve)
}

// reservePercent is the reserve a spawn of this caller keeps.
func (s *Spawner) reservePercent() int {
	if s.deps.ReservePercent == nil {
		return defaultSpawnReservePercent
	}
	return s.deps.ReservePercent()
}

// checkAllowance checks the allowance of s's backend (the agent the spawn
// runs as) against reserve before a spawn runs on it. It returns an error when the spawn must not start, and
// otherwise a note for the result when the allowance could not be checked
// ("" when it was, or when the backend has no usage source).
func (s *Spawner) checkAllowance(ctx context.Context, reserve int, useReserve bool) (note string, err error) {
	if useReserve || s.deps.Usage == nil {
		return "", nil
	}
	r := s.deps.Usage(ctx)
	switch {
	case r.Pending:
		return "\n\n(The backend allowance was not checked: the usage read is still running. Later spawns are checked once it is in.)", nil
	case r.Err != nil:
		spawnLog.Warnf("agent=%s spawn allowance check: usage read failed: %v", s.deps.AgentID, r.Err)
		return fmt.Sprintf("\n\n(The backend allowance was not checked: the usage read failed: %v)", r.Err), nil
	}
	if low := lowWindows(r.Info, reserve, time.Now()); len(low) > 0 {
		backend := ""
		if r.Info != nil {
			backend = r.Info.Backend
		}
		return "", errLowAllowance(s.deps.AgentID, backend, low, reserve)
	}
	return "", nil
}
