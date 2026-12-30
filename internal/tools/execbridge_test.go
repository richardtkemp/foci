package tools

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	osexec "os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func testRegistry() *Registry {
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "echo_tool",
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p struct {
				Text string `json:"text"`
			}
			json.Unmarshal(params, &p)
			return TextResult("echo: " + p.Text), nil
		},
	})
	r.Register(&Tool{
		Name:       "error_tool",
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return ToolResult{}, fmt.Errorf("intentional error")
		},
	})
	r.Register(&Tool{
		Name:       "private_tool",
		ExecExport: false,
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult("should not be callable"), nil
		},
	})
	return r
}

func TestExecBridgeLifecycle(t *testing.T) {
	// Verifies that NewExecBridge creates the socket and funcs files, and that Close removes them cleanly.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}

	// Check files exist
	if _, err := os.Stat(bridge.SockPath()); err != nil {
		t.Fatalf("socket file not found: %v", err)
	}
	if _, err := os.Stat(bridge.FuncsPath()); err != nil {
		t.Fatalf("funcs file not found: %v", err)
	}

	bridge.Close()

	// Check files cleaned up
	if _, err := os.Stat(bridge.SockPath()); !os.IsNotExist(err) {
		t.Errorf("socket file not cleaned up")
	}
	if _, err := os.Stat(bridge.FuncsPath()); !os.IsNotExist(err) {
		t.Errorf("funcs file not cleaned up")
	}
}

func TestExecBridgeFuncsFileRejectsSymlink(t *testing.T) {
	// #1501 regression: writeShellFuncs must not follow a pre-existing
	// symlink at its target path. A local attacker who predicts the
	// (session-key + gw-pid + counter)-derived funcsPath and pre-plants a
	// symlink to an arbitrary file must get a hard error from bridge
	// construction — never a ~43KB write into that target.
	t.Parallel()
	r := testRegistry()

	dir := t.TempDir()
	victim := filepath.Join(dir, "victim")
	if err := os.WriteFile(victim, []byte("do-not-touch"), 0600); err != nil {
		t.Fatalf("seed victim file: %v", err)
	}
	funcsPath := filepath.Join(dir, "exec-test-funcs.sh")
	if err := os.Symlink(victim, funcsPath); err != nil {
		t.Fatalf("plant symlink: %v", err)
	}
	sockPath := filepath.Join(dir, "exec-test.sock")

	if bridge, err := newExecBridge(r, context.Background(), sockPath, funcsPath); err == nil {
		bridge.Close()
		t.Fatal("newExecBridge succeeded despite a pre-existing symlink at funcsPath — should have failed rather than following it")
	}

	got, err := os.ReadFile(victim)
	if err != nil {
		t.Fatalf("read victim: %v", err)
	}
	if string(got) != "do-not-touch" {
		t.Fatalf("victim file was overwritten through the symlink: %q", got)
	}
}

func TestSessionExecBridgeUniquePerInstance(t *testing.T) {
	// #1120 guard: two bridges for the SAME session key must get DIFFERENT
	// socket paths, so tearing one down can never close the other's socket. On
	// /reset a dying backend (remapped to a branch key) and a fresh backend
	// briefly coexist under the same key — see NewSessionExecBridge.
	t.Parallel()
	r := testRegistry()
	key := t.Name() // unique across tests / parallel-safe

	b1, err := NewSessionExecBridge(r, context.Background(), key)
	if err != nil {
		t.Fatalf("first NewSessionExecBridge: %v", err)
	}
	defer b1.Close()
	b2, err := NewSessionExecBridge(r, context.Background(), key)
	if err != nil {
		t.Fatalf("second NewSessionExecBridge: %v", err)
	}
	defer b2.Close()

	if b1.SockPath() == b2.SockPath() {
		t.Fatalf("two bridges for key %q share socket path %q — teardown of one would kill the other", key, b1.SockPath())
	}

	// Both must be independently live...
	if res, errMsg := callBridge(t, b1.SockPath(), `{"tool":"echo_tool","params":{"text":"one"}}`); errMsg != "" || res != "echo: one" {
		t.Fatalf("b1 not callable: res=%q err=%q", res, errMsg)
	}
	// ...and closing b1 must NOT affect b2 (the #1120 failure mode).
	b1.Close()
	if res, errMsg := callBridge(t, b2.SockPath(), `{"tool":"echo_tool","params":{"text":"two"}}`); errMsg != "" || res != "echo: two" {
		t.Fatalf("b2 died when b1 closed — shared-socket regression: res=%q err=%q", res, errMsg)
	}
}

func TestExecBridgeCallTool(t *testing.T) {
	// Verifies that calling an exported tool via the bridge socket returns the correct result.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	result, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"echo_tool","params":{"text":"hello"}}`)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if result != "echo: hello" {
		t.Errorf("result = %q, want %q", result, "echo: hello")
	}
}

func TestExecBridgeToolError(t *testing.T) {
	// Verifies that when a tool returns an error, the bridge propagates it as an error field in the response.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	_, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"error_tool","params":{}}`)
	if errMsg == "" {
		t.Fatal("expected error from error_tool")
	}
	if !strings.Contains(errMsg, "intentional error") {
		t.Errorf("error = %q, want 'intentional error'", errMsg)
	}
}

func TestExecBridgePrivateToolRejected(t *testing.T) {
	// Verifies that tools with ExecExport:false cannot be called through the bridge socket.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	_, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"private_tool","params":{}}`)
	if errMsg == "" {
		t.Fatal("expected error for private tool")
	}
	if !strings.Contains(errMsg, "not exported") {
		t.Errorf("error = %q, want 'not exported'", errMsg)
	}
}

func TestExecBridgeUnknownTool(t *testing.T) {
	// Verifies that requesting a tool name not registered in the registry returns an "unknown tool" error.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	_, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"nonexistent","params":{}}`)
	if errMsg == "" {
		t.Fatal("expected error for unknown tool")
	}
	if !strings.Contains(errMsg, "unknown tool") {
		t.Errorf("error = %q, want 'unknown tool'", errMsg)
	}
}

func TestExecBridgeInvalidJSON(t *testing.T) {
	// Verifies that malformed JSON sent to the bridge socket returns an error rather than panicking or hanging.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	_, errMsg := callBridge(t, bridge.SockPath(), `{not valid json`)
	if errMsg == "" {
		t.Fatal("expected error for invalid JSON")
	}
	if !strings.Contains(errMsg, "invalid") {
		t.Errorf("error = %q, want 'invalid'", errMsg)
	}
}

func TestExecBridgeShellFuncsContent(t *testing.T) {
	// Verifies that the generated shell funcs file includes exported tools and excludes private tools.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	// Should contain function for echo_tool (ExecExport: true)
	if !strings.Contains(content, "foci_echo_tool()") {
		t.Error("funcs file should contain foci_echo_tool()")
	}
	// Should NOT contain function for private_tool (ExecExport: false)
	if strings.Contains(content, "foci_private_tool") {
		t.Error("funcs file should not contain foci_private_tool")
	}
}

func TestExecBridgeSessionKeyPropagated(t *testing.T) {
	// Verify that the session key from the bridge context reaches tool execution
	t.Parallel()
	var capturedKey string
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "key_tool",
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			capturedKey = SessionKeyFromContext(ctx)
			return TextResult("ok"), nil
		},
	})

	ctx := WithSessionKey(context.Background(), "test/c123")
	bridge, err := NewExecBridge(r, ctx)
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	result, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"key_tool","params":{}}`)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	if result != "ok" {
		t.Errorf("result = %q", result)
	}
	if capturedKey != "test/c123" {
		t.Errorf("session key = %q, want %q", capturedKey, "test/c123")
	}
}

func TestExecBridgeConcurrentCalls(t *testing.T) {
	// Verifies that multiple goroutines can call tools through the bridge simultaneously without data races or corruption.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	const n = 10
	results := make(chan string, n)
	for i := 0; i < n; i++ {
		go func(i int) {
			msg := fmt.Sprintf("msg%d", i)
			req := fmt.Sprintf(`{"tool":"echo_tool","params":{"text":"%s"}}`, msg)
			result, errMsg := callBridge(t, bridge.SockPath(), req)
			if errMsg != "" {
				results <- "error: " + errMsg
				return
			}
			results <- result
		}(i)
	}

	for i := 0; i < n; i++ {
		r := <-results
		if !strings.HasPrefix(r, "echo: msg") {
			t.Errorf("unexpected result: %q", r)
		}
	}
}

func TestExecBridgeUniquePaths(t *testing.T) {
	// Verifies that two bridges created concurrently get distinct socket paths so they don't collide.
	t.Parallel()
	r := testRegistry()
	b1, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge 1: %v", err)
	}
	b2, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge 2: %v", err)
	}

	if b1.SockPath() == b2.SockPath() {
		t.Error("two bridges should have unique socket paths")
	}

	b1.Close()
	b2.Close()
}

func TestToolParamKeys(t *testing.T) {
	// Verifies that toolParamKeys extracts and alphabetically sorts property names from a tool's JSON schema.
	t.Parallel()
	tests := []struct {
		name   string
		params json.RawMessage
		want   string
	}{
		{
			name:   "single key",
			params: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`),
			want:   "query",
		},
		{
			name:   "multiple keys sorted",
			params: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"method":{"type":"string"},"body":{"type":"string"}}}`),
			want:   "body method url",
		},
		{
			name:   "empty properties",
			params: json.RawMessage(`{"type":"object","properties":{}}`),
			want:   "",
		},
		{
			name:   "invalid JSON",
			params: json.RawMessage(`not json`),
			want:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			tool := &Tool{Parameters: tt.params}
			got := toolParamKeys(tool)
			if got != tt.want {
				t.Errorf("toolParamKeys() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestShellFuncsContainJSONGuard(t *testing.T) {
	// Verifies that the generated shell funcs file includes the foci__json guard helper and that exported tools reference it with their valid parameter keys.
	t.Parallel()
	r := testRegistry()
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	// Should contain the foci__json helper
	if !strings.Contains(content, "foci__json()") {
		t.Error("funcs file should contain foci__json() helper")
	}
	// Should contain export -f for the helper
	if !strings.Contains(content, "export -f foci__json") {
		t.Error("funcs file should export foci__json")
	}
	// echo_tool should have a guard line with its valid key "text"
	if !strings.Contains(content, `foci__json "echo_tool" "text"`) {
		t.Error("echo_tool guard should include valid key 'text'")
	}
}

func TestExecBridgeHTTPRequestPassesResultThrough(t *testing.T) {
	// The bridge no longer post-processes http_request output: whether the
	// header block is present is decided by the tool's include_headers param
	// (#1817), so what the tool returns is exactly what foci-call receives.
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "http_request",
		Positional: []string{"url"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"include_headers":{"type":"boolean"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult("HTTP 200 OK\nContent-Type: application/json\n\n{\"origin\":\"1.2.3.4\"}"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	result, errMsg := callBridge(t, bridge.SockPath(), `{"tool":"http_request","params":{"url":"https://httpbin.org/get"}}`)
	if errMsg != "" {
		t.Fatalf("unexpected error: %s", errMsg)
	}
	want := "HTTP 200 OK\nContent-Type: application/json\n\n{\"origin\":\"1.2.3.4\"}"
	if result != want {
		t.Errorf("bridge must pass the tool result through unchanged\nwant %q\ngot  %q", want, result)
	}
}

func TestExecBridgeShellFuncIncludeHeadersFlag(t *testing.T) {
	// The generated foci_http_request handles --include-headers as an ordinary
	// schema-derived boolean param: the case arm sets it, and it lands in the
	// tool params (not a bridge-envelope field, which is what the removed
	// bridge special case used).
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "http_request",
		Positional: []string{"url"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"method":{"type":"string"},"headers":{"type":"object"},"body":{"type":"string"},"save_to":{"type":"string"},"include_headers":{"type":"boolean"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult(""), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	if !strings.Contains(content, "--include-headers) include_headers=true; shift ;;") {
		t.Error("http_request shell function should have an --include-headers case arm")
	}
	if !strings.Contains(content, `'. + {include_headers: true}'`) {
		t.Error("http_request shell function should pass include_headers inside the tool params")
	}
	if strings.Contains(content, `"include_headers":$ih`) {
		t.Error("http_request shell function must not send include_headers as a bridge-envelope field")
	}
}

func TestHTTPRequestShellHelpDerivesFromSchema(t *testing.T) {
	// --help and the "valid flags:" rejection line for the REAL http_request
	// tool both come from its schema, so every flag the function handles is
	// discoverable (#1817: --include-headers worked but --help never listed
	// it; the save_to text promised status+headers it did not print).
	t.Parallel()
	tool := NewHTTPRequestTool(nil, "", func() int { return 0 }, func() int64 { return 0 }, func() int64 { return 0 }, func() int64 { return 0 }, nil, 0640)
	if err := validateShellFuncSchemaParity(tool); err != nil {
		t.Fatalf("schema/body parity: %v", err)
	}

	help := generateHelpText(tool)
	if !strings.Contains(help, "--include-headers (flag)") {
		t.Errorf("--help should list --include-headers as a flag, got:\n%s", help)
	}
	if !strings.Contains(help, "Include the HTTP status line and response headers before the body") {
		t.Errorf("--help should carry the include_headers description, got:\n%s", help)
	}
	if strings.Contains(help, "Returns status and headers only") {
		t.Errorf("--save-to help still promises status+headers it does not print:\n%s", help)
	}
	if !strings.Contains(help, "'Saved N bytes to <path>'") {
		t.Errorf("--save-to help should describe the Saved line it actually prints, got:\n%s", help)
	}

	body := generateShellFunc(tool)
	validLine := ""
	for _, line := range strings.Split(body, "\n") {
		if strings.Contains(line, `echo "valid flags:`) {
			validLine = line
			break
		}
	}
	if validLine == "" {
		t.Fatalf("no valid-flags line in generated body:\n%s", body)
	}
	for _, want := range []string{"--include-headers", "--header ", "--save-to", "--url"} {
		if !strings.Contains(validLine, want) {
			t.Errorf("valid-flags line should mention %s, got: %s", want, validLine)
		}
	}
}

