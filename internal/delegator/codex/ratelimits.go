package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"foci/internal/delegator"
	"foci/internal/ratelimit"
	"foci/internal/timeutil"
	"foci/internal/usagehold"
)

// ratelimits.go — the account's Codex usage allowance.
//
// codex app-server reports usage per metered bucket ("limitId"). Verified live
// against codex 0.164.0 on a ChatGPT team account (2026-10-29):
//
//   - account/rateLimits/read returns {rateLimits, rateLimitsByLimitId, …}.
//     The "codex" bucket carries the windows: primary {usedPercent,
//     windowDurationMins: 300, resetsAt} and secondary {…, 10080, …}.
//   - account/rateLimits/updated arrives with no threadId, one bucket per
//     notification. A "premium" bucket arrives with primary and secondary null
//     and only credits + rateLimitReachedType ("workspace_member_credits_depleted"
//     when the workspace is out of credits).
//   - credits.hasCredits is false on that account even while included usage
//     works, so it is NOT an out-of-credits signal; rateLimitReachedType is.
//
// The state is per foci agent, shared by every app-server process and facade
// of that agent: limits are account-wide, so a warning must fire once, not
// once per session.
//
// It feeds the status block (statusLine), the chat warnings, the rate-limit
// gate (gateSignal) and /mana and /usage (QueryUsage).

// rlExhausted is the used-% at which a window is used up. Its notice is sent
// whatever the configured levels (#3145: a reached limit is not a level).
const rlExhausted = 100

// rlLevels are the used-% thresholds that produce one chat warning each per
// window: the configured usage warning levels ([notify]
// usage_warning_levels, #3145; nil = delegator.DefaultUsageWarningLevels)
// plus rlExhausted.
func rlLevels(levels []int) []int {
	if levels == nil {
		levels = delegator.DefaultUsageWarningLevels
	}
	return append(append([]int(nil), levels...), rlExhausted)
}

type rateLimitState struct {
	mu    sync.Mutex
	snaps map[string]rateLimitSnapshot // by limitId
	// marks is the last level seen per warning key. The FIRST observation of a
	// key only seeds its mark and never warns: a foci restart (or a fresh
	// app-server) must not re-announce a level the user was already told
	// about. Warnings come from transitions seen while running.
	marks map[string]rlMark
	// gateUntil is when the agent's rate-limit gate, last closed from here,
	// reopens (see gateSignal). Zero = never closed by this process.
	gateUntil time.Time
	// updatedAt is when codex last reported any bucket (zero = never, in this
	// foci process). /usage shows it when it cannot read fresh numbers.
	updatedAt time.Time
}

// rlNewWindowSlack is how far resetsAt must move before it is a new window.
const rlNewWindowSlack = 300 // seconds

func absDiff(a, b int64) int64 {
	if a > b {
		return a - b
	}
	return b - a
}

type rlMark struct {
	resetsAt int64  // window identity: a new value is a new window
	level    int    // highest rlLevels entry reached (0 = none)
	reached  string // rateLimitReachedType last seen ("" = none)
}

var (
	agentRateLimitsMu sync.Mutex
	agentRateLimits   = map[string]*rateLimitState{}
)

// rateLimitsFor returns the agent's shared rate-limit state.
func rateLimitsFor(agentID string) *rateLimitState {
	agentRateLimitsMu.Lock()
	defer agentRateLimitsMu.Unlock()
	s, ok := agentRateLimits[agentID]
	if !ok {
		s = &rateLimitState{snaps: map[string]rateLimitSnapshot{}, marks: map[string]rlMark{}}
		agentRateLimits[agentID] = s
	}
	return s
}

