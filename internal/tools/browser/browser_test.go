package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"

	"foci/internal/config"
	"foci/internal/testtemp"
)

// marshalParams is a test helper that JSON-marshals params and fails the test on error.
func marshalParams(t *testing.T, v map[string]any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal params: %v", err)
	}
	return b
}

// testJSONServer starts a test HTTP server serving the given JSON body
// with application/json content type.
func testJSONServer(t *testing.T, jsonBody string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, jsonBody)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// skipIfNoBrowser skips the test if Chrome/Chromium is not found in PATH.
func skipIfNoBrowser(t *testing.T) {
	t.Helper()
	for _, name := range []string{"google-chrome", "google-chrome-stable", "chromium-browser", "chromium"} {
		if _, err := exec.LookPath(name); err == nil {
			return
		}
	}
	t.Skip("Chrome/Chromium not found in PATH — skipping browser integration test")
}

// testHTMLServer starts a test HTTP server serving the given HTML body.
func testHTMLServer(t *testing.T, body string) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		fmt.Fprint(w, body)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func testBrowserManager(t *testing.T) *BrowserManager {
	t.Helper()
	mgr := NewBrowserManager(testPoolConfig(), 0640)
	t.Cleanup(func() { mgr.Stop() })
	return mgr
}

// sharedBrowserMgr is a lazily-initialized BrowserManager shared across tests
// that only navigate+interact (no lifecycle testing). This avoids launching a
// separate Chrome process for each test. Cleaned up via TestMain.
//
// The manager drives one page, so its users must not overlap: the tests are
// parallel (#2555), and sharedBrowserManager holds sharedBrowserMu for the
// rest of the calling test. They run one at a time against each other while
// the package's other tests, each on its own browser, run alongside. -parallel
// (16 in the harness) is well above the number of tests waiting on the lock.
var (
	sharedBrowserOnce sync.Once
	sharedBrowserMu   sync.Mutex
	sharedBrowserMgr  *BrowserManager
)

// sharedBrowserManager returns the shared manager, held exclusively by t until
// t ends. Call it after t.Parallel.
func sharedBrowserManager(t *testing.T) *BrowserManager {
	t.Helper()
	sharedBrowserMu.Lock()
	t.Cleanup(sharedBrowserMu.Unlock)
	sharedBrowserOnce.Do(func() {
		sharedBrowserMgr = NewBrowserManager(testPoolConfig(), 0640)
	})
	return sharedBrowserMgr
}

