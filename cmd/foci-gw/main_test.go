package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/anthropic"
	"foci/internal/config"
	"foci/internal/memory"
	"foci/internal/secrets"
	focitools "foci/internal/tools"
)

func TestGracefulShutdown_AllIdle(t *testing.T) {
	t.Parallel()
	agents := map[string]*agentInstance{
		"a": {id: "a", ag: &agent.Agent{}},
		"b": {id: "b", ag: &agent.Agent{}},
	}
	start := time.Now()
	gracefulShutdown(agents, 5*time.Second)
	// The idle path returns on gracefulShutdown's first loop iteration with no
	// tick sleep at all (see cmd/foci-gw/shutdown.go), so real work here is
	// sub-millisecond; a regression that reintroduced polling would balloon
	// this toward the 5s internal deadline, not creep up by tens of ms. The
	// bound is a generous hang-guard against that class of bug, not a
	// precision check — under host load a scheduling delay on a trivial map
	// iteration could plausibly exceed a tight window (was 200ms; #2000).
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("shutdown took %v, expected near-instant when all idle", elapsed)
	}
}

func TestGracefulShutdown_WaitsForProcessing(t *testing.T) {
	t.Parallel()
	const sk = "a/c1"
	ag := &agent.Agent{}
	ag.SetTurnInFlightForTest(sk, true)

	agents := map[string]*agentInstance{
		"a": {id: "a", ag: ag},
	}

	// Complete the "turn" after 300ms
	go func() {
		time.Sleep(300 * time.Millisecond)
		ag.SetTurnInFlightForTest(sk, false)
	}()

	start := time.Now()
	gracefulShutdown(agents, 5*time.Second)
	elapsed := time.Since(start)

	// The lower bound is safe under load: time.Sleep(300ms) never returns
	// early, so elapsed can only grow, not shrink, below the nominal delay.
	// The upper bound used to be 2s (6.6x nominal); widened to comfortably
	// clear scheduling jitter on both the background clearer and
	// gracefulShutdown's 100ms poll tick, while staying well under the 5s
	// internal deadline passed to gracefulShutdown (#2000).
	if elapsed < 250*time.Millisecond {
		t.Errorf("shutdown returned too early (%v), should wait for processing", elapsed)
	}
	if elapsed > 4*time.Second {
		t.Errorf("shutdown took too long (%v), should complete soon after agent finishes", elapsed)
	}
}

func TestGracefulShutdown_TimesOut(t *testing.T) {
	t.Parallel()
	const sk = "a/c1"
	ag := &agent.Agent{}
	ag.SetTurnInFlightForTest(sk, true) // never cleared — simulates stuck agent

	agents := map[string]*agentInstance{
		"a": {id: "a", ag: ag},
	}

	start := time.Now()
	gracefulShutdown(agents, 500*time.Millisecond)
	elapsed := time.Since(start)

	// Lower bound is safe under load (time.After(500ms) cannot fire early).
	// Upper bound guards "did it respect the configured timeout" rather than
	// exact precision — widened from 2s (4x nominal) to clear scheduling
	// jitter on the poll loop while still failing fast if the timeout were
	// ignored entirely (#2000).
	if elapsed < 400*time.Millisecond || elapsed > 5*time.Second {
		t.Errorf("shutdown took %v, expected ~500ms timeout", elapsed)
	}

	ag.SetTurnInFlightForTest(sk, false)
}

func TestReadAndConsumeWelcomeFile(t *testing.T) {
	t.Parallel()
	// Proves that readAndConsumeWelcomeFile reads the file, deletes it, and
	// returns the trimmed content.
	dir := t.TempDir()

	welcomePath := filepath.Join(dir, "WELCOME.md")
	os.WriteFile(welcomePath, []byte("# Updated\n\nNew stuff here."), 0644)

	content := readAndConsumeWelcomeFile(welcomePath)

	// File should be deleted
	if _, err := os.Stat(welcomePath); !os.IsNotExist(err) {
		t.Error("welcome file should be deleted after reading")
	}

	// Should return the changelog content
	if content == "" {
		t.Fatal("expected non-empty content from welcome file")
	}
	if !strings.Contains(content, "New stuff here") {
		t.Errorf("content should contain file text, got %q", content)
	}
}

func TestReadAndConsumeWelcomeFile_NoFile(t *testing.T) {
	t.Parallel()
	// Proves that a missing file returns empty string without error.
	content := readAndConsumeWelcomeFile("/nonexistent/path/WELCOME.md")
	if content != "" {
		t.Errorf("expected empty content when no file, got %q", content)
	}
}