// apply merges one bucket's snapshot and returns the chat notices it
// triggers at levels (the usage warning levels, see rlLevels). A null window
// or credits field leaves the stored one unchanged.
func (s *rateLimitState) apply(snap rateLimitSnapshot, levels []int, now time.Time) []string {
	id := snap.LimitID
	if id == "" {
		id = "codex"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cur := s.snaps[id]
	cur.LimitID = id
	if snap.LimitName != nil {
		cur.LimitName = snap.LimitName
	}
	if snap.Primary != nil {
		cur.Primary = snap.Primary
	}
	if snap.Secondary != nil {
		cur.Secondary = snap.Secondary
	}
	if snap.Credits != nil {
		cur.Credits = snap.Credits
	}
	if snap.PlanType != nil {
		cur.PlanType = snap.PlanType
	}
	cur.RateLimitReachedType = snap.RateLimitReachedType
	s.snaps[id] = cur
	s.updatedAt = now

	var notices []string
	for _, w := range []struct {
		slot string
		win  *rateLimitWindow
	}{{"primary", snap.Primary}, {"secondary", snap.Secondary}} {
		if w.win == nil {
			continue
		}
		if n := s.windowNoticeLocked(id+"|"+w.slot, id, *w.win, levels, now); n != "" {
			notices = append(notices, n)
		}
	}
	if n := s.reachedNoticeLocked(id, cur, now); n != "" {
		notices = append(notices, n)
	}
	return notices
}

func (s *rateLimitState) windowNoticeLocked(key, limitID string, w rateLimitWindow, levels []int, now time.Time) string {
	level := delegator.UsageLevelReached(rlLevels(levels), w.usedPercent())
	resetsAt := int64(0)
	if w.ResetsAt != nil {
		resetsAt = *w.ResetsAt
	}
	prev, seen := s.marks[key]
	// codex's resetsAt for the same window wobbles by a second between
	// reports (seen live: 1793786822 vs 1793786823), so only a real move
	// counts as a new window. A new window starts from no level.
	base := prev.level
	if seen && absDiff(resetsAt, prev.resetsAt) > rlNewWindowSlack {
		base = 0
	}
	// #3242: a warning whose use is not ahead of the time gone in its window
	// is not sent and its level is not marked told, so a later update that
	// is ahead still announces it. A window used up (rlExhausted) is always
	// announced. The first update of a window is a baseline, as before.
	ahead := level >= rlExhausted || delegator.UsageAheadOfWindow(w.UsedPercent, w.resetTime(), w.length(), now)
	store := level
	if seen && level > base && !ahead {
		store = base
	}
	if base > store {
		store = base // same window: usage never goes down, keep the high-water mark
	}
	s.marks[key] = rlMark{resetsAt: resetsAt, level: store}
	if !seen || level <= base || !ahead {
		return ""
	}
	icon := "⚠️"
	what := fmt.Sprintf("at %d%%", w.usedPercent())
	if level >= rlExhausted {
		icon = "🛑"
		what = "used up (100%)"
	}
	msg := fmt.Sprintf("%s Codex %s usage %s.", icon, windowLabel(limitID, w), what)
	if r := resetPhrase(w.ResetsAt, now); r != "" {
		msg += " Resets " + r + "."
	}
	return msg
}

func (s *rateLimitState) reachedNoticeLocked(limitID string, cur rateLimitSnapshot, now time.Time) string {
	key := limitID + "|reached"
	reached := ""
	if cur.RateLimitReachedType != nil {
		reached = *cur.RateLimitReachedType
	}
	prev, seen := s.marks[key]
	s.marks[key] = rlMark{reached: reached}
	if !seen || reached == "" || reached == prev.reached {
		return ""
	}
	msg := "🛑 Codex limit reached: " + reachedLabel(reached) + ". Turns will fail until it is lifted."
	if r := s.earliestFullResetLocked(now); r != "" {
		msg += " Included usage resets " + r + "."
	}
	return msg
}

// earliestFullResetLocked is the reset of the soonest window that is at
// 100%, which is when included usage comes back.
func (s *rateLimitState) earliestFullResetLocked(now time.Time) string {
	var best *int64
	for _, sn := range s.snaps {
		for _, w := range []*rateLimitWindow{sn.Primary, sn.Secondary} {
			if w == nil || w.ResetsAt == nil || w.usedPercent() < 100 {
				continue
			}
			if best == nil || *w.ResetsAt < *best {
				best = w.ResetsAt
			}
		}
	}
	return resetPhrase(best, now)
}

// gateSignal returns the signal that should close the agent's rate-limit gate
// (pausing periodic/background work), or nil when none should.
//
// Only rateLimitReachedType blocks a turn. A window at 100% does not by
// itself: a workspace with credits keeps running on them past its included
// usage, so pausing on usedPercent alone would stop work that would succeed.
// When the limit is reached, the gate reopens at the soonest reset of a
// window at 100% (included usage comes back then). A limit with no such
// window (credits depleted with windows to spare, a bare rate limit) has no
// known reset; the signal then carries none and the shared policy
// (ratelimit.Resolve) gives a usage limit its one-hour fallback — the same
// treatment as a hint-less CC or OpenCode usage limit.
//
// Once closed, the gate is not re-closed until it has reopened: codex
// repeats the same state on every update, and each close broadcasts a
// "rate limited" notice. After it reopens, the next background turn is the
// probe: if the limit still holds, that turn fails at once (no spend), codex
// reports the limit again, and the gate closes for another period. So an
// out-of-credits block costs one failed probe per hour, not one per tick.
// A live update that leaves no bucket reached (credits added) reopens the
// gate at once (limitCleared, ReleaseRateLimit, #3239).
func (s *rateLimitState) gateSignal(now time.Time) *ratelimit.Signal {
	s.mu.Lock()
	defer s.mu.Unlock()
	if now.Before(s.gateUntil) {
		return nil
	}
	var reached []string
	var best *int64
	for _, sn := range s.snaps {
		if sn.RateLimitReachedType != nil && *sn.RateLimitReachedType != "" {
			reached = append(reached, *sn.RateLimitReachedType)
		}
		for _, w := range []*rateLimitWindow{sn.Primary, sn.Secondary} {
			if w == nil || w.ResetsAt == nil || w.usedPercent() < 100 || *w.ResetsAt <= now.Unix() {
				continue
			}
			if best == nil || *w.ResetsAt < *best {
				best = w.ResetsAt
			}
		}
	}
	if len(reached) == 0 {
		return nil
	}
	sort.Strings(reached)
	sig := ratelimit.Signal{Kind: ratelimit.KindUsage, Detail: "codex: " + strings.Join(dedupe(reached), ", ")}
	if best != nil {
		sig.ResetAt = time.Unix(*best, 0)
	}
	s.gateUntil = ratelimit.Resolve(now, sig, 0).Until
	return &sig
}

// limitCleared reports whether no bucket reports a reached limit, so turns
// work again (#3239). It then forgets the gate's deadline, so a limit reached
// again closes the gate at once instead of waiting out the old period.
func (s *rateLimitState) limitCleared() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, sn := range s.snaps {
		if sn.RateLimitReachedType != nil && *sn.RateLimitReachedType != "" {
			return false
		}
	}
	s.gateUntil = time.Time{}
	return true
}