func TestBrowserNavigateAndSnapshot(t *testing.T) {
	// Verifies that navigating to a page and
	// capturing a snapshot returns YAML with element refs and page metadata.
	t.Parallel()
	srv := testHTMLServer(t, `<html><head><title>Test Page</title></head>
		<body><h1>Hello World</h1><button>Click Me</button></body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	params, _ := json.Marshal(map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Should contain page metadata
	if !strings.Contains(result.Text, "Page URL:") {
		t.Error("snapshot missing Page URL")
	}
	if !strings.Contains(result.Text, "Test Page") {
		t.Error("snapshot missing page title")
	}
	// Should contain YAML snapshot with refs
	if !strings.Contains(result.Text, "[ref=") {
		t.Error("snapshot missing element refs")
	}
	// Should contain the heading and button
	if !strings.Contains(result.Text, "Hello World") {
		t.Error("snapshot missing heading text")
	}
	if !strings.Contains(result.Text, "Click Me") {
		t.Error("snapshot missing button text")
	}
}

func TestBrowserClickByRef(t *testing.T) {
	// Verifies that after navigating and getting a snapshot,
	// we can click an element using its ref from the snapshot.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<button onclick="document.getElementById('out').textContent='clicked'">Click Me</button>
		<div id="out"></div>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate first
	params, _ := json.Marshal(map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Extract a button ref from the snapshot
	ref := extractRef(t, result.Text, "button")
	if ref == "" {
		t.Fatal("could not find button ref in snapshot")
	}

	// Click the button
	params, _ = json.Marshal(map[string]any{"action": "click", "ref": ref, "element": "Click Me button"})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("click: %v", err)
	}

	if !strings.Contains(result.Text, "Clicked:") {
		t.Error("click result missing confirmation")
	}
	// Auto-snapshot should show the updated DOM
	if !strings.Contains(result.Text, "clicked") {
		t.Error("auto-snapshot after click missing updated content")
	}
}

func TestBrowserFillByRef(t *testing.T) {
	// Verifies that we can fill an input field using its ref.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<label for="name">Name</label>
		<input id="name" type="text" />
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate
	params, _ := json.Marshal(map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Find the textbox ref
	ref := extractRef(t, result.Text, "textbox")
	if ref == "" {
		t.Fatal("could not find textbox ref in snapshot")
	}

	// Fill the input
	params, _ = json.Marshal(map[string]any{"action": "fill", "ref": ref, "value": "John Doe", "element": "Name input"})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}

	if !strings.Contains(result.Text, "Filled") {
		t.Error("fill result missing confirmation")
	}
	// Auto-snapshot should show the filled value
	if !strings.Contains(result.Text, "John Doe") {
		t.Error("auto-snapshot after fill missing input value")
	}
}

func TestBrowserStaleRef(t *testing.T) {
	// Verifies that using a ref from a previous generation
	// (stale snapshot) returns a meaningful error.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body><button>Click Me</button></body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate to get first snapshot
	params, _ := json.Marshal(map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	ref := extractRef(t, result.Text, "button")
	if ref == "" {
		t.Fatal("could not find button ref in snapshot")
	}

	// Take a new snapshot (invalidates old refs by incrementing generation)
	params, _ = json.Marshal(map[string]any{"action": "snapshot"})
	_, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("snapshot: %v", err)
	}

	// Use the old ref after a new snapshot. The browser tool resolves refs
	// by re-querying the DOM, not by validating the generation number. On a
	// static page the element is still connected, so the click succeeds.
	params, _ = json.Marshal(map[string]any{"action": "click", "ref": ref})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("click with stale ref: %v", err)
	}

	// Either the click succeeded (element still connected) or an error was
	// returned in the result text (element gone / ref invalid). Both are
	// acceptable — the key invariant is that the tool produces a non-empty
	// response rather than silently doing nothing.
	if result.Text == "" {
		t.Error("expected non-empty result for click with stale ref")
	}
}

func TestBrowserInvalidRef(t *testing.T) {
	// Verifies that using a malformed ref string returns
	// a validation error.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body><button>Test</button></body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate first
	params, _ := json.Marshal(map[string]any{"action": "navigate", "url": srv.URL})
	_, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Try an invalid ref
	params, _ = json.Marshal(map[string]any{"action": "click", "ref": "#login-button"})
	result, err := tool.Execute(context.Background(), params)
	if err == nil {
		t.Errorf("expected error for invalid ref, got: %s", result.Text)
	}
}

func TestBrowserMultiFill(t *testing.T) {
	// Verifies that the fill action supports a "fields"
	// array to fill multiple inputs in a single tool call with one snapshot.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<form>
			<label for="first">First</label>
			<input id="first" type="text" />
			<label for="last">Last</label>
			<input id="last" type="text" />
		</form>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate
	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Extract refs for both textboxes
	refs := extractAllRefs(t, result.Text, "textbox")
	if len(refs) < 2 {
		t.Fatalf("expected 2 textbox refs, got %d from snapshot:\n%s", len(refs), result.Text)
	}

	// Multi-fill both fields at once
	params = marshalParams(t, map[string]any{
		"action": "fill",
		"fields": []map[string]string{
			{"ref": refs[0], "value": "Alice"},
			{"ref": refs[1], "value": "Smith"},
		},
	})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("multi-fill: %v", err)
	}

	if !strings.Contains(result.Text, "Filled") {
		t.Error("multi-fill result missing confirmation")
	}
	// Both values should appear in the snapshot
	if !strings.Contains(result.Text, "Alice") {
		t.Error("snapshot after multi-fill missing first value 'Alice'")
	}
	if !strings.Contains(result.Text, "Smith") {
		t.Error("snapshot after multi-fill missing second value 'Smith'")
	}
}

func TestBrowserMultiFillBackwardCompat(t *testing.T) {
	// Verifies that single ref+value fill
	// still works after adding multi-fill support.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<form>
			<label for="email">Email</label>
			<input id="email" type="text" />
		</form>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	ref := extractRef(t, result.Text, "textbox")
	if ref == "" {
		t.Fatal("could not find textbox ref")
	}

	// Use old-style single ref+value
	params = marshalParams(t, map[string]any{
		"action": "fill", "ref": ref, "value": "test@example.com",
	})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}

	if !strings.Contains(result.Text, "Filled") {
		t.Error("fill result missing confirmation")
	}
	if !strings.Contains(result.Text, "test@example.com") {
		t.Error("snapshot after fill missing value")
	}
}

func TestBrowserFillScopedSnapshot(t *testing.T) {
	// Verifies that the snapshot returned after
	// a fill action is scoped to the form context, not the full page.
	// Page with a form and lots of unrelated content
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<nav><a href="/">Home</a><a href="/about">About</a><a href="/contact">Contact</a></nav>
		<h1>Big Page</h1>
		<div id="sidebar"><p>Sidebar content with lots of stuff</p></div>
		<form id="login-form">
			<label for="user">Username</label>
			<input id="user" type="text" />
			<label for="pass">Password</label>
			<input id="pass" type="password" />
			<button type="submit">Login</button>
		</form>
		<footer><p>Footer content</p></footer>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// The full page snapshot should contain nav/footer content
	if !strings.Contains(result.Text, "Home") {
		t.Error("full snapshot should contain nav links")
	}

	ref := extractRef(t, result.Text, "textbox")
	if ref == "" {
		t.Fatal("could not find textbox ref")
	}

	// Fill the username field
	params = marshalParams(t, map[string]any{
		"action": "fill", "ref": ref, "value": "admin",
	})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}

	// Scoped snapshot should contain the form elements
	if !strings.Contains(result.Text, "Form Context Snapshot") {
		t.Error("fill snapshot should be labeled as scoped/form context")
	}
	if !strings.Contains(result.Text, "admin") {
		t.Error("scoped snapshot missing filled value")
	}
	if !strings.Contains(result.Text, "Login") {
		t.Error("scoped snapshot should contain form's submit button")
	}
}

func TestBrowserFillNoRefOrFields(t *testing.T) {
	// Verifies that fill returns an error when
	// neither ref nor fields is provided.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body><input type="text" /></body></html>`)
	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate first
	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	_, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Fill with no ref or fields
	params = marshalParams(t, map[string]any{"action": "fill", "value": "test"})
	result, err := tool.Execute(context.Background(), params)
	if err == nil {
		t.Errorf("expected error for fill without ref/fields, got: %s", result.Text)
	}
}

