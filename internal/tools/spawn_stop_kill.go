package tools

import "foci/internal/session"

// A stop ends a delegated spawn's backend process at once (#3303).
//
// #2821 made a stop interrupt the spawn's backend turn. That ends the tool
// call in flight, but Claude Code then runs any user message it had already
// queued (a spawn_send steered in before the stop), with its tool calls, as
// a new turn. Closing its stdin does not prevent that either: CC runs the
// queue and then exits. So every stop, by spawn_stop or /stop, a repeated
// one included, also kills the branch's backend (SpawnDeps.KillBranch): the
// process gets no grace, the input it had not consumed is dropped, and the
// conversation stays resumable for a later spawn_send. A stop interrupts
// whatever the spawn is doing: its own run, a run its backend started by
// itself, or a wait on its background work, which ends with the process.

// setStopKiller records the func that ends the backend of a stopped spawn of
// agentID's sessions, by the spawn's parent and its record.
func (t *SpawnTracker) setStopKiller(agentID string, fn func(parent string, info RunningSpawn)) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopKillers == nil {
		t.stopKillers = map[string]func(string, RunningSpawn){}
	}
	t.stopKillers[agentID] = fn
}

// stoppedSpawn is a spawn a stop acted on: its parent and its record.
type stoppedSpawn struct {
	parent string
	info   RunningSpawn
}

// killStopped ends the backends of the spawns a stop acted on. Caller does
// not hold t.mu. Each kill runs on its own goroutine: it waits for the
// process to exit, and a stop must return at once.
func (t *SpawnTracker) killStopped(stopped []stoppedSpawn) {
	if t == nil || len(stopped) == 0 {
		return
	}
	t.mu.Lock()
	fns := make([]func(string, RunningSpawn), len(stopped))
	for i, s := range stopped {
		fns[i] = t.stopKillers[session.AgentIDFromAnyKey(s.parent)]
	}
	t.mu.Unlock()
	for i, s := range stopped {
		if fns[i] != nil {
			go fns[i](s.parent, s.info)
		}
	}
}

// killStoppedBranch ends the backend of a stopped spawn's branch, on the
// agent that runs it (SpawnDeps.KillBranch).
func (s *Spawner) killStoppedBranch(parent string, info RunningSpawn) {
	h := s.hostOf(info)
	if h == nil || h.deps.KillBranch == nil || info.BranchKey == "" {
		return
	}
	spawnLog.Infof("spawn=%s branch=%s parent=%s stopped: ending its backend at once (#3303)", info.ID, info.BranchKey, parent)
	h.deps.KillBranch(info.BranchKey)
}