func TestReadAndConsumeWelcomeFile_EmptyFile(t *testing.T) {
	t.Parallel()
	// Proves that an empty file is consumed (deleted) but returns empty string.
	dir := t.TempDir()

	welcomePath := filepath.Join(dir, "WELCOME.md")
	os.WriteFile(welcomePath, []byte(""), 0644)

	content := readAndConsumeWelcomeFile(welcomePath)

	// File should be deleted even if empty
	if _, err := os.Stat(welcomePath); !os.IsNotExist(err) {
		t.Error("empty welcome file should be deleted")
	}

	// Should return empty content
	if content != "" {
		t.Errorf("expected empty content for empty file, got %q", content)
	}
}

func TestReadAndConsumeWelcomeFile_EmptyPath(t *testing.T) {
	t.Parallel()
	// Proves that an empty path returns empty string without panic.
	content := readAndConsumeWelcomeFile("")
	if content != "" {
		t.Errorf("expected empty content for empty path, got %q", content)
	}
}

// ========== buildEnvironmentBlock visibility tests ==========

func TestBuildEnvironmentBlock_VisibilitySection(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		toolCalls config.ToolCallDisplay
		thinking  config.ShowThinking
		wantTool  string
		wantThink string
	}{
		{
			name:      "off/off",
			toolCalls: config.ToolCallOff,
			thinking:  config.ShowThinkingOff,
			wantTool:  "hidden from the user",
			wantThink: "hidden from the user",
		},
		{
			name:      "preview/compact",
			toolCalls: config.ToolCallPreview,
			thinking:  config.ShowThinkingCompact,
			wantTool:  "brief previews",
			wantThink: "toggle button",
		},
		{
			name:      "full/true",
			toolCalls: config.ToolCallFull,
			thinking:  config.ShowThinkingTrue,
			wantTool:  "fully visible",
			wantThink: "shown inline",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			acfg := config.AgentConfig{
				ID:        "test",
				Workspace: "/tmp/test",
			}
			cfg := &config.Config{
				Platforms: []config.PlatformConfig{{
					ID: "telegram",
					Display: config.DisplayConfig{
						ShowToolCalls: &tt.toolCalls,
						ShowThinking:  &tt.thinking,
					},
				}},
				Logging: config.LoggingConfig{
					EventFile: "/tmp/foci.log",
				},
			}

			block := buildEnvironmentAPI(acfg, "/tmp/foci.toml", cfg, config.Resolve(cfg, acfg), 0, nil, nil, "", false)

			if !strings.Contains(block, "## Visibility") {
				t.Error("expected Visibility section")
			}
			if !strings.Contains(block, tt.wantTool) {
				t.Errorf("expected tool call description containing %q", tt.wantTool)
			}
			if !strings.Contains(block, tt.wantThink) {
				t.Errorf("expected thinking description containing %q", tt.wantThink)
			}
		})
	}
}

func TestBuildEnvironmentBlock_AgentOverridesGlobal(t *testing.T) {
	t.Parallel()
	acfg := config.AgentConfig{
		ID:        "test",
		Workspace: "/tmp/test",
		Display: config.DisplayConfig{
			ShowToolCalls: config.Ptr(config.ToolCallFull),
			ShowThinking:  config.Ptr(config.ShowThinkingTrue),
		},
	}
	cfg := &config.Config{
		Platforms: []config.PlatformConfig{{
			ID: "telegram",
			Display: config.DisplayConfig{
				ShowToolCalls: config.Ptr(config.ToolCallOff),
				ShowThinking:  config.Ptr(config.ShowThinkingOff),
			},
		}},
		Logging: config.LoggingConfig{
			EventFile: "/tmp/foci.log",
		},
	}

	block := buildEnvironmentAPI(acfg, "/tmp/foci.toml", cfg, config.Resolve(cfg, acfg), 0, nil, nil, "", false)

	// Agent overrides should win
	if !strings.Contains(block, "fully visible") {
		t.Error("expected agent override for tool calls (full), got global (off)")
	}
	if !strings.Contains(block, "shown inline") {
		t.Error("expected agent override for thinking (true), got global (off)")
	}
}

