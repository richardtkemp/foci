//go:build linux

package procinfo

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const procDir = "/proc"

// MemTotalKB returns total RAM in kB.
func MemTotalKB() (int64, error) {
	return scanField(filepath.Join(procDir, "meminfo"), "MemTotal")
}

// RSSKB returns the resident set size of pid in kB.
func RSSKB(pid int) (int64, error) {
	return scanField(filepath.Join(procDir, strconv.Itoa(pid), "status"), "VmRSS")
}

// FootprintKB returns the memory pid holds in kB, in RAM or swapped out: what
// ending it would give back. RSSKB alone hides the swapped part.
func FootprintKB(pid int) (int64, error) {
	f, err := os.Open(filepath.Join(procDir, strconv.Itoa(pid), "status"))
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	return parseFootprint(f)
}

// parseFootprint sums VmRSS and VmSwap of a status file. A kernel thread has
// neither: 0.
func parseFootprint(r io.Reader) (int64, error) {
	var total int64
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		k, v, _ := strings.Cut(sc.Text(), ":")
		if k != "VmRSS" && k != "VmSwap" {
			continue
		}
		fields := strings.Fields(v)
		if len(fields) == 0 {
			return 0, fmt.Errorf("unexpected %s line: %s", k, sc.Text())
		}
		n, err := strconv.ParseInt(fields[0], 10, 64)
		if err != nil {
			return 0, fmt.Errorf("parse %s: %w", k, err)
		}
		total += n
	}
	return total, sc.Err()
}

// Age returns how long ago pid was started.
func Age(pid int) (time.Duration, error) {
	data, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "stat"))
	if err != nil {
		return 0, err
	}
	started, err := parseStartTime(string(data))
	if err != nil {
		return 0, err
	}
	up, err := Uptime()
	if err != nil {
		return 0, err
	}
	return max(up-started, 0), nil
}

// StartStamp returns the time pid was started, as a number to compare for
// equality only, within one boot. It is 0 if no such process runs; one that has
// exited but was not yet waited for counts as gone.
func StartStamp(pid int) (int64, error) {
	data, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "stat"))
	if errors.Is(err, fs.ErrNotExist) || errors.Is(err, syscall.ESRCH) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	stat := string(data)
	if strings.HasPrefix(stat[strings.LastIndexByte(stat, ')')+1:], " Z") {
		return 0, nil
	}
	started, err := parseStartTime(stat)
	return int64(started), err
}

// parseStartTime returns when, after boot, the process of a /proc/<pid>/stat
// line started: field 22, in ticks of 1/100 s (USER_HZ, fixed on every Linux
// architecture Go supports). comm, field 2, may hold spaces and parentheses,
// so the fields are counted from the last ')'.
func parseStartTime(stat string) (time.Duration, error) {
	f := strings.Fields(stat[strings.LastIndexByte(stat, ')')+1:])
	if len(f) < 20 {
		return 0, errors.New("unexpected format in /proc/<pid>/stat")
	}
	ticks, err := strconv.ParseInt(f[19], 10, 64)
	if err != nil {
		return 0, fmt.Errorf("parse start time: %w", err)
	}
	return time.Duration(ticks) * (time.Second / 100), nil
}

// Cwd returns pid's working directory.
func Cwd(pid int) (string, error) {
	return os.Readlink(filepath.Join(procDir, strconv.Itoa(pid), "cwd"))
}

// EnvValue returns the value of name in the environment pid was started with,
// "" when it is not set there.
func EnvValue(pid int, name string) (string, error) {
	data, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "environ"))
	if err != nil {
		return "", err
	}
	return envLookup(strings.Split(string(data), "\x00"), name), nil
}

// Snapshot returns every process whose status file is readable.
func Snapshot() ([]Proc, error) {
	entries, err := os.ReadDir(procDir)
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", procDir, err)
	}
	var out []Proc
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil || !e.IsDir() {
			continue
		}
		p, ok := readStatus(pid)
		if ok {
			out = append(out, p)
		}
	}
	return out, nil
}

// ChildrenFunc returns a lookup of a PID's direct children. On Linux each
// lookup reads /proc/<pid>/task/<pid>/children, so it is always current.
func ChildrenFunc() func(pid int) []int {
	return func(pid int) []int {
		data, err := os.ReadFile(fmt.Sprintf("%s/%d/task/%d/children", procDir, pid, pid))
		if err != nil {
			return nil
		}
		var out []int
		for _, f := range strings.Fields(string(data)) {
			if c, err := strconv.Atoi(f); err == nil {
				out = append(out, c)
			}
		}
		return out
	}
}

// Cmdline returns pid's argv.
func Cmdline(pid int) ([]string, error) {
	data, err := os.ReadFile(filepath.Join(procDir, strconv.Itoa(pid), "cmdline"))
	if err != nil {
		return nil, err
	}
	s := strings.TrimRight(string(data), "\x00")
	if s == "" {
		return nil, nil
	}
	return strings.Split(s, "\x00"), nil
}

// Uptime returns the time since boot.
func Uptime() (time.Duration, error) {
	data, err := os.ReadFile(filepath.Join(procDir, "uptime"))
	if err != nil {
		return 0, err
	}
	fields := strings.Fields(string(data))
	if len(fields) < 1 {
		return 0, fmt.Errorf("unexpected format in /proc/uptime")
	}
	secs, err := strconv.ParseFloat(fields[0], 64)
	if err != nil {
		return 0, fmt.Errorf("parse uptime: %w", err)
	}
	return time.Duration(secs * float64(time.Second)), nil
}

func readStatus(pid int) (Proc, bool) {
	f, err := os.Open(filepath.Join(procDir, strconv.Itoa(pid), "status"))
	if err != nil {
		return Proc{}, false
	}
	defer func() { _ = f.Close() }()
	p := Proc{PID: pid}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			continue
		}
		fields := strings.Fields(v)
		if len(fields) == 0 {
			continue
		}
		switch k {
		case "Name":
			p.Comm = fields[0]
		case "PPid":
			p.PPID, _ = strconv.Atoi(fields[0])
		case "Uid":
			p.UID, _ = strconv.Atoi(fields[0])
		case "VmRSS":
			p.RSSKB, _ = strconv.ParseInt(fields[0], 10, 64)
		}
	}
	return p, true
}

// scanField reads the first integer after "<field>:" in a /proc file.
func scanField(path, field string) (int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return 0, err
	}
	defer func() { _ = f.Close() }()
	prefix := field + ":"
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, prefix) {
			fields := strings.Fields(line)
			if len(fields) < 2 {
				return 0, fmt.Errorf("unexpected %s line: %s", field, line)
			}
			return strconv.ParseInt(fields[1], 10, 64)
		}
	}
	return 0, fmt.Errorf("%s not found in %s", field, path)
}
