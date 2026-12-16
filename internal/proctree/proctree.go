// Package proctree finds the processes a process started, descendants
// included, and ends them (#3401): a stopped spawn leaves no process of its
// own running (Dick, 2026-12-16: "Shells die, whole tree, stop names them").
//
// The tree is the parent-pid tree under a root, read through procinfo, so it
// holds every process the root started that has not left it: a background
// shell, the loop it runs and that loop's children. A process that left the
// tree before the walk is not in it: one whose parent exited (`nohup x &` in
// a shell that then ended) is reparented to init or a subreaper, and a
// daemon forks away on purpose.
//
// End freezes the tree before it signals it (SIGSTOP, walked again until no
// new process appears), so a loop cannot start a new child between the walk
// and the kill. Then SIGTERM and SIGCONT to every frozen process, a grace
// for them to exit, and SIGKILL to what is left, with its children.
//
// Only processes of this process's own uid are listed and signalled: a
// process another user runs (a sudo child) cannot be signalled from here.
package proctree

import (
	"fmt"
	"strings"
)

// Proc is one process of a tree.
type Proc struct {
	PID  int
	Comm string // executable base name, to tell a reused pid from the one walked
	Args string // its command line, for people to read
}

// String is the form a stop names a process in: "pid 123: bash ./night.sh".
func (p Proc) String() string {
	cmd := p.Args
	if cmd == "" {
		cmd = p.Comm
	}
	const maxCmd = 160
	if r := []rune(cmd); len(r) > maxCmd {
		cmd = string(r[:maxCmd]) + "…"
	}
	return fmt.Sprintf("pid %d: %s", p.PID, cmd)
}

// Strings lists procs in String form.
func Strings(procs []Proc) []string {
	if len(procs) == 0 {
		return nil
	}
	out := make([]string, len(procs))
	for i, p := range procs {
		out[i] = p.String()
	}
	return out
}

// joinArgs is a command line for people to read: argv joined by spaces.
func joinArgs(argv []string) string {
	return strings.Join(argv, " ")
}