// TestBuildEnvironmentBlock_VisibilityFollowsSessionPlatform proves the
// Visibility section describes what the session's own platform shows (#3485):
// a Telegram chat with its own show_tool_calls is told tool calls are visible,
// while the same agent's app chat is not.
func TestBuildEnvironmentBlock_VisibilityFollowsSessionPlatform(t *testing.T) {
	t.Parallel()
	cfg := &config.Config{
		Platforms: []config.PlatformConfig{
			{ID: "app", Display: config.DisplayConfig{ShowToolCalls: config.Ptr(config.ToolCallOff)}},
		},
		Logging: config.LoggingConfig{EventFile: "/tmp/foci.log"},
	}
	acfg := config.AgentConfig{ID: "test", Workspace: "/tmp/test", Platforms: []config.PlatformConfig{
		{ID: "telegram", Display: config.DisplayConfig{ShowToolCalls: config.Ptr(config.ToolCallFull)}},
	}}
	rc := config.Resolve(cfg, acfg)
	for platform, want := range map[string]string{
		"telegram": "Tool calls are fully visible",
		"app":      "Tool calls are hidden from the user",
		"":         "Tool calls are hidden from the user",
	} {
		api := buildEnvironmentAPI(acfg, "/tmp/foci.toml", cfg, rc, 0, nil, nil, platform, false)
		delegated := buildEnvironmentDelegated(acfg, "/tmp/foci.toml", cfg, rc, rc.Permissions, 0, nil, nil, nil, platform, false)
		if !strings.Contains(api, want) || !strings.Contains(delegated, want) {
			t.Errorf("platform %q: Visibility section lacks %q", platform, want)
		}
	}
}

func TestBuildEnvironmentBlock_CrontabInfo(t *testing.T) {
	t.Parallel()
	acfg := config.AgentConfig{
		ID:        "test",
		Workspace: "/tmp/test",
	}
	cfg := &config.Config{
		Environment: config.EnvironmentConfig{
			Enabled: config.Ptr[bool](true),
		},
		Logging: config.LoggingConfig{
			EventFile: "/tmp/foci.log",
		},
	}

	// Test with 0 cron jobs
	block := buildEnvironmentAPI(acfg, "/tmp/foci.toml", cfg, config.Resolve(cfg, acfg), 0, nil, nil, "", false)
	if !strings.Contains(block, "You may schedule recurring tasks using crontab. You have 0 jobs scheduled.") {
		t.Error("expected crontab info with 0 jobs")
	}

	// Test with 3 cron jobs
	block = buildEnvironmentAPI(acfg, "/tmp/foci.toml", cfg, config.Resolve(cfg, acfg), 3, nil, nil, "", false)
	if !strings.Contains(block, "You may schedule recurring tasks using crontab. You have 3 jobs scheduled.") {
		t.Error("expected crontab info with 3 jobs")
	}
}

func TestBuildEnvironmentDelegated(t *testing.T) {
	t.Parallel()
	acfg := config.AgentConfig{
		ID:        "clutch",
		Workspace: "/home/foci/clutch",
		Backend:   "claude-code",
	}
	cfg := &config.Config{
		Logging: config.LoggingConfig{
			EventFile: "/tmp/foci.log",
		},
	}
	rc := config.Resolve(cfg, acfg)
	shellTools := []focitools.ExportedTool{
		{Name: "foci_http_request", Description: "Make an HTTP request."},
		{Name: "foci_memory_search", Description: "Search memory files and conversation history."},
		{Name: "foci_send_to_chat", Description: "Send a proactive message to the user."},
		{Name: "foci_todo", Description: "Manage a persistent todo list."},
		{Name: "foci_web_fetch", Description: "Fetch a URL and return its content as clean Markdown."},
		{Name: "foci_web_search", Description: "Search the web using Brave Search API."},
	}

	block := buildEnvironmentDelegated(acfg, "/tmp/foci.toml", cfg, rc, rc.Permissions, 3, []string{"telegram"}, shellTools, nil, "", false)

	// Core sections present
	if !strings.Contains(block, "You are running on **foci**") {
		t.Error("expected foci identity")
	}
	if !strings.Contains(block, "Agent ID: clutch") {
		t.Error("expected agent ID")
	}

	// Delegated-specific sections
	if !strings.Contains(block, "## Backend") {
		t.Error("expected Backend section")
	}
	if !strings.Contains(block, "Claude Code") {
		t.Error("expected Claude Code mention")
	}
	if !strings.Contains(block, "## Foci Shell Tools") {
		t.Error("expected Shell Tools section")
	}
	for _, tool := range shellTools {
		if !strings.Contains(block, tool.Name) {
			t.Errorf("expected shell tool %q in block", tool.Name)
		}
		if !strings.Contains(block, tool.Description) {
			t.Errorf("expected description %q in block", tool.Description)
		}
	}

	// Crontab awareness present (shared with API path); job count rendered.
	if !strings.Contains(block, "3 jobs scheduled") {
		t.Error("expected crontab job count in delegated block")
	}

	// Should NOT have the API-only Task List section (CC uses native task tools)
	if strings.Contains(block, "Task List") {
		t.Error("delegated block should not mention Task List")
	}
}

