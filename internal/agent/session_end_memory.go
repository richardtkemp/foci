package agent

import (
	"context"
	"time"

	"foci/internal/skills"
	"foci/shared/prompts"
)

// PrepareSessionEndMemory decides whether the reflection pass should run for
// an expiring session and creates the reflection branch. Returns the branch
// key and true when reflection should proceed via RunSessionEndMemory.
//
// Synchronous, and MUST run before the parent session is reset/archived: the
// branch's branch_point is taken against the live history (an archived parent
// is later recovered through the branch loader's archive fallback, P2-5).
//
// For delegated agents the live backend (if any) is remapped to the branch
// key, so reflection drives the existing CC session — which holds the
// conversation context in-process — while the parent key is left clean for a
// fresh backend on next contact.
//
// If skipMetaCheck is true, the NoResetHook check is skipped (used for
// background work branches which set NoResetHook but should still get
// reflection).
func (a *Agent) PrepareSessionEndMemory(sessionKey, orientTemplate string, skipMetaCheck bool) (string, bool) {
	if !a.reflection().SessionEndEnabled {
		return "", false
	}

	// No need to reflect twice: skip if a reflection has already run on this
	// session and nothing substantive has happened since (last_activity_at <=
	// last_reflection). last_activity_at excludes memory-formation turns (see
	// isMemoryTrigger), so a prior reflection's own turn doesn't count as
	// activity here. Unknown / never-reflected sessions return false → reflect.
	if a.SessionIndex != nil && a.SessionIndex.ReflectionRedundant(sessionKey) {
		a.taggedLog("session-end-memory").Debugf("skipping for %s: no activity since last reflection", sessionKey)
		return "", false
	}

	if canFire, reason := a.CanFireBackgroundOperation(context.Background(), sessionKey); !canFire {
		a.taggedLog("session-end-memory").Debugf("skipping for %s: %s", sessionKey, reason)
		return "", false
	}

	if !skipMetaCheck {
		meta, err := a.Sessions.GetBranchMeta(sessionKey)
		if err != nil {
			a.taggedLog("session-end-memory").Warnf("check branch meta for %s: %v", sessionKey, err)
		}
		if meta != nil && meta.NoResetHook {
			a.taggedLog("session-end-memory").Debugf("skipping for %s (no_reset_hook set)", sessionKey)
			return "", false
		}
	}

	// Session-end always forks a branch (BranchStrategyFor returns BranchFork for
	// session-end-memory on every agent) — even for delegated agents, whose
	// backend can't fork a conversation. See the session-end case in
	// BranchStrategyFor for the full rationale: the branch key is a bookkeeping
	// handle we remap the live backend onto so it finishes memory in the
	// background while a fresh session takes over the original key.
	branchKey, ok := a.createMemoryBranch(sessionKey, "session-end-memory", orientTemplate)
	if !ok {
		return "", false
	}

	// Hand the live delegated backend (and its resume ID) to the branch so
	// reflection reaches the CC session that holds the context. (No-op for API
	// agents, which have no live backend.)
	if a.DelegatedManager != nil {
		if !a.DelegatedManager.RemapSession(sessionKey, branchKey) {
			return "", false
		}
	}

	return branchKey, true
}