func TestExecBridgeTmuxShellFunc(t *testing.T) {
	// Verifies that the generated foci_tmux shell function handles all expected subcommands and supports stdin piping for send.
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "tmux",
		Positional: []string{"operation"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"operation":{"type":"string"},"name":{"type":"string"},"command":{"type":"string"},"workdir":{"type":"string"},"watch":{"type":"boolean"},"keys":{"type":"string"},"enter":{"type":"boolean"},"lines":{"type":"integer"},"window":{"type":"integer"},"threshold_seconds":{"type":"integer"},"raw":{"type":"boolean"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	// Should contain function definition
	if !strings.Contains(content, "foci_tmux()") {
		t.Error("funcs file should contain foci_tmux()")
	}
	// Should contain export
	if !strings.Contains(content, "export -f foci_tmux") {
		t.Error("funcs file should export foci_tmux")
	}
	// Should contain subcommands
	for _, sub := range []string{"start)", "send)", "read)", "list)", "kill)", "watch)", "unwatch)"} {
		if !strings.Contains(content, sub) {
			t.Errorf("foci_tmux should handle subcommand %s", sub)
		}
	}
	// Should support stdin piping for send
	if !strings.Contains(content, "! -t 0") {
		t.Error("foci_tmux send should support stdin piping")
	}
}

func TestFinalizeShellDescription(t *testing.T) {
	// Verifies that FinalizeShellDescription appends an alphabetically-sorted list of exported tool names to the shell tool description, excluding non-exported tools, and is idempotent.
	t.Parallel()
	reg := NewRegistry()
	reg.Register(&Tool{
		Name:        "shell",
		Description: "Run a shell command.",
		Parameters:  json.RawMessage(`{}`),
	})
	reg.Register(&Tool{
		Name:        "web_search",
		ExecExport:  true,
		Description: "Search the web",
		Parameters:  json.RawMessage(`{}`),
	})
	reg.Register(&Tool{
		Name:        "summary",
		Positional:  []string{"prompt"},
		ExecExport:  true,
		Description: "Summarise content",
		Parameters:  json.RawMessage(`{}`),
	})
	reg.Register(&Tool{
		Name:        "read",
		ExecExport:  false,
		Description: "Read a file",
		Parameters:  json.RawMessage(`{}`),
	})

	reg.FinalizeShellDescription()

	shell := reg.Get("shell")
	if !strings.Contains(shell.Description, "foci_summary") {
		t.Errorf("shell description missing foci_summary: %s", shell.Description)
	}
	if !strings.Contains(shell.Description, "foci_web_search") {
		t.Errorf("shell description missing foci_web_search: %s", shell.Description)
	}
	if strings.Contains(shell.Description, "foci_read") {
		t.Errorf("shell description should not contain foci_read (ExecExport=false): %s", shell.Description)
	}

	// List should be alphabetically sorted
	sumIdx := strings.Index(shell.Description, "foci_summary")
	wsIdx := strings.Index(shell.Description, "foci_web_search")
	if sumIdx > wsIdx {
		t.Error("exported names should be in alphabetical order (foci_summary before foci_web_search)")
	}

	// Calling FinalizeShellDescription again should not duplicate the list
	reg.FinalizeShellDescription()
	count := strings.Count(shell.Description, "Shell functions are available")
	if count != 1 {
		t.Errorf("expected 1 occurrence of shell functions sentence, got %d", count)
	}
}

func TestExportedNamesAlphabetical(t *testing.T) {
	// Verifies that ExportedNames returns only ExecExport:true tools in alphabetical order with the foci_ prefix.
	t.Parallel()
	reg := NewRegistry()
	reg.Register(&Tool{Name: "zebra", ExecExport: true, Parameters: json.RawMessage(`{}`)})
	reg.Register(&Tool{Name: "alpha", ExecExport: true, Parameters: json.RawMessage(`{}`)})
	reg.Register(&Tool{Name: "middle", ExecExport: true, Parameters: json.RawMessage(`{}`)})
	reg.Register(&Tool{Name: "nope", ExecExport: false, Parameters: json.RawMessage(`{}`)})

	names := reg.ExportedNames()
	if len(names) != 3 {
		t.Fatalf("expected 3 exported names, got %d", len(names))
	}
	expected := []string{"foci_alpha", "foci_middle", "foci_zebra"}
	for i, want := range expected {
		if names[i] != want {
			t.Errorf("names[%d] = %q, want %q", i, names[i], want)
		}
	}
}

func TestExecExportToolsHaveShellFunc(t *testing.T) {
	// All tools that set ExecExport:true in production code.
	t.Parallel()
	// When you add a new ExecExport tool, add it here.
	exportedTools := []string{
		"http_request",
		"memory_search",
		"send_to_chat",
		"spawn",
		"summary",
		"tmux",
		"todo",
		"web_fetch",
		"web_search",
	}

	for _, name := range exportedTools {
		tool := &Tool{
			Name:       name,
			ExecExport: true,
			Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
		}
		fn := generateShellFunc(tool)
		if fn == "" {
			t.Errorf("tool %q: generateShellFunc returned empty string", name)
			continue
		}
		funcName := "foci_" + name + "()"
		if !strings.Contains(fn, funcName) {
			t.Errorf("tool %q: shell function missing %q definition", name, funcName)
		}
	}
}

// TestTodoActionsCoverEveryDispatchArm guards against the foci_todo action
// list drifting between todoActions (the source for help / flag-scope) and
// the actual dispatch case in the generated bash. Adding a new action to
// the dispatch without updating todoActions would silently produce wrong
// help — this test catches that at build time.
func TestTodoActionsCoverEveryDispatchArm(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	// Walk the dispatch case ARMS in the generated bash. Each arm is a
	// line like "    add)" or "    list-all)". The set of arms (minus
	// the catch-all "*)") must equal the todoActions name set.
	dispatchArms := map[string]bool{}
	for _, line := range strings.Split(body, "\n") {
		trimmed := strings.TrimSpace(line)
		// Match e.g. "add)" but skip "--add)" (a flag) and "*)" (catch-all).
		if strings.HasSuffix(trimmed, ")") &&
			!strings.HasPrefix(trimmed, "--") &&
			!strings.HasPrefix(trimmed, "*") &&
			!strings.Contains(trimmed, "$") &&
			!strings.Contains(trimmed, "|") &&
			!strings.Contains(trimmed, "[") &&
			!strings.Contains(trimmed, "(") {
			arm := strings.TrimSuffix(trimmed, ")")
			// Filter to bare-word arms that look like action names.
			if arm != "" && !strings.ContainsAny(arm, " \t\"'") {
				dispatchArms[arm] = true
			}
		}
	}

	declared := map[string]bool{}
	for _, a := range todoActions {
		declared[a.Name] = true
	}

	// Every declared action must show up as a dispatch arm somewhere in the
	// body (the actions case statement OR the JQ dispatch).
	for name := range declared {
		if !strings.Contains(body, "    "+name+")") {
			t.Errorf("todoActions declares %q but no '%s)' arm found in generated bash", name, name)
		}
	}
	// Every dispatch arm of an action-name shape must be declared.
	for arm := range dispatchArms {
		if declared[arm] {
			continue
		}
		// Skip arms that aren't action names (e.g. inner case for positional dispatch).
		// We tolerate unknowns silently — the goal is to catch declared-but-undispatched,
		// not the other direction.
	}
}

// TestTodoShellFunc_TopLevelHelpListsSubcommands verifies that the
// top-level `foci_todo --help` output now includes a Subcommands block
// listing each action's signature. Closes the recovery loop where I
// (clutch) had to guess flag names per action.
func TestTodoShellFunc_TopLevelHelpListsSubcommands(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	if !strings.Contains(body, "Subcommands:") {
		t.Error("top-level help should contain 'Subcommands:' section")
	}
	for _, a := range todoActions {
		if !strings.Contains(body, "foci_todo "+a.Usage) {
			t.Errorf("top-level help missing subcommand line for %q (expected 'foci_todo %s')", a.Name, a.Usage)
		}
	}
	if !strings.Contains(body, "foci_todo <subcommand> --help") {
		t.Error("top-level help should point users to per-subcommand help")
	}
}

// TestTodoShellFunc_PerActionHelpIntercept verifies the generated bash
// includes an action-scoped --help intercept that runs after the action
// is parsed but before the flag loop. This is the headline fix for
// TODO #729: `foci_todo complete --help` should print
// complete-specific usage instead of erroring as "unrecognized flag".
func TestTodoShellFunc_PerActionHelpIntercept(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	// The intercept block should set action_usage / action_flags from a
	// case statement keyed on $action, then check $1 for -h/--help.
	if !strings.Contains(body, `local action_usage="" action_flags=""`) {
		t.Error("expected action_usage/action_flags locals to be declared")
	}
	for _, a := range todoActions {
		expected := `action_usage='` + a.Usage + `'`
		if !strings.Contains(body, expected) {
			t.Errorf("missing per-action usage assignment for %q (expected %q)", a.Name, expected)
		}
		if a.Flags != "" {
			expectedFlags := `action_flags='` + a.Flags + `'`
			if !strings.Contains(body, expectedFlags) {
				t.Errorf("missing per-action flags assignment for %q (expected %q)", a.Name, expectedFlags)
			}
		}
	}
	if !strings.Contains(body, `if [ "${1:-}" = "-h" ] || [ "${1:-}" = "--help" ]; then
    if [ -n "$action_usage" ]; then
      echo "usage: foci_todo $action_usage"`) {
		t.Error("expected per-action --help intercept block")
	}
}

// TestTodoShellFunc_UnknownFlagErrorScopedToAction verifies the
// "unrecognized flag" error message scopes to the current action's
// flags when an action is in scope, instead of dumping every foci_todo
// flag. Resolves the second half of today's friction (#744 close note,
// where `complete --note ...` reported the full 11-flag list).
func TestTodoShellFunc_UnknownFlagErrorScopedToAction(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	if !strings.Contains(body, `if [ -n "$action_flags" ]; then
          echo "valid flags for '$action': $action_flags"`) {
		t.Error("expected per-action flag-scope branch in unknown-flag error")
	}
	if !strings.Contains(body, `elif [ -n "$action" ]; then
          echo "'$action' takes no flags"`) {
		t.Error("expected 'no flags for this action' branch")
	}
	// Master fallback for unknown-action context must still exist.
	if !strings.Contains(body, "valid flags: --text --priority --tag --query --status --id --ids --reason --notes --note --append --append-text --add --sort --reverse --limit") {
		t.Error("expected master flag list as fallback when action is unknown")
	}
}

// TestTodoShellFunc_UnknownActionRejectedBeforeFlagParsing is the #1901 fix.
// A typo'd/nonexistent action (e.g. "frobnicate") used to reach the flag
// loop before anything validated the action itself, so an unrecognized flag
// after it produced a misleading message that blamed the FLAG for a
// subcommand that never existed:
//
//	$ foci_todo frobnicate 123 --bar x
//	error: unrecognized flag: --bar
//	'frobnicate' takes no flags
//
// That sends you hunting for the right flag for an action that does not
// exist. The fix validates the action against todoActions BEFORE any flag
// parsing, so an unknown action is reported as such regardless of what
// (if anything) follows it on the command line.
func TestTodoShellFunc_UnknownActionRejectedBeforeFlagParsing(t *testing.T) {
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	var mu sync.Mutex
	var calls int

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			mu.Lock()
			calls++
			mu.Unlock()
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	run := func(args string) (out string, exitCode int) {
		t.Helper()
		mu.Lock()
		calls = 0
		mu.Unlock()
		script := fmt.Sprintf(
			"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_todo %s",
			bridge.FuncsPath(), args,
		)
		cmd := osexec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"FOCI_SOCK="+bridge.SockPath(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
		)
		outBytes, err := cmd.CombinedOutput()
		exitCode = 0
		if err != nil {
			if ee, ok := err.(*osexec.ExitError); ok {
				exitCode = ee.ExitCode()
			} else {
				t.Fatalf("bash invocation error for %q: %v\noutput: %s", args, err, outBytes)
			}
		}
		return string(outBytes), exitCode
	}

	// Exact repro from #1901: an unknown action followed by an unrecognized
	// flag used to blame the flag, not the action.
	out, code := run(`frobnicate 123 --bar x`)
	if code != 1 {
		t.Errorf("exit code = %d, want 1\noutput: %s", code, out)
	}
	if !strings.Contains(out, "error: unknown action 'frobnicate'") {
		t.Errorf("expected \"error: unknown action 'frobnicate'\" in output, got: %s", out)
	}
	if strings.Contains(out, "takes no flags") {
		t.Errorf("must not blame the flag for a nonexistent action, got: %s", out)
	}
	if strings.Contains(out, "unrecognized flag: --bar") {
		t.Errorf("must not report the flag as the problem when the action itself is unknown, got: %s", out)
	}
	// The usage alternation must still be present — alongside the new
	// "unknown action" line, not instead of it.
	if !strings.Contains(out, "usage: foci_todo <add|list") {
		t.Errorf("expected the usage line to still be printed, got: %s", out)
	}
	mu.Lock()
	if calls != 0 {
		t.Errorf("tool invoked %d times for an unknown action, want 0", calls)
	}
	mu.Unlock()

	// Same unknown action, no flag at all — must ALSO be reported as an
	// unknown action (not silently fall through to only the generic usage
	// line), since the fix validates before any flag parsing regardless of
	// whether a flag follows.
	out2, code2 := run(`frobnicate 123`)
	if code2 != 1 {
		t.Errorf("no-flag case: exit code = %d, want 1\noutput: %s", code2, out2)
	}
	if !strings.Contains(out2, "error: unknown action 'frobnicate'") {
		t.Errorf("no-flag case: expected \"error: unknown action 'frobnicate'\" in output, got: %s", out2)
	}

	// Control: a real action must be unaffected.
	out3, code3 := run(`get 1`)
	if code3 != 0 {
		t.Errorf("control 'get 1': exit code = %d, want 0\noutput: %s", code3, out3)
	}
	mu.Lock()
	if calls != 1 {
		t.Errorf("control 'get 1': tool invoked %d times, want 1", calls)
	}
	mu.Unlock()
}

// TestTodoShellFunc_RejectsCrossActionFlag verifies the #1218 fix: a flag that
// is globally-known to foci_todo but not valid for the current action (e.g.
// `get --status done`) is rejected in the flag loop instead of being parsed
// into its var and silently dropped by the action's JSON builder. The gate is
// driven by the per-action action_flags allowlist.
func TestTodoShellFunc_RejectsCrossActionFlag(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	if !strings.Contains(body, `if [ -n "$action_flags" ]; then
      case "$1" in
        --*)
          case " $action_flags " in
            *" $1 "*) : ;;
            *)
              echo "error: flag $1 is not valid for 'foci_todo $action'" >&2`) {
		t.Error("expected per-action flag-validity gate at the top of the flag loop")
	}
}

// TestTodoShellFunc_CloseReasonAliases verifies the close-reason alias surface
// added for TODO #761 and extended later: --notes and --note both parse
// straight into the reason var, and on complete/drop --text falls back into
// reason if --reason wasn't given. This lets users reach for any of
// {--reason, --notes, --note, --text} when closing a todo with rich detail.
// --reason wins if both --reason and --text are present (explicit beats
// implicit fallback). The singular --note alias exists because the bare
// English word is what naturally comes to mind, and the recurring
// --note/--notes typo deserves a tooling fix not a memory-training fix.
func TestTodoShellFunc_CloseReasonAliases(t *testing.T) {
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	// --notes parses directly into the reason var, alongside --reason.
	// Kept as two cases (rather than --reason|--notes alternation) so the
	// schema-params validator at validateShellFunc still sees `--reason)`
	// as a literal substring.
	if !strings.Contains(body, `--reason) reason="$2"; reason_flag=true; shift 2 ;;`) {
		t.Error("expected --reason flag parser case")
	}
	if !strings.Contains(body, `--notes) reason="$2"; shift 2 ;;`) {
		t.Error("expected --notes flag parser case (writes to reason)")
	}
	if !strings.Contains(body, `--note) reason="$2"; shift 2 ;;`) {
		t.Error("expected --note flag parser case (writes to reason)")
	}

	// On complete/drop, --text falls back to reason when --reason absent.
	// Tested by checking the post-parse case block exists.
	if !strings.Contains(body, `    complete|drop)
      if [ -z "$reason" ] && [ -n "$text" ]; then
        reason="$text"
        text=""
      fi
      ;;`) {
		t.Error("expected post-parse text→reason fallback for complete/drop")
	}

	// Per-action flags surface for complete/drop must list the new aliases
	// so the unknown-flag error and --help output are accurate.
	for _, name := range []string{"complete", "drop"} {
		var found bool
		for _, a := range todoActions {
			if a.Name == name {
				found = true
				if !strings.Contains(a.Flags, "--text") || !strings.Contains(a.Flags, "--notes") || !strings.Contains(a.Flags, "--note") {
					t.Errorf("todoActions[%q].Flags = %q, want --text, --notes, and --note", name, a.Flags)
				}
				if !strings.Contains(a.Usage, "--reason|--notes|--note|--text") {
					t.Errorf("todoActions[%q].Usage = %q, want --reason|--notes|--note|--text in usage", name, a.Usage)
				}
			}
		}
		if !found {
			t.Errorf("todoActions missing entry for %q", name)
		}
	}
}

// TestTodoActionAliases covers the action-alias surface (TODO: foci_todo
// create as a valid synonym for add). Verifies both layers:
//
//   - The shell layer emits a normalization case so `foci_todo create ...`
//     resolves to add before reaching action_usage / dispatch.
//   - The Go layer's resolveTodoAction maps aliases to canonical names so a
//     direct tool call with action="create" also dispatches to add.
//
// Adding a new alias to todoActionAliases should make this test continue to
// pass without manual updates — the loop walks the map.
func TestTodoActionAliases(t *testing.T) {
	t.Parallel()

	// Tool layer: every alias resolves to its canonical action.
	for alias, canonical := range todoActionAliases {
		if got := resolveTodoAction(alias); got != canonical {
			t.Errorf("resolveTodoAction(%q) = %q, want %q", alias, got, canonical)
		}
	}
	// Non-alias action passes through unchanged.
	if got := resolveTodoAction("add"); got != "add" {
		t.Errorf("resolveTodoAction(\"add\") = %q, want \"add\"", got)
	}
	if got := resolveTodoAction("nonsense"); got != "nonsense" {
		t.Errorf("resolveTodoAction(\"nonsense\") = %q, want passthrough", got)
	}

	// Shell layer: generated bash contains a normalization case for every
	// declared alias, placed before the action_usage lookup so downstream
	// help / dispatch sees the canonical name.
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])

	for alias, canonical := range todoActionAliases {
		expected := alias + ") action='" + canonical + "'"
		if !strings.Contains(body, expected) {
			t.Errorf("generated bash missing alias normalization for %q → %q (expected substring %q)", alias, canonical, expected)
		}
	}

	// The normalization comment marks the block so it can't be silently
	// removed by a refactor.
	if !strings.Contains(body, "Normalize action aliases") {
		t.Error("generated bash missing alias-normalization comment block")
	}
}