// ========== Per-agent memory tests ==========

func TestBuildAgentMemorySources_GlobalOnly(t *testing.T) {
	t.Parallel()
	global := map[string]memory.SourceConfig{
		"canonical": {Dir: "/shared/memory", Weight: 1.0},
		"docs":      {Dir: "/shared/docs", Weight: 0.5},
	}
	combined := buildAgentMemorySources(global, nil)

	if len(combined) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(combined))
	}
	if combined["canonical"].Weight != 1.0 {
		t.Errorf("canonical weight = %v, want 1.0", combined["canonical"].Weight)
	}
	if combined["docs"].Weight != 0.5 {
		t.Errorf("docs weight = %v, want 0.5", combined["docs"].Weight)
	}
}

func TestBuildAgentMemorySources_AgentOnly(t *testing.T) {
	t.Parallel()
	agentSources := []config.MemorySource{
		{Name: "workspace", Dir: "/agent/memory", Weight: 0.8},
	}
	combined := buildAgentMemorySources(nil, agentSources)

	if len(combined) != 1 {
		t.Fatalf("expected 1 source, got %d", len(combined))
	}
	src, ok := combined["agent/workspace"]
	if !ok {
		t.Fatal("expected 'agent:workspace' key")
	}
	// Weight should include AgentMemoryBoost (1.0)
	expectedWeight := 0.8 + AgentMemoryBoost
	if src.Weight != expectedWeight {
		t.Errorf("agent source weight = %v, want %v (base 0.8 + boost %v)", src.Weight, expectedWeight, AgentMemoryBoost)
	}
}

func TestBuildAgentMemorySources_Combined(t *testing.T) {
	t.Parallel()
	global := map[string]memory.SourceConfig{
		"canonical": {Dir: "/shared/memory", Weight: 1.0},
	}
	agentSources := []config.MemorySource{
		{Name: "workspace", Dir: "/agent/memory", Weight: 1.0},
	}
	combined := buildAgentMemorySources(global, agentSources)

	if len(combined) != 2 {
		t.Fatalf("expected 2 sources, got %d", len(combined))
	}

	// Global source unchanged
	if combined["canonical"].Weight != 1.0 {
		t.Errorf("global weight = %v, want 1.0", combined["canonical"].Weight)
	}

	// Agent source boosted
	agentSrc := combined["agent/workspace"]
	expectedWeight := 1.0 + AgentMemoryBoost
	if agentSrc.Weight != expectedWeight {
		t.Errorf("agent weight = %v, want %v", agentSrc.Weight, expectedWeight)
	}

	// Agent source should rank higher than global with same base weight
	if agentSrc.Weight <= combined["canonical"].Weight {
		t.Error("agent-specific source should have higher weight than global source with same base weight")
	}
}

func TestBuildAgentMemorySources_Empty(t *testing.T) {
	t.Parallel()
	combined := buildAgentMemorySources(nil, nil)
	if len(combined) != 0 {
		t.Errorf("expected 0 sources, got %d", len(combined))
	}
}

func TestPerAgentMemoryIndex(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()

	// Create directories for global and agent-specific memory
	globalDir := filepath.Join(dir, "global")
	agentDir := filepath.Join(dir, "agent")
	os.MkdirAll(globalDir, 0755)
	os.MkdirAll(agentDir, 0755)

	// Write test files
	os.WriteFile(filepath.Join(globalDir, "shared.md"), []byte("Global shared knowledge about Go interfaces"), 0644)
	os.WriteFile(filepath.Join(agentDir, "local.md"), []byte("Agent-specific knowledge about Go interfaces"), 0644)

	// Build combined sources (simulating what main.go does)
	global := map[string]memory.SourceConfig{
		"global": {Dir: globalDir, Weight: 1.0},
	}
	agentSources := []config.MemorySource{
		{Name: "local", Dir: agentDir, Weight: 1.0},
	}
	combined := buildAgentMemorySources(global, agentSources)

	// Create per-agent index
	dbPath := filepath.Join(dir, "memory-test.db")
	idx, err := memory.NewIndex(dbPath, combined, 0, 0.1)
	if err != nil {
		t.Fatalf("NewIndex: %v", err)
	}
	defer idx.Close()

	if err := idx.Reindex(); err != nil {
		t.Fatalf("Reindex: %v", err)
	}

	results, err := idx.Search("Go interfaces", "", nil)
	if err != nil {
		t.Fatalf("Search: %v", err)
	}
	if len(results) != 2 {
		t.Fatalf("expected 2 results, got %d", len(results))
	}

	// Agent-specific source should rank higher due to weight boost
	if results[0].Source != "agent/local" {
		t.Errorf("first result source = %q, want 'agent:local' (should rank higher due to boost)", results[0].Source)
	}
	if results[1].Source != "global" {
		t.Errorf("second result source = %q, want 'global'", results[1].Source)
	}
}

