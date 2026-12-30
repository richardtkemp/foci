//go:build linux || darwin

package procinfo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// These run against the live OS on both supported platforms: the point of the
// package is that the same calls give the same kind of answer everywhere.

func TestMemTotalAndSelfRSS(t *testing.T) {
	total, err := MemTotalKB()
	if err != nil || total <= 0 {
		t.Fatalf("MemTotalKB = (%d, %v), want > 0", total, err)
	}
	rss, err := RSSKB(os.Getpid())
	if err != nil || rss <= 0 {
		t.Fatalf("RSSKB(self) = (%d, %v), want > 0", rss, err)
	}
	if rss > total {
		t.Errorf("self RSS %d kB > total %d kB: unit mismatch", rss, total)
	}
}

func TestRSSKBDeadPID(t *testing.T) {
	cmd := exec.Command("true") //nolint:forbidigo // test helper child
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	if _, err := RSSKB(cmd.Process.Pid); err == nil {
		t.Error("RSSKB of an exited pid: want error")
	}
}

func TestSnapshotHasSelf(t *testing.T) {
	procs, err := Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	self := os.Getpid()
	for _, p := range procs {
		if p.PID == self {
			if p.UID != os.Getuid() || p.PPID != os.Getppid() || p.RSSKB <= 0 || p.Comm == "" {
				t.Errorf("self row = %+v; want uid %d ppid %d rss>0 comm set", p, os.Getuid(), os.Getppid())
			}
			return
		}
	}
	t.Fatalf("own pid %d not in snapshot of %d procs", self, len(procs))
}

func TestDescendantsAndCmdline(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// sh -> sleep: the sleep is a grandchild of this test.
	cmd := exec.CommandContext(ctx, "sh", "-c", "sleep 30 & wait") //nolint:forbidigo // test helper child
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()

	// A forked child is listed before it has exec'd: until then its cmdline is
	// the shell's, and for a moment inside exec it is empty. So poll until a
	// descendant shows the sleep's argv; only the deadline is a failure.
	var last [][]string
	for ctx.Err() == nil {
		last = nil
		for _, pid := range Descendants([]int{cmd.Process.Pid}) {
			args, err := Cmdline(pid)
			if err != nil {
				continue // it may have exited between the two reads
			}
			if len(args) == 2 && filepath.Base(args[0]) == "sleep" && args[1] == "30" {
				return
			}
			last = append(last, args)
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no descendant of sh with cmdline [sleep 30]; last seen %q", last)
}

func TestUptime(t *testing.T) {
	up, err := Uptime()
	if err != nil {
		t.Fatal(err)
	}
	if up <= 0 || up > 10*365*24*time.Hour {
		t.Errorf("Uptime = %v, want a positive plausible duration", up)
	}
}

// StartStamp names one process: the same on each read, for a process of another
// user too (pid 1; as root the test does not show that), and 0 for one that has
// exited, waited for or not.
func TestStartStamp(t *testing.T) {
	for _, pid := range []int{1, os.Getpid()} {
		a, err := StartStamp(pid)
		if err != nil || a == 0 {
			t.Fatalf("StartStamp(%d) = %d, %v", pid, a, err)
		}
		if b, err := StartStamp(pid); err != nil || b != a {
			t.Errorf("StartStamp(%d) again = %d, %v; want %d", pid, b, err, a)
		}
	}
	cmd := exec.Command("cat") //nolint:forbidigo // test helper child
	in, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := cmd.Process.Pid
	if s, err := StartStamp(pid); err != nil || s == 0 {
		t.Errorf("a running child: %d, %v", s, err)
	}
	_ = in.Close() // cat exits, and stays a zombie until Wait
	deadline := time.Now().Add(10 * time.Second)
	for {
		s, err := StartStamp(pid)
		if err != nil {
			t.Fatal(err)
		}
		if s == 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("a child that exited still has a stamp")
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if s, err := StartStamp(pid); err != nil || s != 0 {
		t.Errorf("a child that is gone: %d, %v", s, err)
	}
}