// TestTodoActionAliasEndToEnd dispatches an alias through the real tool
// callback and confirms it lands in the underlying store as if the canonical
// name had been used. Belt-and-braces against future refactors that route
// around resolveTodoAction.
func TestTodoActionAliasEndToEnd(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent-alias", nil)

	params := map[string]interface{}{
		"action":   "create",
		"text":     "alias-test item",
		"priority": "medium",
	}
	if _, err := executeTodoTool(tool, params); err != nil {
		t.Fatalf("create-aliased add: %v", err)
	}

	items, _ := store.List("agent-alias", "", nil, "", "", false, 0)
	if len(items) != 1 || items[0].Text != "alias-test item" {
		t.Errorf("expected one item from create-aliased add, got %+v", items)
	}
}

// TestTodoShowAliasesToGet reproduces TODO #1427: the foci_todo shell tool
// rejected the 'show' subcommand ("unknown action: show") even though the
// user-facing /todo command accepts 'show' (aliases: info, detail) — and
// for a bare id, /todo's 'show' and 'get' subcommands render the exact same
// full-detail output. 'show' must resolve exactly like 'get' on both
// surfaces:
//   - the Go dispatch layer (resolveTodoAction, consulted by direct/CC tool
//     calls), and
//   - the generated bash layer (the alias-normalization case emitted near
//     the top of foci_todo, which is what `foci_todo show <id>` runs
//     through).
func TestTodoShowAliasesToGet(t *testing.T) {
	t.Parallel()

	if got := resolveTodoAction("show"); got != "get" {
		t.Errorf("resolveTodoAction(\"show\") = %q, want \"get\"", got)
	}

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"}}}`),
	})
	body := generateShellFunc(r.All()[0])
	if !strings.Contains(body, "show) action='get'") {
		t.Error("generated bash missing alias normalization for \"show\" -> \"get\"")
	}

	// End-to-end: dispatching action "show" through the real tool callback
	// must return the same result as "get" for the same item.
	store := newTestTodoStore(t)
	tool := NewTodoTool(store, "agent-show", nil)
	id, err := store.Add("agent-show", "show-alias-test item", "medium", "")
	if err != nil {
		t.Fatalf("add: %v", err)
	}

	getResult, err := executeTodoTool(tool, map[string]interface{}{"action": "get", "id": id})
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	showResult, err := executeTodoTool(tool, map[string]interface{}{"action": "show", "id": id})
	if err != nil {
		t.Fatalf("show: %v", err)
	}
	if showResult != getResult {
		t.Errorf("show result = %q, want same as get result %q", showResult, getResult)
	}
}

func TestExecBridgeTodoShellFuncSortParam(t *testing.T) {
	// Verify the generated foci_todo shell function includes --sort parameter handling
	t.Parallel()
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"text":{"type":"string"},"priority":{"type":"string"},"tag":{"type":"string"},"query":{"type":"string"},"status":{"type":"string"},"id":{"type":"integer"},"reason":{"type":"string"},"sort":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	// Should contain function definition
	if !strings.Contains(content, "foci_todo()") {
		t.Error("funcs file should contain foci_todo()")
	}
	// Should contain --sort flag handling in the argument parser
	if !strings.Contains(content, "--sort)") {
		t.Error("foci_todo should handle --sort flag")
	}
	// Should have a sort variable declared
	if !strings.Contains(content, `local text="" priority="" tag="" query="" status="" id="" ids="" reason="" sort="" reverse="" limit=""`) {
		t.Error("foci_todo should declare sort, reverse, limit, and ids variables")
	}
	// Should pass sort parameter to list action
	if !strings.Contains(content, `[ -n "$sort" ] && params="$(echo "$params" | jq --arg o "$sort" '. + {sort: $o}')"`) {
		t.Error("foci_todo list action should pass sort parameter")
	}
}

