package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"foci/internal/config"
	"foci/internal/log"
	"foci/internal/procx"
	"foci/internal/tempdir"
	"foci/internal/tools"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/defaults"
	"github.com/go-rod/rod/lib/launcher"
	"github.com/go-rod/rod/lib/proto"
)

// BrowserManager manages a browser instance, page, and snapshot state.
type BrowserManager struct {
	mu         sync.Mutex
	browser    *rod.Browser
	page       *rod.Page
	config     *config.ResolvedBrowser
	logger     *log.ComponentLogger
	snapshot   *Snapshot
	generation int
	FileMode   os.FileMode // permission bits for saved files (screenshots, PDFs)
	incognito  bool        // the start action's: no site is signed in from before, and none is kept
	profileDir string      // owned temp user-data-dir; created on Start, removed on Stop
	proc       *process    // the browser that Start launched
	// screen is the virtual screen the browser's window is on; nil when it is
	// on none.
	screen *virtualScreen
	// headless reports that the running browser has no window. userAgent is
	// what it then says it is, and emulated the screen it was given: see
	// identity.go.
	headless  bool
	userAgent string
	emulated  *proto.EmulationSetDeviceMetricsOverride

	keeper *keeper // nil: no site is kept signed in
	kept   keptSites

	// What foci typed from the user's vault, and must not show (hide.go). A
	// SessionPool shares passwords across its managers: a persistent profile
	// can show one again in a later browser.
	passwords *secretSet
	codes     secretSet
	// pictureSecrets is the values of the gateway's redaction list; nil: none.
	pictureSecrets func() []string
	docs           docMarks
	logins         loginState
	typing         typingMark
}

// go-rod takes options for the browser, a proxy among them, from a -rod flag on
// foci's own command line. The browser gets what foci's settings say.
func init() { defaults.Reset() }

// NewBrowserManager creates a new browser manager with the given config.
func NewBrowserManager(cfg *config.ResolvedBrowser, fileMode os.FileMode) *BrowserManager {
	return &BrowserManager{
		config:    cfg,
		FileMode:  fileMode,
		logger:    log.NewComponentLogger("browser"),
		passwords: &secretSet{},
	}
}

// IsConnected reports whether the browser is running.
func (m *BrowserManager) IsConnected() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.browser != nil
}

// baseLauncher builds every flag of the browser that does not depend on the
// host or the profile directory. Start adds those. go-rod's launcher only
// makes the argument list: process.go starts the browser.
func baseLauncher(headless bool) *launcher.Launcher {
	// The new headless mode is the browser itself without its window. The old
	// one, which older versions run by default, is another program.
	l := launcher.New().HeadlessNew(headless)
	// Commands come through a private connection (pipe.go), not a port that
	// every program on the host can use.
	l = l.Delete("remote-debugging-port").Set("remote-debugging-pipe")
	size := fmt.Sprintf("%d,%d", screenWidth, screenHeight)
	l = l.Set("window-position", "0,0").Set("window-size", size)
	if headless {
		l = l.Set("screen-info", fmt.Sprintf("{%dx%d}", screenWidth, screenHeight))
	}
	// Never the desktop's password store, which can wait for a person.
	l = l.Set("password-store", "basic")
	// Always force NoSandbox: go-rod's own default (lib/launcher/launcher.go)
	// only sets it `if inContainer`, a heuristic (checks for /.dockerenv /
	// a container cgroup) that's false on a bare-metal host, so Chrome's
	// setuid-root chrome-sandbox helper is left enabled there by default.
	// That helper requires being able to elevate privileges on execve, which
	// is exactly what prctl(PR_SET_NO_NEW_PRIVS) (set by process sandboxing
	// such as Landlock, foci_todo #1517) forbids — under NO_NEW_PRIVS the
	// setuid path AND Chrome's namespace fallback both fail fatally.
	// Deliberately always-on rather than conditional-on-inContainer/NO_NEW_PRIVS:
	// once the process tree is sealed under Landlock (#1517), that OS-level
	// restriction is the outer sandbox layer and Chrome's own sandbox is
	// redundant defence-in-depth, not the only line of defence — and it must
	// already be forced with no other change for this same launch to work
	// identically whether or not the calling process happens to be sealed.
	l = l.NoSandbox(true)
	// Do not announce automation (navigator.webdriver): an agent acts for the
	// user, on the user's own errands, and shops refuse a browser that sets it
	// (foci_todo #98). go-rod turns enable-automation on by default.
	l = l.Delete("enable-automation").Set("disable-blink-features", "AutomationControlled")
	// Take input at once: a page drops what comes before it was first painted,
	// and with a window that can be a second after it was loaded.
	l = l.Set("allow-pre-commit-input")
	// No back/forward cache: it would bring a page back with the values foci
	// typed into it still in its fields and scripts (#3571).
	l = l.Append("disable-features", "BackForwardCache")
	// Append, not Set: go-rod's own disabled features share this one flag.
	return l.Append("disable-features", noScreenCaptureFeatures...)
}