// forgetGate forgets the deadline of the gate the last reached limit closed,
// when the host force-lifts that gate (#3379): a limit that still holds then
// closes it again at the next update instead of waiting out the old deadline.
func (s *rateLimitState) forgetGate() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gateUntil = time.Time{}
}

// LimitReset implements delegator.LimitResetAcceptor: the host force-lifted
// the agent's rate-limit gate (/limit_reset, or /usage finding usage
// available).
func (b *Backend) LimitReset() { b.rateLimits().forgetGate() }

// statusLine renders the current allowance for the status block, e.g.
// "usage: 5h 100% (resets 02:09), 7d 34% (resets Wed 4 Nov 10:07) | limit
// reached: workspace member credits depleted". Empty when nothing is known.
func (s *rateLimitState) statusLine(now time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var windows, credits, reached []string
	for _, id := range s.sortedIDsLocked() {
		sn := s.snaps[id]
		for _, w := range []*rateLimitWindow{sn.Primary, sn.Secondary} {
			if w == nil {
				continue
			}
			part := fmt.Sprintf("%s %d%%", windowLabel(id, *w), w.usedPercent())
			if w.ResetsAt != nil {
				part += " (resets " + formatReset(*w.ResetsAt, now) + ")"
			}
			windows = append(windows, part)
		}
		if c := sn.Credits; c != nil {
			switch {
			case c.Unlimited:
				credits = append(credits, "unlimited")
			case c.Balance != nil && *c.Balance != "":
				credits = append(credits, *c.Balance)
			}
		}
		if sn.RateLimitReachedType != nil && *sn.RateLimitReachedType != "" {
			reached = append(reached, reachedLabel(*sn.RateLimitReachedType))
		}
	}
	var parts []string
	if len(windows) > 0 {
		parts = append(parts, "usage: "+strings.Join(windows, ", "))
	}
	if len(credits) > 0 {
		parts = append(parts, "credits: "+strings.Join(dedupe(credits), ", "))
	}
	if len(reached) > 0 {
		parts = append(parts, "limit reached: "+strings.Join(dedupe(reached), ", "))
	}
	return strings.Join(parts, " | ")
}

