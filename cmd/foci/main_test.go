package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"foci/internal/delegator/pretool"
	"foci/internal/testtemp"
)

// testBinary is the path to the CLI binary built once in TestMain.
var testBinary string

func TestMain(m *testing.M) {
	// Build the CLI binary once for all tests.
	//
	// NOTE: os.Exit does not run deferred calls, so `defer os.RemoveAll(dir)`
	// here would silently never fire once TestMain itself ends in os.Exit —
	// this used to be exactly that bug (foci_todo #1498: every run of this
	// package's tests leaked its temp dir + built binary, unconditionally).
	// Every exit path below must remove dir explicitly before calling os.Exit.
	dir, err := os.MkdirTemp(testtemp.Dir(), "foci-test-*")
	if err != nil {
		fmt.Fprintf(os.Stderr, "create temp dir: %v\n", err)
		os.Exit(1)
	}

	testBinary = filepath.Join(dir, "foci")
	// -buildvcs=false: VCS stamping shells out to git, which fails when `make test`
	// redirects HOME away from ~/.gitconfig and its safe.directory exception, which
	// git needs when the checkout is owned by a different user than the test runner
	// (#1561). The stamp is worthless to a throwaway test binary anyway.
	build := exec.Command("go", "build", "-buildvcs=false", "-o", testBinary, ".")
	build.Dir = "."
	if out, err := build.CombinedOutput(); err != nil {
		fmt.Fprintf(os.Stderr, "build failed: %v\n%s\n", err, out)
		os.RemoveAll(dir)
		os.Exit(1)
	}

	// The pretool tests assert the verdicts of real when-checks. A check cut off by
	// its live 2s limit fails open, which reads as a wrong verdict (#3487), so the
	// limits here only stop a hang. pretool's own tests cover the limits.
	pretool.WhenTimeout, pretool.WhenBudget = time.Minute, time.Minute

	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}

// mockGateway creates a test server that mimics the foci HTTP gateway.
// It echoes the agent field back in responses so tests can verify it.
func mockGateway() *httptest.Server {
	mux := http.NewServeMux()

	mux.HandleFunc("/send", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Agent      string `json:"agent"`
			Session    string `json:"session"`
			Text       string `json:"text"`
			IfActive   string `json:"if_active"`
			IfInactive string `json:"if_inactive"`
			Async      bool   `json:"async"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Agent == "nonexistent" {
			http.Error(w, "unknown agent: \"nonexistent\"", http.StatusBadRequest)
			return
		}
		if req.Async {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{"status": "queued"})
			return
		}
		resp := "echo: " + req.Text
		if req.Agent != "" {
			resp = "[" + req.Agent + "] " + resp
		}
		if req.Session != "" {
			resp = "(session:" + req.Session + ") " + resp
		}
		if req.IfActive != "" {
			resp = "(if_active:" + req.IfActive + ") " + resp
		}
		if req.IfInactive != "" {
			resp = "(if_inactive:" + req.IfInactive + ") " + resp
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"response": resp})
	})

	mux.HandleFunc("/branch", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Agent      string `json:"agent"`
			Text       string `json:"text"`
			NoCompact  bool   `json:"no_compact"`
			IfActive   string `json:"if_active"`
			IfInactive string `json:"if_inactive"`
			WaitCold   string `json:"wait_cold"`
			Async      bool   `json:"async"`
			Silent     bool   `json:"silent"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		if req.Agent == "nonexistent" {
			http.Error(w, "unknown agent: \"nonexistent\"", http.StatusBadRequest)
			return
		}
		if req.Async {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusAccepted)
			json.NewEncoder(w).Encode(map[string]string{"status": "queued"})
			return
		}
		resp := "wake ok"
		if req.NoCompact {
			resp = "wake ok (no_compact)"
		}
		if req.Agent != "" {
			resp = "[" + req.Agent + "] " + resp
		}
		if req.IfActive != "" {
			resp = "(if_active:" + req.IfActive + ") " + resp
		}
		if req.IfInactive != "" {
			resp = "(if_inactive:" + req.IfInactive + ") " + resp
		}
		if req.WaitCold != "" {
			resp = "(wait_cold:" + req.WaitCold + ") " + resp
		}
		if req.Silent {
			resp = resp + " (silent)"
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"response": resp})
	})

	mux.HandleFunc("/status", func(w http.ResponseWriter, r *http.Request) {
		agent := r.URL.Query().Get("agent")
		resp := "status: idle"
		if agent != "" {
			resp = "[" + agent + "] " + resp
		}
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]string{"response": resp})
	})

	mux.HandleFunc("/command", func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Agent    string `json:"agent"`
			Command  string `json:"command"`
			WaitCold string `json:"wait_cold"`
		}
		json.NewDecoder(r.Body).Decode(&req)
		// Only /ping is known: any other command string 404s, which also
		// proves a wait flag never leaks into the command string.
		if req.Command == "/ping" {
			resp := "pong"
			if req.Agent != "" {
				resp = "[" + req.Agent + "] " + resp
			}
			if req.WaitCold != "" {
				resp = "(wait_cold:" + req.WaitCold + ") " + resp
			}
			w.Header().Set("Content-Type", "application/json")
			json.NewEncoder(w).Encode(map[string]string{"response": resp})
			return
		}
		http.Error(w, "unknown command", http.StatusNotFound)
	})

	return httptest.NewServer(mux)
}

