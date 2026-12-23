//go:build darwin

package resources

import (
	"fmt"

	"golang.org/x/sys/unix"

	"foci/internal/procinfo"
)

// Pressure comes from sysctl
// kern.memorystatus_vm_pressure_level, mapped onto the PSI avg10 scale the
// threshold is configured in (see darwinPressure).

// platformCandidates are the uid's processes that descend from selfPid
// (foci-gw). On macOS foci runs as the login user, so "owned by uid" alone
// covers the user's own apps (browser, IDE, a build over ssh): the guard once
// killed a 20 GB golangci-lint that foci had not started. Only foci's own
// process tree is foci's to kill.
func platformCandidates(procs []procinfo.Proc, uid, selfPid int) []procinfo.Proc {
	children := make(map[int][]procinfo.Proc)
	for _, p := range procs {
		children[p.PPID] = append(children[p.PPID], p)
	}
	var out []procinfo.Proc
	seen := map[int]bool{selfPid: true}
	stack := []int{selfPid}
	for len(stack) > 0 {
		pid := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		for _, c := range children[pid] {
			if seen[c.PID] {
				continue
			}
			seen[c.PID] = true
			stack = append(stack, c.PID)
			if c.UID == uid {
				out = append(out, c)
			}
		}
	}
	return out
}

func platformPressure() (float64, error) {
	lvl, err := unix.SysctlUint32("kern.memorystatus_vm_pressure_level")
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.memorystatus_vm_pressure_level: %w", err)
	}
	return darwinPressure(lvl), nil
}

// darwinPressure maps the kernel's coarse pressure level onto the PSI avg10
// scale (percent of time stalled, 0-100) that memory_pressure_threshold is
// written in. macOS reports only three levels, so the mapping is a step:
//
//	1 normal   -> 0    never satisfies a positive threshold
//	2 warning  -> 5    below the default threshold of 10
//	4 critical -> 100  the kernel is about to kill processes
//
// "warning" means macOS has started compressing memory, which is routine on a
// busy Mac (a 20 GB golangci-lint on a 48 GB machine reached it), not the
// sustained stall that PSI >= 10 means on Linux. So by default the guard acts
// only at "critical". An unknown level is treated as critical.
func darwinPressure(level uint32) float64 {
	switch level {
	case 1:
		return 0
	case 2:
		return 5
	default:
		return 100
	}
}
