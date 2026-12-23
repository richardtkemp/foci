//go:build darwin

package resources

import (
	"os"
	"os/exec"
	"testing"

	"foci/internal/procinfo"
)

func TestPlatformCandidates(t *testing.T) {
	procs := []procinfo.Proc{
		{PID: 1, PPID: 0, UID: 0, RSSKB: 10, Comm: "launchd"},
		{PID: 10, PPID: 1, UID: 501, RSSKB: 900, Comm: "foci-gw"},
		{PID: 11, PPID: 10, UID: 501, RSSKB: 500, Comm: "node"},
		{PID: 12, PPID: 10, UID: 0, RSSKB: 9000, Comm: "root-thing"},
		{PID: 13, PPID: 11, UID: 501, RSSKB: 700, Comm: "claude"},
		{PID: 20, PPID: 1, UID: 501, RSSKB: 20000, Comm: "firefox"},
		{PID: 21, PPID: 1, UID: 501, RSSKB: 19000, Comm: "golangci-lint"},
	}
	got := map[int]bool{}
	for _, p := range platformCandidates(procs, 501, 10) {
		got[p.PID] = true
	}
	if len(got) != 2 || !got[11] || !got[13] {
		t.Errorf("platformCandidates = %v, want 11 and 13: only foci-gw's own descendants of the uid, never the user's other apps", got)
	}
	if c := platformCandidates(procs[:2], 501, 10); len(c) != 0 {
		t.Errorf("no descendants: got %+v", c)
	}
}

func TestDarwinPressure(t *testing.T) {
	for _, c := range []struct {
		level uint32
		want  float64
	}{{1, 0}, {2, 5}, {4, 100}, {7, 100}} {
		if got := darwinPressure(c.level); got != c.want {
			t.Errorf("darwinPressure(%d) = %v, want %v", c.level, got, c.want)
		}
	}
	// At the default threshold (10) only critical acts: warning is routine
	// compression on a Mac, not a stall.
	if darwinPressure(2) >= 10 || darwinPressure(4) < 10 {
		t.Error("default threshold 10 must sit between warning and critical")
	}
}

// The live sources must work on a real Mac: these are what the guard reads.
func TestDarwinLiveSources(t *testing.T) {
	if _, err := platformPressure(); err != nil {
		t.Errorf("platformPressure: %v", err)
	}
	child := exec.Command("/bin/sleep", "30")
	if err := child.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	defer func() { _ = child.Process.Kill(); _ = child.Wait() }()
	procs, err := procinfo.Snapshot()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, p := range platformCandidates(procs, os.Getuid(), os.Getpid()) {
		found = found || p.PID == child.Process.Pid
	}
	if !found {
		t.Errorf("our child %d is not a candidate", child.Process.Pid)
	}
	if kb, err := procinfo.FootprintKB(child.Process.Pid); err != nil || kb <= 0 {
		t.Errorf("FootprintKB(child) = (%d, %v), want > 0", kb, err)
	}
}
