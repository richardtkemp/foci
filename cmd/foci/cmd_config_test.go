package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/configapprove"
)

// fakeConfigGateway serves /config/request: POST answers with submit, and
// each GET answers with the next scripted poll (status code + status).
type fakeConfigGateway struct {
	mu     sync.Mutex
	submit configapprove.Status
	polls  []struct {
		code int
		st   configapprove.Status
	}
	posted map[string]any
	// cancel answers a DELETE, whose query lands in cancelled.
	cancel     configapprove.Status
	cancelCode int
	cancelled  url.Values
}

func (f *fakeConfigGateway) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if r.Method == http.MethodPost {
		_ = json.NewDecoder(r.Body).Decode(&f.posted)
		_ = json.NewEncoder(w).Encode(f.submit)
		return
	}
	if r.Method == http.MethodDelete {
		f.cancelled = r.URL.Query()
		w.WriteHeader(f.cancelCode)
		_ = json.NewEncoder(w).Encode(f.cancel)
		return
	}
	p := f.polls[0]
	if len(f.polls) > 1 {
		f.polls = f.polls[1:]
	}
	w.WriteHeader(p.code)
	_ = json.NewEncoder(w).Encode(p.st)
}

func (f *fakeConfigGateway) poll(code int, o configapprove.Outcome, reason string) {
	f.polls = append(f.polls, struct {
		code int
		st   configapprove.Status
	}{code, configapprove.Status{ID: "cfg-1", Outcome: o, Path: "agent_loop.max_tool_loops", Old: "10", New: "20", Reason: reason}})
}

// TestConfigSet_PrintsEachOutcome proves `foci config set` against a gateway
// prints each outcome on one line, exits 0 only for applied,
// follows pending polls until the outcome, and reports a gateway restart
// (404 on the poll) as failed instead of hanging.
func TestConfigSet_PrintsEachOutcome(t *testing.T) {
	configPollSleep = func(time.Duration) {}
	t.Cleanup(func() { configPollSleep = time.Sleep })
	t.Setenv("FOCI_SESSION_KEY", "main/app/1")

	pending := configapprove.Status{ID: "cfg-1", Outcome: configapprove.Pending, Path: "agent_loop.max_tool_loops", Old: "10", New: "20"}
	cases := []struct {
		name     string
		setup    func(*fakeConfigGateway)
		wantLine string
		wantCode int
	}{
		{"applied", func(f *fakeConfigGateway) {
			f.poll(200, configapprove.Pending, "")
			f.poll(200, configapprove.Applied, "")
		}, "applied: agent_loop.max_tool_loops = 20 (was 10)", 0},
		{"denied", func(f *fakeConfigGateway) { f.poll(200, configapprove.Denied, "x") }, "denied:", 1},
		{"timed out", func(f *fakeConfigGateway) { f.poll(200, configapprove.TimedOut, "x") }, "timed out:", 1},
		{"withdrawn", func(f *fakeConfigGateway) { f.poll(200, configapprove.Withdrawn, "x") }, "withdrawn:", 1},
		{"failed", func(f *fakeConfigGateway) { f.poll(200, configapprove.Failed, "the file changed") }, "failed: the file changed", 1},
		{"restart", func(f *fakeConfigGateway) { f.poll(404, configapprove.Failed, "unknown request") }, "failed: the gateway restarted", 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeConfigGateway{submit: pending}
			tc.setup(f)
			srv := httptest.NewServer(f)
			defer srv.Close()
			var out, errOut strings.Builder
			code := cmdConfig(srv.URL, []string{"set", "agent_loop.max_tool_loops", "20"}, &out, &errOut)
			if code != tc.wantCode || !strings.HasPrefix(out.String(), tc.wantLine) {
				t.Errorf("exit %d stdout %q, want %d %q (stderr %q)", code, out.String(), tc.wantCode, tc.wantLine, errOut.String())
			}
			if strings.Count(strings.TrimSpace(out.String()), "\n") != 0 {
				t.Errorf("want one outcome line, got %q", out.String())
			}
			if !strings.Contains(errOut.String(), "foci config cancel cfg-1") {
				t.Errorf("stderr does not say how to withdraw the request: %q", errOut.String())
			}
			if f.posted["session"] != "main/app/1" || f.posted["op"] != "set" || f.posted["value"] != "20" {
				t.Errorf("posted %v", f.posted)
			}
		})
	}
}

