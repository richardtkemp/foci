//go:build linux

package resources

import "foci/internal/procinfo"

func platformPressure() (float64, error) { return readMemoryPressure("/proc") }

// platformCandidates are all the user's processes but foci-gw: on Linux the
// uid is the dedicated foci user, so ownership already means foci's.
func platformCandidates(procs []procinfo.Proc, uid, selfPid int) []procinfo.Proc {
	var out []procinfo.Proc
	for _, p := range procs {
		if p.UID == uid && p.PID != selfPid {
			out = append(out, p)
		}
	}
	return out
}
