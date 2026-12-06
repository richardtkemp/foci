package agent

import (
	"context"
	"time"

	"foci/internal/delegator"
)

// spawnQuietLimit bounds a spawn's gentle stop (QuietSpawnBranch): past it
// the stop gives up and leaves the backend running; a second stop, or
// spawn_kill, ends it.
var spawnQuietLimit = 2 * time.Minute

// QuietSession is a spawn's gentle stop on sessionKey's backend (#3372): it
// interrupts the turn in flight and every turn the backend starts after it
// until the backend is idle (delegator.Quieter), or interrupts once where
// the backend cannot. The process, its background shells and subagents keep
// running, and the backend is not closed as idle meanwhile (evictable). It
// returns when the backend is idle, gone (a kill ended it), or ctx ends.
// Reports whether a backend was there to stop.
func (m *DelegatedManager) QuietSession(ctx context.Context, sessionKey string) bool {
	mb, ok := m.getManaged(sessionKey)
	if !ok || mb.creating.Load() {
		return false
	}
	m.setQuieting(sessionKey, 1)
	defer m.setQuieting(sessionKey, -1)
	q, ok := delegator.As[delegator.Quieter](mb.be)
	if !ok {
		m.logger().Infof("quieting session %s: its backend cannot quiet, interrupting once", sessionKey)
		if err := mb.be.Interrupt(ctx); err != nil {
			m.logger().Infof("quieting session %s: interrupt: %v", sessionKey, err)
		}
		return true
	}
	m.logger().Infof("quieting session %s (session %s): interrupting until idle", sessionKey, mb.be.SessionID())
	if err := q.Quiet(ctx); err != nil {
		m.logger().Warnf("quieting session %s: not idle after the gentle stop (%v); it runs on until a second stop or spawn_kill", sessionKey, err)
	}
	return true
}

// setQuieting adds d to sessionKey's count of gentle stops in progress.
func (m *DelegatedManager) setQuieting(sessionKey string, d int) {
	m.quietMu.Lock()
	defer m.quietMu.Unlock()
	if m.quieting == nil {
		m.quieting = map[string]int{}
	}
	if n := m.quieting[sessionKey] + d; n > 0 {
		m.quieting[sessionKey] = n
	} else {
		delete(m.quieting, sessionKey)
	}
}

// isQuieting reports whether a gentle stop of sessionKey is in progress.
func (m *DelegatedManager) isQuieting(sessionKey string) bool {
	m.quietMu.Lock()
	defer m.quietMu.Unlock()
	return m.quieting[sessionKey] > 0
}

// QuietSpawnBranch is a stopped spawn's gentle stop on its branch
// (DelegatedManager.QuietSession, #3372), bounded by spawnQuietLimit. It
// blocks until the branch's backend is idle. A no-op for an API agent, whose
// spawn turns end with their ctx.
func (a *Agent) QuietSpawnBranch(branchKey string) {
	if a.DelegatedManager == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), spawnQuietLimit)
	defer cancel()
	a.DelegatedManager.QuietSession(ctx, branchKey)
}
