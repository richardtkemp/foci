//go:build linux || darwin

package procinfo

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
)

// FootprintKB must follow what a process really holds: this one's grows by
// about the size of a buffer it fills.
func TestFootprintKB_Live(t *testing.T) {
	before, err := FootprintKB(os.Getpid())
	if err != nil || before <= 0 {
		t.Fatalf("FootprintKB(self) = (%d, %v), want > 0", before, err)
	}
	const mb = 64
	buf := make([]byte, mb<<20)
	for i := range buf {
		buf[i] = byte(i * 7)
	}
	after, err := FootprintKB(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if grew := (after - before) / 1024; grew < mb*3/4 || grew > mb*2 {
		t.Errorf("footprint grew by %d MB after filling %d MB (%d -> %d kB)", grew, mb, before, after)
	}
	runtime.KeepAlive(buf)
	if _, err := FootprintKB(1 << 30); err == nil {
		t.Error("no such process: want an error")
	}
}

// Cwd and EnvValue of a child, so neither can pass by reading this process.
// The child is this test again: it says it is up, then waits for its stdin to
// close.
func TestCwdAndEnvValue_Live(t *testing.T) {
	if os.Getenv("PROCINFO_HELPER") != "" {
		_, _ = os.Stdout.WriteString("x")
		_, _ = os.Stdin.Read(make([]byte, 1))
		return
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	child := exec.Command(self, "-test.run=^TestCwdAndEnvValue_Live$")
	child.Dir = dir
	child.Env = append(os.Environ(), "PROCINFO_HELPER=wait here")
	in, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	out, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = in.Close(); _ = child.Wait() }()
	if _, err := out.Read(make([]byte, 1)); err != nil { // the child runs its own program now
		t.Fatal(err)
	}
	if got, err := Cwd(child.Process.Pid); err != nil || got != dir {
		t.Errorf("Cwd = (%q, %v), want %q", got, err, dir)
	}
	if got, err := EnvValue(child.Process.Pid, "PROCINFO_HELPER"); err != nil || got != "wait here" {
		t.Errorf("EnvValue = (%q, %v), want %q", got, err, "wait here")
	}
	if got, err := EnvValue(child.Process.Pid, "PROCINFO_NOT_SET"); err != nil || got != "" {
		t.Errorf("EnvValue(unset) = (%q, %v), want empty", got, err)
	}
}
