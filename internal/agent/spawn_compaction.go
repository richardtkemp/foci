package agent

import (
	"context"

	"foci/internal/delegator/accounting"
	"foci/internal/tools"
)

// Compaction of a background spawn's session (#3316).
//
// A spawn's session compacts on its own threshold curve
// (compaction.Compactor.SpawnEffectiveThreshold), and LAZILY: a turn that ends
// above the threshold does nothing (skipPostTurnSpawnCompaction). When foci
// starts the spawn's next turn (a spawn_send follow-up, a resume), that turn
// reads the session's size from the cost ledger and, if it is over the
// threshold, compacts first, memory pass first, as a chat's does
// (compactSpawnBeforeTurn, #3333). A spawn that ends after the turn never pays
// for a compaction, and its [SPAWN RESULT] is not delayed by one: post-turn
// runs inside HandleMessage, before the spawn runner delivers the result
// (clutch 2026-12-01, recorded on #3316). No in-memory mark carries the
// decision, so a foci restart between the turns does not lose it.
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

// skipPostTurnSpawnCompaction is the post-turn decision for a session over
// its threshold: for a background spawn's session (not no_compact) it logs and
// reports true, and the caller does not compact. A spawn's turn that ends over
// the threshold does nothing more: its next turn decides for itself at its
// start (compactSpawnBeforeTurn). Any other session gets false and compacts as
// before.
func (a *Agent) skipPostTurnSpawnCompaction(sessionKey string, tokens, limit int) bool {
	if !isSpawnSession(sessionKey) || a.SessionNoCompact(sessionKey) {
		return false
	}
	a.logger().Infof("session=%s spawn over its compaction threshold (%d/%d tokens): compacts before its next turn, if it gets one", sessionKey, tokens, limit)
	return true
}

// spawnContextFill is sessionKey's context fill from foci's cost ledger
// (accounting.Ledger.LatestCallFill), or 0 when unknown: no ledger, no call
// booked, or a compaction booked after the latest call. The ledger is the
// size source, not the backend's own context report (Dick 2026-12-02: "Don't
// ask cc, use foci's data do it works for all backends and api"): every
// delegated backend and the API transport book there, and it outlives a foci
// restart.
func (a *Agent) spawnContextFill(sessionKey string) int {
	l := accounting.Live()
	if l == nil {
		return 0
	}
	fill, err := l.LatestCallFill(sessionKey)
	if err != nil {
		a.logger().Warnf("session=%s spawn compaction check: %v", sessionKey, err)
		return 0
	}
	return fill
}

// compactSpawnBeforeTurn compacts a background spawn's session before the
// turn ts sends its prompt, when the session's context is over the spawn
// threshold NOW (Dick 2026-12-02: "we should only compact spawns when they
// start a new turn above the limit"). The decision reads only durable data —
// the ledger's fill and the session's context limit — so a spawn resumed
// after a foci restart decides exactly as one that never stopped. The memory
// pass runs first, then the compaction, as for a chat. The pre-compaction
// reflection's own turn never triggers it. A failed compaction is logged and
// the turn goes on; the next turn's start decides again.
func (a *Agent) compactSpawnBeforeTurn(ts *TurnState) {
	sk := ts.SessionKey
	if ts.Trigger == compactionMemoryTrigger || a.Compactor == nil || !isSpawnSession(sk) || a.SessionNoCompact(sk) {
		return
	}
	fill := a.spawnContextFill(sk)
	if fill <= 0 {
		return
	}
	limit := a.SessionContextLimit(sk)
	if limit <= 0 {
		return
	}
	threshold := a.compactionThreshold(sk, limit)
	if fill <= threshold {
		return
	}
	a.logger().Infof("session=%s spawn over its compaction threshold at turn start (%d/%d tokens, ledger): compacting before its turn", sk, fill, threshold)
	ctx := ts.Ctx
	if ctx == nil {
		ctx = context.Background()
	}
	// The session is quiescent: this turn has not sent its prompt. The memory
	// pass runs as in the post-turn phase (InSessionTurn). The restart after
	// the compaction waits for background work rather than killing it.
	if _, err := a.compactSession(WithInSessionTurn(ctx), sk, false, compactDeferRestart); err != nil {
		a.logger().Warnf("session=%s spawn compaction before its turn failed: %v", sk, err)
		return
	}
	a.resetAfterCompaction(a.getSessionMeta(sk))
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