// sortedIDsLocked lists the known buckets: "codex" (the main bucket) first,
// then alphabetical.
func (s *rateLimitState) sortedIDsLocked() []string {
	ids := make([]string, 0, len(s.snaps))
	for id := range s.snaps {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool {
		if (ids[i] == "codex") != (ids[j] == "codex") {
			return ids[i] == "codex"
		}
		return ids[i] < ids[j]
	})
	return ids
}

// allowance renders the state for /usage (delegator.Allowance). It shows only
// what codex reported: a bucket's windows, its credits when codex gave a
// balance or "unlimited" (hasCredits alone is not an out-of-credits signal,
// see the file comment), and its limit-reached state.
func (s *rateLimitState) allowance() *delegator.Allowance {
	s.mu.Lock()
	defer s.mu.Unlock()
	a := &delegator.Allowance{AsOf: s.updatedAt}
	for _, id := range s.sortedIDsLocked() {
		sn := s.snaps[id]
		if a.PlanType == "" && sn.PlanType != nil {
			a.PlanType = *sn.PlanType
		}
		bk := delegator.AllowanceBucket{}
		if id != "codex" {
			bk.Name = id // the main bucket's lines carry no prefix, as in statusLine
		}
		for _, w := range []*rateLimitWindow{sn.Primary, sn.Secondary} {
			if w == nil {
				continue
			}
			aw := delegator.AllowanceWindow{Label: windowLabel("", *w), Percent: w.usedPercent()}
			if w.ResetsAt != nil && *w.ResetsAt != 0 {
				aw.ResetsAt = time.Unix(*w.ResetsAt, 0)
			}
			bk.Windows = append(bk.Windows, aw)
		}
		if c := sn.Credits; c != nil {
			switch {
			case c.Unlimited:
				bk.Credits = "unlimited"
			case c.Balance != nil && *c.Balance != "":
				bk.Credits = *c.Balance
			}
		}
		if sn.RateLimitReachedType != nil && *sn.RateLimitReachedType != "" {
			bk.LimitReached = reachedLabel(*sn.RateLimitReachedType)
		}
		a.Buckets = append(a.Buckets, bk)
	}
	return a
}