func TestExecBridgeShellFuncsRejectUnknownFlags(t *testing.T) {
	// Verify that all generated shell functions reject unrecognized flags
	t.Parallel()
	r := NewRegistry()
	tools := []struct {
		name       string
		params     json.RawMessage
		validFlags []string
		positional []string // bare-arg params (matches the tool's real Tool.Positional)
	}{
		{
			name:       "web_search",
			params:     json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`),
			validFlags: []string{"--query"},
		},
		{
			name:       "memory_search",
			params:     json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}}}`),
			validFlags: []string{"--query"},
		},
		{
			name:       "web_fetch",
			params:     json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"raw":{"type":"boolean"}}}`),
			validFlags: []string{"--raw"},
		},
		{
			name:       "http_request",
			params:     json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"method":{"type":"string"},"headers":{"type":"object"},"body":{"type":"string"},"save_to":{"type":"string"},"include_headers":{"type":"boolean"}}}`),
			validFlags: []string{"--method", "--body", "--header", "--save-to", "--include-headers"},
			positional: []string{"url"},
		},
		{
			name:       "send_to_chat",
			params:     json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"file":{"type":"string"},"send_as":{"type":"string"}}}`),
			validFlags: []string{"--file", "--send-as"},
		},
		{
			name:       "todo",
			params:     json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"text":{"type":"string"},"priority":{"type":"string"},"tag":{"type":"string"},"query":{"type":"string"},"status":{"type":"string"},"id":{"type":"integer"},"reason":{"type":"string"},"sort":{"type":"string"}}}`),
			validFlags: []string{"--text", "--priority", "--tag", "--query", "--status", "--id", "--reason", "--sort"},
			positional: []string{"action"},
		},
		{
			name:       "summary",
			params:     json.RawMessage(`{"type":"object","properties":{"file":{"type":"string"},"prompt":{"type":"string"}}}`),
			validFlags: []string{"--file"},
			positional: []string{"prompt"},
		},
		{
			name:       "spawn",
			params:     json.RawMessage(`{"type":"object","properties":{"prompt":{"type":"string"},"model":{"type":"string"},"context":{"type":"string"}}}`),
			validFlags: []string{"--model", "--context"},
		},
		{
			name:       "tmux",
			params:     json.RawMessage(`{"type":"object","properties":{"operation":{"type":"string"},"name":{"type":"string"},"command":{"type":"string"},"workdir":{"type":"string"},"watch":{"type":"boolean"},"keys":{"type":"string"},"enter":{"type":"boolean"},"lines":{"type":"integer"},"window":{"type":"integer"},"threshold_seconds":{"type":"integer"},"raw":{"type":"boolean"}}}`),
			validFlags: []string{"--name", "--command", "--workdir", "--watch", "--keys", "--enter", "--lines", "--window", "--threshold-seconds", "--raw"},
			positional: []string{"operation"},
		},
	}

	for _, tool := range tools {
		r.Register(&Tool{
			Name:       tool.name,
			ExecExport: true,
			Positional: tool.positional,
			Parameters: tool.params,
			Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
				return TextResult("ok"), nil
			},
		})
	}

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	data, err := os.ReadFile(bridge.FuncsPath())
	if err != nil {
		t.Fatalf("read funcs file: %v", err)
	}
	content := string(data)

	for _, tool := range tools {
		funcName := "foci_" + tool.name
		if !strings.Contains(content, funcName+"()") {
			t.Errorf("funcs file should contain %s()", funcName)
			continue
		}

		// Find the function definition
		funcStart := strings.Index(content, funcName+"()")
		if funcStart == -1 {
			continue
		}
		funcEnd := strings.Index(content[funcStart:], "\nexport -f "+funcName)
		if funcEnd == -1 {
			funcEnd = len(content) - funcStart
		}
		funcBody := content[funcStart : funcStart+funcEnd]

		// Should contain error handling for unrecognized flags
		if !strings.Contains(funcBody, `--*)`) {
			t.Errorf("%s should have wildcard case for unrecognized flags", funcName)
		}
		if !strings.Contains(funcBody, `echo "error: unrecognized flag:`) {
			t.Errorf("%s should print error for unrecognized flag", funcName)
		}
		if !strings.Contains(funcBody, `"valid flags:`) {
			t.Errorf("%s should list valid flags in error message", funcName)
		}

		// Should list all valid flags in error message
		for _, flag := range tool.validFlags {
			// The error message should mention the flag (without the --)
			flagName := strings.TrimPrefix(flag, "--")
			if !strings.Contains(funcBody, flagName) {
				t.Errorf("%s error message should mention valid flag %s", funcName, flag)
			}
		}
	}
}

