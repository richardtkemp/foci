package periodic

import (
	"context"
	"fmt"
	"time"

	"foci/internal/session"
	"foci/internal/skills"

	"foci/shared/prompts"
)

// reflectionLead is how far ahead of its target moment a session's periodic
// reflection fires (#3315): ahead of the keepalive that would next warm its
// cache, so the fork reads that cache warm and its own read pushes the
// keepalive back, and ahead of the reflection.interval cap, so the tick
// cadence cannot carry it past the cap. A cap under ten minutes (tests) gets
// a tenth of itself instead (reflectionLeadFor).
const reflectionLead = time.Minute

// reflectionLeadFor is the lead for the cap maxWait: reflectionLead, or a
// tenth of a short cap, so the lead never swallows the cap.
func reflectionLeadFor(maxWait time.Duration) time.Duration {
	return min(reflectionLead, maxWait/10)
}

// reflectionRetryDelay is how long a session whose reflection branch failed
// waits before the periodic reflection tries it again.
const reflectionRetryDelay = 5 * time.Minute

// maybeReflection is the periodic reflection, scheduled per session (#3315).
// Each session with activity since its last reflection is reflected:
//
//   - at the latest, reflection.interval (the cap, default 1h) after its
//     oldest unreflected activity, so the memory files other sessions read
//     never fall more than that behind;
//   - earlier, when keepalive would warm its cache before the cap: just
//     before that keepalive, so the fork reads a warm cache and keepalive's
//     own timing then defers it (its warm window runs from the cache touch
//     the fork makes).
//   - earlier, for a cache that lives an hour or more, 5 minutes before
//     that cache expires, whether or not keepalive warms it (#3319).
//
// It fires at a turn boundary: a session whose turn is running waits for the
// turn to end. Past the cap it does not wait: a backend that forks
// (BranchForksBackend) forks the running session, and the fork sees the
// turn so far; the rest of the turn is new activity, reflected within the
// next cap. A path that cannot run beside a turn (an API agent's branch, an
// in-place reflection turn) still waits for its end.
//
// There is no idle or quiet wait, and no minimum amount of activity.
// Reflections run one at a time per agent, as they always have.
func (r *Runner) maybeReflection() {
	if !r.reflectCfg.IntervalEnabled || r.agent == nil {
		return
	}

	skip := ""
	defer func() {
		if skip != "" {
			r.log.Debugf("skip reflection: %s", skip)
		}
	}()

	maxWait, ok := r.parseDuration("reflection interval", r.reflectCfg.Interval)
	if !ok {
		return
	}

	now := time.Now()

	r.mu.Lock()
	running := r.reflectionRunning
	consolidationRunning := r.consolidationRunning
	resetRunning := r.resetRunning
	r.mu.Unlock()

	if running {
		skip = "already running"
		return
	}
	// Memory-mutating passes are mutually exclusive: reflection, consolidation
	// and reset all form/curate memory on the same session, so none may run
	// while another is in flight (consolidation and reset already defer to the
	// others; this makes reflection defer too).
	if consolidationRunning {
		skip = "consolidation running"
		return
	}
	if resetRunning {
		skip = "reset running"
		return
	}

	if r.sessionIndex == nil {
		skip = "no session index"
		return
	}
	pending, err := r.sessionIndex.SessionsAwaitingReflection(r.agentID)
	if err != nil {
		skip = fmt.Sprintf("query sessions: %v", err)
		return
	}
	if len(pending) == 0 {
		skip = "no sessions need reflection"
		return
	}

	var keys []string
	for _, p := range pending {
		why, midTurn := r.reflectionHold(p, now, maxWait)
		if why != "" {
			r.log.Debugf("reflection: %s not yet: %s", p.Key, why)
			continue
		}
		if midTurn {
			// Logged here, after every gate, so the line means the fork is
			// really dispatched (#3354).
			r.log.Infof("reflection: %s past the %s cap with a turn in flight: forking it mid-turn", p.Key, maxWait)
			r.forgetMidTurnHold(p.Key)
		}
		keys = append(keys, p.Key)
	}
	if len(keys) == 0 {
		skip = "no session due"
		return
	}

	promptText := prompts.ResolvePrompt(r.reflectCfg.IntervalPrompt, "reflection.md", prompts.Reflection(), r.promptSearchDirs...)
	if promptText == "" {
		return
	}

	r.mu.Lock()
	r.reflectionRunning = true
	r.mu.Unlock()

	r.log.Infof("firing reflection for agent %s (%d session(s))", r.agentID, len(keys))

	// Read the dirs once: before and after must scan the same set, or a live
	// extra_dirs edit mid-pass would report a whole dir as "created" (#2657).
	skillDirs := r.skillDirs.List()
	notifySkills := r.reflectCfg.NotifyOnSkillCreation && len(skillDirs) > 0 && (r.notifySkillChange != nil || r.notifySkillChangeText != nil)

	go func() {
		defer func() {
			r.mu.Lock()
			r.reflectionRunning = false
			r.mu.Unlock()
		}()
		// Snapshot before each reflection branch and diff after it, so a skill
		// create/update is attributed to the session that was reflected (the
		// branch's parent) and the notification goes there — not to keys[0].
		// The mtime diff only tells us WHICH files moved. Non-git-repo skill
		// dirs fire the plain text notification unconditionally (unchanged
		// pre-#1404 behaviour, per Dick); git-repo dirs are gated on a commit
		// landing inside [winStart, winEnd] (skills.AttributeToGit) so a
		// concurrent writer to the shared skills dir (another session's own
		// reflection, another agent process, a human edit) can't get
		// misattributed to this branch — see #1404.
		var prev skills.SkillSnapshot
		if notifySkills {
			prev = skills.Snapshot(skillDirs)
		}
		for _, key := range keys {
			last, _ := r.sessionIndex.LastReflection(key)
			winStart := time.Now()
			ran := r.agent.Branch(context.Background(), "reflection", key, prompts.WithReflectionCheckpoint(promptText, last), true)
			if ran {
				r.sessionIndex.StampReflection(key, winStart)
				r.clearReflectionAttempt(key)
			} else {
				r.noteReflectionAttempt(key, time.Now())
			}
			if notifySkills && ran {
				winEnd := time.Now()
				after := skills.Snapshot(skillDirs)
				changes := skills.Diff(prev, after)
				gitDirChanges, nonGitDirChanges := skills.SplitByGitRepo(context.Background(), changes)
				if r.notifySkillChangeText != nil {
					if msg := skills.FormatChanges(nonGitDirChanges); msg != "" {
						r.notifySkillChangeText(key, msg)
					}
				}
				if r.notifySkillChange != nil {
					for _, rep := range skills.AttributeToGit(context.Background(), gitDirChanges, winStart, winEnd) {
						r.notifySkillChange(key, rep.Name, rep.Markdown)
					}
				}
				prev = after
			}
		}
	}()
}