// noScreenCaptureFeatures turns off Chromium's WarmScreenCapture
// (ui/base/cocoa/permissions_utils.mm). On macOS, where screen recording is
// allowed, that startup task takes a throwaway 16x10 ScreenCaptureKit
// screenshot. For a Chromium started over SSH, macOS answers each one with a
// "bypass the system private window picker" dialog that is never remembered
// (foci_todo #3222). foci never captures the screen: screenshots come from
// CDP. go-rod pins Chromium 1321438, where WarmScreenCaptureSonoma is the
// switch for every macOS >= 14; newer Chromium also gates macOS >= 15 on
// WarmScreenCaptureSequoia. The features exist only on macOS; other platforms
// ignore the names. Every Chromium foci starts must carry them, the binary
// check in pinnedChromium included.
var noScreenCaptureFeatures = []string{"WarmScreenCaptureSonoma", "WarmScreenCaptureSequoia"}

// pinnedChromium returns go-rod's pinned Chromium, downloading it if absent
// or broken. It replaces go-rod's own lookup, which Launch runs when no binary
// is set: that lookup checks the binary by starting it with fixed flags, and
// a Chromium started without noScreenCaptureFeatures shows the macOS dialog.
// The check here is go-rod's (launcher.Browser.Validate) plus those features.
// When it fails, go-rod's Get repeats its own check, which fails before
// starting a Chromium for a missing binary and cannot reach the warm-up for
// a broken one, then downloads.
func pinnedChromium() (string, error) {
	b := launcher.NewBrowser()
	if err := validateChromium(b.BinPath()); err == nil {
		return b.BinPath(), nil
	}
	return b.Get()
}

// validateChromium returns nil if bin runs as a headless Chromium. It mirrors
// go-rod v0.116.2 launcher.Browser.Validate, with noScreenCaptureFeatures.
func validateChromium(bin string) error {
	if _, err := os.Stat(bin); err != nil {
		return err
	}
	out, err := procx.Spawn(context.Background(), procx.Trusted, bin, validateArgs()...).CombinedOutput()
	if err != nil {
		if strings.Contains(string(out), "error while loading shared libraries") {
			// go-rod treats a binary missing only OS libraries as valid.
			return nil
		}
		return fmt.Errorf("failed to run the browser: %w\n%s", err, out)
	}
	if !bytes.Contains(out, []byte(`<html><head></head><body></body></html>`)) {
		return fmt.Errorf("the browser executable doesn't support headless mode")
	}
	return nil
}

// validateArgs is the argument list validateChromium starts Chromium with.
func validateArgs() []string {
	return []string{"--headless", "--no-sandbox", "--use-mock-keychain",
		"--disable-dev-shm-usage", "--disable-gpu",
		"--disable-features=" + strings.Join(noScreenCaptureFeatures, ","),
		"--dump-dom", "about:blank"}
}