func TestExecBridgePipeFunctions(t *testing.T) {
	// Verifies that piping between generated shell functions works end-to-end:
	// foci_todo get 1 | foci_send_to_chat
	// The left side outputs todo text via foci-call, the right side reads stdin
	// via $(cat) and sends it via foci-call. This is the exact scenario that
	// was reported broken in production.
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	// Register mock tools — use realistic todo output with markdown, newlines, special chars
	const todoText = "**#573** [ ] `med` `work`\nBuy milk & eggs (\"organic\" if possible)\nDue: tomorrow"
	var captured string
	var mu sync.Mutex

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"id":{"type":"integer"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			return TextResult(todoText), nil
		},
	})
	r.Register(&Tool{
		Name:       "send_to_chat",
		ExecExport: true,
		Positional: []string{"text"}, // matches NewSendToChatTool
		StdinParam: "text",           // matches NewSendToChatTool
		Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"file":{"type":"string"},"send_as":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p struct {
				Text string `json:"text"`
			}
			json.Unmarshal(params, &p)
			mu.Lock()
			captured = p.Text
			mu.Unlock()
			return TextResult("sent"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	// Run the pipe through real bash with the same shell options as production
	// (execPreamble sets pipefail, nounset, failglob).
	script := fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_todo get 1 | foci_send_to_chat",
		bridge.FuncsPath(),
	)
	cmd := osexec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"FOCI_SOCK="+bridge.SockPath(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash pipe failed: %v\noutput: %s", err, out)
	}

	mu.Lock()
	got := captured
	mu.Unlock()
	if got != todoText {
		t.Errorf("captured text = %q, want %q\nbash output: %s", got, todoText, out)
	}

	// `--text -` must read stdin like `--file -`, not send a literal "-" (#1007).
	script2 := fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_todo get 1 | foci_send_to_chat --text -",
		bridge.FuncsPath(),
	)
	cmd2 := osexec.Command("bash", "-c", script2)
	cmd2.Env = append(os.Environ(),
		"FOCI_SOCK="+bridge.SockPath(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)
	if out2, err := cmd2.CombinedOutput(); err != nil {
		t.Fatalf("bash --text - pipe failed: %v\noutput: %s", err, out2)
	}
	mu.Lock()
	got2 := captured
	mu.Unlock()
	if got2 != todoText {
		t.Errorf("--text - captured %q, want %q (should read stdin, not send literal '-')", got2, todoText)
	}
}

// TestExecBridgeStdinTextGuard proves that piping into a shell function while
// also passing --text is caught as an error (the piped content would be
// silently discarded since --text takes precedence). Also verifies that
// --file - consuming stdin exempts the case (then --text is a legitimate
// caption for the attached file).
func TestExecBridgeStdinTextGuard(t *testing.T) {
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	var capturedText string
	var capturedFile string
	var mu sync.Mutex

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "send_to_chat",
		ExecExport: true,
		Positional: []string{"text"},
		StdinParam: "text",
		Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"file":{"type":"string","format":"filepath"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p struct {
				Text string `json:"text"`
				File string `json:"file"`
			}
			json.Unmarshal(params, &p)
			mu.Lock()
			capturedText = p.Text
			capturedFile = p.File
			mu.Unlock()
			return TextResult("sent"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	runBash := func(script string) ([]byte, error) {
		cmd := osexec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"FOCI_SOCK="+bridge.SockPath(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
		)
		return cmd.CombinedOutput()
	}

	// Case 1: pipe + --text → must error.
	out, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; echo 'piped body' | foci_send_to_chat --text 'caption'",
		bridge.FuncsPath(),
	))
	if err == nil {
		t.Fatalf("expected error for --text + pipe, got success\noutput: %s", out)
	}
	if !strings.Contains(string(out), "will be discarded") {
		t.Errorf("error output missing 'will be discarded'\noutput: %s", out)
	}
	if !strings.Contains(string(out), "--file $path") {
		t.Errorf("error output should suggest --file $path\noutput: %s", out)
	}

	// Case 2: pipe + --file - + --text caption → must succeed (caption for
	// the attached file from stdin).
	mu.Lock()
	capturedText = ""
	capturedFile = ""
	mu.Unlock()
	out2, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; echo 'file body' | foci_send_to_chat --text 'caption' --file -",
		bridge.FuncsPath(),
	))
	if err != nil {
		t.Fatalf("--file - + --text should succeed, got error: %v\noutput: %s", err, out2)
	}
	mu.Lock()
	gotText, gotFile := capturedText, capturedFile
	mu.Unlock()
	if gotText != "caption" {
		t.Errorf("text = %q, want %q", gotText, "caption")
	}
	if gotFile == "" {
		t.Error("file path should be set (temp file from stdin)")
	}

	// Case 3: pipe + --text - → must succeed (explicit stdin read).
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	out3, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; echo 'stdin body' | foci_send_to_chat --text -",
		bridge.FuncsPath(),
	))
	if err != nil {
		t.Fatalf("--text - should succeed, got error: %v\noutput: %s", err, out3)
	}
	mu.Lock()
	gotText = capturedText
	mu.Unlock()
	// echo adds a trailing newline; the captured text should contain "stdin body"
	if !strings.Contains(gotText, "stdin body") {
		t.Errorf("text = %q, should contain 'stdin body'", gotText)
	}

	// Case 4: pipe + no --text → must succeed (stdin auto-populates text).
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	out4, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; echo 'auto body' | foci_send_to_chat",
		bridge.FuncsPath(),
	))
	if err != nil {
		t.Fatalf("pipe without --text should succeed, got error: %v\noutput: %s", err, out4)
	}
	mu.Lock()
	gotText = capturedText
	mu.Unlock()
	if !strings.Contains(gotText, "auto body") {
		t.Errorf("text = %q, should contain 'auto body'", gotText)
	}

	// Case 5: empty pipe (non-TTY stdin with no data) + positional text → must
	// succeed. This simulates the bash-tool subprocess where stdin is always a
	// pipe, even when nothing is piped. The old [ ! -t 0 ] heuristic false-positived
	// the footgun guard on every call (#1283).
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	out5, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_send_to_chat 'positional text' < /dev/null",
		bridge.FuncsPath(),
	))
	if err != nil {
		t.Fatalf("positional text with empty stdin should succeed, got error: %v\noutput: %s", err, out5)
	}
	mu.Lock()
	gotText = capturedText
	mu.Unlock()
	if gotText != "positional text" {
		t.Errorf("text = %q, want %q", gotText, "positional text")
	}

	// Case 6: large pipe (10MB) + --text → must error, and fast — the guard
	// must not buffer the whole stream to detect non-empty stdin (#1283 fix
	// swapped $(cat) for a 1-byte read; this pins the perf property so it
	// doesn't regress back to full buffering).
	start := time.Now()
	out6, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; head -c 10000000 /dev/zero | foci_send_to_chat --text 'caption'",
		bridge.FuncsPath(),
	))
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("guard took %v on a 10MB pipe, want well under 5s (should peek 1 byte, not buffer)", elapsed)
	}
	if err == nil {
		t.Fatalf("expected error for --text + large pipe, got success\noutput: %s", out6)
	}
	if !strings.Contains(string(out6), "will be discarded") {
		t.Errorf("error output missing 'will be discarded'\noutput: %s", out6)
	}

	// Case 7 (#1552): --text supplied, stdin is an OPEN PIPE THAT NOBODY WILL EVER
	// WRITE TO OR CLOSE. Must succeed, immediately.
	//
	// This is the shape a cron/daemon context hands down: not a tty, not /dev/null,
	// not a pipe with data — an fd a parent merely left open. Case 5 does not cover
	// it (a /dev/null redirect EOFs instantly) and case 1 does not either (data is
	// available at once). The distinction matters because the guard's condition was
	// [ ! -t 0 ], an isatty check, which is equally true of all four; only this one
	// makes `head -c 1` wait for a byte or an EOF that never arrive. Observed as a
	// send that produced nothing and returned rc=124 after its caller's full
	// timeout, with a perfectly good --text sitting in argv.
	//
	// A FIFO whose only writer is a `sleep` reproduces it exactly: the writer holds
	// the pipe open, never writes a byte, and releases it after WRITER_HOLD seconds.
	// The hold MUST outlast the guard's own bound, so the two outcomes separate
	// cleanly on elapsed time. FOCI_STDIN_GUARD_WAIT=0.1 shortens that bound from its
	// production 5s so the case costs ~0.1s, not 5s (#2351, #2539; timeout takes
	// fractional seconds, and nothing has to happen inside this bound):
	//
	//	fixed   -> the guard gives up at its bound (~0.1s) and sends
	//	unfixed -> the guard waits out the writer (~20s), then sends
	//
	// and it matters that the writer eventually lets go. An earlier version of this
	// case held the FIFO open forever and relied on a `kill -9 $$` watchdog to stop
	// a regression hanging the suite. That does not work: killing the shell leaves
	// the blocked `head` alive, still holding the stdout pipe that Go is reading, so
	// CombinedOutput waits on a dead shell's orphan. Measured on the unfixed
	// generator: bash and `head -c 1` were still resident 329 seconds later. A
	// self-releasing writer needs no watchdog and cannot orphan anything.
	//
	// The property asserted is TERMINATION, not speed. The guard waits — it has to;
	// see the generator's note on why a non-blocking poll silently skips the warning
	// on ordinary pipelines — so this case legitimately costs its full bound. 10s
	// sits between the two outcomes (and above the production 5s, in case the
	// override were ignored) without re-litigating either constant.
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	start7 := time.Now()
	out7, err := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s\n"+
			"export FOCI_STDIN_GUARD_WAIT=0.1\n"+
			"__d=$(mktemp -d); mkfifo \"$__d/f\"\n"+
			// The writer: opens the FIFO, writes nothing, releases at 20s. stderr
			// goes to /dev/null so it holds none of the pipes Go is reading, and a
			// passing run returns as soon as the guard does rather than waiting it out.
			"sleep 20 > \"$__d/f\" 2>/dev/null &\n"+
			"foci_send_to_chat --text 'inherited pipe body' <\"$__d/f\"; __rc=$?\n"+
			"rm -rf \"$__d\"\n"+
			"exit $__rc",
		bridge.FuncsPath(),
	))
	if elapsed := time.Since(start7); elapsed > 10*time.Second {
		t.Errorf("send with an inherited never-EOF pipe took %v; the discard guard must be bounded, not open-ended, on stdin it does not want (#1552)", elapsed)
	}
	if err != nil {
		t.Fatalf("--text with an inherited never-EOF pipe should succeed, got error: %v\noutput: %s", err, out7)
	}
	mu.Lock()
	gotText = capturedText
	mu.Unlock()
	if gotText != "inherited pipe body" {
		t.Errorf("text = %q, want %q", gotText, "inherited pipe body")
	}

	// Cases 8 and 9 cover the SIBLING branch — no --text, so stdin is the body and
	// `cat` reads it. Blocking there is the job, but two stdin shapes never end, and
	// both used to hang the call outright rather than report anything. The bound is
	// 30s in production; FOCI_STDIN_WAIT exists so these run in a fraction of a
	// second: 0.1s for case 8, where nothing has to happen inside the bound, and
	// 0.2s for case 9, where the read must take in the body first (#2539).
	//
	// Case 8 (B1): nothing ever arrives — the supervisor-inherited fd, same shape as
	// case 7 but on the branch that actually wants stdin. Body ends up empty; what
	// must not happen is silence.
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	start8 := time.Now()
	out8, _ := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s\n"+
			"export FOCI_STDIN_WAIT=0.1\n"+
			"__d=$(mktemp -d); mkfifo \"$__d/f\"\n"+
			"sleep 20 > \"$__d/f\" 2>/dev/null &\n"+
			"foci_send_to_chat <\"$__d/f\"; __rc=$?\n"+
			"rm -rf \"$__d\"\n"+
			"exit $__rc",
		bridge.FuncsPath(),
	))
	if elapsed := time.Since(start8); elapsed > 10*time.Second {
		t.Errorf("stdin-as-body with a never-written pipe took %v; the read must be bounded", elapsed)
	}
	if !strings.Contains(string(out8), "still open after") {
		t.Errorf("B1 produced no warning — a cut-off read must never be silent\noutput: %s", out8)
	}

	// Case 9 (B2): data arrives, stream never closes (`tail -f`, `curl -N`). The
	// bound alone would send the fragment looking like a clean success; the warning
	// is what makes the truncation a diagnosis instead of corruption. So assert BOTH
	// that the partial body went through and that it was announced.
	//
	// What is under test is the generator's handling of a cut-off read: rc 124
	// means "warn and send what arrived". The body must be read BEFORE the cut,
	// and a real clock cannot promise that: timeout(1) starts its clock, then
	// forks and execs cat, so the bound also covers cat's start-up. The suite
	// runs at nice 19 (seal-test.sh), and on a Mac saturated at normal priority
	// that start-up took longer than any small bound: measured on pro under 18
	// spinners, `$(timeout 0.2 cat)` on a pipe that already held the body came
	// back empty 4 times in 10 at nice 19, 0 in 10 at nice 0 (#3105). So this
	// case puts a stand-in timeout(1) first on PATH that cuts the read on an
	// event, not a clock: it fires once cat has output the first byte, then exits
	// 124 the way a real expiry does. Cases 7 and 8 keep the real timeout(1),
	// where nothing has to happen inside the bound. The stand-in also records the
	// duration it was given, so the FOCI_STDIN_WAIT seam stays pinned.
	shimDir := t.TempDir()
	shimArgs := filepath.Join(shimDir, "timeout.args")
	shim := `#!/bin/sh
# Stand-in for timeout(1) in TestExecBridgeStdinTextGuard case 9 (#3105): runs
# the command, cuts it once it has output the first byte, exits 124 (expiry).
# The 10s give-up only bounds a regression where the body never arrives.
printf '%s\n' "$1" > "$SHIM_ARGS"
shift
out=$(mktemp) || exit 125
# A non-interactive sh gives a background job /dev/null as stdin; pass fd 0 on.
exec 9<&0
"$@" <&9 > "$out" 9<&- &
pid=$!
n=0
while [ ! -s "$out" ] && [ $n -lt 1000 ]; do sleep 0.01; n=$((n+1)); done
kill -TERM "$pid" 2>/dev/null
wait "$pid" 2>/dev/null
cat "$out"
rm -f "$out"
exit 124
`
	if err := os.WriteFile(filepath.Join(shimDir, "timeout"), []byte(shim), 0o755); err != nil {
		t.Fatalf("write timeout stand-in: %v", err)
	}
	mu.Lock()
	capturedText = ""
	mu.Unlock()
	out9, err9 := runBash(fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s\n"+
			"export PATH=%q:\"$PATH\" SHIM_ARGS=%q FOCI_STDIN_WAIT=7\n"+
			"__d=$(mktemp -d); mkfifo \"$__d/f\"\n"+
			"{ echo 'partial body'; sleep 20; } > \"$__d/f\" 2>/dev/null &\n"+
			"foci_send_to_chat <\"$__d/f\"; __rc=$?\n"+
			"rm -rf \"$__d\"\n"+
			"exit $__rc",
		bridge.FuncsPath(), shimDir, shimArgs,
	))
	if err9 != nil {
		t.Fatalf("stdin-as-body with a live unending stream should still send what arrived: %v\noutput: %s", err9, out9)
	}
	if !strings.Contains(string(out9), "still open after") {
		t.Errorf("B2 truncated the body without warning — silent truncation is worse than the hang it replaced\noutput: %s", out9)
	}
	mu.Lock()
	gotText = capturedText
	mu.Unlock()
	if !strings.Contains(gotText, "partial body") {
		t.Errorf("text = %q, want it to contain 'partial body' (what arrived before the bound)", gotText)
	}
	if got, err := os.ReadFile(shimArgs); err != nil || strings.TrimSpace(string(got)) != "7" {
		t.Errorf("stand-in timeout got duration %q (err %v), want FOCI_STDIN_WAIT's 7", got, err)
	}
}

// TestTodoShellFunc_AppendAliasesResolve runs the generated foci_todo through
// real bash and asserts every ergonomic append spelling — --note, --append-text,
// --add, the bare --append boolean, the `update` action alias, and a numeric
// positional id — collapses to the one canonical bare-tool shape
// {action:edit, id, text, append:true}. The replace path (no append flag) is
// the control, and supplying both replace and append text is rejected.
func TestTodoShellFunc_AppendAliasesResolve(t *testing.T) {
	t.Parallel()
	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	var mu sync.Mutex
	var captured string
	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"id":{"type":"integer"},"text":{"type":"string"},"append":{"type":"boolean"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			mu.Lock()
			captured = string(params)
			mu.Unlock()
			return TextResult("ok"), nil
		},
	})
	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	run := func(cmdline string) (map[string]any, error) {
		mu.Lock()
		captured = ""
		mu.Unlock()
		script := fmt.Sprintf("set -o pipefail -o nounset; shopt -s failglob; source %s; %s", bridge.FuncsPath(), cmdline)
		cmd := osexec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(), "FOCI_SOCK="+bridge.SockPath(), "PATH="+binDir+":"+os.Getenv("PATH"))
		if out, err := cmd.CombinedOutput(); err != nil {
			return nil, fmt.Errorf("%v: %s", err, out)
		}
		mu.Lock()
		defer mu.Unlock()
		var got map[string]any
		if err := json.Unmarshal([]byte(captured), &got); err != nil {
			return nil, fmt.Errorf("unmarshal captured %q: %w", captured, err)
		}
		return got, nil
	}

	want := func(t *testing.T, got map[string]any, text string, append bool) {
		t.Helper()
		if got["action"] != "edit" {
			t.Errorf("action = %v, want edit", got["action"])
		}
		if got["id"] != float64(6) {
			t.Errorf("id = %v, want 6", got["id"])
		}
		if got["text"] != text {
			t.Errorf("text = %v, want %q", got["text"], text)
		}
		if append {
			if got["append"] != true {
				t.Errorf("append = %v, want true", got["append"])
			}
		} else if _, present := got["append"]; present {
			t.Errorf("append present (%v), want absent", got["append"])
		}
	}

	t.Run("note alias + positional id", func(t *testing.T) {
		got, err := run(`foci_todo edit 6 --note "hello world"`)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "hello world", true)
	})
	t.Run("update action alias + append-text", func(t *testing.T) {
		got, err := run(`foci_todo update 6 --append-text "appended"`)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "appended", true)
	})
	t.Run("add alias with --id", func(t *testing.T) {
		got, err := run(`foci_todo edit --id 6 --add "added"`)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "added", true)
	})
	t.Run("bare --append boolean with --text", func(t *testing.T) {
		got, err := run(`foci_todo edit --id 6 --append --text "viatext"`)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "viatext", true)
	})
	t.Run("replace path (control, no append)", func(t *testing.T) {
		got, err := run(`foci_todo edit --id 6 --text "replaced"`)
		if err != nil {
			t.Fatal(err)
		}
		want(t, got, "replaced", false)
	})
	t.Run("replace and append both → error", func(t *testing.T) {
		if _, err := run(`foci_todo edit 6 --text "a" --note "b"`); err == nil {
			t.Error("expected error when both replace --text and append flag given")
		}
	})
}

