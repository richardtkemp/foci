//go:build unix

package proctree

import (
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"foci/internal/procinfo"
)

// startTree runs script under sh and waits until want processes run under
// it. The sh is killed and reaped when the test ends.
func startTree(t *testing.T, script string, want int) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("/bin/sh", "-c", script)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	t.Cleanup(func() {
		for _, p := range Descendants(cmd.Process.Pid) {
			_ = syscall.Kill(p.PID, syscall.SIGKILL)
		}
		_ = cmd.Process.Kill()
		<-done
	})
	deadline := time.Now().Add(10 * time.Second)
	for len(Descendants(cmd.Process.Pid)) < want {
		if time.Now().After(deadline) {
			t.Fatalf("tree under %d never reached %d processes: %v", cmd.Process.Pid, want, Strings(Descendants(cmd.Process.Pid)))
		}
		time.Sleep(20 * time.Millisecond)
	}
	return cmd
}

func gone(pid int) bool {
	err := syscall.Kill(pid, 0)
	if err != nil {
		return true
	}
	// A zombie still answers signal 0: count it as gone once it shows Z.
	procs, _ := procinfo.Snapshot()
	for _, p := range procs {
		if p.PID == pid {
			return false
		}
	}
	return true
}

// #3401: Cam's night.sh case. A shell loop the spawn started runs children
// of its own; ending the tree ends the loop and its children, descendants
// included. Fail-arm: Descendants without its walk (direct children only)
// misses the nested sleep, and End leaves it running.
func TestEnd_EndsWholeTree(t *testing.T) {
	cmd := startTree(t, `/bin/sh -c '/bin/sleep 61 & wait' & /bin/sleep 62 & wait`, 3)
	procs := Descendants(cmd.Process.Pid)
	var args []string
	for _, p := range procs {
		args = append(args, p.Args)
	}
	joined := strings.Join(args, "\n")
	for _, want := range []string{"sleep 61", "sleep 62"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("Descendants = %q, want a process running %q", args, want)
		}
	}
	ended := End(procs, 2*time.Second)
	if len(ended) < len(procs) {
		t.Errorf("End signalled %d processes, want at least the %d walked: %v", len(ended), len(procs), Strings(ended))
	}
	deadline := time.Now().Add(5 * time.Second)
	for _, p := range procs {
		for !gone(p.PID) {
			if time.Now().After(deadline) {
				t.Fatalf("%s still runs after End", p)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// A process that ignores SIGTERM is killed once the grace ends. Fail-arm:
// End without its SIGKILL rung leaves the sleep running.
func TestEnd_KillsWhatIgnoresTerm(t *testing.T) {
	cmd := startTree(t, `trap "" TERM; /bin/sleep 63 & wait`, 1)
	procs := Descendants(cmd.Process.Pid)
	End(procs, 200*time.Millisecond)
	deadline := time.Now().Add(5 * time.Second)
	for _, p := range procs {
		for !gone(p.PID) {
			if time.Now().After(deadline) {
				t.Fatalf("%s ignored SIGTERM and still runs after End", p)
			}
			time.Sleep(20 * time.Millisecond)
		}
	}
}

// fakeOps is a process table End and Descendants can act on.
type fakeOps struct {
	procs   map[int]procinfo.Proc
	signals map[int][]syscall.Signal
}

func (f *fakeOps) ops() osOps {
	return osOps{
		snapshot: func() ([]procinfo.Proc, error) {
			var out []procinfo.Proc
			for _, p := range f.procs {
				out = append(out, p)
			}
			return out, nil
		},
		children: func() func(int) []int {
			return func(pid int) []int {
				var out []int
				for _, p := range f.procs {
					if p.PPID == pid {
						out = append(out, p.PID)
					}
				}
				return out
			}
		},
		cmdline: func(pid int) ([]string, error) { return []string{f.procs[pid].Comm}, nil },
		signal: func(pid int, sig syscall.Signal) error {
			if _, ok := f.procs[pid]; !ok {
				return syscall.ESRCH
			}
			f.signals[pid] = append(f.signals[pid], sig)
			if sig == syscall.SIGTERM || sig == syscall.SIGKILL {
				delete(f.procs, pid)
			}
			return nil
		},
		uid:  1000,
		self: 1,
	}
}

// A pid whose process ended and was reused by another executable, and a
// process of another uid, are left alone; the rest is ended. Fail-arm:
// without the comm and uid checks End signals pid 20 and 30.
func TestEnd_SkipsReusedPidAndOtherUID(t *testing.T) {
	f := &fakeOps{
		procs: map[int]procinfo.Proc{
			10: {PID: 10, PPID: 2, UID: 1000, Comm: "bash"},
			20: {PID: 20, PPID: 2, UID: 1000, Comm: "postgres"}, // was "python"
			30: {PID: 30, PPID: 2, UID: 0, Comm: "sleep"},
		},
		signals: map[int][]syscall.Signal{},
	}
	ended := f.ops().end([]Proc{{PID: 10, Comm: "bash"}, {PID: 20, Comm: "python"}, {PID: 30, Comm: "sleep"}}, time.Second)
	if len(ended) != 1 || ended[0].PID != 10 {
		t.Fatalf("ended %v, want pid 10 only", Strings(ended))
	}
	if len(f.signals[20]) != 0 || len(f.signals[30]) != 0 {
		t.Errorf("signalled a reused pid or another uid's process: %v", f.signals)
	}
}

// Descendants lists only this uid's processes, and never the root or
// this process.
func TestDescendants_OwnUIDOnly(t *testing.T) {
	f := &fakeOps{
		procs: map[int]procinfo.Proc{
			5:  {PID: 5, PPID: 2, UID: 1000, Comm: "claude"},
			6:  {PID: 6, PPID: 5, UID: 1000, Comm: "bash"},
			7:  {PID: 7, PPID: 6, UID: 0, Comm: "sudo"},
			8:  {PID: 8, PPID: 7, UID: 1000, Comm: "make"},
			40: {PID: 40, PPID: 2, UID: 1000, Comm: "other"},
		},
		signals: map[int][]syscall.Signal{},
	}
	got := f.ops().descendants([]int{5})
	var ids []int
	for _, p := range got {
		ids = append(ids, p.PID)
	}
	if len(ids) != 2 || ids[0] != 6 || ids[1] != 8 {
		t.Fatalf("descendants of 5 = %v, want [6 8] (sudo's own uid skipped, its child walked)", ids)
	}
}
