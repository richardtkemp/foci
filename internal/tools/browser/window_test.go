package browser

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"foci/internal/config"
	"foci/internal/testtemp"
)

// newMode returns a browser that runs in one way: headless as given.
func newMode(t *testing.T, headless *bool) *BrowserManager {
	t.Helper()
	cfg := testPoolConfig()
	cfg.Headless = headless
	mgr := NewBrowserManager(cfg, 0o640)
	t.Cleanup(func() { _ = mgr.Stop() })
	return mgr
}

// needScreen skips a test of the virtual screen where none can start. The
// sealed test run is such a place: Xvfb writes in /tmp. FOCI_TEST_UNSEALED=1
// runs these.
func needScreen(t *testing.T) {
	t.Helper()
	skipIfNoBrowser(t)
	if runtime.GOOS != "linux" {
		t.Skip("a virtual screen is for Linux")
	}
	dir, err := testtemp.Mkdir("foci-screen-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s, err := startScreen(dir)
	if err != nil {
		t.Skipf("no virtual screen can start here: %v", err)
	}
	s.stop()
}

func eachMode(t *testing.T, test func(t *testing.T, mgr *BrowserManager)) {
	t.Run("as the platform has it", func(t *testing.T) {
		t.Parallel()
		test(t, newMode(t, nil))
	})
	t.Run("headless", func(t *testing.T) {
		t.Parallel()
		test(t, newMode(t, config.Ptr(true)))
	})
}

// traitsJS is what sites read to tell what browser they have.
const traitsJS = `async () => {
	const worker = await new Promise(done => {
		const w = new SharedWorker('data:text/javascript,onconnect = e => e.ports[0].postMessage(navigator.userAgent)');
		w.port.onmessage = e => done(e.data);
	});
	const d = navigator.userAgentData;
	const all = d ? await d.getHighEntropyValues(['platform', 'architecture', 'bitness', 'fullVersionList']) : {};
	let gl = 'none';
	const c = document.createElement('canvas').getContext('webgl');
	if (c) { const e = c.getExtension('WEBGL_debug_renderer_info'); gl = e ? c.getParameter(e.UNMASKED_RENDERER_WEBGL) : 'unnamed'; }
	return {
		ua: navigator.userAgent, worker, brands: (d ? d.brands : []).map(b => b.brand + ' ' + b.version),
		full: (all.fullVersionList || []).map(b => b.version), platform: all.platform, arch: all.architecture + all.bitness,
		webdriver: navigator.webdriver, languages: navigator.languages, locale: Intl.DateTimeFormat().resolvedOptions().locale,
		screen: [screen.width, screen.height], outer: [outerWidth, outerHeight], inner: [innerWidth, innerHeight], at: [screenX, screenY],
		visible: document.visibilityState, focus: document.hasFocus(), webgl: gl,
	};
}`

type traits struct {
	UA, Worker, Platform, Arch, Locale, Visible, WebGL string
	Brands, Full, Languages                            []string
	Webdriver, Focus                                   bool
	Screen, Outer, Inner, At                           [2]int
}

// A site sees one consistent browser: the running one, in its own version,
// with the user's languages and a window that fits its screen, and no sign of
// automation (#98, #3574).
func TestTraits(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	srv := testHTMLServer(t, `<title>t</title>`)
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		page, err := mgr.getPage()
		if err != nil {
			t.Fatal(err)
		}
		version, err := mgr.browser.Version()
		if err != nil {
			t.Fatal(err)
		}
		_, number, _ := strings.Cut(version.Product, "/")
		major, _, _ := strings.Cut(number, ".")
		// A page on localhost counts as secure, which the brand list needs.
		page.MustNavigate(strings.Replace(srv.URL, "127.0.0.1", "localhost", 1)).MustWaitLoad()
		res, err := page.Eval(traitsJS)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("%s, %s: %s", mgr.where(), version.Product, res.Value.JSON("", ""))
		var got traits
		if err := json.Unmarshal([]byte(res.Value.JSON("", "")), &got); err != nil {
			t.Fatal(err)
		}
		for what, ua := range map[string]string{"page": got.UA, "worker": got.Worker} {
			if major == "" || !strings.Contains(ua, " Chrome/"+major+".") || strings.Contains(ua, "Headless") {
				t.Errorf("the user agent of a %s is %q, and the browser is %q", what, ua, version.Product)
			}
		}
		if !slices.Contains(got.Brands, "Chromium "+major) || slices.ContainsFunc(got.Brands, func(b string) bool { return strings.Contains(b, "Headless") }) {
			t.Errorf("brands = %q, want Chromium %s and no Headless", got.Brands, major)
		}
		if !slices.Contains(got.Full, number) {
			t.Errorf("full versions = %q, want %s", got.Full, number)
		}
		wantPlatform := map[string]string{"linux": "Linux", "darwin": "macOS"}[runtime.GOOS]
		wantArch := map[string]string{"amd64": "x8664", "arm64": "arm64"}[runtime.GOARCH]
		if got.Platform != wantPlatform || got.Arch != wantArch {
			t.Errorf("platform %q %q, want %q %q", got.Platform, got.Arch, wantPlatform, wantArch)
		}
		if got.Webdriver {
			t.Error("navigator.webdriver is true")
		}
		if len(got.Languages) == 0 || got.Languages[0] != got.Locale && !strings.HasPrefix(got.Languages[0], got.Locale+"-") {
			t.Errorf("languages = %q, and dates are written as in %q", got.Languages, got.Locale)
		}
		for i := range 2 {
			if got.At[i] < 0 || got.At[i]+got.Outer[i] > got.Screen[i] || got.Inner[i] > got.Outer[i] || got.Inner[i] < 700 {
				t.Errorf("a page of %v in a window of %v at %v on a screen of %v", got.Inner, got.Outer, got.At, got.Screen)
				break
			}
		}
		if got.Visible != "visible" || !got.Focus {
			t.Errorf("the page is %s, focus %t", got.Visible, got.Focus)
		}
	})
}

