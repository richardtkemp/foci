package agent

import (
	"context"

	"foci/internal/tools"
)

// Compaction of a background spawn's session (#3316).
//
// A spawn's session compacts on its own threshold curve
// (compaction.Compactor.SpawnEffectiveThreshold), and LAZILY: a turn that ends
// above the threshold only marks the session due (deferSpawnCompaction). The
// compaction runs before the spawn's NEXT turn that foci starts (a spawn_send
// follow-up, a resume), memory pass first, as a chat's does
// (runDueSpawnCompaction). A spawn that ends after the turn never pays for a
// compaction, and its [SPAWN RESULT] is not delayed by one: post-turn runs
// inside HandleMessage, before the spawn runner delivers the result (clutch
// 2026-12-01, recorded on #3316).
//
// A spawn's compaction notices go to foci.log only (Dick 2026-12-01, Q-b):
// see compactionNoticesLogOnly.

// isSpawnSession reports whether sessionKey is a background spawn's branch:
// a character or inherit spawn, which runs a multi-call session. A direct
// spawn's batch session is not one.
func isSpawnSession(sessionKey string) bool {
	sp, ok := tools.SpawnOfSession(sessionKey)
	return ok && !sp.Direct
}

// compactionThreshold is the token count at which sessionKey compacts in a
// context window of limit tokens: the spawn curve for a background spawn's
// session, else the agent's curve or flat threshold. a.Compactor must be set.
func (a *Agent) compactionThreshold(sessionKey string, limit int) int {
	if isSpawnSession(sessionKey) {
		return a.Compactor.SpawnEffectiveThreshold(limit)
	}
	return a.Compactor.EffectiveThreshold(limit)
}

// deferSpawnCompaction is the post-turn decision for a session over its
// threshold: for a background spawn's session (not no_compact) it marks the
// session due, logs, and reports true; the caller then does not compact. Any
// other session gets false and compacts as before.
func (a *Agent) deferSpawnCompaction(sessionKey string, tokens, limit int) bool {
	if !isSpawnSession(sessionKey) || a.SessionNoCompact(sessionKey) {
		return false
	}
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) { sm.spawnCompactDue = true })
	a.logger().Infof("session=%s spawn over its compaction threshold (%d/%d tokens): compacts before its next turn", sessionKey, tokens, limit)
	return true
}

// spawnCompactionDue reports whether a spawn's session is marked due.
func (a *Agent) spawnCompactionDue(sessionKey string) bool {
	sm := a.getSessionMeta(sessionKey)
	a.metaMu.Lock()
	defer a.metaMu.Unlock()
	return sm.spawnCompactDue
}

// clearSpawnCompactionDue drops the mark: the session was compacted, by any
// path, or its due compaction was tried.
func (a *Agent) clearSpawnCompactionDue(sessionKey string) {
	a.setMetaLocked(sessionKey, func(sm *sessionMeta) { sm.spawnCompactDue = false })
}

// runDueSpawnCompaction compacts a spawn's session marked due, before the
// turn ts sends its prompt: the memory pass, then the compaction, as for a
// chat. The pre-compaction reflection's own turn never triggers it. A failed
// compaction is logged and the turn goes on; the next turn's end marks the
// session again if it is still over.
func (a *Agent) runDueSpawnCompaction(ts *TurnState) {
	if ts.Trigger == compactionMemoryTrigger || !a.spawnCompactionDue(ts.SessionKey) {
		return
	}
	// Cleared first: the memory pass is a turn on this session.
	a.clearSpawnCompactionDue(ts.SessionKey)
	if !isSpawnSession(ts.SessionKey) || a.SessionNoCompact(ts.SessionKey) {
		return
	}
	a.logger().Infof("session=%s spawn compaction due: compacting before its turn", ts.SessionKey)
	ctx := ts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// The session is quiescent: this turn has not sent its prompt. The memory
	// pass runs as in the post-turn phase (InSessionTurn). The restart after
	// the compaction waits for background work rather than killing it.
	if _, err := a.compactSession(WithInSessionTurn(ctx), ts.SessionKey, false, compactDeferRestart); err != nil {
		a.logger().Warnf("session=%s spawn compaction before its turn failed: %v", ts.SessionKey, err)
		return
	}
	a.resetAfterCompaction(a.getSessionMeta(ts.SessionKey))
}

// compactionNoticesLogOnly reports whether sessionKey's compaction notices
// go to foci.log only, not to any chat: a background spawn's session (Dick
// 2026-12-01, #3316 Q-b). Its session has no chat of its own, and the
// connection fallback would put the notice in the parent's main chat.
func compactionNoticesLogOnly(sessionKey string) bool {
	return isSpawnSession(sessionKey)
}

// compactionStarted, compactionNotify and compactionDebug fire the
// compaction notice hooks, or log the notice for a session whose notices are
// log only.
func (a *Agent) compactionStarted(sessionKey, msg string) {
	if compactionNoticesLogOnly(sessionKey) {
		a.logger().Infof("session=%s compaction notice (spawn, log only): %s", sessionKey, msg)
		return
	}
	for _, fn := range a.CompactionStartFunc {
		fn(sessionKey, msg)
	}
}

func (a *Agent) compactionNotify(sessionKey, msg, summary string) {
	if compactionNoticesLogOnly(sessionKey) {
		a.logger().Infof("session=%s compaction notice (spawn, log only): %s (summary %d chars)", sessionKey, msg, len(summary))
		return
	}
	for _, fn := range a.CompactionNotifyFunc {
		fn(sessionKey, msg, summary)
	}
}

func (a *Agent) compactionDebug(sessionKey, summary string) {
	if compactionNoticesLogOnly(sessionKey) {
		return
	}
	for _, fn := range a.CompactionDebugFunc {
		fn(sessionKey, summary)
	}
}
