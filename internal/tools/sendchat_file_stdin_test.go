package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSendToChatFileDoesNotReadStdin is the #3336 repro. `foci_send_to_chat
// --file PATH` with no caption, from a CC Bash call, stalled 30 s and then
// warned "stdin was still open": the caption reader read stdin because --text
// was empty, and CC Bash leaves an inherited pipe open that nobody writes to.
// With a file given, the message is the file; the caption is optional and
// stdin is not read for it.
func TestSendToChatFileDoesNotReadStdin(t *testing.T) {
	t.Parallel()
	requireBashJq(t)
	binDir := buildFociCall(t)

	var (
		mu       sync.Mutex
		captured map[string]any
	)
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "send_to_chat",
		ExecExport: true,
		Positional: []string{"text"}, // matches NewSendToChatTool
		StdinParam: "text",           // matches NewSendToChatTool
		Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"file":{"type":"string","format":"filepath"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p map[string]any
			_ = json.Unmarshal(params, &p)
			mu.Lock()
			captured = p
			mu.Unlock()
			return TextResult("sent"), nil
		},
	})
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	// Subtests run serially: they share the bridge and the captured params.
	defer bridge.Close()

	attach := filepath.Join(t.TempDir(), "plan.md")
	if err := os.WriteFile(attach, []byte("# plan\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(t *testing.T, script string) (map[string]any, string, error, time.Duration) {
		t.Helper()
		mu.Lock()
		captured = nil
		mu.Unlock()
		cmd := osexec.Command("bash", "-c", fmt.Sprintf(
			"set -o pipefail -o nounset; shopt -s failglob; source %s\n%s", bridge.FuncsPath(), script))
		cmd.Env = append(os.Environ(),
			"FOCI_SOCK="+bridge.SockPath(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
		)
		start := time.Now()
		out, err := cmd.CombinedOutput()
		el := time.Since(start)
		mu.Lock()
		defer mu.Unlock()
		return captured, string(out), err, el
	}

	// The ticket's shape: an inherited pipe whose writer never writes nor
	// closes. FOCI_STDIN_WAIT/GUARD_WAIT are set high, so a read of any kind
	// shows as a multi-second stall rather than hiding inside a small bound.
	t.Run("inherited never-written pipe", func(t *testing.T) {
		p, out, err, el := run(t, fmt.Sprintf(
			"export FOCI_STDIN_WAIT=6 FOCI_STDIN_GUARD_WAIT=6\n"+
				"__d=$(mktemp -d); mkfifo \"$__d/f\"\n"+
				"sleep 20 > \"$__d/f\" 2>/dev/null &\n"+
				"foci_send_to_chat --file %q <\"$__d/f\"; __rc=$?\n"+
				"rm -rf \"$__d\"\n"+
				"exit $__rc", attach))
		if err != nil {
			t.Fatalf("send failed: %v\n%s", err, out)
		}
		if el > 3*time.Second {
			t.Errorf("send took %v: stdin was read although --file was given\n%s", el, out)
		}
		if strings.Contains(out, "warning") {
			t.Errorf("unexpected warning\n%s", out)
		}
		if p["file"] != attach {
			t.Errorf("file = %v, want %q", p["file"], attach)
		}
		if v, ok := p["text"]; ok && v != "" {
			t.Errorf("text = %q, want none", v)
		}
	})

	// Piped content beside --file is not the caption any more. It is not
	// dropped silently: when it is visibly there, a warning names the flags
	// that do use it. The file still goes.
	t.Run("piped content beside --file warns", func(t *testing.T) {
		p, out, err, _ := run(t, fmt.Sprintf(
			"__d=$(mktemp -d); printf 'cap' > \"$__d/in\"\n"+
				"foci_send_to_chat --file %q <\"$__d/in\"; __rc=$?\n"+
				"rm -rf \"$__d\"\n"+
				"exit $__rc", attach))
		if err != nil {
			t.Fatalf("send failed: %v\n%s", err, out)
		}
		if !strings.Contains(out, "ignored") || !strings.Contains(out, "--file -") {
			t.Errorf("no ignored-stdin warning naming --file -\n%s", out)
		}
		if p["file"] != attach {
			t.Errorf("file = %v, want %q", p["file"], attach)
		}
		if v, ok := p["text"]; ok && v != "" {
			t.Errorf("text = %q, want none (stdin is not the caption beside --file)", v)
		}
	})

	// Controls: an empty stdin and an explicit caption change nothing; with no
	// file, stdin is still the body.
	t.Run("empty stdin, no warning", func(t *testing.T) {
		p, out, err, _ := run(t, fmt.Sprintf("foci_send_to_chat --file %q </dev/null", attach))
		if err != nil || strings.Contains(out, "warning") || p["file"] != attach {
			t.Errorf("err=%v params=%v\n%s", err, p, out)
		}
	})
	t.Run("caption with --file", func(t *testing.T) {
		p, out, err, _ := run(t, fmt.Sprintf("foci_send_to_chat 'the caption' --file %q </dev/null", attach))
		if err != nil || p["text"] != "the caption" || p["file"] != attach {
			t.Errorf("err=%v params=%v\n%s", err, p, out)
		}
	})
	t.Run("no file: stdin is the body", func(t *testing.T) {
		p, out, err, _ := run(t, "printf 'piped body' | foci_send_to_chat")
		if err != nil || p["text"] != "piped body" {
			t.Errorf("err=%v params=%v\n%s", err, p, out)
		}
	})
}
