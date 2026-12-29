package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"foci/internal/provider"
	"foci/internal/tempdir"
)

// The process has one redactor, so the tests here are not parallel.
const listedSecret = "vault-Secret-3584"

func withListedSecret(t *testing.T) {
	t.Helper()
	SetRedactor(func(s string) string { return strings.ReplaceAll(s, listedSecret, "[REDACTED]") })
	t.Cleanup(func() { SetRedactor(nil) })
}

func toolOf(run func() (ToolResult, error)) *Tool {
	return &Tool{Name: "leaky", ExecExport: true, Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(context.Context, json.RawMessage) (ToolResult, error) { return run() }}
}

// Every tool's result, error, panic and result file loses the values of the
// list, and nothing else.
func TestToolCallRedacts(t *testing.T) {
	withListedSecret(t)
	call := func(run func() (ToolResult, error)) (ToolResult, error) {
		return toolOf(run).Call(context.Background(), nil)
	}
	r, _ := call(func() (ToolResult, error) {
		return ToolResult{Text: "a " + listedSecret, ExtraBlocks: []provider.ContentBlock{{Type: "text", Text: "b " + listedSecret}}}, nil
	})
	if r.Text != "a [REDACTED]" || r.ExtraBlocks[0].Text != "b [REDACTED]" {
		t.Errorf("result = %+v", r)
	}
	if _, err := call(func() (ToolResult, error) { return ToolResult{}, fmt.Errorf("no %s", listedSecret) }); err == nil || err.Error() != "no [REDACTED]" {
		t.Errorf("error = %v", err)
	}
	if _, err := call(func() (ToolResult, error) { return ToolResult{}, fmt.Errorf("x: %w", os.ErrNotExist) }); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("an error without a secret lost its cause: %v", err)
	}
	if _, err := call(func() (ToolResult, error) { panic(listedSecret) }); err == nil || strings.Contains(err.Error(), listedSecret) {
		t.Errorf("panic = %v", err)
	}
	// A picture's data can hold a short value by chance.
	if r, _ := call(func() (ToolResult, error) { return ToolResult{Text: listedSecret, Image: true}, nil }); r.Text != listedSecret {
		t.Errorf("a picture was changed: %q", r.Text)
	}

	path := filepath.Join(t.TempDir(), "spill.tmp")
	write := func() {
		if err := os.WriteFile(path, []byte("full "+listedSecret), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	spilled := func() (ToolResult, error) { return ToolResult{Text: "head", ResultFile: path}, nil }
	write()
	if r, err := call(spilled); err != nil || r.ResultFile != path {
		t.Fatalf("result = %+v, %v", r, err)
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "full [REDACTED]" {
		t.Errorf("result file = %q, %v", b, err)
	}
	// A file that cannot be redacted is handed to nobody.
	write()
	if err := os.WriteFile(path+".scrub", nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if r, err := call(spilled); err == nil || r.ResultFile != "" {
		t.Errorf("result = %+v, %v, want an error", r, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Errorf("the raw file is still there: %v", err)
	}
}

// The exec bridge, which is how a delegated backend calls foci_* functions,
// gives out redacted text, errors and oversize files.
func TestExecBridgeRedacts(t *testing.T) {
	withListedSecret(t)
	line := listedSecret + " " + strings.Repeat("x", 100) + "\n"
	reg := NewRegistry()
	add := func(name string, run func() (ToolResult, error)) {
		tool := toolOf(run)
		tool.Name = name
		reg.Register(tool)
	}
	add("text", func() (ToolResult, error) { return TextResult(line), nil })
	add("fails", func() (ToolResult, error) { return ToolResult{}, errors.New(line) })
	add("huge", func() (ToolResult, error) { return TextResult(strings.Repeat(line, 20000)), nil })
	bridge, err := NewExecBridge(reg, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	for _, request := range []string{`{"tool":"text"}`, `{"tool":"text","hints":{"format":"json"}}`, `{"tool":"fails"}`} {
		result, failure := callBridge(t, bridge.SockPath(), request)
		if got := result + failure; strings.Contains(got, listedSecret) || !strings.Contains(got, "[REDACTED]") {
			t.Errorf("%s gave %q", request, got)
		}
	}
	before, _ := filepath.Glob(filepath.Join(tempdir.Dir(), "foci-spill-*.tmp"))
	if result, failure := callBridge(t, bridge.SockPath(), `{"tool":"huge"}`); strings.Contains(result+failure, listedSecret) {
		t.Error("the preview of the oversize file holds the secret")
	}
	after, _ := filepath.Glob(filepath.Join(tempdir.Dir(), "foci-spill-*.tmp"))
	seen := 0
	for _, f := range after {
		if strings.Contains(strings.Join(before, "\n"), f) {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil || !strings.HasPrefix(string(b), "[REDACTED] xxx") {
			continue
		}
		seen++
		if strings.Contains(string(b), listedSecret) {
			t.Error("the oversize file holds the secret")
		}
		_ = os.Remove(f)
	}
	if seen != 1 {
		t.Errorf("found %d redacted oversize files, want 1", seen)
	}
}

// A result that comes later does not go through Tool.Call.
func TestAsyncNotifierRedacts(t *testing.T) {
	withListedSecret(t)
	var got []string
	n := NewAsyncNotifier(func(_, message, _, _ string, _ *AgentOrigin) { got = append(got, message) })
	n.InjectToAgent("s", "a "+listedSecret, "", "async_notify")
	n.InjectToAgentThen("s", "b "+listedSecret, "async_notify", nil)
	n.WithDeliverThen(func(_, message, _ string, _ func(), _ func(bool)) { got = append(got, message) })
	n.InjectToAgentThen("s", "c "+listedSecret, "async_notify", nil)
	if s := strings.Join(got, ","); s != "a [REDACTED],b [REDACTED],c [REDACTED]" {
		t.Errorf("delivered %q", s)
	}
}