// TestConfigCancel proves `foci config cancel` (#3479) sends the id and the
// session, exits 0 only when it withdrew the request, reports how an ended
// request ended, follows an approved one still being applied to its end, and
// passes on a refusal.
func TestConfigCancel(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "main/app/1")
	status := func(o configapprove.Outcome, tooLate bool, reason string) configapprove.Status {
		return configapprove.Status{ID: "cfg-1", Outcome: o, Path: "a.b", Old: "10", New: "20", TooLate: tooLate, Reason: reason}
	}
	const late = "not cancelled, the request had already been answered or ended: "
	for _, tc := range []struct {
		name     string
		code     int
		answer   configapprove.Status
		want     string
		wantCode int
	}{
		{"withdrawn", 200, status(configapprove.Withdrawn, false, ""), "withdrawn: the agent cancelled the request for a.b; nothing was changed\n", 0},
		{"applied before", 200, status(configapprove.Applied, true, ""), late + "applied: a.b = 20 (was 10)\n", 1},
		{"withdrawn before", 200, status(configapprove.Withdrawn, true, ""), late + "withdrawn: ", 1},
		{"being applied", 200, status(configapprove.Pending, true, ""), late + "applied: agent_loop.max_tool_loops = 20 (was 10)\n", 1},
		{"refused", 403, status(configapprove.Failed, false, "another agent"), "failed: another agent\n", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeConfigGateway{cancel: tc.answer, cancelCode: tc.code}
			f.poll(200, configapprove.Pending, "")
			f.poll(200, configapprove.Applied, "")
			srv := httptest.NewServer(f)
			defer srv.Close()
			var out, errOut strings.Builder
			code := cmdConfig(srv.URL, []string{"cancel", "cfg-1"}, &out, &errOut)
			if code != tc.wantCode || !strings.HasPrefix(out.String(), tc.want) {
				t.Errorf("exit %d stdout %q, want %d %q (stderr %q)", code, out.String(), tc.wantCode, tc.want, errOut.String())
			}
			if f.cancelled.Get("id") != "cfg-1" || f.cancelled.Get("session") != "main/app/1" {
				t.Errorf("sent %v", f.cancelled)
			}
		})
	}
}

// TestConfigCancel_Usage proves cancel without an id, with an unknown flag, or
// without a session is a usage error.
func TestConfigCancel_Usage(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"cancel"}, "usage: foci config cancel"},
		{[]string{"cancel", "cfg-1", "--wait", "5m"}, "unknown flag --wait"},
		{[]string{"cancel", "cfg-1"}, "FOCI_SESSION_KEY"},
	} {
		var out, errOut strings.Builder
		if code := cmdConfig("http://unused", tc.args, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), tc.want) {
			t.Errorf("%v: exit %d stderr %q, want 2 %q", tc.args, code, errOut.String(), tc.want)
		}
	}
}

// TestConfigSet_RefusedAtOnce proves a request the gateway refuses on
// submit prints failed with the reason, exit 1, with no polling.
func TestConfigSet_RefusedAtOnce(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "main/app/1")
	f := &fakeConfigGateway{submit: configapprove.Status{Outcome: configapprove.Failed, Reason: "unknown key"}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	var out, errOut strings.Builder
	if code := cmdConfig(srv.URL, []string{"unset", "a.b"}, &out, &errOut); code != 1 || out.String() != "failed: unknown key\n" {
		t.Errorf("exit %d stdout %q", code, out.String())
	}
	if f.posted["op"] != "unset" {
		t.Errorf("posted %v", f.posted)
	}
}

// TestConfigAdd_PostsAddWithValue proves `foci config add` (#2938) posts op
// add with its value, and needs exactly a path and a value.
func TestConfigAdd_PostsAddWithValue(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "main/app/1")
	f := &fakeConfigGateway{submit: configapprove.Status{Outcome: configapprove.Failed, Reason: "x"}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	var out, errOut strings.Builder
	cmdConfig(srv.URL, []string{"add", "a.list", `"v"`}, &out, &errOut)
	if f.posted["op"] != "add" || f.posted["path"] != "a.list" || f.posted["value"] != `"v"` {
		t.Errorf("posted %v", f.posted)
	}
	if code := cmdConfig(srv.URL, []string{"add", "a.list"}, &out, &errOut); code != 2 {
		t.Errorf("add without a value: exit %d", code)
	}
}

// TestConfigSet_NeedsSession proves set without a session is a usage error.
func TestConfigSet_NeedsSession(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "")
	var out, errOut strings.Builder
	if code := cmdConfig("http://unused", []string{"set", "a.b", "1"}, &out, &errOut); code != 2 || !strings.Contains(errOut.String(), "FOCI_SESSION_KEY") {
		t.Errorf("exit %d stderr %q", code, errOut.String())
	}
}

// TestConfigGet proves get reads the config file: a set value renders as
// TOML, an agent key resolves through agents[id], an unset key says so.
func TestConfigGet(t *testing.T) {
	path := filepath.Join(t.TempDir(), "foci.toml")
	body := "[agent_loop]\nmax_tool_loops = 10\n\n[[agents]]\nid = \"main\"\nworkspace = \"/w\"\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	for args, want := range map[string]string{
		"agent_loop.max_tool_loops": "agent_loop.max_tool_loops = 10\n",
		"agents[main].workspace":    "agents[main].workspace = \"/w\"\n",
		"agent_loop.streaming":      "agent_loop.streaming is unset in " + path + " (the default applies)\n",
	} {
		var out, errOut strings.Builder
		if code := cmdConfig("", []string{"get", args, "--config", path}, &out, &errOut); code != 0 || out.String() != want {
			t.Errorf("get %s: exit %d stdout %q stderr %q", args, code, out.String(), errOut.String())
		}
	}
}

