//go:build darwin

package procinfo

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"

	"foci/internal/procx"
)

// psTimeout bounds one ps run. A full process listing takes tens of
// milliseconds; a hung ps must not stall a monitor goroutine forever.
const psTimeout = 10 * time.Second

// MemTotalKB returns total RAM in kB.
func MemTotalKB() (int64, error) {
	b, err := unix.SysctlUint64("hw.memsize")
	if err != nil {
		return 0, fmt.Errorf("sysctl hw.memsize: %w", err)
	}
	return int64(b / 1024), nil //nolint:gosec // RAM in kB fits in int64
}

// RSSKB returns the resident set size of pid in kB.
func RSSKB(pid int) (int64, error) {
	out, err := ps("-o", "rss=", "-p", strconv.Itoa(pid))
	if err != nil {
		return 0, err
	}
	s := strings.TrimSpace(out)
	if s == "" {
		return 0, fmt.Errorf("pid %d: no such process", pid)
	}
	return strconv.ParseInt(s, 10, 64)
}

// Snapshot returns every process from one ps run.
func Snapshot() ([]Proc, error) {
	out, err := ps("-axo", "pid=,ppid=,uid=,rss=,comm=")
	if err != nil {
		return nil, err
	}
	return parsePS(out), nil
}

// ChildrenFunc takes one snapshot and returns a lookup over it. A process
// started after the snapshot is not seen; callers that kill a tree call this
// again after each kill round if they need to catch late forks.
func ChildrenFunc() func(pid int) []int {
	procs, err := Snapshot()
	if err != nil {
		return func(int) []int { return nil }
	}
	byParent := make(map[int][]int)
	for _, p := range procs {
		byParent[p.PPID] = append(byParent[p.PPID], p.PID)
	}
	return func(pid int) []int { return byParent[pid] }
}

// Cmdline returns pid's argv, read from sysctl kern.procargs2 (no exec).
func Cmdline(pid int) ([]string, error) {
	args, _, err := procargs(pid)
	return args, err
}

// EnvValue returns the value of name in the environment pid was started with,
// "" when it is not set there. macOS leaves the environment out for its own
// protected programs (/bin/bash), which reads as not set.
func EnvValue(pid int, name string) (string, error) {
	_, env, err := procargs(pid)
	if err != nil {
		return "", err
	}
	return envLookup(env, name), nil
}

func procargs(pid int) (args, env []string, err error) {
	raw, err := unix.SysctlRaw("kern.procargs2", pid)
	if err != nil {
		return nil, nil, fmt.Errorf("sysctl kern.procargs2 %d: %w", pid, err)
	}
	return parseProcargs2(raw)
}

// The proc_info syscall is what libproc's proc_pid_rusage and proc_pidinfo
// call. foci is built without cgo, so it makes the syscall itself. The
// constants and offsets are from <sys/proc_info.h> and <sys/resource.h>.
const (
	procInfoCallPidInfo   = 2 // PROC_INFO_CALL_PIDINFO
	procInfoCallPidRusage = 9 // PROC_INFO_CALL_PIDRUSAGE

	rusageInfoV0      = 0  // RUSAGE_INFO_V0
	rusageInfoV0Size  = 96 // sizeof(struct rusage_info_v0)
	ruPhysFootprintAt = 72 // ri_phys_footprint: uuid[16], then 7 uint64 fields

	pidVnodePathInfo     = 9    // PROC_PIDVNODEPATHINFO
	pidVnodePathInfoSize = 2352 // sizeof(struct proc_vnodepathinfo)
	cdirPathAt           = 152  // pvi_cdir.vip_path: after one struct vnode_info
	maxPathLen           = 1024 // MAXPATHLEN
)