// TestCLIEnvVars verifies that FOCI_* environment variables are correctly
// honoured, including overrides from explicit flags. The test execs the built
// foci binary as a subprocess and asserts on stdout/exit codes — it cannot
// reference package symbols directly.
//
// disconnected-test-ok: black-box CLI integration test; execs compiled binary
func TestCLIEnvVars(t *testing.T) {
	server := mockGateway()
	defer server.Close()
	addr := strings.TrimPrefix(server.URL, "http://")

	// Create temp file for -mf tests
	msgFile := t.TempDir() + "/msg.md"
	os.WriteFile(msgFile, []byte("env file msg"), 0644)

	tests := []struct {
		name    string
		args    []string
		env     []string // extra env vars beyond FOCI_ADDR
		want    string
		wantErr bool
	}{
		{
			name: "FOCI_AGENT env var",
			args: []string{"send", "--sync", "hello"},
			env:  []string{"FOCI_AGENT=research"},
			want: "[research] echo: hello",
		},
		{
			name: "flag overrides FOCI_AGENT",
			args: []string{"send", "--sync", "-a", "main", "hello"},
			env:  []string{"FOCI_AGENT=research"},
			want: "[main] echo: hello",
		},
		{
			name: "FOCI_SESSION env var",
			args: []string{"send", "--sync", "hello"},
			env:  []string{"FOCI_SESSION=research"},
			want: "(session:research) echo: hello",
		},
		{
			name: "FOCI_IF_ACTIVE env var for send",
			args: []string{"send", "--sync", "hello"},
			env:  []string{"FOCI_IF_ACTIVE=8h"},
			want: "(if_active:8h) echo: hello",
		},
		{
			name: "FOCI_MESSAGE_TEXT env var",
			args: []string{"send", "--sync"},
			env:  []string{"FOCI_MESSAGE_TEXT=from env"},
			want: "echo: from env",
		},
		{
			name: "FOCI_MESSAGE_FILE env var",
			args: []string{"send", "--sync"},
			env:  []string{"FOCI_MESSAGE_FILE=" + msgFile},
			want: "echo: env file msg",
		},
		{
			name: "FOCI_NO_COMPACT env var",
			args: []string{"branch", "--sync"},
			env:  []string{"FOCI_NO_COMPACT=1"},
			want: "wake ok (no_compact)",
		},
		{
			name: "FOCI_ONESHOT env var",
			args: []string{"branch", "--sync"},
			env:  []string{"FOCI_ONESHOT=1"},
			want: "wake ok (no_compact)",
		},
		{
			name: "FOCI_IF_ACTIVE env var for branch",
			args: []string{"branch", "--sync"},
			env:  []string{"FOCI_IF_ACTIVE=12h"},
			want: "(if_active:12h) wake ok",
		},
		{
			name: "FOCI_IF_INACTIVE env var for send",
			args: []string{"send", "--sync", "hello"},
			env:  []string{"FOCI_IF_INACTIVE=30m"},
			want: "(if_inactive:30m) echo: hello",
		},
		{
			name: "FOCI_IF_INACTIVE env var for branch",
			args: []string{"branch", "--sync"},
			env:  []string{"FOCI_IF_INACTIVE=45m"},
			want: "(if_inactive:45m) wake ok",
		},
		{
			name: "FOCI_WAIT_COLD env var for branch",
			args: []string{"branch", "--sync", "check"},
			env:  []string{"FOCI_WAIT_COLD=55m"},
			want: "(wait_cold:55m) wake ok",
		},
		{
			name: "FOCI_WAIT_COLD env var for command",
			args: []string{"command", "/ping"},
			env:  []string{"FOCI_WAIT_COLD=55m"},
			want: "(wait_cold:55m) pong",
		},
		{
			name: "--addr flag",
			args: []string{"--addr", addr, "send", "--sync", "hello"},
			env:  nil, // no FOCI_ADDR
			want: "echo: hello",
		},
		{
			name: "--addr=value flag",
			args: []string{"--addr=" + addr, "send", "--sync", "hello"},
			env:  nil,
			want: "echo: hello",
		},
		{
			name: "FOCI_AGENT env var for branch",
			args: []string{"branch", "--sync", "do work"},
			env:  []string{"FOCI_AGENT=research"},
			want: "[research] wake ok",
		},
		{
			name: "FOCI_SYNC env var for send",
			args: []string{"send", "hello"},
			env:  []string{"FOCI_SYNC=1"},
			want: "echo: hello",
		},
		{
			name: "FOCI_SYNC env var for branch",
			args: []string{"branch"},
			env:  []string{"FOCI_SYNC=1"},
			want: "wake ok",
		},
		{
			name: "FOCI_ASYNC env var for send",
			args: []string{"send", "hello"},
			env:  []string{"FOCI_ASYNC=1"},
			want: "queued",
		},
		{
			name: "FOCI_ASYNC env var for branch",
			args: []string{"branch"},
			env:  []string{"FOCI_ASYNC=1"},
			want: "queued",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cmd := exec.Command(testBinary, tt.args...)
			// Start with minimal env to avoid inheriting FOCI_ vars.
			// FOCI_GW_SOCK=/nonexistent prevents resolveGWSocket from finding
			// $HOME/data/foci-gw.sock and bypassing the mock FOCI_ADDR.
			env := []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME"), "FOCI_GW_SOCK=/nonexistent"}
			if tt.env != nil {
				env = append(env, tt.env...)
			}
			// Add FOCI_ADDR unless --addr is being tested
			hasAddr := false
			for _, e := range tt.env {
				if strings.HasPrefix(e, "FOCI_ADDR=") {
					hasAddr = true
				}
			}
			for _, a := range tt.args {
				if a == "--addr" || strings.HasPrefix(a, "--addr=") {
					hasAddr = true
				}
			}
			if !hasAddr {
				env = append(env, "FOCI_ADDR="+addr)
			}
			cmd.Env = env

			out, err := cmd.CombinedOutput()
			output := strings.TrimSpace(string(out))

			if tt.wantErr && err == nil {
				t.Errorf("expected error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected error: %v\noutput: %s", err, output)
			}
			if !strings.Contains(output, tt.want) {
				t.Errorf("output %q does not contain %q", output, tt.want)
			}
		})
	}
}