func dedupe(in []string) []string {
	seen := map[string]bool{}
	out := in[:0]
	for _, v := range in {
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out
}

// windowLabel names a window by its length ("5h", "7d"), prefixed with the
// bucket when it is not the main "codex" one.
func windowLabel(limitID string, w rateLimitWindow) string {
	label := "window"
	if w.WindowDurationMins != nil && *w.WindowDurationMins > 0 {
		m := *w.WindowDurationMins
		switch {
		case m%1440 == 0:
			label = fmt.Sprintf("%dd", m/1440)
		case m%60 == 0:
			label = fmt.Sprintf("%dh", m/60)
		default:
			label = fmt.Sprintf("%dm", m)
		}
	}
	if limitID != "" && limitID != "codex" {
		label = limitID + " " + label
	}
	return label
}

// reachedLabel turns codex's rateLimitReachedType into words.
func reachedLabel(t string) string {
	switch t {
	case "rate_limit_reached":
		return "rate limit reached"
	case "workspace_owner_credits_depleted", "workspace_member_credits_depleted":
		return "workspace out of credits"
	case "workspace_owner_usage_limit_reached", "workspace_member_usage_limit_reached":
		return "workspace usage limit reached"
	default:
		return strings.ReplaceAll(t, "_", " ")
	}
}

// formatReset renders a reset instant in foci's timezone: "02:09" when it
// is today, "Wed 4 Nov 10:07" otherwise.
func formatReset(unix int64, now time.Time) string {
	loc := timeutil.Location()
	t := time.Unix(unix, 0).In(loc)
	n := now.In(loc)
	if t.Year() == n.Year() && t.YearDay() == n.YearDay() {
		return t.Format("15:04")
	}
	return t.Format("Mon 2 Jan 15:04")
}

// resetPhrase is "at 02:09 (in 1h 40m)", or "" when unknown.
func resetPhrase(unix *int64, now time.Time) string {
	if unix == nil || *unix == 0 {
		return ""
	}
	return "at " + formatReset(*unix, now) + " (" + untilPhrase(now, time.Unix(*unix, 0)) + ")"
}

func untilPhrase(now, reset time.Time) string {
	d := reset.Sub(now)
	if d <= 0 {
		return "now"
	}
	days := int(d.Hours()) / 24
	hrs := int(d.Hours()) % 24
	mins := int(d.Minutes()) % 60
	switch {
	case days > 0:
		return fmt.Sprintf("in %dd %dh", days, hrs)
	case hrs > 0:
		return fmt.Sprintf("in %dh %dm", hrs, mins)
	default:
		return fmt.Sprintf("in %dm", mins)
	}
}

// --- backend wiring ---

// usageWarningLevels is the live [notify] usage_warning_levels (#3145), nil
// when the gateway wired none (rlLevels then uses the default).
func (b *Backend) usageWarningLevels() []int {
	b.mu.Lock()
	fn := b.usageLevels
	b.mu.Unlock()
	if fn == nil {
		return nil
	}
	return fn()
}

// rateLimits is this backend's agent-wide rate-limit state.
func (b *Backend) rateLimits() *rateLimitState {
	return rateLimitsFor(b.startOpts.AgentID)
}

// onRateLimitsUpdated handles account/rateLimits/updated. It has no threadId,
// so it reaches the process owner; the notice goes to the owner's session
// (the gateway's rate-limit notice hook falls back to the configured
// [notify] target).
func (b *Backend) onRateLimitsUpdated(params json.RawMessage) {
	var p struct {
		RateLimits rateLimitSnapshot `json:"rateLimits"`
	}
	if err := json.Unmarshal(params, &p); err != nil {
		b.logWarnf("dropping malformed account/rateLimits/updated: %v", err)
		return
	}
	b.logDebugf("account/rateLimits/updated: %s", string(params))
	now := timeutil.Now()
	st := b.rateLimits()
	notices := st.apply(p.RateLimits, b.usageWarningLevels(), now)
	b.reportUsageWindows(p.RateLimits)
	// Stored before the notice is raised: the gateway puts the stored
	// windows in a table under it (#3154).
	b.reportUsage(delegator.UsageSourceCodexUpdate, snapshotReportWindows(p.RateLimits), params)
	b.deliverRateLimitNotices(notices)
	// The startup read (seedRateLimits) never closes the gate: the gate's
	// deadline survives a foci restart on its own, and re-closing it would
	// re-broadcast the "rate limited" notice on every restart. A live update
	// is what a failed turn produces, so it is the signal to pause.
	if sig := st.gateSignal(now); sig != nil {
		b.mu.Lock()
		fn := b.onRateLimited
		b.mu.Unlock()
		b.logInfof("rate limit reached (%s); pausing background work", sig.Detail)
		if fn != nil {
			fn(*sig)
		}
	} else if st.limitCleared() {
		// No bucket reports a reached limit (credits added, #3239): reopen
		// a gate the limit closed now, not at its deadline. The agent's
		// release does nothing to an open gate, and it also opens a gate
		// whose deadline a previous foci process stored. Live updates only,
		// as for closing: a read (startup seed, /usage) never moves the
		// gate by itself. /usage lifts it only through the host's forced
		// lift, when its read shows usage available (#3379).
		b.mu.Lock()
		fn := b.onRateLimitReleased
		b.mu.Unlock()
		if fn != nil {
			fn()
		}
	}
}

// reportUsageWindows feeds one live bucket update to the account-wide usage
// hold (#2491): each window's use and reset, and the bucket's reached signal
// as a window of its own (cleared when an update carries none).
func (b *Backend) reportUsageWindows(snap rateLimitSnapshot) {
	b.mu.Lock()
	fn := b.onUsageWindow
	b.mu.Unlock()
	if fn == nil {
		return
	}
	id := snap.LimitID
	if id == "" {
		id = "codex"
	}
	var soonest time.Time
	for name, w := range map[string]*rateLimitWindow{"primary": snap.Primary, "secondary": snap.Secondary} {
		if w == nil {
			continue
		}
		ev := usagehold.Event{Window: "codex " + id + " " + name, Util: w.UsedPercent / 100, HasUtil: true}
		if w.ResetsAt != nil {
			ev.ResetAt = time.Unix(*w.ResetsAt, 0)
			if w.UsedPercent >= 100 && (soonest.IsZero() || ev.ResetAt.Before(soonest)) {
				soonest = ev.ResetAt
			}
		}
		fn(ev)
	}
	reached := usagehold.Event{Window: "codex " + id + " reached", HasUtil: true}
	if snap.RateLimitReachedType != nil && *snap.RateLimitReachedType != "" {
		reached = usagehold.Event{Window: reached.Window, Reached: true, ResetAt: soonest}
	}
	fn(reached)
}

// seedRateLimits reads the current allowance once at startup so the status
// block shows it before the first turn. Seeding never warns (see marks).
// Best-effort: a failure is logged, not fatal.
func (b *Backend) seedRateLimits() {
	if _, err := b.readRateLimits(delegator.UsageSourceCodexRead); err != nil {
		b.logDebugf("%v", err)
	}
}

// readRateLimits asks the app-server for the current allowance
// (account/rateLimits/read) and merges it into the agent's state. Like a
// startup seed it never closes the rate-limit gate (only a live update does,
// see onRateLimitsUpdated); notices fire only for a real change since the
// buckets were last seen.
//
// source, when not "", hands the read to the usage store as a report of that
// source (#3103). /usage passes "": the gateway stores its result itself.
// It returns the response as received.
func (b *Backend) readRateLimits(source string) (json.RawMessage, error) {
	raw, err := b.sendAndWait("account/rateLimits/read", nil)
	if err != nil {
		return nil, fmt.Errorf("account/rateLimits/read failed: %w", err)
	}
	var r struct {
		RateLimits          *rateLimitSnapshot           `json:"rateLimits"`
		RateLimitsByLimitID map[string]rateLimitSnapshot `json:"rateLimitsByLimitId"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		b.logWarnf("malformed account/rateLimits/read response: %v", err)
		return nil, fmt.Errorf("malformed account/rateLimits/read response: %w", err)
	}
	st := b.rateLimits()
	now := timeutil.Now()
	levels := b.usageWarningLevels()
	var notices []string
	var windows []delegator.UsageReportWindow
	if len(r.RateLimitsByLimitID) > 0 {
		for id, sn := range r.RateLimitsByLimitID {
			if sn.LimitID == "" {
				sn.LimitID = id
			}
			notices = append(notices, st.apply(sn, levels, now)...)
			windows = append(windows, snapshotReportWindows(sn)...)
		}
	} else if r.RateLimits != nil {
		notices = st.apply(*r.RateLimits, levels, now)
		windows = snapshotReportWindows(*r.RateLimits)
	}
	if source != "" {
		b.reportUsage(source, windows, raw)
	}
	// Only a second process of an agent that already saw these buckets can
	// get notices here, and only for a real change since then. Delivered
	// after the read is stored, for the gateway's table (#3154).
	b.deliverRateLimitNotices(notices)
	return raw, nil
}

// SetUsageSink implements delegator.UsageReporter (#3103): every
// account/rateLimits/updated and the start-up account/rateLimits/read go to
// sink.
func (b *Backend) SetUsageSink(sink delegator.UsageSink) {
	b.mu.Lock()
	b.usageSink = sink
	b.mu.Unlock()
}

// reportUsage hands one report to the usage store, when one is set.
func (b *Backend) reportUsage(source string, windows []delegator.UsageReportWindow, payload json.RawMessage) {
	b.mu.Lock()
	sink := b.usageSink
	b.mu.Unlock()
	if sink == nil {
		return
	}
	sink(delegator.UsageReport{
		Source:  source,
		Windows: windows,
		Payload: append(json.RawMessage(nil), payload...),
	})
}

// snapshotReportWindows lists one bucket's windows as a usage report keeps
// them: "<bucket>/<length>" with codex's used percent and reset, and the
// bucket's limit-reached state on each. A bucket with no window but a
// reached limit gets one "<bucket>/limit" entry. The names match
// UsageInfo.ReportWindows for a /usage read.
func snapshotReportWindows(snap rateLimitSnapshot) []delegator.UsageReportWindow {
	id := snap.LimitID
	if id == "" {
		id = "codex"
	}
	reached := ""
	if snap.RateLimitReachedType != nil {
		reached = *snap.RateLimitReachedType
	}
	var out []delegator.UsageReportWindow
	for _, w := range []*rateLimitWindow{snap.Primary, snap.Secondary} {
		if w == nil {
			continue
		}
		used := w.UsedPercent
		rw := delegator.UsageReportWindow{
			Window: id + "/" + windowLabel("", *w), Used: &used, UsedUnit: delegator.UsageUnitPercent,
			Status: reached, LimitReached: reached != "",
		}
		if w.WindowDurationMins != nil && *w.WindowDurationMins > 0 {
			rw.Length = time.Duration(*w.WindowDurationMins) * time.Minute
		}
		if w.ResetsAt != nil && *w.ResetsAt != 0 {
			rw.ResetsAt = time.Unix(*w.ResetsAt, 0)
		}
		out = append(out, rw)
	}
	if len(out) == 0 && reached != "" {
		out = append(out, delegator.UsageReportWindow{Window: id + "/limit", Status: reached, LimitReached: true})
	}
	return out
}

// deliverRateLimitNotices hands one update's notices to the gateway as ONE
// message (#3154): the gateway adds a table of the account's windows to each
// message, and one update can raise several notices (both windows, the
// limit reached).
func (b *Backend) deliverRateLimitNotices(notices []string) {
	if len(notices) == 0 {
		return
	}
	b.mu.Lock()
	fn := b.onRateLimitNotice
	b.mu.Unlock()
	for _, n := range notices {
		b.logInfof("rate-limit notice: %s", n)
	}
	if fn != nil && !b.startOpts.BatchOnly {
		fn(b.startOpts.SessionKey, strings.Join(notices, "\n"))
	}
}

// --- /usage ---

// usageDisplayName heads the /usage reply.
const usageDisplayName = "Codex"

// QueryUsage is the codex Spec's UsageQuery (/mana, /usage): the allowance of
// agentID's codex account.
//
// When the agent has a running app-server it reads fresh numbers first
// (account/rateLimits/read: one JSON-RPC on a connection that already exists,
// no model call). With no running app-server it does NOT start one —
// launching codex for a status check costs a process start and login refresh
// — and reports the numbers codex last pushed instead (it pushes
// account/rateLimits/updated after each turn), with the time they arrived.
func QueryUsage(_ context.Context, agentID string) (*delegator.UsageInfo, error) {
	st := rateLimitsFor(agentID)
	fresh := false
	note := ""
	var raw json.RawMessage
	if owner := pooledOwner(agentID); owner == nil {
		note = "no codex process is running for this agent"
	} else if r, err := owner.readRateLimits(""); err != nil {
		owner.logInfof("/usage: %v", err)
		note = "the read failed: " + err.Error()
	} else {
		fresh, raw = true, r
	}
	a := st.allowance()
	a.Fresh = fresh
	if !fresh {
		a.Note = note
	}
	return &delegator.UsageInfo{Backend: usageDisplayName, Allowance: a, Raw: raw}, nil
}