// ========== /-/reload-credentials endpoint tests ==========

func TestReloadCredentialsEndpoint_Success(t *testing.T) {
	t.Parallel()
	// Write a secrets.toml with an API key
	dir := t.TempDir()
	secretsPath := filepath.Join(dir, "secrets.toml")
	os.WriteFile(secretsPath, []byte(`[anthropic]
api_key = "sk-ant-test-new-token-value-for-reload"`+"\n"), 0600)

	holder := anthropic.NewTokenHolder("old-token")
	cfg := &config.Config{}

	reloadFn := func() error {
		st, err := secrets.Load(secretsPath)
		if err != nil {
			return err
		}
		token, _ := st.Get("anthropic.api_key")
		if token == "" {
			return nil
		}
		holder.Set(token)
		return nil
	}

	d, _ := httpTestSetup(t, httpTestOpts{})
	d.cfg = cfg
	d.reloadCredentials = reloadFn
	mux := newTestMux(d)

	req := httptest.NewRequest(http.MethodPost, "/-/reload-credentials", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body: %s", w.Code, w.Body.String())
	}

	var resp map[string]string
	json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["status"] == "" {
		t.Error("expected non-empty status in response")
	}

	tok, _ := holder.Get()
	expected := "sk-ant-test-new-token-value-for-reload"
	if tok != expected {
		t.Errorf("holder token = %q, want %q", tok, expected)
	}
}

func TestReloadCredentialsEndpoint_MethodNotAllowed(t *testing.T) {
	t.Parallel()
	d, _ := httpTestSetup(t, httpTestOpts{})
	d.reloadCredentials = func() error { return nil }
	mux := newTestMux(d)

	req := httptest.NewRequest(http.MethodGet, "/-/reload-credentials", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusMethodNotAllowed {
		t.Errorf("status = %d, want 405", w.Code)
	}
}

func TestReloadCredentialsEndpoint_NotRegisteredWithoutHolder(t *testing.T) {
	t.Parallel()
	// reloadCredentials stays nil — endpoint should not be registered.
	d, _ := httpTestSetup(t, httpTestOpts{})
	mux := newTestMux(d)

	req := httptest.NewRequest(http.MethodPost, "/-/reload-credentials", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)

	if w.Code != http.StatusNotFound {
		t.Errorf("status = %d, want 404 (endpoint not registered)", w.Code)
	}
}

func TestPprofGatedByConfig(t *testing.T) {
	t.Parallel()
	// Proves /debug/pprof/* returns 404 when the gate is off and 200 when on.
	// The gate is seeded from [debug] enable_pprof at startup (as main.go does).
	enabled := true
	cases := []struct {
		name       string
		cfg        *config.Config
		wantStatus int
	}{
		{"default off", &config.Config{}, http.StatusNotFound},
		{"explicitly on", &config.Config{Debug: config.DebugConfig{EnablePprof: &enabled}}, http.StatusOK},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gate := &atomic.Bool{}
			gate.Store(config.DerefBool(tc.cfg.Debug.EnablePprof))
			d, _ := httpTestSetup(t, httpTestOpts{})
			d.cfg = tc.cfg
			d.pprofGate = gate
			mux := newTestMux(d)
			req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, req)
			if w.Code != tc.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tc.wantStatus)
			}
		})
	}
}