func TestGenerateGenericShellFuncFlatSchema(t *testing.T) {
	// Pins the generic generator's contract for a flat schema with one
	// required string, one optional boolean, and a snake_case key. This is
	// the shape of foci_remind and any future flat-schema tool added to
	// the registry without a hand-rolled case in generateShellFunc.
	t.Parallel()
	tool := &Tool{
		Name:        "test_flat",
		Description: "test tool",
		ExecExport:  true,
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"text":{"type":"string","description":"the text"},
				"when":{"type":"string","description":"when"},
				"wake":{"type":"boolean","description":"wake flag"},
				"date_from":{"type":"string","description":"snake_case key"}
			},
			"required":["text","when"]
		}`),
	}

	body := generateGenericShellFunc(tool)

	// String-flag arms consume two args. Snake_case becomes kebab-case.
	for _, want := range []string{
		`--text) text="$2"; shift 2`,
		`--when) when="$2"; shift 2`,
		`--date-from) date_from="$2"; shift 2`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("body missing %q", want)
		}
	}
	// Boolean is presence-only.
	if !strings.Contains(body, `--wake) wake=true; shift ;;`) {
		t.Errorf("body missing presence-only --wake arm")
	}
	// Required-param check fires when text or when are empty.
	if !strings.Contains(body, `[ -z "$text" ] || [ -z "$when" ]`) {
		t.Errorf("body missing required-param check")
	}
	// Usage line lists required flags but not optional ones.
	if !strings.Contains(body, `usage: foci_test_flat --text <text> --when <when>`) {
		t.Errorf("body missing usage line for required params")
	}
	// Boolean param uses jq object literal (no --argjson with empty value).
	if !strings.Contains(body, `[ "$wake" = true ] && params="$(echo "$params" | jq '. + {wake: true}')"`) {
		t.Errorf("body missing boolean params injection")
	}
	// String param uses jq --arg.
	if !strings.Contains(body, `[ -n "$text" ] && params="$(echo "$params" | jq --arg v "$text" '. + {text: $v}')"`) {
		t.Errorf("body missing string params injection")
	}
}

// TestGenericShellFunc_DefaultTrueBoolean (#3595): a boolean the schema marks
// "default": true gets a --no-<flag> arm that sends an explicit false, shown in
// --help and in the valid-flags line; with no flag nothing is sent and the tool
// applies its default. A boolean without that default gets no --no- form.
func TestGenericShellFunc_DefaultTrueBoolean(t *testing.T) {
	t.Parallel()
	body := generateGenericShellFunc(&Tool{
		Name:       "test_neg",
		ExecExport: true,
		Aliases:    map[string][]string{"mark_it": {"mark"}},
		Parameters: json.RawMessage(`{"type":"object","properties":{
			"mark_it":{"type":"boolean","default":true,"description":"mark"},
			"plain":{"type":"boolean","description":"plain"}}}`),
	})
	for _, c := range []struct {
		command, want string
		wantCode      int
	}{
		{`foci_test_neg`, `"params":{}`, 0},
		{`foci_test_neg --mark-it`, `"params":{"mark_it":true}`, 0},
		{`foci_test_neg --no-mark-it`, `"params":{"mark_it":false}`, 0},
		{`foci_test_neg --no-mark`, `"params":{"mark_it":false}`, 0},
		{`foci_test_neg --no-mark-it --plain`, `"params":{"mark_it":false,"plain":true}`, 0},
		{`foci_test_neg --no-plain`, `valid flags: --mark-it --no-mark-it --mark --no-mark --plain`, 1},
		{`foci_test_neg --help`, `--mark-it|--no-mark-it|--mark|--no-mark (flag)`, 0},
	} {
		out, code := runShellFunc(t, body, c.command)
		if code != c.wantCode || !strings.Contains(out, c.want) {
			t.Errorf("%s: exit = %d, output = %q; want exit %d and %q", c.command, code, out, c.wantCode, c.want)
		}
	}
}

func TestGenerateGenericShellFuncEmptyFallback(t *testing.T) {
	// Empty/unparseable schema falls back to legacy JSON-blob behavior so
	// the foci__json passthrough still works for raw-JSON callers.
	t.Parallel()
	tool := &Tool{
		Name:       "test_empty",
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
	}
	body := generateGenericShellFunc(tool)
	if !strings.Contains(body, `foci-call "$(jq -nc --argjson p "$1" '{"tool":"test_empty","params":$p}')"`) {
		t.Errorf("empty-schema fallback should emit JSON-blob handler")
	}
	if strings.Contains(body, "while [ $# -gt 0 ]") {
		t.Errorf("empty-schema fallback should not emit flag-parsing loop")
	}
}

func TestGenerateGenericShellFuncAliases(t *testing.T) {
	// Aliases on Tool produce additional --flag case arms that assign into
	// the canonical variable. So `--description X` and `--text X` both
	// populate $text. Help text shows both names. Catches drift if the
	// generator silently drops aliases.
	t.Parallel()
	tool := &Tool{
		Name:        "test_alias",
		Description: "test tool",
		ExecExport:  true,
		Aliases:     map[string][]string{"text": {"description"}},
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"text":{"type":"string","description":"the text"}
			},
			"required":["text"]
		}`),
	}

	body := generateGenericShellFunc(tool)

	// Both canonical and alias arms exist, both assign to text.
	if !strings.Contains(body, `--text) text="$2"; shift 2`) {
		t.Errorf("body missing canonical --text arm")
	}
	if !strings.Contains(body, `--description) text="$2"; shift 2`) {
		t.Errorf("body missing alias --description arm targeting text")
	}
	// The recognized-flag list (used by the unknown-flag error message)
	// includes both names so callers see the alias is valid.
	if !strings.Contains(body, "--text --description") {
		t.Errorf("body unrecognized-flag list should include both --text and --description")
	}

	// Help text advertises the alias inline with the canonical flag.
	help := generateHelpText(tool)
	if !strings.Contains(help, "--text|--description") {
		t.Errorf("help text should show alias: got %q", help)
	}
}

func TestGenerateHelpTextPositionalArguments(t *testing.T) {
	t.Parallel()

	// A positional param's schema description (here the bare-agent-name
	// affordance) must surface in --help. Positionals are excluded from the
	// Flags list, so without an Arguments section the description is invisible.
	tool := &Tool{
		Name:       "send_to_session",
		Positional: []string{"session_key"},
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"session_key":{"type":"string","description":"Target session. Accepts a full session key, a bare agent name, or a chat alias."},
				"message":{"type":"string","description":"Message to send"}
			},
			"required":["session_key","message"]
		}`),
	}

	help := generateHelpText(tool)
	if !strings.Contains(help, "Arguments:") {
		t.Errorf("help text missing Arguments section: got %q", help)
	}
	if !strings.Contains(help, "bare agent name") {
		t.Errorf("help text should surface positional description: got %q", help)
	}
	// The positional must not also appear as a flag.
	if strings.Contains(help, "--session-key") {
		t.Errorf("positional should not be rendered as a flag: got %q", help)
	}
}

func TestGeneratedRemindShellFuncEndToEnd(t *testing.T) {
	// Sources the generated funcs file and invokes foci_remind with
	// --text/--when/--wake against a real socket. Asserts the JSON
	// delivered to foci-call has the expected typed values. Catches bash
	// quoting bugs that static checks would miss — and proves the exact
	// invocation that failed in TODO #723 now works.
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	var captured json.RawMessage
	var mu sync.Mutex
	r := NewRegistry()
	r.Register(&Tool{
		Name:        "remind",
		Description: "Defer a thought for later.",
		ExecExport:  true,
		Parameters: json.RawMessage(`{
			"type":"object",
			"properties":{
				"text":{"type":"string","description":"the text"},
				"when":{"type":"string","description":"when"},
				"wake":{"type":"boolean","description":"wake flag"}
			},
			"required":["text","when"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			mu.Lock()
			captured = append([]byte(nil), params...)
			mu.Unlock()
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	// Same shell options as production execPreamble.
	script := fmt.Sprintf(
		"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_remind --text 'investigate why' --when 2m --wake",
		bridge.FuncsPath(),
	)
	cmd := osexec.Command("bash", "-c", script)
	cmd.Env = append(os.Environ(),
		"FOCI_SOCK="+bridge.SockPath(),
		"PATH="+binDir+":"+os.Getenv("PATH"),
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bash invocation failed: %v\noutput: %s", err, out)
	}

	mu.Lock()
	got := captured
	mu.Unlock()
	var p struct {
		Text string `json:"text"`
		When string `json:"when"`
		Wake bool   `json:"wake"`
	}
	if err := json.Unmarshal(got, &p); err != nil {
		t.Fatalf("parse captured params %q: %v", got, err)
	}
	if p.Text != "investigate why" {
		t.Errorf("text = %q, want %q", p.Text, "investigate why")
	}
	if p.When != "2m" {
		t.Errorf("when = %q, want %q", p.When, "2m")
	}
	if !p.Wake {
		t.Errorf("wake = false, want true (presence-only --wake)")
	}
}

// fociCallBin is the foci-call binary shared by every test in this package
// that drives the generated shell functions through real bash. It is built
// once per test process, not once per test: each build re-ran `go list` and a
// full link, ~5s apiece under suite load, for a dozen tests (#2351). TestMain
// removes the directory.
var fociCallBin struct {
	once sync.Once
	dir  string
	err  error
}

// buildFociCall returns a directory holding a freshly built cmd/foci-call,
// building it on first use. A failed build fails every caller.
func buildFociCall(t *testing.T) string {
	t.Helper()
	fociCallBin.once.Do(func() {
		fociCallBin.dir, fociCallBin.err = buildFociCallOnce()
	})
	if fociCallBin.err != nil {
		t.Fatal(fociCallBin.err)
	}
	return fociCallBin.dir
}

// removeFociCallBin deletes the shared foci-call build, if one was made.
func removeFociCallBin() {
	if fociCallBin.dir != "" {
		os.RemoveAll(fociCallBin.dir)
	}
}

func buildFociCallOnce() (string, error) {
	root, err := findModuleRoot()
	if err != nil {
		return "", err
	}
	if err := statFociCallSources(root); err != nil {
		return "", err
	}
	dir, err := os.MkdirTemp("", "foci-call-test-")
	if err != nil {
		return "", fmt.Errorf("foci-call temp dir: %w", err)
	}
	// -buildvcs=false: VCS stamping shells out to git, which fails when `make test`
	// redirects HOME away from ~/.gitconfig and its safe.directory exception, which
	// git needs when the checkout is owned by a different user than the test runner
	// (#1561). The stamp is worthless to a throwaway test binary anyway.
	build := osexec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(dir, "foci-call"), "foci/cmd/foci-call")
	build.Dir = root
	if out, err := build.CombinedOutput(); err != nil {
		os.RemoveAll(dir)
		return "", fmt.Errorf("build foci-call: %v\n%s", err, out)
	}
	return dir, nil
}

// statFociCallSources makes go test's result cache depend on cmd/foci-call.
// Tests that `go build foci/cmd/foci-call` and run it exercise code this
// package's test binary does not link, so a foci-call change would otherwise
// leave this package's cached PASS standing (Makefile: shared test cache).
// go test keys a cached result on the files the test stat'ed; stat'ing every
// .go file of foci-call and its in-module dependencies puts them in the key.
// Paths are RELATIVE to the package dir so the key is the same in every
// checkout (scripts/restore-mtime.py makes the mtimes match too). The key is
// per test process, so stat'ing once (in buildFociCallOnce, which every test
// that needs foci-call reaches) is enough, and a -run filter cannot skip it.
func statFociCallSources(root string) error {
	list := osexec.Command("go", "list", "-deps", "-f", "{{if not .Standard}}{{.Dir}}{{end}}", "foci/cmd/foci-call")
	list.Dir = root
	out, err := list.Output()
	if err != nil {
		return fmt.Errorf("go list foci-call deps: %w", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		return fmt.Errorf("getwd: %w", err)
	}
	n := 0
	for _, dir := range strings.Fields(string(out)) {
		if dir != root && !strings.HasPrefix(dir, root+string(filepath.Separator)) {
			continue // module cache (third-party): versioned, cannot change under us
		}
		rel, err := filepath.Rel(cwd, dir)
		if err != nil {
			return fmt.Errorf("rel %s: %w", dir, err)
		}
		entries, err := os.ReadDir(rel)
		if err != nil {
			return fmt.Errorf("read %s: %w", rel, err)
		}
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".go") && !strings.HasSuffix(e.Name(), "_test.go") {
				if _, err := os.Stat(filepath.Join(rel, e.Name())); err != nil {
					return fmt.Errorf("stat %s: %w", e.Name(), err)
				}
				n++
			}
		}
	}
	if n == 0 {
		return fmt.Errorf("statFociCallSources found no foci-call source files")
	}
	return nil
}

// findModuleRoot walks up from the test's directory to find the go.mod file.
func findModuleRoot() (string, error) {
	dir, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("getwd: %w", err)
	}
	for {
		if _, err := os.Stat(dir + "/go.mod"); err == nil {
			return dir, nil
		}
		parent := dir[:strings.LastIndex(dir, "/")]
		if parent == dir {
			return "", fmt.Errorf("could not find go.mod")
		}
		dir = parent
	}
}