// On Linux the browser has a window, without any set-up.
func TestWindowOnAVirtualScreen(t *testing.T) {
	t.Parallel()
	needScreen(t)
	mgr := newMode(t, nil)
	if _, err := mgr.getPage(); err != nil {
		t.Fatal(err)
	}
	if mgr.headless || mgr.screen == nil {
		t.Fatalf("the browser runs in %s", mgr.where())
	}
	// Only who has the key can use the screen: it shows passwords and cards.
	if out, err := exec.Command("sh", "-c", "command -v xdpyinfo").Output(); err == nil && len(out) > 0 {
		cmd := exec.Command("xdpyinfo")
		cmd.Env = []string{mgr.screen.env[0], "XAUTHORITY=/nonexistent", "HOME=/nonexistent"}
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Errorf("the screen opens without its key:\n%.300s", out)
		}
	}
}

// With no virtual screen the browser still works, headless.
func TestNoScreenFallsBackToHeadless(t *testing.T) {
	skipIfNoBrowser(t)
	if runtime.GOOS != "linux" {
		t.Skip("a virtual screen is for Linux")
	}
	dir, err := testtemp.Mkdir("foci-noscreen-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if err := os.WriteFile(filepath.Join(dir, "Xvfb"), []byte("#!/bin/sh\necho no screen today >&2\nexit 1\n"), 0o700); err != nil { // #nosec G306 - it must be executable
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	forget := func() {
		screens.Lock()
		defer screens.Unlock()
		screens.failed = nil
	}
	forget()
	t.Cleanup(forget)
	mgr := newMode(t, nil)
	res, err := NewBrowserTool(mgr).Execute(context.Background(), marshalParams(t, map[string]any{"action": "start"}))
	if err != nil || !strings.Contains(res.Text, "headless") {
		t.Errorf("start = %q, %v", res.Text, err)
	}
}

func alive(pid int) bool { return stillRunning(procState(pid)) }

// eventually waits for an end that nothing announces.
func eventually(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for end := time.Now().Add(hang); !ok(); time.Sleep(20 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("not so: %s", what)
		}
	}
}

// processesWith returns the running programs that have s in their arguments.
func processesWith(t *testing.T, s string) (pids []int) {
	t.Helper()
	files, err := filepath.Glob("/proc/[0-9]*/cmdline")
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if b, err := os.ReadFile(f); err == nil && strings.Contains(string(b), s) {
			if pid, err := strconv.Atoi(filepath.Base(filepath.Dir(f))); err == nil && alive(pid) {
				pids = append(pids, pid)
			}
		}
	}
	return pids
}