func TestSubcommandHelp(t *testing.T) {
	// Each subcommand should return nil (no error) when given -h or --help,
	// without making any HTTP requests.
	base := "http://127.0.0.1:0" // unreachable — proves no HTTP call is made

	cmds := []struct {
		name string
		fn   func(string, []string) error
	}{
		{"send", cmdSend},
		{"branch", cmdBranch},
		{"status", cmdStatus},
		{"eval", cmdEval},
		{"command", cmdCommand},
		{"todo", cmdTodo},
	}

	for _, cmd := range cmds {
		for _, flag := range []string{"-h", "--help"} {
			t.Run(cmd.name+"/"+flag, func(t *testing.T) {
				err := cmd.fn(base, []string{flag})
				if err != nil {
					t.Errorf("%s %s returned error: %v", cmd.name, flag, err)
				}
			})
		}
	}

	// Test wantsHelp directly for ping (handled in main switch)
	for _, flag := range []string{"-h", "--help"} {
		t.Run("ping/"+flag, func(t *testing.T) {
			if !wantsHelp([]string{flag}) {
				t.Errorf("wantsHelp(%q) = false, want true", flag)
			}
		})
	}

	// Standalone commands (no base URL needed)
	standaloneHelp := []struct {
		name string
		fn   func([]string) error
	}{
		{"auth", cmdAuth},
		{"first-run", cmdSetup},
		{"secrets", cmdSecrets},
	}

	for _, cmd := range standaloneHelp {
		for _, flag := range []string{"-h", "--help"} {
			t.Run(cmd.name+"/"+flag, func(t *testing.T) {
				err := cmd.fn([]string{flag})
				if err != nil {
					t.Errorf("%s %s returned error: %v", cmd.name, flag, err)
				}
			})
		}
	}

	// Secrets subcommands
	for _, sub := range []string{"list", "get", "set", "delete"} {
		for _, flag := range []string{"-h", "--help"} {
			t.Run("secrets_"+sub+"/"+flag, func(t *testing.T) {
				err := cmdSecrets([]string{sub, flag})
				if err != nil {
					t.Errorf("secrets %s %s returned error: %v", sub, flag, err)
				}
			})
		}
	}
}