// reflectionHold reports why session p is not reflected on this tick, or ""
// when it is; midTurn is true when it is reflected by forking it beside a
// turn in flight. maxWait is the cap (reflection.interval).
//
// A mid-turn fork held by the rate-limit gate logs its reason at INFO once
// per stuck turn (#3354): on 4 Dec an API outage held one for 13 minutes and
// the old line claimed a fork on every 30 s tick.
func (r *Runner) reflectionHold(p session.UnreflectedSession, now time.Time, maxWait time.Duration) (why string, midTurn bool) {
	due, dueWhy := r.reflectionDueAt(p, now, maxWait)
	if now.Before(due) {
		return fmt.Sprintf("due at %s (%s)", due.Format("15:04:05"), dueWhy), false
	}
	if wait := r.reflectionRetryWait(p.Key, now); wait > 0 {
		return fmt.Sprintf("last attempt failed; retry in %s", wait.Round(time.Second)), false
	}
	if r.agent.IsTurnInFlight(p.Key) {
		overdue := !now.Before(p.Since.Add(maxWait - reflectionLeadFor(maxWait)))
		if !overdue {
			return "turn in flight (reflects at its end)", false
		}
		if !r.agent.BranchForksBackend("reflection") {
			return "turn in flight past the cap; this reflection cannot run beside a turn", false
		}
		midTurn = true
	} else {
		r.forgetMidTurnHold(p.Key)
	}
	// Shared rate-limit gate, per specific session (no can_run_background).
	if lim, reason := r.agent.RateLimited(p.Key); lim {
		if midTurn && r.noteMidTurnHold(p) {
			r.log.Infof("reflection: %s past the %s cap with a turn in flight: not forking it mid-turn: rate-limited (%s); logged once for this turn", p.Key, maxWait, reason)
		}
		return "rate-limited", false
	}
	return "", midTurn
}

