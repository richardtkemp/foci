package tools

import (
	"fmt"
	"slices"
	"strings"
	"time"
)

// How long a finished spawn stays known (#3217, Dick 2026-12-01: "Fix both":
// keep finished spawns by AGE, not by count, with a large count as a
// backstop; spawn_send and spawn_status say when a spawn was dropped by the
// retention limit).
const (
	// finishedSpawnKeep is how long a finished spawn stays known for
	// spawn_status and follow-ups after its last run ended. About as long as
	// a resume is useful: a finished spawn whose prompt cache has gone cold
	// is not woken anyway (Spawner.send, #2491).
	finishedSpawnKeep = time.Hour
	// maxFinishedSpawns is the backstop: at most this many finished spawns
	// per parent stay known, however recently they ended.
	maxFinishedSpawns = 200
	// maxDroppedSpawns bounds the record of dropped spawns per parent; the
	// oldest go first.
	maxDroppedSpawns = 200
	// spawnStatusDroppedShown is how many dropped spawns a spawn_status list
	// names; the rest are only counted.
	spawnStatusDroppedShown = 5
)

// droppedSpawn is a finished spawn the retention limit made the tracker
// forget (pruneFinished): enough to tell a caller that asks for it why it is
// gone.
type droppedSpawn struct {
	ID, Name, BranchKey string
	Ended, Dropped      time.Time
	// Why names the limit that dropped it: its age, or the count backstop.
	Why string
	// HandedTo: see trackedSpawn.handedTo (#3401).
	HandedTo string
}

// pruneFinished forgets parent's finished spawns that ended more than
// finishedSpawnKeep ago, then the oldest beyond maxFinishedSpawns, and
// records each it forgets in t.dropped. A finished spawn stays known while
// its own spawns run or hold a result for it, or while reports wait to wake
// it (#3163). Caller holds t.mu.
func (t *SpawnTracker) pruneFinished(parent string) {
	now := time.Now()
	var done []*trackedSpawn
	for _, s := range t.spawns[parent] {
		if !s.running && !s.waking && len(s.wake) == 0 && !t.liveChildrenLocked(s.info.BranchKey) {
			done = append(done, s)
		}
	}
	slices.SortFunc(done, func(a, b *trackedSpawn) int { return a.ended.Compare(b.ended) })
	// A zero end time sorts first and is never aged out (only the backstop
	// drops it), so the age check must not stop at it: decide each spawn on
	// its own.
	var keep []*trackedSpawn
	for i, s := range done {
		why := ""
		switch {
		case !s.ended.IsZero() && now.Sub(s.ended) > finishedSpawnKeep:
			why = fmt.Sprintf("it finished more than %s ago (finished spawns are kept %s)", keepLabel(), keepLabel())
		case len(keep)+len(done)-i > maxFinishedSpawns:
			why = fmt.Sprintf("this session had more than %d finished spawns (at most %d are kept)", maxFinishedSpawns, maxFinishedSpawns)
		}
		if why == "" {
			keep = append(keep, s)
			continue
		}
		delete(t.spawns[parent], s.info.ID)
		t.recordDroppedLocked(parent, droppedSpawn{
			ID: s.info.ID, Name: s.info.Name, BranchKey: s.info.BranchKey,
			Ended: s.ended, Dropped: now, Why: why, HandedTo: s.handedTo,
		})
		spawnLog.Infof("spawn=%s (%q) of %s dropped by the retention limit: %s", s.info.ID, s.info.Name, parent, why)
	}
}

// recordDroppedLocked keeps d in parent's dropped record. Caller holds t.mu.
func (t *SpawnTracker) recordDroppedLocked(parent string, d droppedSpawn) {
	if t.dropped == nil {
		t.dropped = map[string][]droppedSpawn{}
	}
	list := append(t.dropped[parent], d)
	if over := len(list) - maxDroppedSpawns; over > 0 {
		list = slices.Delete(list, 0, over)
	}
	t.dropped[parent] = list
}