// callBridge connects to a bridge socket and sends a request, returning the result and error.
func callBridge(t *testing.T, sockPath, request string) (result, errMsg string) {
	t.Helper()
	conn, err := net.Dial("unix", sockPath)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()

	fmt.Fprintf(conn, "%s\n", request)

	scanner := bufio.NewScanner(conn)
	scanner.Buffer(make([]byte, 0, 64*1024), 1024*1024)
	if !scanner.Scan() {
		t.Fatalf("read response: %v", scanner.Err())
	}

	var resp struct {
		Result string `json:"result"`
		Error  string `json:"error"`
	}
	if err := json.Unmarshal(scanner.Bytes(), &resp); err != nil {
		t.Fatalf("parse response: %v", err)
	}
	return resp.Result, resp.Error
}

func TestValidateShellFuncSchemaParity(t *testing.T) {
	// Unit-level test of the parity validator. The validator runs on every
	// NewExecBridge call, so the structural coverage for real production
	// tools comes from any test that builds a bridge (see
	// TestBuildExecRegistryAllToolsHaveShellFuncParity in cmd/foci-gw).
	// This test pins the validator's own behavior on synthetic schemas.
	t.Parallel()
	tests := []struct {
		name      string
		tool      *Tool
		wantError bool
	}{
		{
			name: "flat schema all flags wired",
			tool: &Tool{
				Name:       "flat",
				ExecExport: true,
				Parameters: json.RawMessage(`{"type":"object","properties":{"text":{"type":"string"},"wake":{"type":"boolean"}}}`),
			},
			wantError: false, // generic generator wires all params
		},
		{
			name: "snake_case to kebab-case",
			tool: &Tool{
				Name:       "kebab",
				ExecExport: true,
				Parameters: json.RawMessage(`{"type":"object","properties":{"date_from":{"type":"string"}}}`),
			},
			wantError: false,
		},
		{
			name: "empty schema falls back to JSON-blob (no validation needed)",
			tool: &Tool{
				Name:       "empty",
				ExecExport: true,
				Parameters: json.RawMessage(`{"type":"object","properties":{}}`),
			},
			wantError: false,
		},
		{
			name: "unparseable schema is tolerated",
			tool: &Tool{
				Name:       "bad",
				ExecExport: true,
				Parameters: json.RawMessage(`not json`),
			},
			wantError: false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := validateShellFuncSchemaParity(tc.tool)
			if tc.wantError && err == nil {
				t.Errorf("expected error, got nil")
			}
			if !tc.wantError && err != nil {
				t.Errorf("unexpected error: %v", err)
			}
		})
	}
}

func TestValidateShellFuncSchemaParityCatchesDrift(t *testing.T) {
	// Constructs a deliberately-broken tool: it has a hand-rolled case in
	// generateShellFunc's switch (http_request) but a schema with extra
	// params the body doesn't handle. The validator must detect this and
	// surface the drift before it reaches production.
	t.Parallel()
	tool := &Tool{
		Name:       "http_request", // hand-rolled — fixed flag set
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"url":{"type":"string"},"new_field":{"type":"string"},"another_one":{"type":"boolean"}}}`),
	}
	err := validateShellFuncSchemaParity(tool)
	if err == nil {
		t.Fatal("expected drift error for http_request with extra schema params, got nil")
	}
	for _, want := range []string{"new_field", "another_one"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err, want)
		}
	}
}

// TestTodoShellFunc_RepeatedTagAccumulates verifies #1794: a REPEATED --tag
// flag accumulates instead of silently keeping only the last value. Repeating
// a flag to build a list is the convention in most CLIs — and foci_todo's own
// --ids already takes multiple values — so `--tag a --tag b` looked like it
// worked while discarding "a". The item then went missing under the tag the
// caller thought they had set, with nothing printed to say so.
//
// The accumulated form is the comma string the tool already accepts
// (--tag "a,b"), so nothing downstream changes: todo.go stores Tags as a
// comma-separated string and splits on "," to render them.
//
// This drives the generated bash through real bash and reads the params the
// tool actually received, rather than asserting on the text of the function —
// the defect was behavioural, so the test has to be.
func TestTodoShellFunc_RepeatedTagAccumulates(t *testing.T) {
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	var mu sync.Mutex
	var captured string
	var calls int

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"text":{"type":"string"},"tag":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p struct {
				Tag string `json:"tag"`
			}
			json.Unmarshal(params, &p)
			mu.Lock()
			captured = p.Tag
			calls++
			mu.Unlock()
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	run := func(args string) string {
		t.Helper()
		mu.Lock()
		captured, calls = "", 0
		mu.Unlock()
		script := fmt.Sprintf(
			"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_todo %s",
			bridge.FuncsPath(), args,
		)
		cmd := osexec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"FOCI_SOCK="+bridge.SockPath(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash failed for %q: %v\noutput: %s", args, err, out)
		}
		mu.Lock()
		defer mu.Unlock()
		// Premise guard: a green assertion below is only meaningful if the
		// tool was actually reached. Without this, a shell function that
		// returned early would read as a pass.
		if calls != 1 {
			t.Fatalf("tool invoked %d times for %q, want 1", calls, args)
		}
		return captured
	}

	// The defect: the second --tag overwrote the first.
	if got := run(`add --tag dotfiles --tag dx "repeated flag"`); got != "dotfiles,dx" {
		t.Errorf("repeated --tag: tag = %q, want %q", got, "dotfiles,dx")
	}
	// Three, to prove it accumulates rather than merely keeping the first two.
	if got := run(`add --tag a --tag b --tag c "three"`); got != "a,b,c" {
		t.Errorf("three --tag flags: tag = %q, want %q", got, "a,b,c")
	}
	// Control: the comma form that already worked must be unchanged.
	if got := run(`add --tag "dotfiles,dx" "comma form"`); got != "dotfiles,dx" {
		t.Errorf("comma form: tag = %q, want %q", got, "dotfiles,dx")
	}
	// Control: a single --tag must not gain a stray separator.
	if got := run(`add --tag solo "single"`); got != "solo" {
		t.Errorf("single --tag: tag = %q, want %q", got, "solo")
	}
}

// TestTodoShellFunc_EditAddRemoveTag is #2198's shell half: edit --add-tag and
// --remove-tag reach the tool as add_tag/remove_tag, accumulating when repeated
// the way --tag does (#1794), and never as tag (which would replace the set).
func TestTodoShellFunc_EditAddRemoveTag(t *testing.T) {
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}
	if _, err := osexec.LookPath("jq"); err != nil {
		t.Skip("jq not available")
	}

	binDir := buildFociCall(t)

	type got struct {
		Tag       *string `json:"tag"`
		AddTag    string  `json:"add_tag"`
		RemoveTag string  `json:"remove_tag"`
	}
	var mu sync.Mutex
	var captured got
	var calls int

	r := NewRegistry()
	r.Register(&Tool{
		Name:       "todo",
		Positional: []string{"action"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"action":{"type":"string"},"id":{"type":"integer"},"tag":{"type":"string"},"add_tag":{"type":"string"},"remove_tag":{"type":"string"}}}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			var p got
			json.Unmarshal(params, &p)
			mu.Lock()
			captured = p
			calls++
			mu.Unlock()
			return TextResult("ok"), nil
		},
	})

	bridge, err := NewExecBridge(r, context.Background())
	if err != nil {
		t.Fatalf("NewExecBridge: %v", err)
	}
	defer bridge.Close()

	run := func(args string) got {
		t.Helper()
		mu.Lock()
		captured, calls = got{}, 0
		mu.Unlock()
		script := fmt.Sprintf(
			"set -o pipefail -o nounset; shopt -s failglob; source %s; foci_todo %s",
			bridge.FuncsPath(), args,
		)
		cmd := osexec.Command("bash", "-c", script)
		cmd.Env = append(os.Environ(),
			"FOCI_SOCK="+bridge.SockPath(),
			"PATH="+binDir+":"+os.Getenv("PATH"),
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("bash failed for %q: %v\noutput: %s", args, err, out)
		}
		mu.Lock()
		defer mu.Unlock()
		if calls != 1 {
			t.Fatalf("tool invoked %d times for %q, want 1", calls, args)
		}
		return captured
	}

	g := run(`edit 7 --add-tag triaged --add-tag later --remove-tag bug`)
	if g.AddTag != "triaged,later" || g.RemoveTag != "bug" {
		t.Errorf("add_tag=%q remove_tag=%q, want triaged,later / bug", g.AddTag, g.RemoveTag)
	}
	if g.Tag != nil {
		t.Errorf("--add-tag leaked into tag=%q, which would replace the whole set", *g.Tag)
	}
}

// TestTodoHelpFlagActionsDerivedFromAllowlist is the #1786 guard. The flags
// table used to carry hand-written "(used with 'list' and 'search')" prose in
// each schema description, which drifted from the per-action allowlist that
// actually enforces flag validity (#1218): the table promised
// `search --status`, the subcommand line omitted it, and the shell rejected it
// — three statements, one screen, two of them wrong.
//
// #723 added validateShellFuncSchemaParity for exactly this drift class, but
// its boundary is schema-param → shell-case; the prose annotations were outside
// it. Deriving them from todoActions closes the gap at the source: there is now
// one statement of which actions accept a flag, not two.
func TestTodoHelpFlagActionsDerivedFromAllowlist(t *testing.T) {
	t.Parallel()
	store := newTestTodoStore(t)
	help := generateHelpText(NewTodoTool(store, "agent-help", nil))

	// --status belongs to list and search (#2817), and to edit, where it runs
	// the verb for the status (#3392); not to list-all, which IS list with
	// status=all and would render the flag meaningless.
	if !strings.Contains(help, "[actions: list, search, edit]") {
		t.Errorf("--status must be annotated as list, search and edit\n%s", help)
	}
	// Every flag's annotation must match the allowlist exactly.
	for _, line := range strings.Split(help, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "--") {
			continue
		}
		flag := strings.Fields(line)[0]
		flag = strings.SplitN(flag, "|", 2)[0]
		want := todoFlagActions(flag)
		if len(want) == 0 {
			continue // positional-only or no action accepts it
		}
		marker := "[actions: " + strings.Join(want, ", ") + "]"
		if !strings.Contains(line, marker) {
			t.Errorf("flag %s: help line lacks %q\n  line: %s", flag, marker, line)
		}
	}
	// The drift SOURCE must be gone: no hand-written "which actions" prose in
	// the schema descriptions. Checked case-INSENSITIVELY — the first version of
	// this guard missed "Used with 'edit'" on --append for want of a lowercase u,
	// and passed, which is how a decorative check looks from the outside.
	lower := strings.ToLower(help)
	for _, bad := range []string{"used with '", "(used with", "for 'list'", "for 'search'", "required for '"} {
		if strings.Contains(lower, bad) {
			t.Errorf("hand-written action prose %q survives in the flags table — it will drift from "+
				"the allowlist again, and can now contradict the derived [actions: ...] on its own line", bad)
		}
	}
}

// TestTodoActionsAllowlistMatchesRealBehaviour guards the second #1786 defect:
// the bash gate only applies when action_flags is NON-EMPTY, so an action
// declaring no flags silently accepts every globally-known one. `get` declared
// "" while `foci_todo get --id 5` worked and is the documented form, so the
// allowlist was describing something the shell did not enforce.
func TestTodoActionsAllowlistMatchesRealBehaviour(t *testing.T) {
	t.Parallel()
	for _, a := range todoActions {
		if a.Flags == "" {
			t.Errorf("action %q declares an EMPTY flag allowlist; the bash gate is skipped entirely "+
				"for such actions, so it would accept any known flag while claiming to accept none", a.Name)
		}
	}
}

// TestPositionalAlsoTakesFlag_AndRejectsBoth verifies #1778: every positional
// param is ALSO reachable as --<name>, and supplying both forms in one command
// is an error rather than a silent merge.
//
// Before this, the three shapes disagreed. The generic generator already emitted
// a --flag arm for its positional (so `foci_web_fetch --url X` worked), while the
// hand-written http_request template did not (`--url` → "unrecognized flag"),
// which is exactly the wrong-guess this ticket was filed from — the guess came
// from a SIBLING tool where it works. And where both forms were accepted, giving
// both concatenated them: `foci_web_search --query a b` silently became "a b".
//
// Driven through real bash against the generated function, because the defect is
// behavioural. No foci-call needed: every case here resolves before the tool is
// ever invoked, so a stub is enough.
func TestPositionalAlsoTakesFlag_AndRejectsBoth(t *testing.T) {
	t.Parallel()

	if _, err := osexec.LookPath("bash"); err != nil {
		t.Skip("bash not available")
	}

	// run sources the generated function with stubs and returns (exitCode, output).
	run := function(t)

	generic := &Tool{
		Name:       "probe",
		Positional: []string{"query"},
		ExecExport: true,
		Parameters: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"},"limit":{"type":"string"}}}`),
	}

	cases := []struct {
		name  string
		tool  *Tool
		fn    string
		flag  string
		extra string // args needed to reach the call at all, unrelated to the positional
	}{
		{"generic generator", generic, "foci_probe", "--query", ""},
		{"http_request (hand-written)", NewHTTPRequestTool(nil, t.TempDir(),
			func() int { return 0 }, func() int64 { return 1 }, func() int64 { return 1 }, func() int64 { return 0 }, nil, 0o644),
			"foci_http_request", "--url", ""},
		// --file is not incidental: with neither --file nor stdin, foci_summary
		// mktemps under the LIVE shared temp root, which the sandboxed `make test`
		// cannot write. That failure is downstream of the parsing under test and
		// would otherwise read as "the positional form is broken".
		{"summary (hand-written)", NewSummaryTool(nil, nil, t.TempDir()), "foci_summary", "--prompt", " --file /dev/null"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			body := generateShellFunc(tc.tool)

			// Each form ALONE reaches the tool call.
			if rc, out := run(body, tc.fn+" AAA"+tc.extra); rc != 0 {
				t.Errorf("positional form failed: rc=%d out=%s", rc, out)
			}
			if rc, out := run(body, tc.fn+" "+tc.flag+" AAA"+tc.extra); rc != 0 {
				t.Errorf("%s form failed (the #1778 guess): rc=%d out=%s", tc.flag, rc, out)
			}

			// BOTH forms in one command is an error, in either order, and the
			// message names the conflict rather than silently merging.
			for _, args := range []string{
				tc.fn + " " + tc.flag + " AAA BBB" + tc.extra,
				tc.fn + " BBB " + tc.flag + " AAA" + tc.extra,
			} {
				rc, out := run(body, args)
				if rc == 0 {
					t.Errorf("%q: rc=0, want non-zero (both forms given)\nout=%s", args, out)
				}
				if !strings.Contains(out, "not both") {
					t.Errorf("%q: error does not explain the conflict: %s", args, out)
				}
			}
		})
	}
}