func procInfo(call, pid, flavor int, buf []byte) (int, error) {
	n, _, errno := unix.Syscall6(unix.SYS_PROC_INFO, uintptr(call), uintptr(pid), uintptr(flavor), 0,
		uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	if errno != 0 {
		return 0, fmt.Errorf("proc_info call %d flavor %d pid %d: %w", call, flavor, pid, errno)
	}
	return int(n), nil
}

// FootprintKB returns the memory pid holds in kB, compressed and swapped pages
// included: what ending it would give back, and the figure Activity Monitor
// and top show. RSSKB alone hides most of a process on a Mac that swaps.
func FootprintKB(pid int) (int64, error) {
	buf := make([]byte, rusageInfoV0Size)
	if _, err := procInfo(procInfoCallPidRusage, pid, rusageInfoV0, buf); err != nil {
		return 0, err
	}
	return int64(binary.LittleEndian.Uint64(buf[ruPhysFootprintAt:]) / 1024), nil //nolint:gosec // kB fits in int64
}

// Age returns how long ago pid was started.
func Age(pid int) (time.Duration, error) {
	kp, err := unix.SysctlKinfoProc("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	return time.Since(time.Unix(kp.Proc.P_starttime.Unix())), nil
}

// StartStamp returns the time pid was started, as a number to compare for
// equality only: with the pid it names one process, also when the number is used
// again. It is 0 if no such process runs; one that has exited but was not yet
// waited for counts as gone. It works for a process of any user, unlike
// proc_pidinfo's PROC_PIDTBSDINFO.
func StartStamp(pid int) (int64, error) {
	kps, err := unix.SysctlKinfoProcSlice("kern.proc.pid", pid)
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.proc.pid %d: %w", pid, err)
	}
	if len(kps) == 0 || kps[0].Proc.P_stat == statZombie {
		return 0, nil
	}
	return kps[0].Proc.P_starttime.Nano(), nil
}

// statZombie is SZOMB in <sys/proc.h>.
const statZombie = 5

// Cwd returns pid's working directory.
func Cwd(pid int) (string, error) {
	buf := make([]byte, pidVnodePathInfoSize)
	n, err := procInfo(procInfoCallPidInfo, pid, pidVnodePathInfo, buf)
	if err != nil {
		return "", err
	}
	if n < cdirPathAt+maxPathLen {
		return "", fmt.Errorf("proc_info vnode path pid %d: short answer (%d bytes)", pid, n)
	}
	path, _, _ := bytes.Cut(buf[cdirPathAt:cdirPathAt+maxPathLen], []byte{0})
	return string(path), nil
}

// Uptime returns the time since boot, from sysctl kern.boottime.
func Uptime() (time.Duration, error) {
	tv, err := unix.SysctlTimeval("kern.boottime")
	if err != nil {
		return 0, fmt.Errorf("sysctl kern.boottime: %w", err)
	}
	return time.Since(time.Unix(tv.Unix())), nil
}

func ps(args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), psTimeout)
	defer cancel()
	out, err := procx.Spawn(ctx, procx.Trusted, "/bin/ps", args...).Output()
	if err != nil {
		// ps -p <dead pid> exits 1 with empty output: report as no process.
		var ee interface{ ExitCode() int }
		if errors.As(err, &ee) && ee.ExitCode() == 1 && len(bytes.TrimSpace(out)) == 0 {
			return "", nil
		}
		return "", fmt.Errorf("ps %s: %w", strings.Join(args, " "), err)
	}
	return string(out), nil
}

// parsePS parses `ps -axo pid=,ppid=,uid=,rss=,comm=`. comm can contain
// spaces ("Google Chrome Helper"), so it is the rest of the line after the
// four numeric columns. Malformed lines are skipped.
func parsePS(out string) []Proc {
	var procs []Proc
	for _, line := range strings.Split(out, "\n") {
		f := strings.Fields(line)
		if len(f) < 5 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		uid, e3 := strconv.Atoi(f[2])
		rss, e4 := strconv.ParseInt(f[3], 10, 64)
		if e1 != nil || e2 != nil || e3 != nil || e4 != nil {
			continue
		}
		procs = append(procs, Proc{PID: pid, PPID: ppid, UID: uid, RSSKB: rss,
			Comm: filepath.Base(strings.Join(f[4:], " "))})
	}
	return procs
}

// parseProcargs2 decodes the kern.procargs2 buffer: a native-endian int32
// argc, the executable path, NUL padding, argc NUL-terminated args, then the
// NUL-terminated environment up to an empty string.
func parseProcargs2(raw []byte) (args, env []string, err error) {
	if len(raw) < 4 {
		return nil, nil, errors.New("procargs2: short buffer")
	}
	argc := int(binary.LittleEndian.Uint32(raw[:4])) // darwin is little-endian on arm64 and amd64
	rest := raw[4:]
	// Skip the exec path and its NUL padding.
	i := bytes.IndexByte(rest, 0)
	if i < 0 {
		return nil, nil, errors.New("procargs2: no exec path terminator")
	}
	rest = bytes.TrimLeft(rest[i:], "\x00")
	next := func() string {
		s, after, _ := bytes.Cut(rest, []byte{0})
		rest = after
		return string(s)
	}
	for len(args) < argc && len(rest) > 0 {
		args = append(args, next())
	}
	for len(rest) > 0 && rest[0] != 0 {
		env = append(env, next())
	}
	return args, env, nil
}
