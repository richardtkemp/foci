package resources

import (
	"os"
	"strings"
	"testing"

	"foci/internal/procinfo"
)

func TestCleanCommand(t *testing.T) {
	g := &MemoryGuard{redact: func(s string) string { return strings.ReplaceAll(s, "known-value", redacted) }}
	for _, c := range []struct {
		argv []string
		want string
	}{
		{[]string{"node", "server.js", "--port", "80"}, "node server.js --port 80"},
		{[]string{"x", "a-known-value-b"}, "x a-[REDACTED]-b"},
		{[]string{"x", "--db-password", "two words", "run"}, "x --db-password [REDACTED] run"},
		{[]string{"x", "--api-key=abc def", "run"}, "x --api-key=[REDACTED] run"},
		{[]string{"env", "GITHUB_TOKEN=abc", "make"}, "env GITHUB_TOKEN=[REDACTED] make"},
		{[]string{"bash", "-c", "SECRET_KEY='a b' ./run --token abc; ls"}, "bash -c SECRET_KEY=[REDACTED] ./run --token [REDACTED] ls"},
		{[]string{"curl", "-H", "Authorization: Basic abc", "https://u:pw@host/x"}, "curl -H Authorization: [REDACTED] https://[REDACTED]@host/x"},
		{[]string{"curl", "-u", "me:pw", "host"}, "curl -u [REDACTED] host"},
		{[]string{"bash", "-c", `curl -u me:pw -d '{"password": "abc"}' host`}, `bash -c curl -u [REDACTED] -d '{"password": "[REDACTED]"}' host`},
		{[]string{"bash", "-c", "one\n  two"}, "bash -c one two"},
	} {
		if got := g.cleanCommand(c.argv); got != c.want {
			t.Errorf("cleanCommand(%q)\n got %q\nwant %q", c.argv, got, c.want)
		}
	}
	long := g.cleanCommand([]string{"claude", strings.Repeat("é", 1000)})
	if n := len([]rune(long)); n != maxCommandRunes+1 {
		t.Errorf("long command: %d runes, want %d and an ellipsis", n, maxCommandRunes)
	}
}

func TestSessionOf(t *testing.T) {
	procs := []procinfo.Proc{{PID: 10, PPID: 1}, {PID: 11, PPID: 10}, {PID: 12, PPID: 11}, {PID: 20, PPID: 1}}
	env := func(pid int, name string) (string, error) {
		if pid == 11 && name == "FOCI_SESSION_KEY" {
			return "cam/c1", nil
		}
		return "", nil
	}
	if got := sessionOf(12, procs, env); got != "cam/c1" {
		t.Errorf("sessionOf(child of the session's process) = %q, want cam/c1", got)
	}
	if got := sessionOf(20, procs, env); got != "" {
		t.Errorf("sessionOf(unrelated) = %q, want none", got)
	}
}

// The live sources behind describe must work on the host's own OS.
func TestDescribe_Live(t *testing.T) {
	wd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	got := (&MemoryGuard{}).describe(os.Getpid(), nil)
	if !strings.Contains(got, "; running for ") || !strings.Contains(got, "; command: ") || !strings.Contains(got, "; directory: ") || !strings.Contains(got, "/internal/resources") {
		t.Errorf("describe(self) = %q, want the test binary's age, command and directory %s", got, wd)
	}
}