// RunSessionEndMemory runs the reflection turn on a prepared branch.
// Blocks until the turn completes (HandleMessage is synchronous for all
// transports). For delegated agents the branch's backend is destroyed
// afterwards — reflection is the branch's last act.
//
// parentKey is the session this branch was forked from (the key
// PrepareSessionEndMemory was called with) — needed to stamp last_reflection
// on IT, not the branch, on success (see #1465 below).
func (a *Agent) RunSessionEndMemory(ctx context.Context, parentKey, branchKey string) {
	refl := a.reflection()
	prompt := prompts.ResolvePrompt(refl.SessionEndPrompt, "reflection.md", prompts.Reflection(), a.PromptSearchDirs...)
	if prompt == "" {
		return
	}
	if a.SessionIndex != nil && parentKey != "" {
		last, _ := a.SessionIndex.LastReflection(parentKey)
		prompt = prompts.WithReflectionCheckpoint(prompt, last)
	}

	a.taggedLog("session-end-memory").Infof("firing on %s", branchKey)

	var skillBefore skills.SkillSnapshot
	var winStart time.Time
	skillDirs := a.SkillDirs.List() // once: before and after scan the same set (#2657)
	notifySkills := refl.NotifyOnSkillCreation && len(skillDirs) > 0 && (a.SkillChangeNotify != nil || a.SkillChangeNotifyText != nil)
	if notifySkills {
		skillBefore = skills.Snapshot(skillDirs)
		winStart = time.Now()
	}

	dispatchedAt := time.Now()
	hookCtx, cancel := context.WithTimeout(ctx, 120*time.Second)
	defer cancel()
	hookCtx = WithTrigger(hookCtx, "session_end_memory")
	if err := a.HandleMessage(hookCtx, branchKey, []string{prompt}, nil); err != nil {
		a.taggedLog("session-end-memory").Warnf("failed for %s: %v", branchKey, err)
	} else if a.SessionIndex != nil && parentKey != "" {
		// #1465: this used to be missing — only the unrelated periodic
		// interval-reflection pass (internal/periodic/reflection.go) ever
		// called StampReflection, so ReflectionRedundant (the "reflect-twice
		// guard" PrepareSessionEndMemory checks on every /reset, scheduled
		// reset, and TTL reclaim) could never see that a session-end pass had
		// just covered parentKey. Symptom: "Memories from the previous
		// session are being saved in the background" fired again on the very
		// next reset even with zero activity since the prior reflection
		// completed. Stamp with the pre-turn timestamp (not post-turn) so any
		// activity that arrives while this turn is running is still counted
		// as "since the last reflection" on the next check.
		a.SessionIndex.StampReflection(parentKey, dispatchedAt)
	}

	if notifySkills {
		a.detectAndNotifySkillChanges(ctx, branchKey, skillDirs, skillBefore, winStart, time.Now())
	}

	if a.DelegatedManager != nil {
		a.DelegatedManager.ResetSession(branchKey)
	}
	// The branch is done — drop its metadata rows (no_compact, remapped
	// cc_resume_id, …) so nothing leaks per reset.
	if a.SessionIndex != nil {
		if err := a.SessionIndex.DeleteAllSessionMetadata(branchKey); err != nil {
			a.taggedLog("session-end-memory").Warnf("cleanup metadata for %s: %v", branchKey, err)
		}
	}
}

// FireSessionEndMemory runs the reflection pass on the expiring session:
// PrepareSessionEndMemory + RunSessionEndMemory. Blocks until the turn
// completes. Callers that reset/archive the parent themselves should call the
// two phases separately, with the reset between them.
func (a *Agent) FireSessionEndMemory(ctx context.Context, sessionKey, orientTemplate string, skipMetaCheck bool) {
	branchKey, ok := a.PrepareSessionEndMemory(sessionKey, orientTemplate, skipMetaCheck)
	if !ok {
		return
	}
	a.RunSessionEndMemory(ctx, sessionKey, branchKey)
}

// detachedTurnWait bounds how long EndDetachedSession waits for a cancelled
// turn to unwind before it gives up on the reflection.
const detachedTurnWait = 30 * time.Second

// EndDetachedSession ends a session whose chat has already been released (/done
// on a facet bot): the reflection pass, then the backend closes. It returns at
// once and does the work in the background, because the reflection can take
// minutes and the caller is the bot's command worker. After /done nothing else
// can end this key: it is no longer TTL-reclaimable (#2763).
func (a *Agent) EndDetachedSession(sessionKey string) {
	ctx := a.inboxCtx
	if ctx == nil {
		ctx = context.Background()
	}
	go a.endDetachedSession(ctx, sessionKey, detachedTurnWait)
}