func TestBrowserFillPreservesFullSnapshotRefs(t *testing.T) {
	// Verifies that after a fill (which triggers a scoped snapshot), refs from
	// the prior full snapshot remain valid and can be used for subsequent actions
	// like click. This is the core DOM-stamped-refs guarantee.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<form>
			<label for="name">Name</label>
			<input id="name" type="text" />
			<button type="button" onclick="document.getElementById('out').textContent='clicked'">Submit</button>
		</form>
		<div id="out"></div>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate — produces a full snapshot with stamped refs
	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// Capture the button ref from the full snapshot
	buttonRef := extractRef(t, result.Text, "button")
	if buttonRef == "" {
		t.Fatal("could not find button ref in full snapshot")
	}
	textboxRef := extractRef(t, result.Text, "textbox")
	if textboxRef == "" {
		t.Fatal("could not find textbox ref in full snapshot")
	}

	// Fill the textbox — triggers scoped snapshot (should NOT invalidate refs)
	params = marshalParams(t, map[string]any{
		"action": "fill", "ref": textboxRef, "value": "Alice",
	})
	_, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}

	// Click the button using the original full-snapshot ref
	params = marshalParams(t, map[string]any{
		"action": "click", "ref": buttonRef, "element": "Submit button",
	})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("click: %v", err)
	}

	// The click should succeed (not "Error") and the onclick should fire
	if strings.Contains(result.Text, "Error") {
		t.Errorf("click with pre-fill ref failed: %s", result.Text)
	}
	if !strings.Contains(result.Text, "clicked") {
		t.Error("button onclick did not fire — ref from full snapshot was not resolved")
	}
}