// TestVersionCommand verifies that version, --version, and -v all print a
// line starting with "foci " and exit zero. Execs the compiled binary as a
// subprocess — cannot reference package symbols directly.
//
// disconnected-test-ok: black-box CLI integration test; execs compiled binary
func TestVersionCommand(t *testing.T) {
	for _, arg := range []string{"version", "--version", "-v"} {
		t.Run(arg, func(t *testing.T) {
			cmd := exec.Command(testBinary, arg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", arg, err, out)
			}
			output := string(out)
			if !strings.HasPrefix(output, "foci ") {
				t.Errorf("output %q does not start with 'foci '", output)
			}
		})
	}
}

// TestHelpCommand verifies that help, --help, and -h all print usage output
// and exit zero. Execs the compiled binary as a subprocess — cannot reference
// package symbols directly.
//
// disconnected-test-ok: black-box CLI integration test; execs compiled binary
func TestHelpCommand(t *testing.T) {
	for _, arg := range []string{"help", "--help", "-h"} {
		t.Run(arg, func(t *testing.T) {
			cmd := exec.Command(testBinary, arg)
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("%s failed: %v\n%s", arg, err, out)
			}
			output := string(out)
			if !strings.Contains(output, "Usage:") {
				t.Errorf("output %q does not contain 'Usage:'", output)
			}
		})
	}
}

func TestWantsHelp(t *testing.T) {
	tests := []struct {
		args []string
		want bool
	}{
		{[]string{"-h"}, true},
		{[]string{"--help"}, true},
		{[]string{"-a", "clutch", "-h"}, true},
		{[]string{"--help", "extra"}, true},
		{[]string{"hello"}, false},
		{[]string{"-a", "clutch"}, false},
		{nil, false},
	}
	for _, tt := range tests {
		got := wantsHelp(tt.args)
		if got != tt.want {
			t.Errorf("wantsHelp(%v) = %v, want %v", tt.args, got, tt.want)
		}
	}
}

type failRoundTripper struct{}

func (failRoundTripper) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("dial unix: connect: connection refused")
}

func TestPostJSON_RetriesThenGivesUpLoudly(t *testing.T) {
	// #998: an unreachable daemon (dial refused) is retried on a bounded clock,
	// then postJSON returns a loud 'unreachable' error (→ CLI exit 1) instead of
	// failing on the first dial.
	origClient, origGiveUp, origSleep, origNow := client, postSendGiveUpAfter, postSendSleep, postSendNow
	defer func() {
		client, postSendGiveUpAfter, postSendSleep, postSendNow = origClient, origGiveUp, origSleep, origNow
	}()

	client = &http.Client{Transport: failRoundTripper{}}
	// Fake clock: each sleep advances virtual time so the loop terminates fast.
	var virtual time.Duration
	sleeps := 0
	postSendSleep = func(d time.Duration) { sleeps++; virtual += d }
	base := time.Unix(0, 0)
	postSendNow = func() time.Time { return base.Add(virtual) }
	postSendGiveUpAfter = 12 * time.Second // with 5s retryEvery → ~3 retries then give up

	err := postJSON("http://unix/send", map[string]string{"text": "hi"})
	if err == nil {
		t.Fatal("expected an error when the daemon is unreachable")
	}
	if !strings.Contains(err.Error(), "unreachable") {
		t.Errorf("error = %q, want it to mention 'unreachable'", err.Error())
	}
	if sleeps == 0 {
		t.Error("expected at least one retry sleep, got 0 — did not retry")
	}
}