// noteMidTurnHold records that session p's mid-turn fork was held, and
// reports whether this is the first hold for its stuck turn. The turn is
// identified by p.Since (its unreflected window), which changes once the
// session is reflected. Under mu.
func (r *Runner) noteMidTurnHold(p session.UnreflectedSession) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if since, ok := r.reflectionMidTurnHeld[p.Key]; ok && since.Equal(p.Since) {
		return false
	}
	if r.reflectionMidTurnHeld == nil {
		r.reflectionMidTurnHeld = map[string]time.Time{}
	}
	r.reflectionMidTurnHeld[p.Key] = p.Since
	return true
}

// forgetMidTurnHold clears sk's held mid-turn fork: its turn ended, or the
// fork was dispatched.
func (r *Runner) forgetMidTurnHold(sk string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.reflectionMidTurnHeld, sk)
}

// reflectionCacheMinTTL and reflectionCacheMargin are the cache-expiry rule
// (#3319, Dick 2026-12-01): a session whose prompt cache lives at least
// reflectionCacheMinTTL is due reflectionCacheMargin before that cache
// expires, whether or not keepalive warms it, so the fork reads it warm.
// Shorter caches (5 min) keep only the cap.
const (
	reflectionCacheMinTTL = time.Hour
	reflectionCacheMargin = 5 * time.Minute
)

// reflectionDueAt is the moment session p's reflection is due, and which
// rule set it, the earliest of: the cap (its oldest unreflected activity
// plus maxWait) and the keepalive moment, when keepalive will warm its cache
// before that, both less reflectionLead; and, for a cache of at least
// reflectionCacheMinTTL, reflectionCacheMargin before that cache expires.
func (r *Runner) reflectionDueAt(p session.UnreflectedSession, now time.Time, maxWait time.Duration) (time.Time, string) {
	lead := reflectionLeadFor(maxWait)
	due, why := p.Since.Add(maxWait-lead), "cap"
	if warm, ok := r.keepaliveNextWarm(p.Key, now); ok && warm.Add(-lead).Before(due) {
		due, why = warm.Add(-lead), "before keepalive"
	}
	if exp, ok := r.reflectionCacheExpiry(p.Key); ok && exp.Add(-reflectionCacheMargin).Before(due) {
		due, why = exp.Add(-reflectionCacheMargin), "before its cache expires"
	}
	return due, why
}

// reflectionCacheExpiry is when sk's prompt cache expires (last_cache_touch
// plus its TTL), for a cache that lives at least reflectionCacheMinTTL; false
// for a shorter or unknown TTL or no recorded touch. The touch and TTL are
// the ones keepalive and the app's warmth indicator read (lastCacheTouchAge,
// ttlFor = Agent.SessionCacheTTL, as Agent.CacheExpiry).
func (r *Runner) reflectionCacheExpiry(sk string) (time.Time, bool) {
	ttl := r.ttlFor(sk)
	if ttl < reflectionCacheMinTTL || r.sessionIndex == nil {
		return time.Time{}, false
	}
	touch, ok := r.sessionIndex.LastCacheTouch(sk)
	if !ok {
		return time.Time{}, false
	}
	return touch.Add(ttl), true
}