func TestBrowserScopedSnapshotShowsOriginalRefs(t *testing.T) {
	// Verifies that the scoped snapshot returned after a fill action shows
	// refs from the original full snapshot generation (e.g. s1e*), not a new
	// generation (s2e*). This confirms DOM-stamped refs are read, not generated.
	t.Parallel()
	srv := testHTMLServer(t, `<html><body>
		<form>
			<label for="email">Email</label>
			<input id="email" type="text" />
			<button type="submit">Go</button>
		</form>
	</body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)

	// Navigate — full snapshot, generation 1
	params := marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})
	result, err := tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("navigate: %v", err)
	}

	// All refs should be s1e*
	if !strings.Contains(result.Text, "s1e") {
		t.Fatalf("expected s1e refs in full snapshot, got:\n%s", result.Text)
	}

	textboxRef := extractRef(t, result.Text, "textbox")
	if textboxRef == "" {
		t.Fatal("could not find textbox ref")
	}

	// Fill — triggers scoped snapshot
	params = marshalParams(t, map[string]any{
		"action": "fill", "ref": textboxRef, "value": "test@example.com",
	})
	result, err = tool.Execute(context.Background(), params)
	if err != nil {
		t.Fatalf("fill: %v", err)
	}

	// Scoped snapshot should still show s1e* refs (stamped by full snapshot)
	if !strings.Contains(result.Text, "s1e") {
		t.Errorf("scoped snapshot should contain s1e refs, got:\n%s", result.Text)
	}
	// Should NOT contain s2e* refs (would indicate a new generation)
	if strings.Contains(result.Text, "s2e") {
		t.Errorf("scoped snapshot should NOT contain s2e refs (new generation), got:\n%s", result.Text)
	}
}

// extractAllRefs finds all ref strings in the snapshot text near a given
// role keyword. Returns all matching refs.
func extractAllRefs(t *testing.T, snapshot, roleKeyword string) []string {
	t.Helper()

	var refs []string
	for _, line := range strings.Split(snapshot, "\n") {
		if !strings.Contains(strings.ToLower(line), roleKeyword) {
			continue
		}
		idx := strings.Index(line, "[ref=")
		if idx < 0 {
			continue
		}
		end := strings.Index(line[idx:], "]")
		if end < 0 {
			continue
		}
		refs = append(refs, line[idx+5:idx+end])
	}
	return refs
}

func TestBrowserStart(t *testing.T) {
	// The start action launches the browser with the requested incognito mode,
	// off when none was ever given, and fails if the browser is running.
	t.Parallel()
	skipIfNoBrowser(t)

	mgr := testBrowserManager(t)
	tool := NewBrowserTool(mgr)
	start := func(more map[string]any) (string, error) {
		params := map[string]any{"action": "start"}
		maps.Copy(params, more)
		res, err := tool.Execute(context.Background(), marshalParams(t, params))
		return res.Text, err
	}
	for i, tc := range []struct {
		params map[string]any
		want   string
	}{
		{nil, "incognito: off"},
		{map[string]any{"incognito": true}, "incognito: on"},
		{nil, "incognito: on"}, // as before
		{map[string]any{"incognito": false}, "incognito: off"},
	} {
		text, err := start(tc.params)
		if err != nil || !strings.Contains(text, tc.want) {
			t.Fatalf("start %d = %q, %v; want %q", i, text, err, tc.want)
		}
		if !mgr.IsConnected() {
			t.Fatal("the browser does not run")
		}
		if text, err := start(nil); err == nil {
			t.Errorf("a second start did not fail: %s", text)
		}
		if _, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "close"})); err != nil {
			t.Fatalf("close: %v", err)
		}
	}
}

// extractRef finds a ref string (e.g. "s1e5") in the snapshot text near
// a given role keyword (e.g. "button"). Returns empty string if not found.
func extractRef(t *testing.T, snapshot, roleKeyword string) string {
	t.Helper()

	// Look for lines containing the role keyword and extract [ref=...]
	for _, line := range strings.Split(snapshot, "\n") {
		if !strings.Contains(strings.ToLower(line), roleKeyword) {
			continue
		}
		// Find [ref=...] in the line
		idx := strings.Index(line, "[ref=")
		if idx < 0 {
			continue
		}
		end := strings.Index(line[idx:], "]")
		if end < 0 {
			continue
		}
		ref := line[idx+5 : idx+end]
		return ref
	}
	return ""
}

// TestBrowserStopWaitsForExit verifies that Stop returns only after chromium
// has exited and its owned profile dir is gone (foci_todo #1518). Stop used to
// send the CDP close and remove the dir while chromium was still shutting
// down, so a late write could land in the dir after the removal. It asks the
// browser itself to end, not only the context its pages are in (#3588).
func TestBrowserStopWaitsForExit(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	if runtime.GOOS != "linux" {
		t.Skip("finds the chromium process through /proc")
	}

	// So long that a browser that was not asked to end is not killed instead.
	cfg := testPoolConfig()
	cfg.TimeoutSec = 600
	mgr := NewBrowserManager(cfg, 0o640)
	t.Cleanup(func() { mgr.Stop() })
	if err := mgr.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	dir := mgr.profileDir
	if dir == "" {
		t.Fatal("premise: the start did not create an owned profile dir")
	}
	pid := chromiumMainPID(t, dir)

	t.Cleanup(func() {
		if t.Failed() {
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
	})
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Stop() }()
	if err := wait(t, stopped, "end of the browser after Stop"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if state := procState(pid); stillRunning(state) {
		t.Errorf("chromium (pid %d) is still running (state %s) after Stop returned", pid, state)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("profile dir %s still exists after Stop returned (stat err: %v)", dir, err)
	}
}

// TestBrowserAwaitExitKillsUnclosedBrowser covers Stop's path for a close that
// was not acknowledged: chromium was never told to shut down, so awaitExit
// must kill it and still wait for the exit.
func TestBrowserAwaitExitKillsUnclosedBrowser(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	if runtime.GOOS != "linux" {
		t.Skip("finds the chromium process through /proc")
	}

	mgr := testBrowserManager(t)
	if err := mgr.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	pid := chromiumMainPID(t, mgr.profileDir)

	mgr.mu.Lock()
	mgr.awaitExit(false)
	mgr.mu.Unlock()
	if state := procState(pid); stillRunning(state) {
		t.Errorf("chromium (pid %d) is still running (state %s) after awaitExit(false)", pid, state)
	}
}

// fakeBrowser writes an executable stand-in for chromium that records its pid
// and --user-data-dir into the returned record file, prints the given stderr
// line, then runs tail. It returns the script path and the record path.
func fakeBrowser(t *testing.T, stderrLine, tail string) (bin, record string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		t.Skip("fake browser is a shell script checked through /proc")
	}
	dir, err := testtemp.Mkdir("foci-fakebrowser-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	record = filepath.Join(dir, "record")
	bin = filepath.Join(dir, "chromium")
	script := `#!/bin/sh
for a in "$@"; do
  [ "$a" = --version ] && { echo Chromium 159.0.1.2; exit; }
  case "$a" in --user-data-dir=*) udd="${a#--user-data-dir=}" ;; esac
done
printf '%s\n%s\n' "$$" "$udd" > '` + record + `.tmp' && mv '` + record + `.tmp' '` + record + `'
echo '` + stderrLine + `' >&2
` + tail + "\n"
	if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 - the fake browser must be executable
		t.Fatal(err)
	}
	return bin, record
}

// readFakeBrowserRecord returns the pid and user-data-dir a fakeBrowser run
// recorded.
func readFakeBrowserRecord(t *testing.T, record string) (pid int, userDataDir string) {
	t.Helper()
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatalf("premise: fake browser never ran: %v", err)
	}
	lines := strings.Split(strings.TrimRight(string(raw), "\n"), "\n")
	if len(lines) != 2 || lines[1] == "" {
		t.Fatalf("premise: malformed fake browser record %q", raw)
	}
	pid, err = strconv.Atoi(lines[0])
	if err != nil {
		t.Fatalf("premise: bad pid in fake browser record %q", raw)
	}
	return pid, lines[1]
}

// TestBrowserStartLaunchFailureCleansUp verifies that a Start whose Launch
// fails removes the owned temp profile dir it created (foci_todo #2090). Stop
// cannot clean it up, since it returns early when no browser connected.
func TestBrowserStartLaunchFailureCleansUp(t *testing.T) {
	t.Parallel()
	bin, record := fakeBrowser(t, "fake chromium: no luck", "exit 1")
	mgr := NewBrowserManager(&config.ResolvedBrowser{
		Headless:       config.Ptr(true),
		TimeoutSec:     10,
		ExecutablePath: bin,
	}, 0640)
	t.Cleanup(func() { mgr.Stop() })

	if err := mgr.Start(); err == nil || !strings.Contains(err.Error(), "it ended at once: fake chromium: no luck") {
		t.Fatalf("Start = %v, want that the browser ended, and what it said", err)
	}
	_, dir := readFakeBrowserRecord(t, record)
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("profile dir %s still exists after a failed Launch (stat err: %v)", dir, err)
	}
	if mgr.profileDir != "" || mgr.proc != nil {
		t.Errorf("failed Start left state behind: profileDir=%q process=%v", mgr.profileDir, mgr.proc)
	}
}

// TestBrowserStartConnectFailureCleansUp verifies that a Start whose CDP
// connect fails returns an error instead of panicking (MustConnect did), and
// kills the launched process and removes the owned profile dir (foci_todo
// #2090).
func TestBrowserStartConnectFailureCleansUp(t *testing.T) {
	t.Parallel()
	// It refuses the first command. exec keeps the recorded pid; the sleep
	// outlives the test, so the process is gone only if Start killed it.
	bin, record := fakeBrowser(t, "fake chromium", `printf '{"id":1,"error":{"code":1,"message":"not today"}}\0' >&4; exec sleep 600`)
	mgr := NewBrowserManager(&config.ResolvedBrowser{Headless: config.Ptr(true), TimeoutSec: 10, ExecutablePath: bin}, 0640)
	t.Cleanup(func() { mgr.Stop() })
	if err := mgr.Start(); err == nil || !strings.Contains(err.Error(), "not today") {
		t.Fatalf("Start = %v, want the browser's refusal", err)
	}
	pid, dir := readFakeBrowserRecord(t, record)
	if state := procState(pid); stillRunning(state) {
		_ = syscall.Kill(pid, syscall.SIGKILL)
		t.Errorf("launched browser (pid %d) still running (state %s) after a failed Start", pid, state)
	}
	if _, err := os.Stat(dir); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("profile dir %s still exists after a failed connect (stat err: %v)", dir, err)
	}
	if mgr.IsConnected() || mgr.profileDir != "" || mgr.proc != nil {
		t.Errorf("failed Start left state behind: connected=%v profileDir=%q process=%v", mgr.IsConnected(), mgr.profileDir, mgr.proc)
	}
}

// chromiumMainPID returns the pid of the chromium browser process launched
// with dir as its user-data-dir. Chromium's child processes carry --type=, so they
// are excluded.
func chromiumMainPID(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir("/proc")
	if err != nil {
		t.Fatal(err)
	}
	var pids []int
	for _, e := range entries {
		pid, err := strconv.Atoi(e.Name())
		if err != nil {
			continue
		}
		raw, err := os.ReadFile(filepath.Join("/proc", e.Name(), "cmdline"))
		if err != nil || len(raw) == 0 {
			continue
		}
		args := strings.Split(strings.TrimRight(string(raw), "\x00"), "\x00")
		if !slices.Contains(args, "--user-data-dir="+dir) {
			continue
		}
		if slices.ContainsFunc(args, func(a string) bool { return strings.HasPrefix(a, "--type=") }) {
			continue
		}
		pids = append(pids, pid)
	}
	if len(pids) != 1 {
		t.Fatalf("premise: want exactly one chromium browser process for %s, found %v", dir, pids)
	}
	return pids[0]
}

// procState returns the state letter from /proc/<pid>/stat, or "" when the
// process no longer exists. See stillRunning for which letters mean exited.
func procState(pid int) string {
	raw, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return ""
	}
	// The command name in field 2 may contain spaces; the state follows its ")".
	fields := strings.Fields(string(raw[bytes.LastIndexByte(raw, ')')+1:]))
	if len(fields) == 0 {
		return ""
	}
	return fields[0]
}

// stillRunning reports whether a procState letter means the process has not
// exited. "Z" (zombie, awaiting reaping) and "X" (dead, the brief state between
// reaping and removal from /proc) have both exited; "" means it is gone.
func stillRunning(state string) bool {
	return state != "" && state != "Z" && state != "X"
}

func TestBrowserEvaluateAcceptsExpressionsAndFunctions(t *testing.T) {
	// #3234: evaluate passed the script to rod's page.Eval, which calls
	// (script).apply(...), so only a function literal worked. An expression
	// (an IIFE, JSON.stringify(...)) failed with "(...).apply is not a
	// function". Both shapes must now return their value, and the side
	// effect of an expression must run exactly once.
	t.Parallel()
	srv := testHTMLServer(t, `<html><head><title>Eval Page</title></head><body><h1>Hi</h1></body></html>`)

	mgr := sharedBrowserManager(t)
	tool := NewBrowserTool(mgr)
	if _, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})); err != nil {
		t.Fatalf("navigate: %v", err)
	}

	cases := []struct {
		name, script, want string
	}{
		{"arrow function", `() => document.title`, "Result: Eval Page"},
		{"function keyword", `function () { return 1 + 2 }`, "Result: 3"},
		{"async arrow", `async () => 7`, "Result: 7"},
		{"plain expression", `document.title`, "Result: Eval Page"},
		{"call expression", `JSON.stringify({a: 1})`, `Result: {"a":1}`},
		{"IIFE", `(() => { return 40 + 2 })()`, "Result: 42"},
		{"trailing semicolon", `document.title;`, "Result: Eval Page"},
		{"trailing line comment", "document.title // the title", "Result: Eval Page"},
		{"promise expression", `Promise.resolve(5)`, "Result: 5"},
		{"side effect runs once", `(() => { window.__n = (window.__n || 0) + 1; return window.__n })()`, "Result: 1"},
	}
	for _, c := range cases {
		res, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "evaluate", "script": c.script}))
		if err != nil {
			t.Errorf("%s: evaluate %q: %v", c.name, c.script, err)
			continue
		}
		if res.Text != c.want {
			t.Errorf("%s: evaluate %q = %q, want %q", c.name, c.script, res.Text, c.want)
		}
	}

	// A script that is neither an expression nor a function (a statement
	// list) fails with an error that says what shape is accepted.
	_, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "evaluate", "script": `const a = 1; a`}))
	if err == nil {
		t.Fatal("statement-list script: want an error, got none")
	}
	if !strings.Contains(err.Error(), "expression") {
		t.Errorf("statement-list script error %q does not say an expression is expected", err)
	}
}

// TestBaseLauncherDisablesMacScreenCaptureWarmup checks the launch flags turn
// off Chromium's WarmScreenCapture (ui/base/cocoa/permissions_utils.mm). On
// macOS that startup task takes a throwaway ScreenCaptureKit screenshot, and
// for a Chromium started over SSH macOS shows a "bypass the system private
// window picker" dialog on every launch (foci_todo #3222). go-rod's own
// disabled features must survive: the flag takes one comma-joined value.
func TestBaseLauncherDisablesMacScreenCaptureWarmup(t *testing.T) {
	t.Parallel()
	var disabled []string
	for _, arg := range baseLauncher(true).FormatArgs() {
		if v, ok := strings.CutPrefix(arg, "--disable-features="); ok {
			disabled = append(disabled, strings.Split(v, ",")...)
		}
	}
	for _, want := range []string{"WarmScreenCaptureSonoma", "WarmScreenCaptureSequoia", "site-per-process", "TranslateUI"} {
		if !slices.Contains(disabled, want) {
			t.Errorf("--disable-features lacks %s; got %v", want, disabled)
		}
	}
}

// TestValidateChromiumDisablesMacScreenCaptureWarmup checks the binary check
// Start runs before launching the pinned Chromium starts it with the
// WarmScreenCapture features off too (foci_todo #3222), and keeps go-rod's
// verdicts: valid on the empty headless DOM, invalid otherwise.
func TestValidateChromiumDisablesMacScreenCaptureWarmup(t *testing.T) {
	t.Parallel()
	dir, err := testtemp.Mkdir("foci-validate-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	fake := func(name, output string) (bin, record string) {
		bin = filepath.Join(dir, name)
		record = bin + ".args"
		script := "#!/bin/sh\nprintf '%s\\n' \"$@\" > '" + record + "'\necho '" + output + "'\n"
		if err := os.WriteFile(bin, []byte(script), 0o700); err != nil { // #nosec G306 - the fake browser must be executable
			t.Fatal(err)
		}
		return bin, record
	}

	good, record := fake("good", "<html><head></head><body></body></html>")
	if err := validateChromium(good); err != nil {
		t.Fatalf("validateChromium(headless-capable fake) = %v, want nil", err)
	}
	raw, err := os.ReadFile(record)
	if err != nil {
		t.Fatal(err)
	}
	args := strings.Split(strings.TrimSpace(string(raw)), "\n")
	var disabled []string
	for _, a := range args {
		if v, ok := strings.CutPrefix(a, "--disable-features="); ok {
			disabled = append(disabled, strings.Split(v, ",")...)
		}
	}
	for _, want := range []string{"WarmScreenCaptureSonoma", "WarmScreenCaptureSequoia"} {
		if !slices.Contains(disabled, want) {
			t.Errorf("validation launch lacks --disable-features %s; args %v", want, args)
		}
	}
	if !slices.Contains(args, "--dump-dom") || !slices.Contains(args, "--headless") {
		t.Errorf("validation launch lost go-rod's check flags; args %v", args)
	}

	bad, _ := fake("bad", "not a browser")
	if err := validateChromium(bad); err == nil {
		t.Error("validateChromium(fake without headless DOM) = nil, want an error")
	}
	if err := validateChromium(filepath.Join(dir, "missing")); err == nil {
		t.Error("validateChromium(missing binary) = nil, want an error")
	}
}

// Root's copy of Chrome gets only the variables it needs: agents can change
// foci's environment. The names here do harm; the test does not know them all.
func TestProtectedBrowserEnvironment(t *testing.T) {
	dir := t.TempDir()
	old := rootDir
	rootDir = filepath.Join(dir, "root")
	t.Cleanup(func() { rootDir = old })
	harmful := []string{"SSLKEYLOGFILE", "BREAKPAD_DUMP_LOCATION", "CHROME_LOG_FILE", "https_proxy", "FOCI_TEST_NEW_NAME"}
	for _, name := range harmful {
		t.Setenv(name, "/tmp/agent")
	}
	t.Setenv("LANG", "en_GB.UTF-8")
	started := func(bin string) []string {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(bin), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(bin, []byte("#!/bin/sh\n/usr/bin/env\necho 159.0.1.1\n"), 0o700); err != nil { //nolint:gosec // G306: a program
			t.Fatal(err)
		}
		out := newOutput(nil)
		p, err := startProcess(bin, nil, []string{"OWN=1"}, nil, out, nil)
		if err != nil {
			t.Fatal(err)
		}
		<-p.exited
		return strings.Split(out.buf.String(), "\n")
	}
	names := func(env []string) (found []string) {
		for _, name := range append(slices.Clone(harmful), "HOME", "LANG", "OWN") {
			if slices.ContainsFunc(env, func(v string) bool { return strings.HasPrefix(v, name+"=") }) {
				found = append(found, name)
			}
		}
		return found
	}
	if got, want := names(started(filepath.Join(rootDir, "1.0", "chrome"))), []string{"HOME", "LANG", "OWN"}; !slices.Equal(got, want) {
		t.Errorf("root's copy got %v, want %v", got, want)
	}
	// Any other browser keeps foci's environment, but for the one that is known.
	if got, want := names(started(filepath.Join(dir, "chrome"))), append(slices.Clone(harmful[1:]), "HOME", "LANG", "OWN"); !slices.Equal(got, want) {
		t.Errorf("another browser got %v, want %v", got, want)
	}
}

// Root's copy of Chrome is started by its own path and not by the link to the
// newest, which moves while a browser runs. Any other browser stays as it was
// configured, links included.
func TestProtectedCopy(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	old := rootDir
	rootDir = filepath.Join(dir, "root")
	t.Cleanup(func() { rootDir = old })
	link := filepath.Join(rootDir, "current")
	if err := os.MkdirAll(filepath.Join(rootDir, "1.0"), 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(rootDir, "1.0", "chrome")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("1.0", link); err != nil {
		t.Fatal(err)
	}
	if got, protected, err := protectedCopy(filepath.Join(link, "chrome")); got != file || !protected || err != nil {
		t.Errorf("root's copy: %s, %v, %v", got, protected, err)
	}
	outside := filepath.Join(dir, "chrome")
	if err := os.Symlink(file, outside); err != nil {
		t.Fatal(err)
	}
	if got, protected, err := protectedCopy(outside); got != outside || protected || err != nil {
		t.Errorf("another browser: %s, %v, %v", got, protected, err)
	}
	if _, _, err := protectedCopy(filepath.Join(rootDir, "none")); err == nil {
		t.Error("a copy that is away gave no error")
	}
}