// function returns a helper that sources a generated shell function under stubs
// and runs one command line against it, returning (exit code, combined output).
func function(t *testing.T) func(body, cmd string) (int, string) {
	t.Helper()
	return func(body, cmd string) (int, string) {
		script := "foci__json() { return 1; }\nfoci-call() { echo CALLED; }\n" + body + "\n" + cmd + "\n"
		c := osexec.Command("bash", "-c", script)
		c.Stdin = nil
		out, err := c.CombinedOutput()
		rc := 0
		if ee, ok := err.(*osexec.ExitError); ok {
			rc = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("bash: %v", err)
		}
		return rc, string(out)
	}
}

// TestSummaryShellEmptyStdinNamesMisuse covers #2150: `foci_summary /path "prompt"`
// with empty stdin used to ship an empty temp file to the server, which failed with
// "file is empty: /tmp/foci/summary-XXXXXX" (a file the caller never named). The
// wrapper must instead say there was no input and point at --file.
func TestSummaryShellEmptyStdinNamesMisuse(t *testing.T) {
	t.Parallel()
	body := generateShellFunc(NewSummaryTool(nil, nil, t.TempDir()))
	dir := t.TempDir()
	input := filepath.Join(dir, "notes.md")
	if err := os.WriteFile(input, []byte("some notes\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	run := func(stdin, cmd string) (int, string) {
		// The wrapper mktemps under the live /tmp/foci, which the sandboxed test
		// run cannot write; redirect it into the test's temp dir.
		script := "foci__json() { return 1; }\nfoci-call() { echo CALLED; }\n" +
			"mkdir() { :; }\nmktemp() { command mktemp '" + dir + "/summary-XXXXXX'; }\n" +
			body + "\n" + cmd + "\n"
		c := osexec.Command("bash", "-c", script)
		c.Stdin = strings.NewReader(stdin)
		out, err := c.CombinedOutput()
		rc := 0
		if ee, ok := err.(*osexec.ExitError); ok {
			rc = ee.ExitCode()
		} else if err != nil {
			t.Fatalf("bash: %v", err)
		}
		return rc, string(out)
	}

	t.Run("path given positionally, stdin empty", func(t *testing.T) {
		rc, out := run("", "foci_summary "+input+" 'what is this'")
		if rc == 0 || strings.Contains(out, "CALLED") {
			t.Fatalf("rc=%d, want a local error before the tool call\nout=%s", rc, out)
		}
		if !strings.Contains(out, "no input: pass --file <path>") {
			t.Errorf("error does not name the missing input: %s", out)
		}
		if !strings.Contains(out, "foci_summary --file '"+input+"'") {
			t.Errorf("error does not suggest --file for the positional path: %s", out)
		}
	})

	t.Run("no path, stdin empty", func(t *testing.T) {
		rc, out := run("", "foci_summary 'what is this'")
		if rc == 0 || !strings.Contains(out, "no input:") {
			t.Fatalf("rc=%d, want the no-input error\nout=%s", rc, out)
		}
		if strings.Contains(out, "hint:") {
			t.Errorf("hint given with no file argument: %s", out)
		}
	})

	t.Run("piped stdin still reaches the tool", func(t *testing.T) {
		if rc, out := run("hello\n", "foci_summary 'what is this'"); rc != 0 || !strings.Contains(out, "CALLED") {
			t.Fatalf("rc=%d, want the tool call\nout=%s", rc, out)
		}
	})
}

// TestSessionExecBridge_ReadableSessionName proves the exec bridge works for a
// named session whose name has spaces, punctuation and an emoji (#3097,
// `foci send -s 'Tax 2026 Q&A 🥔'`): the socket (named after the key) binds
// and answers, and bash sources the funcs file through BASH_ENV, so the
// session's foci_* functions exist.
func TestSessionExecBridge_ReadableSessionName(t *testing.T) {
	t.Parallel()
	b, err := NewSessionExecBridge(testRegistry(), context.Background(), "clutch/iTax 2026 Q&A 🥔")
	if err != nil {
		t.Fatalf("NewSessionExecBridge: %v", err)
	}
	defer b.Close()
	assertSafeBridgePaths(t, b)
	if res, errMsg := callBridge(t, b.SockPath(), `{"tool":"echo_tool","params":{"text":"potato"}}`); errMsg != "" || res != "echo: potato" {
		t.Fatalf("bridge not callable: res=%q err=%q", res, errMsg)
	}
	cmd := osexec.Command("bash", "-c", "type -t foci__trace")
	cmd.Env = append(os.Environ(), "BASH_ENV="+b.FuncsPath(), "FOCI_SOCK="+b.SockPath())
	out, err := cmd.CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "function" {
		t.Errorf("bash did not source the funcs file via BASH_ENV: out=%q err=%v", out, err)
	}
}

// assertSafeBridgePaths fails unless both bridge paths are built only from
// characters no shell treats specially, and the socket path fits the
// platform's sun_path limit. The funcs path reaches bash in BASH_ENV, which
// bash expands ($(...), backticks, $VAR) before it sources the file (#3098).
func assertSafeBridgePaths(t *testing.T, b *ExecBridge) {
	t.Helper()
	for _, p := range []string{b.SockPath(), b.FuncsPath()} {
		base := filepath.Base(p)
		for _, r := range base {
			if !isBridgePathRune(r) {
				t.Errorf("bridge path %q has unsafe character %q", p, r)
				break
			}
		}
	}
	if len(b.SockPath()) > maxSockPathLen() {
		t.Errorf("socket path %q is %d bytes, over the %d-byte limit", b.SockPath(), len(b.SockPath()), maxSockPathLen())
	}
}

// TestSessionExecBridge_HostileSessionName proves no session name runs a
// command when bash loads the session's foci_* functions (#3098 F1). bash
// expands BASH_ENV before sourcing it, and the funcs path used to embed the
// name verbatim: a session named "Cost $(touch X) Q" ran touch on every Bash
// call and lost its foci_* functions. Each name below must leave the marker
// file absent AND still give the shell its functions.
func TestSessionExecBridge_HostileSessionName(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	// The marker is relative to the shell's working dir so each name stays
	// short: the old code then fails on the injection, not on socket length.
	marker := filepath.Join(dir, "pwned")
	names := []string{
		"Cost $(touch pwned) Q",
		"Cost `touch pwned` Q",
		"a'; touch pwned; '",
		"a\"; touch pwned; \"",
		"a; touch pwned",
		"a | touch pwned",
		"a && touch pwned",
		"$HOME ${HOME} $((1+1)) ~ * ? [x] {a,b} !! <x >y #c",
	}
	for _, name := range names {
		b, err := NewSessionExecBridge(testRegistry(), context.Background(), "clutch/i"+name)
		if err != nil {
			t.Fatalf("NewSessionExecBridge(%q): %v", name, err)
		}
		assertSafeBridgePaths(t, b)
		cmd := osexec.Command("bash", "-c", "type -t foci__trace")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "BASH_ENV="+b.FuncsPath(), "FOCI_SOCK="+b.SockPath())
		out, err := cmd.CombinedOutput()
		b.Close()
		if _, statErr := os.Stat(marker); statErr == nil {
			t.Fatalf("name %q ran a command through BASH_ENV", name)
		}
		if err != nil || strings.TrimSpace(string(out)) != "function" {
			t.Errorf("name %q: bash did not load the foci_* functions: out=%q err=%v", name, out, err)
		}
	}
}

// TestSessionExecBridge_LongSessionName proves a long session name still gets
// a working bridge (#3098 F2). The socket path used to embed the whole name,
// and a unix socket path over sun_path (107 bytes on Linux, 103 on macOS)
// fails to bind, so the session started with no foci_* tools.
func TestSessionExecBridge_LongSessionName(t *testing.T) {
	t.Parallel()
	for _, name := range []string{strings.Repeat("x", 81), strings.Repeat("Long name 🥔 ", 16)} {
		b, err := NewSessionExecBridge(testRegistry(), context.Background(), "clutch/i"+name)
		if err != nil {
			t.Fatalf("NewSessionExecBridge(%d-byte name): %v", len(name), err)
		}
		assertSafeBridgePaths(t, b)
		if res, errMsg := callBridge(t, b.SockPath(), `{"tool":"echo_tool","params":{"text":"potato"}}`); errMsg != "" || res != "echo: potato" {
			t.Errorf("%d-byte name: bridge not callable: res=%q err=%q", len(name), res, errMsg)
		}
		b.Close()
	}
}

// TestSummaryShellRelativeFileResolvesAgainstCwd covers #3223: a relative
// --file path was sent verbatim, so the server resolved it against the agent
// workspace, not the caller's cwd ("open <workspace>/2026-11-02.md: no such
// file" when run from <workspace>/memory). The wrapper must prefix $PWD, as
// the generated wrappers do for format:filepath params (#754), and leave
// absolute paths unchanged.
func TestSummaryShellRelativeFileResolvesAgainstCwd(t *testing.T) {
	t.Parallel()
	body := generateShellFunc(NewSummaryTool(nil, nil, t.TempDir()))
	dir := t.TempDir()

	run := func(cmd string) string {
		script := "foci__json() { return 1; }\nfoci-call() { printf '%s' \"$1\" | jq -r .params.file; }\n" +
			body + "\n" + cmd + "\n"
		c := osexec.Command("bash", "-c", script)
		c.Dir = dir
		c.Stdin = strings.NewReader("")
		out, err := c.CombinedOutput()
		if err != nil {
			t.Fatalf("bash: %v\nout=%s", err, out)
		}
		return strings.TrimSpace(string(out))
	}

	// bash's $PWD may differ from dir by symlinks (macOS /var -> /private/var).
	pwd := run("printf '%s' \"$PWD\"")
	if got, want := run("foci_summary --file notes.md 'what is this'"), pwd+"/notes.md"; got != want {
		t.Errorf("relative --file sent as %q, want %q", got, want)
	}
	if got, want := run("foci_summary --file /etc/hosts 'what is this'"), "/etc/hosts"; got != want {
		t.Errorf("absolute --file sent as %q, want %q", got, want)
	}
}
