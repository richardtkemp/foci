//go:build unix

package proctree

import (
	"errors"
	"os"
	"syscall"
	"time"

	"foci/internal/procinfo"
)

// osOps is the host access End and Descendants need; a test swaps it.
type osOps struct {
	snapshot func() ([]procinfo.Proc, error)
	children func() func(pid int) []int
	cmdline  func(pid int) ([]string, error)
	signal   func(pid int, sig syscall.Signal) error
	uid      int
	self     int
}

func hostOps() osOps {
	return osOps{
		snapshot: procinfo.Snapshot,
		children: procinfo.ChildrenFunc,
		cmdline:  procinfo.Cmdline,
		signal:   syscall.Kill,
		uid:      os.Getuid(),
		self:     os.Getpid(),
	}
}

// maxFreezeRounds bounds the freeze walk: each round stops the processes the
// last one found and walks their children again. A tree that keeps growing
// past it is signalled as found; SIGKILL then walks it once more.
const maxFreezeRounds = 8

// pollEvery is how often End checks whether the signalled processes exited.
const pollEvery = 50 * time.Millisecond

// Descendants lists the processes root started, descendants included,
// running now and run by this uid (not root itself). root <= 1 has none.
func Descendants(root int) []Proc {
	return hostOps().descendants([]int{root})
}

// End ends procs and every process they started meanwhile: it freezes them
// (SIGSTOP), sends SIGTERM and SIGCONT, waits up to grace for them to exit,
// then SIGKILLs the rest and their children. A pid that now runs a
// different executable than procs recorded (the process ended and its pid
// was reused) is left alone. It returns the processes it signalled.
func End(procs []Proc, grace time.Duration) []Proc {
	return hostOps().end(procs, grace)
}

// descendants walks roots' trees in one snapshot and describes each process
// of this uid.
func (o osOps) descendants(roots []int) []Proc {
	var valid []int
	for _, r := range roots {
		if r > 1 {
			valid = append(valid, r)
		}
	}
	if len(valid) == 0 {
		return nil
	}
	table := o.table()
	children := o.children()
	seen := map[int]bool{}
	var out []Proc
	var walk func(int)
	walk = func(pid int) {
		for _, c := range children(pid) {
			if c <= 1 || seen[c] || c == o.self {
				continue
			}
			seen[c] = true
			if p, ok := table[c]; ok && p.UID == o.uid {
				out = append(out, o.describe(p))
			}
			walk(c)
		}
	}
	for _, r := range valid {
		seen[r] = true
	}
	for _, r := range valid {
		walk(r)
	}
	return out
}

// table is the process table by pid (empty when it cannot be read).
func (o osOps) table() map[int]procinfo.Proc {
	procs, err := o.snapshot()
	if err != nil {
		return nil
	}
	m := make(map[int]procinfo.Proc, len(procs))
	for _, p := range procs {
		m[p.PID] = p
	}
	return m
}

func (o osOps) describe(p procinfo.Proc) Proc {
	out := Proc{PID: p.PID, Comm: p.Comm}
	if argv, err := o.cmdline(p.PID); err == nil {
		out.Args = joinArgs(argv)
	}
	return out
}

// end is End on o.
func (o osOps) end(procs []Proc, grace time.Duration) []Proc {
	if len(procs) == 0 {
		return nil
	}
	table := o.table()
	var targets []Proc
	for _, p := range procs {
		cur, ok := table[p.PID]
		if !ok || p.PID <= 1 || p.PID == o.self || cur.UID != o.uid || (p.Comm != "" && cur.Comm != p.Comm) {
			continue // gone, or its pid now belongs to another process
		}
		targets = append(targets, p)
	}
	frozen := o.freeze(targets)
	if len(frozen) == 0 {
		return nil
	}
	for _, p := range frozen {
		_ = o.signal(p.PID, syscall.SIGTERM)
		_ = o.signal(p.PID, syscall.SIGCONT)
	}
	deadline := time.Now().Add(grace)
	alive := o.alive(frozen)
	for len(alive) > 0 && time.Now().Before(deadline) {
		time.Sleep(pollEvery)
		alive = o.alive(alive)
	}
	if len(alive) > 0 {
		// What ignored SIGTERM, and anything it started during the grace.
		rest := append([]Proc(nil), alive...)
		rest = append(rest, o.descendants(pids(alive))...)
		seen := map[int]bool{}
		for _, p := range frozen {
			seen[p.PID] = true
		}
		for _, p := range rest {
			_ = o.signal(p.PID, syscall.SIGKILL)
			if !seen[p.PID] {
				seen[p.PID] = true
				frozen = append(frozen, p)
			}
		}
	}
	return frozen
}

// freeze stops targets and every process they start until a walk finds no
// new one, and returns the processes it stopped, in order.
func (o osOps) freeze(targets []Proc) []Proc {
	stopped := map[int]bool{}
	var out []Proc
	next := targets
	for round := 0; round < maxFreezeRounds && len(next) > 0; round++ {
		var added []int
		for _, p := range next {
			if stopped[p.PID] {
				continue
			}
			if err := o.signal(p.PID, syscall.SIGSTOP); err != nil {
				continue // exited meanwhile, or not ours to signal
			}
			stopped[p.PID] = true
			out = append(out, p)
			added = append(added, p.PID)
		}
		next = nil
		for _, c := range o.descendants(added) {
			if !stopped[c.PID] {
				next = append(next, c)
			}
		}
	}
	// A tree still growing after the last round: its newest processes are
	// signalled too, unfrozen.
	for _, p := range next {
		if !stopped[p.PID] {
			stopped[p.PID] = true
			out = append(out, p)
		}
	}
	return out
}

// alive is the procs that still exist (a zombie counts until it is reaped).
func (o osOps) alive(procs []Proc) []Proc {
	var out []Proc
	for _, p := range procs {
		if err := o.signal(p.PID, 0); err == nil || errors.Is(err, syscall.EPERM) {
			out = append(out, p)
		}
	}
	return out
}

func pids(procs []Proc) []int {
	out := make([]int, len(procs))
	for i, p := range procs {
		out[i] = p.PID
	}
	return out
}