// endDetachedSession is the blocking body of EndDetachedSession. The caller's
// /stop only cancels the turn, and RemapSession must not move a backend out from
// under a turn that is still unwinding (ResetSession refuses that case). So it
// waits for the turn to end first. A turn that outlasts turnWait loses the
// reflection, and only the backend closes.
func (a *Agent) endDetachedSession(ctx context.Context, sessionKey string, turnWait time.Duration) {
	if a.waitTurnEnd(ctx, sessionKey, turnWait) {
		orientTemplate := ""
		if a.ResetOrientTemplateFn != nil {
			orientTemplate = a.ResetOrientTemplateFn()
		}
		a.FireSessionEndMemory(ctx, sessionKey, orientTemplate, false)
	} else {
		a.taggedLog("session-end-memory").Warnf("skipping for %s: its cancelled turn did not end within %s", sessionKey, turnWait)
	}
	// When a reflection ran, it took the backend with it and this is a no-op.
	if a.DelegatedManager != nil {
		a.DelegatedManager.ResetSession(sessionKey)
	}
}

// waitTurnEnd blocks until no turn is in flight on sessionKey, and reports
// whether that happened within limit and before ctx ended.
func (a *Agent) waitTurnEnd(ctx context.Context, sessionKey string, limit time.Duration) bool {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	for {
		wait := a.InFlightWaitCh(sessionKey) // fetched before the check, so a change between them still wakes us
		if !a.IsTurnInFlight(sessionKey) {
			return true
		}
		select {
		case <-wait:
		case <-timer.C:
			return false
		case <-ctx.Done():
			return false
		}
	}
}

// detectAndNotifySkillChanges diffs the current state of dirs (the same set
// before was taken over) against before,
// then splits the changes on whether their skill dir is a git repo
// (skills.SplitByGitRepo — #1404, per Dick: a non-git-repo skill dir must
// keep its EXACT pre-#1404 behaviour):
//   - non-git-repo changes fire SkillChangeNotifyText with the plain
//     mtime-diff message (skills.FormatChanges), unconditionally — same as
//     before this fix ever existed.
//   - git-repo changes are gated on a real git commit landing inside
//     [winStart, winEnd] that touches the changed files
//     (skills.AttributeToGit) — the causal check that replaces the old "any
//     mtime moved in the window" attribution for the case that actually can
//     have concurrent writers colliding via a shared directory. Only
//     git-attributed changes fire SkillChangeNotify; anything else (no
//     commit in the window) produces nothing.
//
// Shared by all reflection paths (interval, session-end, compaction).
//
// sessionKey is the session the reflection turn ran on — for session-end and
// branch-strategy compaction that is a memory BRANCH (agent/c123/b<ts>). No
// chat is bound to a branch key (the app drops a notice with no binding for
// its key), so the notice goes to the branch's root: the chat whose session
// was reflected (#1652).
func (a *Agent) detectAndNotifySkillChanges(ctx context.Context, sessionKey string, dirs []string, before skills.SkillSnapshot, winStart, winEnd time.Time) {
	if root, ok := rootKeyIfChild(sessionKey); ok {
		sessionKey = root
	}
	after := skills.Snapshot(dirs)
	changes := skills.Diff(before, after)
	gitDirChanges, nonGitDirChanges := skills.SplitByGitRepo(ctx, changes)

	if a.SkillChangeNotifyText != nil {
		if msg := skills.FormatChanges(nonGitDirChanges); msg != "" {
			a.SkillChangeNotifyText(sessionKey, msg)
		}
	}
	if a.SkillChangeNotify != nil {
		for _, rep := range skills.AttributeToGit(ctx, gitDirChanges, winStart, winEnd) {
			a.SkillChangeNotify(sessionKey, rep.Name, rep.Markdown)
		}
	}
}