// droppedFor finds a dropped spawn of the spawns session owns now (#3206) by
// its id or branch key, or else by its name (the latest dropped under it).
func (t *SpawnTracker) droppedFor(session, ref string) (droppedSpawn, bool) {
	if t == nil {
		return droppedSpawn{}, false
	}
	ref = strings.TrimSpace(ref)
	if ref == "" {
		return droppedSpawn{}, false
	}
	var byKey, byName *droppedSpawn
	t.mu.Lock()
	defer t.mu.Unlock()
	for p, list := range t.dropped {
		for i := range list {
			d := &list[i]
			if t.ownerLocked(routeKey(p, d.HandedTo)) != session {
				continue
			}
			switch {
			case d.ID == ref || d.BranchKey == ref:
				if byKey == nil || d.Dropped.After(byKey.Dropped) {
					byKey = d
				}
			case d.Name != "" && d.Name == ref:
				if byName == nil || d.Dropped.After(byName.Dropped) {
					byName = d
				}
			}
		}
	}
	if byKey != nil {
		return *byKey, true
	}
	if byName != nil {
		return *byName, true
	}
	return droppedSpawn{}, false
}

// droppedList is every dropped spawn session owns now (#3206), the most
// recently dropped first.
func (t *SpawnTracker) droppedList(session string) []droppedSpawn {
	if t == nil {
		return nil
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []droppedSpawn
	for p, list := range t.dropped {
		for _, d := range list {
			if t.ownerLocked(routeKey(p, d.HandedTo)) == session {
				out = append(out, d)
			}
		}
	}
	slices.SortFunc(out, func(a, b droppedSpawn) int {
		if c := b.Dropped.Compare(a.Dropped); c != 0 {
			return c
		}
		return strings.Compare(a.ID, b.ID)
	})
	return out
}

// droppedLabel names a dropped spawn: its name and id.
func (d droppedSpawn) label() string {
	if d.Name == "" {
		return d.ID
	}
	return fmt.Sprintf("%q (%s)", d.Name, d.ID)
}

// droppedSentence says when and why d was dropped.
func (d droppedSpawn) sentence(now time.Time) string {
	ended := "at an unknown time"
	if !d.Ended.IsZero() {
		ended = spawnAge(now.Sub(d.Ended)) + " ago"
	}
	return fmt.Sprintf("spawn %s finished %s and was dropped by the retention limit %s ago, at %s: %s",
		d.label(), ended, spawnAge(now.Sub(d.Dropped)), d.Dropped.UTC().Format("15:04:05Z"), d.Why)
}

// noSpawnError is the error for a spawn reference ref that matches none of
// caller's spawns: when the retention limit dropped it, it says so and when;
// otherwise base, which names the tool's own way on.
func (s *Spawner) noSpawnError(caller, ref, base string, now time.Time) error {
	if d, ok := s.deps.Tracker.droppedFor(caller, ref); ok {
		return fmt.Errorf("%s. Its context cannot be resumed: start a new spawn to go on with this work", upperFirst(d.sentence(now)))
	}
	return fmt.Errorf("%s", base)
}

// formatDroppedSpawns is the spawn_status list's note of the spawns the
// retention limit dropped: the latest few named, the rest counted. "" when
// there are none.
func formatDroppedSpawns(dropped []droppedSpawn, now time.Time) string {
	if len(dropped) == 0 {
		return ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%d finished spawn(s) dropped by the retention limit (finished spawns are kept %s after they end, at most %d per session); they cannot be resumed:",
		len(dropped), keepLabel(), maxFinishedSpawns)
	for i, d := range dropped {
		if i == spawnStatusDroppedShown {
			fmt.Fprintf(&b, "\n  ... and %d more", len(dropped)-i)
			break
		}
		fmt.Fprintf(&b, "\n  %s", d.sentence(now))
	}
	return b.String()
}

// keepLabel is finishedSpawnKeep for a message: "1h" rather than "1h00m".
func keepLabel() string {
	if d := finishedSpawnKeep; d >= time.Hour && d%time.Hour == 0 {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return spawnAge(finishedSpawnKeep)
}

func upperFirst(s string) string {
	if s == "" {
		return s
	}
	return strings.ToUpper(s[:1]) + s[1:]
}