func TestPprofLiveToggle(t *testing.T) {
	t.Parallel()
	// Proves the pprof gate can be toggled at runtime via POST /-/pprof,
	// and that the change takes effect immediately without a restart.
	gate := &atomic.Bool{} // start disabled
	d, _ := httpTestSetup(t, httpTestOpts{})
	d.pprofGate = gate
	mux := newTestMux(d)

	// Initially off → 404
	req := httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("before toggle: status = %d, want 404", w.Code)
	}

	// Toggle on via POST /-/pprof
	req = httptest.NewRequest(http.MethodPost, "/-/pprof", strings.NewReader(`{"enabled":true}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("toggle POST: status = %d, want 200", w.Code)
	}

	// Now pprof is reachable → 200
	req = httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("after toggle on: status = %d, want 200", w.Code)
	}

	// Toggle off
	req = httptest.NewRequest(http.MethodPost, "/-/pprof", strings.NewReader(`{"enabled":false}`))
	req.Header.Set("Content-Type", "application/json")
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusOK {
		t.Fatalf("toggle-off POST: status = %d, want 200", w.Code)
	}

	// Back to 404
	req = httptest.NewRequest(http.MethodGet, "/debug/pprof/", nil)
	w = httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusNotFound {
		t.Fatalf("after toggle off: status = %d, want 404", w.Code)
	}
}

func TestSendBodySizeLimit(t *testing.T) {
	t.Parallel()
	// Proves POST /send rejects an over-cap request body with 413 before it is
	// buffered, rather than reading an unbounded body into memory. (P3.)
	d, _ := httpTestSetup(t, httpTestOpts{})
	mux := newTestMux(d)
	big := strings.Repeat("a", (1<<20)+1024) // just over the 1 MiB cap
	body := `{"text":"` + big + `"}`
	req := httptest.NewRequest(http.MethodPost, "/send", strings.NewReader(body))
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, req)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("status = %d, want 413", w.Code)
	}
}

func TestAuthMiddleware(t *testing.T) {
	t.Parallel()
	const apiKey = "test-secret-key"

	backend := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("ok"))
	})

	handler := authMiddleware(apiKey, backend)

	tests := []struct {
		name       string
		path       string
		bearer     string // Authorization: Bearer value
		queryKey   string // api_key query param
		wantStatus int
	}{
		{
			name:       "bearer valid",
			path:       "/status",
			bearer:     apiKey,
			wantStatus: http.StatusOK,
		},
		{
			name:       "bearer invalid",
			path:       "/status",
			bearer:     "wrong-key",
			wantStatus: http.StatusForbidden,
		},
		{
			// The api_key query param is a credential-in-URL (leaks via proxy /
			// access logs), so it is honored ONLY on /voice (WebSocket compat).
			// On any other path a valid query key is ignored -> unauthenticated.
			name:       "query param ignored off /voice",
			path:       "/status",
			queryKey:   apiKey,
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "query param valid on /voice",
			path:       "/voice",
			queryKey:   apiKey,
			wantStatus: http.StatusOK,
		},
		{
			name:       "query param invalid on /voice",
			path:       "/voice",
			queryKey:   "wrong-key",
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "no auth",
			path:       "/status",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "voice endpoint requires auth",
			path:       "/voice",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "voice endpoint with bearer",
			path:       "/voice",
			bearer:     apiKey,
			wantStatus: http.StatusOK,
		},
		{
			name:       "bearer on send",
			path:       "/send",
			bearer:     apiKey,
			wantStatus: http.StatusOK,
		},
		{
			name:       "no auth on command",
			path:       "/command",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "no auth on reload-credentials",
			path:       "/-/reload-credentials",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "bearer on reload-credentials",
			path:       "/-/reload-credentials",
			bearer:     apiKey,
			wantStatus: http.StatusOK,
		},
		{
			// /app/* self-authenticates downstream (Hub.authMaster / ServeWS
			// against app.api_key), so the outer http.api_key gate must NOT run
			// for it — even with no bearer the request reaches the backend.
			name:       "app path bypasses outer gate (no auth)",
			path:       "/app/pair",
			wantStatus: http.StatusOK,
		},
		{
			// A wrong outer key on /app/* must also pass through — the real
			// credential is app.api_key, checked by the downstream handler.
			name:       "app path bypasses outer gate (wrong key)",
			path:       "/app/ws",
			bearer:     "wrong-key",
			wantStatus: http.StatusOK,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			target := tt.path
			if tt.queryKey != "" {
				target += "?api_key=" + tt.queryKey
			}
			req := httptest.NewRequest(http.MethodGet, target, nil)
			if tt.bearer != "" {
				req.Header.Set("Authorization", "Bearer "+tt.bearer)
			}
			w := httptest.NewRecorder()
			handler.ServeHTTP(w, req)

			if w.Code != tt.wantStatus {
				t.Errorf("status = %d, want %d", w.Code, tt.wantStatus)
			}
		})
	}
}
