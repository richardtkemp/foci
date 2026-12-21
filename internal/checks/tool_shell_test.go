package checks

import (
	"bytes"
	"context"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"foci/internal/tools"
)

// buildFociCall builds the foci-call client the generated shell functions
// call, into a temp dir.
func buildFociCall(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			break
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod above the test")
		}
		dir = parent
	}
	out := t.TempDir()
	build := osexec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(out, "foci-call"), "foci/cmd/foci-call")
	build.Dir = dir
	if b, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build foci-call: %v\n%s", err, b)
	}
	return out
}

// TestToolThroughShell drives foci_check through the real path (generated
// shell function, foci-call, bridge, tool): add with two commands on
// separate lines, list, cancel by a bare id, and a refusal on stderr with a
// non-zero exit.
func TestToolThroughShell(t *testing.T) {
	for _, bin := range []string{"bash", "jq"} {
		if _, err := osexec.LookPath(bin); err != nil {
			t.Skipf("%s not available", bin)
		}
	}
	binDir := buildFociCall(t)
	h := newHarness(t, time.Hour)
	r := tools.NewRegistry()
	r.Register(NewTool(func() *Engine { return h.e }))
	bridge, err := tools.NewExecBridge(r, tools.WithSessionKey(context.Background(), "a/c1"))
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()
	run := func(command string) (string, string, error) {
		cmd := osexec.Command("bash", "-c", "source "+bridge.FuncsPath()+"; "+command)
		cmd.Env = append(os.Environ(), "FOCI_SOCK="+bridge.SockPath(), "PATH="+binDir+":"+os.Getenv("PATH"))
		var o, e bytes.Buffer
		cmd.Stdout, cmd.Stderr = &o, &e
		err := cmd.Run()
		return o.String(), e.String(), err
	}

	out, stderr, err := run(`foci_check add --title "deploy live" --due 2h --why "PR #3" --commands "$(printf 'curl -sf http://x\ntest -f /y')"`)
	if err != nil {
		t.Fatalf("add: %v\n%s", err, stderr)
	}
	if !strings.Contains(out, "armed") || !strings.Contains(out, "curl -sf http://x\ntest -f /y") {
		t.Fatalf("add output:\n%s", out)
	}
	all, _ := h.e.List()
	if len(all) != 1 || len(all[0].Commands) != 2 || all[0].SessionKey != "a/c1" || all[0].Why != "PR #3" {
		t.Fatalf("stored: %+v", all)
	}

	out, stderr, err = run(`foci_check list`)
	if err != nil || !strings.Contains(out, `"deploy live"`) || !strings.Contains(out, "armed, in") {
		t.Fatalf("list: %v\n%s%s", err, out, stderr)
	}

	out, stderr, err = run(`foci_check cancel ` + strconv.FormatInt(all[0].ID, 10))
	if err != nil || !strings.Contains(out, "Cancelled check") {
		t.Fatalf("cancel: %v\n%s%s", err, out, stderr)
	}

	out, stderr, err = run(`foci_check add --title x --due 1h --why y`)
	if err == nil || out != "" || !strings.Contains(stderr, "at least one command") {
		t.Fatalf("refusal: err=%v stdout=%q stderr=%q", err, out, stderr)
	}
}