// wantsWindow reports whether the browser is to have a window, and whether
// that is to be on a virtual screen.
//
// By default it has one on Linux, where foci can give it a screen of its own.
// macOS has no such screen: a window there always opens on the user's, with a
// second Chrome icon in the Dock (#3574). headless = false asks for a window
// on the user's own screen, where there is one.
func (m *BrowserManager) wantsWindow() (window, virtual bool) {
	linux := runtime.GOOS == "linux"
	switch h := m.config.Headless; {
	case h == nil:
		return linux, linux
	case *h:
		return false, false
	}
	return true, linux && os.Getenv("DISPLAY") == "" && os.Getenv("WAYLAND_DISPLAY") == ""
}

// noScreen logs once that the host has no virtual screen: every browser that
// starts there finds the same.
var noScreen sync.Once

// Start launches the browser process.
func (m *BrowserManager) Start() (err error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.browser != nil {
		return nil
	}
	defer func() {
		// Stop cannot undo a failed start: it returns early when m.browser is
		// nil (#2090).
		if err != nil {
			m.release(false)
		}
	}()

	bin := m.config.ExecutablePath
	if bin == "" {
		if bin, err = pinnedChromium(); err != nil {
			return fmt.Errorf("launch browser: %w", err)
		}
	}
	bin, protected, err := protectedCopy(bin)
	if err != nil {
		return fmt.Errorf("launch browser: %w", err)
	}
	// Always launch with an explicit, isolated user-data-dir. Relying on
	// go-rod's implicit default is unreliable on some hosts (notably the Linux
	// Mint chromium wrapper): the implicit flag fails to take and chromium falls
	// back to the host's real profile (~/.config/chromium). That both risks
	// corrupting the user's actual browser data and causes SingletonLock
	// collisions when two instances run concurrently. It is always a new one:
	// what is to last from browser to browser goes through kept.go. It holds
	// nothing of the sites (see the context below).
	if m.profileDir, err = tempdir.Mkdir("foci-browser-*"); err != nil {
		return fmt.Errorf("create browser profile dir: %w", err)
	}

	if err := os.MkdirAll(filepath.Join(m.profileDir, "Default"), 0o700); err != nil {
		return fmt.Errorf("create browser profile: %w", err)
	}
	if err := os.WriteFile(filepath.Join(m.profileDir, "Default", "Preferences"), []byte(preferences), 0o600); err != nil {
		return fmt.Errorf("create browser profile: %w", err)
	}

	window, virtual := m.wantsWindow()
	var env []string
	if virtual {
		if m.screen, err = startScreen(m.profileDir); err != nil {
			window = false
			noScreen.Do(func() {
				m.logger.Warnf("no virtual screen for the browser, so it runs headless, which some sites refuse (install Xvfb): %v", err)
			})
		} else {
			env = m.screen.env
		}
	}
	m.headless = !window
	l := baseLauncher(m.headless).UserDataDir(m.profileDir)
	if m.screen != nil {
		l = l.Set("ozone-platform", "x11")
	}
	if protected {
		// Chrome registers its own path with Google's updater, under one name
		// for all copies: the user's Chrome would then not be updated.
		l = l.Set("disable-updater-scheduler")
	}
	m.userAgent = ""
	if m.headless {
		if m.userAgent, err = headlessUserAgent(bin); err != nil {
			m.logger.Warnf("sites can see that the browser is headless: %v", err)
		} else {
			l = l.Set("user-agent", m.userAgent)
		}
	}

	proc, client, err := startBrowser(bin, l.FormatArgs(), env)
	m.proc = proc
	if err != nil {
		return fmt.Errorf("launch browser: %w", err)
	}

	browser := rod.New().Client(client)
	if err := browser.Connect(); err != nil {
		return fmt.Errorf("connect to browser: %w", err)
	}
	// Every page opens in a context of its own that the browser keeps in memory
	// only (what it calls incognito): cookies, stored data and the page cache
	// of a normal one are files in the profile, which every program of the foci
	// user can read (#3588). The --incognito flag does not do this: it holds
	// for the windows the browser opens by itself, and not for foci's pages.
	if browser, err = browser.Incognito(); err != nil {
		return fmt.Errorf("open a memory-only browser context: %w", err)
	}
	if err := m.saveDownloads(browser); err != nil {
		m.logger.Warnf("the browser cannot save downloads: %v", err)
	}
	// go-rod's default device would claim to be Chrome 114 on a Mac, with no
	// brand list and only English, whatever browser is running (#3574).
	m.browser = browser.NoDefaultDevice()
	go m.afterCrash(m.proc)
	m.logger.Infof("Browser started (%s, incognito=%v)", m.where(), m.incognito)
	return nil
}