// TestConfigHelp proves `foci -h` lists config and `foci config -h` prints
// every operation, through the built binary.
func TestConfigHelp(t *testing.T) {
	var out, errOut strings.Builder
	if code := cmdConfig("", []string{"-h"}, &out, &errOut); code != 0 {
		t.Errorf("exit %d", code)
	}
	for _, want := range []string{"show", "get <path>", "set <path> <value>", "unset <path>", "wait <request-id>", "cancel <request-id>", "does NOT withdraw", "applied, denied, timed out"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("help lacks %q", want)
		}
	}
}

// An approved action request (/agents new over HTTP, #3122) prints its
// report, not a "path = new (was old)" line with empty values.
func TestPrintConfigOutcome_ActionResult(t *testing.T) {
	var out strings.Builder
	code := printConfigOutcome(&out, configapprove.Status{Outcome: configapprove.Applied, Path: "new agent stuart", Result: "✅ Workspace: /home/foci/stuart"})
	if code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
	if got := out.String(); got != "applied: new agent stuart\n✅ Workspace: /home/foci/stuart\n" {
		t.Errorf("output = %q", got)
	}
}

// An applied change the running gateway did not pick up (#3227) says the
// change needs a restart, on its own line after the applied line; the exit
// stays 0 (the file was written). A live change prints no such line.
func TestPrintConfigOutcome_RestartNeeded(t *testing.T) {
	var out strings.Builder
	code := printConfigOutcome(&out, configapprove.Status{Outcome: configapprove.Applied, Path: "sandbox.writable_roots", New: `["/x"]`, Old: "(unset)",
		Restart: "this setting does not apply live; the change takes effect after a foci restart"})
	if code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
	want := "applied: sandbox.writable_roots = [\"/x\"] (was (unset))\nrestart needed: this setting does not apply live; the change takes effect after a foci restart\n"
	if got := out.String(); got != want {
		t.Errorf("output = %q\nwant     %q", got, want)
	}

	out.Reset()
	printConfigOutcome(&out, configapprove.Status{Outcome: configapprove.Applied, Path: "logging.level", New: `"debug"`, Old: `"info"`})
	if strings.Contains(out.String(), "restart") {
		t.Errorf("live change output mentions a restart: %q", out.String())
	}
}

// A change that applied live but reaches some consumers later (#3439: a
// model group reaches the next turn) prints when, on its own "live:" line.
func TestPrintConfigOutcome_LiveNote(t *testing.T) {
	var out strings.Builder
	code := printConfigOutcome(&out, configapprove.Status{Outcome: configapprove.Applied, Path: "groups.fast", New: `"qwen4"`, Old: `"qwen36"`,
		Live: "each API agent's next turn and side call use it"})
	if code != 0 {
		t.Errorf("exit = %d, want 0", code)
	}
	want := "applied: groups.fast = \"qwen4\" (was \"qwen36\")\nlive: each API agent's next turn and side call use it\n"
	if got := out.String(); got != want {
		t.Errorf("output = %q\nwant     %q", got, want)
	}
}

// TestConfigSet_NamesStrayFlag proves #3199 part 2: a flag config does not
// know is named in the error (not just the usage line), a known flag with no
// value says so, an attached value never reaches the error line, and a
// negative number value is still a value. Nothing is posted.
func TestConfigSet_NamesStrayFlag(t *testing.T) {
	t.Setenv("FOCI_SESSION_KEY", "main/app/1")
	f := &fakeConfigGateway{submit: configapprove.Status{Outcome: configapprove.Failed, Reason: "x"}}
	srv := httptest.NewServer(f)
	defer srv.Close()
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"set", "debug.x", "true", "--sockett", "/tmp/s"}, "config set: unknown flag --sockett"},
		{[]string{"set", "debug.x", "true", "--sockett=secret"}, "config set: unknown flag --sockett "},
		{[]string{"unset", "debug.x", "--session"}, "config unset: flag --session needs a value"},
		{[]string{"set", "debug.x", "true", "--socket"}, "config set: flag --socket needs a value"},
		{[]string{"get", "debug.x", "--nope"}, "config get: unknown flag --nope"},
	}
	for _, c := range cases {
		var out, errOut strings.Builder
		code := cmdConfig(srv.URL, c.args, &out, &errOut)
		if code != 2 || !strings.Contains(errOut.String(), c.want) || strings.Contains(errOut.String(), "secret") {
			t.Errorf("%v: exit %d stderr %q, want %q", c.args, code, errOut.String(), c.want)
		}
	}
	if f.posted != nil {
		t.Errorf("posted %v", f.posted)
	}
	var out, errOut strings.Builder
	cmdConfig(srv.URL, []string{"set", "agent_loop.x", "-5"}, &out, &errOut)
	if f.posted["value"] != "-5" {
		t.Errorf("negative value: posted %v stderr %q", f.posted, errOut.String())
	}
}
