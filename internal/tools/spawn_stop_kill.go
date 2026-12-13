package tools

import "foci/internal/session"

// How a stop ends a delegated spawn's backend: gently, or by a kill
// (#3303, #3372).
//
// #2821 made a stop interrupt the spawn's backend turn. That ends the tool
// call in flight, but Claude Code then runs any user message it had already
// queued (a spawn_send steered in before the stop), with its tool calls, as
// a new ask. #3303 made every stop kill the backend's process. Dick
// (2026-12-05, #3372) split the two:
//
//   - A gentle stop (spawn_stop, every /stop form, spawn_stop all) stops
//     the run, drops the input foci holds for the spawn (its queued
//     spawn_send messages, at the run's end), refuses spawn_send while it
//     runs, and interrupts the backend until it is idle (SpawnDeps.QuietBranch
//     → Agent.QuietSpawnBranch → delegator.Quieter). The process lives on, and
//     with it the spawn's background shells and subagents; a message already
//     in Claude Code's queue can still slip a tool call in between interrupts.
//   - A kill (spawn_kill, or any stop of a spawn still being stopped: Dick,
//     "First /stop is gentle; pressing it again while the spawn still runs
//     kills it") ends the backend's process at once (SpawnDeps.KillBranch):
//     no grace, the input it had not consumed is dropped, and the
//     conversation stays resumable for a later spawn_send.

// stopMode is how a stop asks a spawn to end.
type stopMode int

const (
	stopGentle stopMode = iota // spawn_stop, /stop: interrupt until idle
	stopKill                   // spawn_kill: end the process at once
)

// stopAction is what a stop did to one spawn.
type stopAction int

const (
	stopNone    stopAction = iota // not running, not being stopped: nothing
	stopStarted                   // a gentle stop began
	stopKilled                    // killed: spawn_kill, or it was being stopped already
)

// stoppedBySpawnKill is stoppedBy for spawn_kill.
const stoppedBySpawnKill = "its parent agent (spawn_kill)"

// stopLocked stops s in mode for by and reports what it did, and whether this
// stop is the one that marked it stopped (first: persist it). A spawn neither
// running nor quieting is left alone. One being stopped already (its run not
// ended, or its gentle stop still running) is killed. Caller holds the
// tracker's lock, and then ends the backends (endStopped) without it.
func (s *trackedSpawn) stopLocked(by string, mode stopMode) (act stopAction, first bool) {
	if !s.running && !s.quieting {
		return stopNone, false
	}
	again := (s.running && s.stopped) || s.quieting
	if s.running && !s.stopped {
		s.stopped, s.stoppedBy, first = true, by, true
	}
	if s.running {
		s.cancel()
	}
	if mode == stopKill || again {
		return stopKilled, first
	}
	s.quieting = true
	return stopStarted, first
}

// endStopped ends the backends of the spawns a stop acted on, as act says:
// a gentle stop (quietStopped) or a kill (killStopped). Caller does not hold
// t.mu.
func (t *SpawnTracker) endStopped(act stopAction, stopped []stoppedSpawn) {
	switch act {
	case stopStarted:
		t.quietStopped(stopped)
	case stopKilled:
		t.killStopped(stopped)
	}
}

// setStopKiller records the func that ends the backend of a killed spawn of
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

// setStopQuieter records the func that gives the gentle stop of a stopped
// spawn of agentID's sessions on its backend: work that returns once the
// backend is idle, or nil when that spawn's backend has none to run.
func (t *SpawnTracker) setStopQuieter(agentID string, fn func(parent string, info RunningSpawn) func()) {
	if t == nil {
		return
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.stopQuieters == nil {
		t.stopQuieters = map[string]func(string, RunningSpawn) func(){}
	}
	t.stopQuieters[agentID] = fn
}

// stoppedSpawn is a spawn a stop acted on: its parent and its record.
type stoppedSpawn struct {
	parent string
	info   RunningSpawn
}

// killStopped ends the backends of the spawns a kill acted on. Caller does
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

// quietStopped runs the gentle stop of each spawn on its backend, each on
// its own goroutine, and ends its quieting when that returns (endQuiet). A
// spawn with no gentle stop to run (its agent has no quieter, or its backend
// none: an API agent, whose turns end with their ctx) stops quieting before
// quietStopped returns, so a stop that follows its run's end finds it not
// running (#3406). Caller does not hold t.mu.
func (t *SpawnTracker) quietStopped(stopped []stoppedSpawn) {
	if t == nil || len(stopped) == 0 {
		return
	}
	t.mu.Lock()
	fns := make([]func(string, RunningSpawn) func(), len(stopped))
	for i, s := range stopped {
		fns[i] = t.stopQuieters[session.AgentIDFromAnyKey(s.parent)]
	}
	t.mu.Unlock()
	for i, s := range stopped {
		var work func()
		if fns[i] != nil {
			work = fns[i](s.parent, s.info)
		}
		if work == nil {
			t.endQuiet(s.parent, s.info.ID)
			continue
		}
		go func(work func(), s stoppedSpawn) {
			work()
			t.endQuiet(s.parent, s.info.ID)
		}(work, s)
	}
}

// endQuiet marks parent's spawn id no longer quieting, and reports whether
// its run has ended meanwhile (its branch may close now).
func (t *SpawnTracker) endQuiet(parent, id string) (ended bool) {
	if t == nil {
		return false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	s := t.spawns[parent][id]
	if s == nil {
		return false
	}
	s.quieting = false
	return !s.running
}

// killStoppedBranch ends the backend of a killed spawn's branch, on the
// agent that runs it (SpawnDeps.KillBranch).
func (s *Spawner) killStoppedBranch(parent string, info RunningSpawn) {
	h := s.hostOf(info)
	if h == nil || h.deps.KillBranch == nil || info.BranchKey == "" {
		return
	}
	spawnLog.Infof("spawn=%s branch=%s parent=%s killed: ending its backend at once (#3303)", info.ID, info.BranchKey, parent)
	h.deps.KillBranch(info.BranchKey)
}

// quietStoppedBranch gives the gentle stop of a stopped spawn's branch, on
// the agent that runs it (SpawnDeps.QuietBranch): work that returns once its
// backend is idle, or nil when that agent has no gentle stop (so the spawn
// stops quieting at once, #3406). A background spawn whose run has ended by
// the time the work returns has its branch closed, as the run's end would
// have done had the stop not held the backend open.
func (s *Spawner) quietStoppedBranch(parent string, info RunningSpawn) func() {
	h := s.hostOf(info)
	if h == nil || h.deps.QuietBranch == nil || info.BranchKey == "" {
		return nil
	}
	return func() {
		spawnLog.Infof("spawn=%s branch=%s parent=%s stopped: interrupting its backend until idle (#3372)", info.ID, info.BranchKey, parent)
		h.deps.QuietBranch(info.BranchKey)
		spawnLog.Infof("spawn=%s branch=%s: its gentle stop has ended", info.ID, info.BranchKey)
		if ended := s.deps.Tracker.endQuiet(parent, info.ID); ended && !info.Direct {
			s.closeBranch(info)
		}
	}
}