// rootDir is what root installed on a Mac; swappable in tests.
var rootDir = config.RootInstallDir

// isProtected reports whether bin is in what root installed.
func isProtected(bin string) bool { return strings.HasPrefix(bin, rootDir+"/") }

// protectedCopy returns the file to run for bin, and whether it is root's copy
// of Chrome (scripts/macos-gateway.sh, #3597). That one is named by a link to
// the newest copy. Chrome starts its helpers by the path it was started with,
// so it gets the copy's own: a running browser keeps it when the link moves on.
func protectedCopy(bin string) (string, bool, error) {
	if !isProtected(bin) {
		return bin, false, nil
	}
	file, err := filepath.EvalSymlinks(bin)
	return file, true, err
}

// preferences are the settings of a new profile: the browser does not offer to
// save a password, card or address. With a window, such an offer takes the
// focus from the page, and what foci types is then lost.
const preferences = `{
	"credentials_enable_service": false,
	"profile": {"password_manager_enabled": false},
	"autofill": {"profile_enabled": false, "credit_card_enabled": false}
}`

// where says how the browser runs.
func (m *BrowserManager) where() string {
	switch {
	case m.headless:
		return "headless"
	case m.screen != nil:
		return "a window on a virtual screen"
	}
	return "a window"
}

// afterCrash cleans up when the browser ends by itself. The next call then
// starts a new one.
func (m *BrowserManager) afterCrash(p *process) {
	<-p.exited
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.proc != p { // Stop ended it
		return
	}
	m.logger.Warnf("The browser ended unexpectedly")
	m.reset(true)
}

// Stop shuts down the browser.
func (m *BrowserManager) Stop() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	if m.browser == nil {
		return nil
	}
	m.saveKept(m.browser, m.page)
	// Not m.browser.Close, which ends only its context.
	closeErr := proto.BrowserClose{}.Call(m.browser)
	if closeErr != nil {
		m.logger.Warnf("Error closing browser: %v", closeErr)
	}
	m.reset(closeErr == nil)
	m.logger.Infof("Browser stopped")
	return nil
}

// reset forgets the browser and everything that holds for one run of it.
// closing means it was already asked to end. m.mu must be held.
func (m *BrowserManager) reset(closing bool) {
	m.browser, m.page, m.snapshot, m.emulated = nil, nil, nil, nil
	m.forgetLogins()
	m.kept.clear()
	m.release(closing)
}

// release ends the browser process and its screen, and removes its profile.
func (m *BrowserManager) release(closing bool) {
	m.awaitExit(closing)
	if m.screen != nil {
		m.screen.stop()
		m.screen = nil
	}
	if m.profileDir != "" {
		if err := os.RemoveAll(m.profileDir); err != nil {
			m.logger.Warnf("Error removing browser profile dir %s: %v", m.profileDir, err)
		}
		m.profileDir = ""
	}
}

// awaitExit blocks until the chromium process has exited. CDP Browser.close
// only starts chromium's shutdown, and chromium keeps writing its profile dir
// until it exits, so removing the dir earlier fails with "directory not empty"
// (#1518). If the close was not acknowledged, or chromium outlives the
// configured browser operation timeout (the bound this manager already puts on
// one CDP operation), it is killed; SIGKILL makes the second wait finite.
// closing means chromium was already asked to shut down.
func (m *BrowserManager) awaitExit(closing bool) {
	p := m.proc
	m.proc = nil
	if p == nil {
		return
	}
	if closing {
		if p.waitExit(m.Timeout()) {
			return
		}
		m.logger.Warnf("Browser did not exit within %s of close; killing it", m.Timeout())
	}
	p.kill()
}

