package tools

// A spawn's shell jobs pass to its spawner when it ends (#3401, Dick
// 2026-12-16 20:47, "Hand job to spawner": "after its spawn ends or is
// stopped, a shell job moves to the spawner, listed in its spawn_status and
// stoppable by it, as the depth handover does (#3206)").
//
// A background spawn may start shell jobs (shell_job.go), and a stop of the
// spawn does not end them. Without a handover, a job that outlives its spawn
// was reachable only through the spawn's own session, which nothing reads
// once the spawn has ended: its spawner's spawn_status did not list it, and
// neither the spawner's spawn_stop nor the user's /stop in its chat could
// stop it.
//
// So when a background spawn's run ends (its result is delivered: it
// finished, failed or was stopped), each shell job it owns that still runs
// is handed to the session that started the spawn (trackedSpawn.handedTo).
// From then on every surface that reads a spawn's owner reads the job's
// as the owner of that session's spawns (spawnOwnerLocked): spawn_status,
// spawn_stop, spawn_kill, /stop and the app's per-item stop, the [running]
// line, the deploy gate's in-flight list, and the app, where the job's entry
// moves from the spawn's session to the spawner's chat (showMoved). That
// owner is the spawner itself, or, when the spawner is a depth leaf that has
// since reported, the node it reported to (#3206), so the two handovers
// compose. When the spawner is itself a background spawn, its own end hands
// the job on up, as it does its own jobs.
//
// The handover is one way, as a depth handover is: a spawn_send or a wake
// that runs the spawn again does not take its jobs back. Only running jobs
// move: a job that ended before its spawn did stays in the spawn's list.
//
// What moves is the job's OWNER, not where its result goes: that keeps the
// #3163 child rules (Dick 2026-12-16 20:47 accepted them for jobs): the
// result resumes a spawn whose run ended, and passes up past a stopped one.

import "fmt"

// shellJobHandedOverNote ends a handed-over job's entry in the session it
// leaves.
const shellJobHandedOverNote = "↪ Handed over: the spawn that owned this shell job has ended, so the job now belongs to that spawn's spawner, and carries on there."

// routeKey is the session whose route owns a spawn of parent's: parent, or
// the session a shell job was handed to (#3401).
func routeKey(parent, handedTo string) string {
	if handedTo != "" {
		return handedTo
	}
	return parent
}

// spawnOwnerLocked is the session that owns parent's spawn s now: the owner
// of parent's spawns (#3206), or, for a shell job handed over (#3401), the
// owner of the spawns of the session it was handed to. Caller holds t.mu.
func (t *SpawnTracker) spawnOwnerLocked(parent string, s *trackedSpawn) string {
	return t.ownerLocked(routeKey(parent, s.handedTo))
}

// handOverJobs hands every running shell job that parent's spawn id owns to
// parent, once the spawn's run has ended (#3401), and moves each one's entry
// in the app to its new owner's chat. A no-op for a spawn that still runs, a
// direct spawn, a shell job, or one with no running job.
func (s *Spawner) handOverJobs(parent, id string) {
	tr := s.deps.Tracker
	if tr == nil {
		return
	}
	tr.obsMu.Lock()
	defer tr.obsMu.Unlock()
	moved, refs := tr.handOverJobs(parent, id)
	for _, r := range refs {
		tr.persist(r.parent, r.id)
	}
	for _, m := range moved {
		spawnLog.Infof("shell job=%s (started by %s) passes from %s to %s: its spawn %s has ended", m.info.ID, m.parent, m.from.Owner, m.to.Owner, id)
		s.showMoved(m)
	}
}

// handOverJobs is the tracker side of Spawner.handOverJobs: it marks the
// jobs handed over and returns the ones whose owner changed, for the app,
// and every job it marked, to persist.
func (t *SpawnTracker) handOverJobs(parent, id string) ([]movedSpawn, []spawnRef) {
	t.mu.Lock()
	sp := t.spawns[parent][id]
	if sp == nil || sp.running || sp.info.Direct || sp.info.BranchKey == "" || sp.info.Mode == spawnModeShell {
		t.mu.Unlock()
		return nil, nil
	}
	branch := sp.info.BranchKey
	from := fmt.Sprintf("your spawn %s (%s)", sp.info.Label(), sp.info.ID)
	// The jobs the spawn owns: started on its branch and still its own, or
	// handed to it by a spawn of its own that ended before it.
	type job struct {
		parent string
		s      *trackedSpawn
	}
	var jobs []job
	for p, m := range t.spawns {
		for _, j := range m {
			if j.running && j.info.Mode == spawnModeShell && routeKey(p, j.handedTo) == branch {
				jobs = append(jobs, job{p, j})
			}
		}
	}
	t.mu.Unlock()
	if len(jobs) == 0 {
		return nil, nil
	}
	// Resolved without t.mu (the resolver takes the depth manager's
	// lock): the new owner is known before anything reads it.
	t.routeOf(parent)
	t.mu.Lock()
	defer t.mu.Unlock()
	var moved []movedSpawn
	var refs []spawnRef
	for _, j := range jobs {
		if !j.s.running || routeKey(j.parent, j.s.handedTo) != branch {
			continue // it ended, or moved, meanwhile
		}
		oldOwner := t.spawnOwnerLocked(j.parent, j.s)
		j.s.handedTo, j.s.handedFrom = parent, from
		refs = append(refs, spawnRef{j.parent, j.s.info.ID})
		if newOwner := t.spawnOwnerLocked(j.parent, j.s); newOwner != oldOwner {
			// The app's entry heads the job with where it came from.
			moved = append(moved, movedSpawn{
				parent: j.parent, from: SpawnRoute{Owner: oldOwner}, to: SpawnRoute{Owner: newOwner, Via: from},
				info: j.s.info, prompt: "$ " + j.s.prompt, queued: j.s.queued, note: shellJobHandedOverNote,
			})
		}
	}
	sortSpawns(moved, func(m movedSpawn) RunningSpawn { return m.info })
	return moved, refs
}