// What foci started ends with the browser: at a stop, and when the browser
// ends by itself. The next call then starts a new one.
func TestNothingIsLeft(t *testing.T) {
	t.Parallel()
	needScreen(t)
	mgr := newMode(t, nil)
	start := func() (chromium, xvfb int, dir string) {
		t.Helper()
		if _, err := mgr.getPage(); err != nil {
			t.Fatal(err)
		}
		mgr.mu.Lock()
		defer mgr.mu.Unlock()
		return chromiumMainPID(t, mgr.profileDir), mgr.screen.proc.pid, mgr.profileDir
	}
	gone := func(when string, chromium, xvfb int, dir string) {
		t.Helper()
		if _, err := os.Stat(dir); alive(chromium) || alive(xvfb) || err == nil {
			t.Errorf("%s: chromium runs %t, Xvfb runs %t, its profile: %v", when, alive(chromium), alive(xvfb), err)
		}
		eventually(t, when+" no process of the browser is left", func() bool { return len(processesWith(t, dir)) == 0 })
	}
	chromium, xvfb, dir := start()
	if !alive(chromium) || !alive(xvfb) {
		t.Fatal("premise: the browser and its screen do not run")
	}
	if err := mgr.Stop(); err != nil {
		t.Fatal(err)
	}
	gone("after a stop", chromium, xvfb, dir)

	chromium, xvfb, dir = start()
	if err := syscall.Kill(chromium, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the crash is seen", func() bool { return !mgr.IsConnected() })
	gone("after a crash", chromium, xvfb, dir)
	start()
}

// crashEnv makes TestLeavesNothingWhenFociDies play foci.
const crashEnv = "FOCI_TEST_BROWSER_CRASH"

// A foci that is killed cannot stop anything, and still nothing runs on.
func TestLeavesNothingWhenFociDies(t *testing.T) {
	if report := os.Getenv(crashEnv); report != "" {
		mgr := newMode(t, nil)
		if _, err := mgr.getPage(); err != nil {
			t.Fatal(err)
		}
		pids := fmt.Sprintf("%d %d", chromiumMainPID(t, mgr.profileDir), mgr.screen.proc.pid)
		if err := os.WriteFile(report, []byte(pids), 0o600); err != nil {
			t.Fatal(err)
		}
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	t.Parallel()
	needScreen(t)
	dir, err := testtemp.Mkdir("foci-dies-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	report := filepath.Join(dir, "pids")
	cmd := exec.Command(os.Args[0], "-test.run=^TestLeavesNothingWhenFociDies$")
	cmd.Env = append(os.Environ(), crashEnv+"="+report)
	out, _ := cmd.CombinedOutput()
	b, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("premise: the helper did not start a browser: %v\n%s", err, out)
	}
	for i, name := range []string{"chromium", "Xvfb"} {
		pid, err := strconv.Atoi(strings.Fields(string(b))[i])
		if err != nil {
			t.Fatal(err)
		}
		eventually(t, name+" ended with foci", func() bool { return !alive(pid) })
	}
}

// killedEnv makes TestProgramsEndWhenFociIsKilled play foci.
const killedEnv = "FOCI_TEST_KILLED_FOCI"

// When foci is killed, a program it started ends, and what that one started
// too. Unlike TestLeavesNothingWhenFociDies this needs no browser and no
// screen, so it also covers macOS.
func TestProgramsEndWhenFociIsKilled(t *testing.T) {
	if os.Getenv(killedEnv) != "" {
		pids := newOutput(func(s string) string {
			if line, _, whole := strings.Cut(s, "\n"); whole {
				return line
			}
			return ""
		})
		p, err := startProcess("/bin/sh", []string{"-c", "sleep 600 >/dev/null 2>&1 & echo $$ $!; wait"}, nil, nil, pids, nil)
		if err != nil {
			t.Fatal(err)
		}
		s, err := pids.ready(p, startTimeout)
		if err != nil {
			t.Fatal(err)
		}
		fmt.Printf("started: %s\n", s)
		_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
	}
	t.Parallel()
	cmd := exec.Command(os.Args[0], "-test.run=^TestProgramsEndWhenFociIsKilled$")
	cmd.Env = append(os.Environ(), killedEnv+"=1")
	out, _ := cmd.CombinedOutput()
	_, line, ok := strings.Cut(string(out), "started: ")
	var pids [2]int
	if n, err := fmt.Sscan(line, &pids[0], &pids[1]); !ok || n != 2 {
		t.Fatalf("premise: the helper started nothing: %v\n%s", err, out)
	}
	for i, name := range []string{"the program", "the program's own"} {
		t.Cleanup(func() { _ = syscall.Kill(pids[i], syscall.SIGKILL) })
		eventually(t, name+" ended with foci", func() bool { return errors.Is(syscall.Kill(pids[i], 0), syscall.ESRCH) })
	}
}

// Several browsers start at the same time, each with a screen of its own.
func TestManyScreensAtOnce(t *testing.T) {
	t.Parallel()
	needScreen(t)
	const n = 4
	mgrs, errs := make([]*BrowserManager, n), make(chan error, n)
	for i := range mgrs {
		mgrs[i] = newMode(t, nil)
		go func() { errs <- mgrs[i].Start() }()
	}
	for range mgrs {
		if err := <-errs; err != nil {
			t.Fatal(err)
		}
	}
	seen := map[string]bool{}
	for _, m := range mgrs {
		if m.screen == nil || seen[m.screen.env[0]] {
			t.Fatalf("a browser has no screen of its own: %v", seen)
		}
		seen[m.screen.env[0]] = true
	}
}

// Input is taken from the start, and after the page opened a tab or a file
// dialog in front of itself.
func TestInputReachesThePage(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		if req.URL.Path != "/" {
			fmt.Fprint(w, "another tab")
			return
		}
		fmt.Fprint(w, `<a target=_blank href=/other>Open</a><input type=file aria-label=File><input aria-label=Name>
			<button onclick="out.textContent = 'clicked ' + (++n)">Count</button><p id=out></p><script>n = 0</script>`)
	}))
	t.Cleanup(srv.Close)
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		tool := NewBrowserTool(mgr)
		do := func(params map[string]any) string {
			t.Helper()
			res, err := tool.Execute(context.Background(), marshalParams(t, params))
			if err != nil {
				t.Fatalf("%v: %v", params, err)
			}
			return res.Text
		}
		snap := do(map[string]any{"action": "navigate", "url": srv.URL})
		links, texts, button := extractAllRefs(t, snap, "link"), extractAllRefs(t, snap, "textbox"), extractRef(t, snap, "button")
		check := func(when string, n int) {
			t.Helper()
			if out := do(map[string]any{"action": "click", "ref": button}); !strings.Contains(out, fmt.Sprintf("clicked %d", n)) {
				t.Errorf("%s: the click was lost:\n%s", when, out)
			}
			if out := do(map[string]any{"action": "fill", "ref": texts[1], "value": when}); !strings.Contains(out, ": "+when) {
				t.Errorf("%s: the text was lost:\n%s", when, out)
			}
		}
		check("at once", 1)
		do(map[string]any{"action": "click", "ref": links[0]})
		check("behind a tab", 2)
		do(map[string]any{"action": "click", "ref": texts[0]})
		check("with a file dialog", 3)
	})
}

// What a program started goes when that program is gone, also when it holds the
// output open: a browser that crashes can leave its GPU process running.
func TestACrashLeavesNothing(t *testing.T) {
	t.Parallel()
	number := newOutput(func(s string) string {
		if line, _, whole := strings.Cut(s, "\n"); whole {
			return line
		}
		return ""
	})
	p, err := startProcess("/bin/sh", []string{"-c", "sleep 600 & echo $!; wait"}, nil, nil, number, nil)
	if err != nil {
		t.Fatal(err)
	}
	printed, err := number.ready(p, startTimeout)
	if err != nil {
		t.Fatal(err)
	}
	left, err := strconv.Atoi(printed)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = syscall.Kill(left, syscall.SIGKILL) })
	if err := syscall.Kill(left, 0); err != nil {
		t.Fatalf("premise: the child runs: %v", err)
	}
	_ = syscall.Kill(p.pid, syscall.SIGKILL) // the crash
	if !p.waitExit(hang) {
		t.Fatal("the crash is not seen")
	}
	eventually(t, "the child and the guard ended", func() bool { return errors.Is(syscall.Kill(-p.group, 0), syscall.ESRCH) })
}