func (m *BrowserManager) ensureStarted() error {
	if !m.IsConnected() {
		return m.Start()
	}
	return nil
}

func (m *BrowserManager) ensurePage() error {
	if err := m.ensureStarted(); err != nil {
		return err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	if m.browser == nil {
		return errors.New("the browser ended unexpectedly: try again")
	}
	if m.page == nil {
		page, err := m.newPage()
		if err != nil {
			return fmt.Errorf("create page: %w", err)
		}
		m.page = page
		m.restoreKept(m.browser)
	}
	return nil
}

func (m *BrowserManager) newPage() (*rod.Page, error) {
	page, err := m.browser.Page(proto.TargetCreateTarget{})
	if err != nil || !m.headless {
		return page, err
	}
	if err := focusPage(page); err != nil {
		return nil, err
	}
	if m.userAgent != "" {
		about, err := describeHeadless(m.browser, m.userAgent, m.Timeout())
		if err == nil {
			err = about.Call(page)
		}
		if err != nil {
			m.logger.Warnf("sites can see that the browser is headless: %v", err)
		}
	}
	if m.emulated, err = screenOverride(page); err != nil {
		return nil, err
	}
	if m.emulated != nil {
		err = page.SetViewport(m.emulated)
	}
	return page, err
}

func (m *BrowserManager) getPage() (*rod.Page, error) {
	if err := m.ensurePage(); err != nil {
		return nil, err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.page, nil
}

// showPage brings the page back in front of a tab it opened. A tab behind
// another one is not painted, and a click or a picture waits for that without
// end.
func (m *BrowserManager) showPage() {
	m.mu.Lock()
	page := m.page
	m.mu.Unlock()
	if page == nil {
		return
	}
	page = page.Timeout(5 * time.Second)
	defer page.CancelTimeout()
	// Only then: on the user's own screen it would take the focus every time.
	if res, err := page.Eval(`() => document.hidden`); err == nil && res.Value.Bool() {
		if err := (proto.PageBringToFront{}).Call(page); err != nil {
			m.logger.Debugf("bring the page to the front: %v", err)
		}
	}
}

// Timeout returns the configured browser timeout.
func (m *BrowserManager) Timeout() time.Duration {
	return tools.ResolveTimeout(m.config.TimeoutSec, tools.TimeoutConfig{DefaultSec: 30})
}

func (m *BrowserManager) withTimeout(page *rod.Page, timeoutMs int) *rod.Page {
	d := m.Timeout()
	if timeoutMs > 0 {
		d = time.Duration(timeoutMs) * time.Millisecond
	}
	return page.Timeout(d)
}

// CaptureSnapshot takes a fresh accessibility tree snapshot of the current page.
func (m *BrowserManager) CaptureSnapshot() (*Snapshot, error) {
	page, err := m.getPage()
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.generation++
	gen := m.generation
	m.mu.Unlock()

	snap, err := BuildSnapshot(page, gen)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	m.snapshot = snap
	m.mu.Unlock()

	return snap, nil
}

// LatestSnapshot returns the most recent snapshot, or nil.
func (m *BrowserManager) LatestSnapshot() *Snapshot {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.snapshot
}

// WaitDOMStable waits for the DOM to stabilize by comparing page content
// hashes at intervals. Uses config dom_stable_sec and dom_stable_diff.
func (m *BrowserManager) WaitDOMStable(page *rod.Page) {
	interval := m.config.DOMStableSec
	diff := m.config.DOMStableDiff
	_ = page.WaitDOMStable(time.Duration(interval*float64(time.Second)), diff)
}

// ResetSnapshot clears the stored snapshot (e.g., on navigation).
func (m *BrowserManager) ResetSnapshot() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.snapshot = nil
}

// newBrowserTool builds the tool definition using the snapshot/ref paradigm;
// run executes one parsed call against whichever manager the caller picks.
func newBrowserTool(run func(context.Context, browserParams) (tools.ToolResult, error)) *tools.Tool {
	description := `Control a browser via accessibility snapshots and element refs. Navigate to URLs, read the snapshot YAML to find [ref=...] locators, then use click/fill/select/press with refs to interact. Each action auto-returns a fresh snapshot. login and sign_up use the user's saved logins without showing you a password; fill_card fills in the user's saved card without showing it to you. Read the browser skill (SKILL.md) for the full action and parameter reference.`

	return &tools.Tool{
		Name:        "browser",
		ExecExport:  true,
		Positional:  []string{"action"},
		Description: description,
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"action": {
					"type": "string",
					"description": "Action to perform",
					"enum": ["start", "snapshot", "navigate", "click", "fill", "select", "press", "go_back", "go_forward", "reload", "screenshot", "pdf", "evaluate", "wait", "close", "find_login", "login", "sign_up", "change_password", "undo_password", "address", "find_card", "fill_card"]
				},
				"url": {"type": "string", "description": "URL to navigate to"},
				"ref": {"type": "string", "description": "Element ref from snapshot (e.g., s1e5)"},
				"element": {"type": "string", "description": "Human-readable element description (for logging)"},
				"value": {"type": "string", "description": "Value to fill into input"},
				"fields": {"type": "array", "items": {"type": "object", "properties": {"ref": {"type": "string"}, "value": {"type": "string"}}, "required": ["ref", "value"]}, "description": "Multiple fields to fill at once: [{ref, value}, ...]. Takes one snapshot at the end."},
				"values": {"type": "array", "items": {"type": "string"}, "description": "Values for select"},
				"submit": {"type": "boolean", "description": "Press Enter after filling"},
				"key": {"type": "string", "description": "Key to press (Enter, Tab, Escape, etc.)"},
				"script": {"type": "string", "description": "JavaScript to evaluate: one expression (document.title, JSON.stringify(x), an IIFE) or a function expression (() => …, async () => …). A function is called and its result returned; promises are awaited. For statements, wrap them: (() => { …; return x })()"},
				"waitType": {"type": "string", "description": "Wait type: load or idle"},
				"fullPage": {"type": "boolean", "description": "Capture full page screenshot"},
				"returnPath": {"type": "boolean", "description": "Return file path instead of base64"},
				"incognito": {"type": "boolean", "description": "start: true opens the browser signed out everywhere and keeps no site signed in after it (default false)"},
				"site": {"type": "string", "description": "find_login: web address to find saved logins for (default: the open page)"},
				"name": {"type": "string", "description": "find_login: part of the login's name, username or site. find_card: part of the card's name"},
				"item": {"type": "string", "description": "login, change_password, address, fill_card: the saved item, from find_login or find_card. Needed only when several match"},
				"usernameRef": {"type": "string", "description": "login, sign_up: ref of the username or email field"},
				"passwordRef": {"type": "string", "description": "login, sign_up, change_password: ref of the password field (the new password's, for change_password)"},
				"confirmRef": {"type": "string", "description": "sign_up, change_password: ref of the field that repeats the password"},
				"codeRef": {"type": "string", "description": "login: ref of the two-step code field, or of its first box"},
				"username": {"type": "string", "description": "sign_up: the email address or username of the new account"},
				"newAccount": {"type": "boolean", "description": "sign_up: the user asked for another account on a site that has a saved login"},
				"length": {"type": "integer", "description": "sign_up, change_password: password length (default 20)"},
				"symbols": {"type": "string", "description": "sign_up, change_password: symbols the site allows, or none"},
				"numberRef": {"type": "string", "description": "fill_card: ref of the card number field"},
				"expiryRef": {"type": "string", "description": "fill_card: ref of the expiry date field, when the date is one field"},
				"monthRef": {"type": "string", "description": "fill_card: ref of the expiry month field or list"},
				"yearRef": {"type": "string", "description": "fill_card: ref of the expiry year field or list"},
				"cvcRef": {"type": "string", "description": "fill_card: ref of the security code (CVC, CVV) field"},
				"holderRef": {"type": "string", "description": "fill_card: ref of the name-on-card field"},
				"deliverTo": {"type": "string", "description": "fill_card: the delivery address of this order, shown to the user, or that nothing is delivered"}
			},
			"required": ["action"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (tools.ToolResult, error) {
			var p browserParams
			if err := json.Unmarshal(params, &p); err != nil {
				return tools.ToolResult{}, fmt.Errorf("parse params: %w", err)
			}
			return run(ctx, p)
		},
	}
}

// fillField is a single ref+value pair for multi-fill operations.
type fillField struct {
	Ref   string `json:"ref"`
	Value string `json:"value"`
}

type browserParams struct {
	Action    string      `json:"action"`
	URL       string      `json:"url"`
	Ref       string      `json:"ref"`
	Element   string      `json:"element"`
	Value     string      `json:"value"`
	Values    []string    `json:"values"`
	Fields    []fillField `json:"fields"`
	Submit    bool        `json:"submit"`
	Key       string      `json:"key"`
	Script    string      `json:"script"`
	WaitType  string      `json:"waitType"`
	FullPage  bool        `json:"fullPage"`
	RetPath   bool        `json:"returnPath"`
	Incognito *bool       `json:"incognito"`

	// The login actions (logins.go).
	Site        string `json:"site"`
	Name        string `json:"name"`
	Item        string `json:"item"`
	UsernameRef string `json:"usernameRef"`
	PasswordRef string `json:"passwordRef"`
	ConfirmRef  string `json:"confirmRef"`
	CodeRef     string `json:"codeRef"`
	Username    string `json:"username"`
	NewAccount  bool   `json:"newAccount"`
	Length      int    `json:"length"`
	Symbols     string `json:"symbols"`

	// fill_card (card.go).
	NumberRef string `json:"numberRef"`
	ExpiryRef string `json:"expiryRef"`
	MonthRef  string `json:"monthRef"`
	YearRef   string `json:"yearRef"`
	CVCRef    string `json:"cvcRef"`
	HolderRef string `json:"holderRef"`
	DeliverTo string `json:"deliverTo"`
}

// dispatchBrowserAction runs an action. What it returns holds no value that
// foci typed; a screenshot is an image, blanked where it was taken.
func dispatchBrowserAction(mgr *BrowserManager, p browserParams) (tools.ToolResult, error) {
	mgr.showPage()
	mark := mgr.typing.read()
	res, err := runBrowserAction(mgr, p)
	if p.Action != "start" && p.Action != "close" && mgr.typing.since(mark) {
		return tools.ToolResult{}, errTyping
	}
	if p.Action == "screenshot" && err == nil {
		return res, nil
	}
	return mgr.clean(res, err)
}

func runBrowserAction(mgr *BrowserManager, p browserParams) (tools.ToolResult, error) {
	switch p.Action {
	case "start":
		return browserStart(mgr, p)
	case "snapshot":
		return browserSnapshot(mgr)
	case "navigate":
		return browserNavigate(mgr, p)
	case "click":
		return browserClick(mgr, p)
	case "fill":
		return browserFill(mgr, p)
	case "select":
		return browserSelect(mgr, p)
	case "press":
		return browserPress(mgr, p)
	case "go_back":
		return browserGoBack(mgr)
	case "go_forward":
		return browserGoForward(mgr)
	case "reload":
		return browserReload(mgr)
	case "screenshot":
		return browserScreenshot(mgr, p)
	case "pdf":
		return browserPDF(mgr)
	case "evaluate":
		return browserEvaluate(mgr, p)
	case "wait":
		return browserWait(mgr, p)
	case "close":
		return browserClose(mgr)
	default:
		return tools.ToolResult{}, fmt.Errorf("unknown action: %q", p.Action)
	}
}
