package agent

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"foci/internal/provider"
	"foci/internal/session"
	"foci/internal/tools"
	"foci/internal/workspace"
)

// The file that the guard writes for an oversized result is redacted: the
// agent is told to read it (#3584). Not parallel: the process has one redactor.
func TestGuardFileIsRedacted(t *testing.T) {
	const secret = "guard-Secret-3584"
	tools.SetRedactor(func(s string) string { return strings.ReplaceAll(s, secret, "[REDACTED]") })
	t.Cleanup(func() { tools.SetRedactor(nil) })

	var calls atomic.Int32
	client := newTestClient(func(*provider.MessageRequest) *provider.MessageResponse {
		if calls.Add(1) == 1 {
			return &provider.MessageResponse{ID: "1", Type: "message", Role: "assistant", StopReason: "tool_use",
				Content: []provider.ContentBlock{{Type: "tool_use", ID: "tu", Name: "leaky", Input: json.RawMessage(`{}`)}}}
		}
		return &provider.MessageResponse{ID: "2", Type: "message", Role: "assistant", StopReason: "end_turn", Content: provider.TextContent("Done.")}
	})
	registry := tools.NewRegistry()
	registry.Register(&tools.Tool{Name: "leaky", Parameters: json.RawMessage(`{"type":"object"}`),
		Execute: func(context.Context, json.RawMessage) (tools.ToolResult, error) {
			return tools.TextResult(strings.Repeat("x", 100) + secret), nil
		}})
	dir := t.TempDir()
	ag := &Agent{Client: client, Sessions: session.NewStore(t.TempDir()), Tools: registry, Bootstrap: workspace.NewBootstrap(t.TempDir(), []string{}),
		Model: "claude-haiku-4-5", MaxResultChars: 10, ToolResultTempDir: dir}
	if _, err := ag.hmTest(context.Background(), "test/iguardredact", "go"); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(dir, "tool-result-*"))
	if len(files) != 1 {
		t.Fatalf("files = %v, want one", files)
	}
	if b, err := os.ReadFile(files[0]); err != nil || string(b) != strings.Repeat("x", 100)+"[REDACTED]" {
		t.Errorf("the file holds %q, %v", b, err)
	}
}