// noteReflectionAttempt records a failed reflection branch of sk at at, so
// the next try waits reflectionRetryDelay. In memory: a restart retries.
func (r *Runner) noteReflectionAttempt(sk string, at time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.reflectionFailedAt == nil {
		r.reflectionFailedAt = map[string]time.Time{}
	}
	r.reflectionFailedAt[sk] = at
}

// clearReflectionAttempt forgets sk's failed attempt after a reflection ran.
func (r *Runner) clearReflectionAttempt(sk string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.reflectionFailedAt, sk)
}

// reflectionRetryWait is how long sk must still wait after a failed attempt.
func (r *Runner) reflectionRetryWait(sk string, now time.Time) time.Duration {
	r.mu.Lock()
	at, ok := r.reflectionFailedAt[sk]
	r.mu.Unlock()
	if !ok {
		return 0
	}
	if age := now.Sub(at); age < reflectionRetryDelay {
		return reflectionRetryDelay - age
	}
	return 0
}

// ReflectSessionIfDue fires a single reflection branch for sessionKey iff it is
// due by the same "activity since last reflection" rule the periodic pass uses,
// then stamps it. Used for the final reflection when an app session is archived
// (#app-binding-restore) — wired into the app hub via app.SetReflectOnArchive.
// No-op if the runner has no agent/index, the session isn't due, or no reflection
// prompt resolves.
func (r *Runner) ReflectSessionIfDue(sessionKey string) {
	r.reflectSession(context.Background(), sessionKey)
}

// reflectSession is ReflectSessionIfDue under ctx (the usage hold's
// reflection before its compaction carries the hold's permit, #2491).
func (r *Runner) reflectSession(ctx context.Context, sessionKey string) {
	if r == nil || r.agent == nil || r.sessionIndex == nil {
		return
	}
	if !r.sessionIndex.SessionNeedsReflection(sessionKey) {
		return
	}
	promptText := prompts.ResolvePrompt(r.reflectCfg.IntervalPrompt, "reflection.md", prompts.Reflection(), r.promptSearchDirs...)
	if promptText == "" {
		return
	}

	var skillBefore skills.SkillSnapshot
	skillDirs := r.skillDirs.List() // once: before and after scan the same set (#2657)
	notifySkills := r.reflectCfg.NotifyOnSkillCreation && len(skillDirs) > 0 && (r.notifySkillChange != nil || r.notifySkillChangeText != nil)
	if notifySkills {
		skillBefore = skills.Snapshot(skillDirs)
	}

	last, _ := r.sessionIndex.LastReflection(sessionKey)
	winStart := time.Now()
	if r.agent.Branch(ctx, "reflection", sessionKey, prompts.WithReflectionCheckpoint(promptText, last), true) {
		r.sessionIndex.StampReflection(sessionKey, winStart)
	}

	if notifySkills {
		after := skills.Snapshot(skillDirs)
		changes := skills.Diff(skillBefore, after)
		gitDirChanges, nonGitDirChanges := skills.SplitByGitRepo(context.Background(), changes)
		if r.notifySkillChangeText != nil {
			if msg := skills.FormatChanges(nonGitDirChanges); msg != "" {
				r.notifySkillChangeText(sessionKey, msg)
			}
		}
		if r.notifySkillChange != nil {
			for _, rep := range skills.AttributeToGit(context.Background(), gitDirChanges, winStart, time.Now()) {
				r.notifySkillChange(sessionKey, rep.Name, rep.Markdown)
			}
		}
	}
}
