package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"foci/internal/agent"
	"foci/internal/config"
	"foci/internal/delegator"
	"foci/internal/fap"
	flog "foci/internal/log"
	"foci/internal/platform"
	"foci/internal/session"
	"foci/internal/tools"
)

const runTestAgent = "runner"

// fakePhone stands in for the app connection of one agent: no test here can
// reach a real device.
type fakePhone struct {
	stubConn
	mu    sync.Mutex
	calls []string
}

func (p *fakePhone) record(s string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, s)
}

func (p *fakePhone) seen() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]string(nil), p.calls...)
}

func (p *fakePhone) InvokeTool(_ context.Context, tool, action string, args json.RawMessage) (fap.ToolResult, error) {
	p.record(tool + " " + action + " " + string(args))
	if action == "contact_lookup" {
		return fap.ToolResult{Status: fap.ToolStatusError, Error: "contact_lookup is switched off in the app"}, nil
	}
	return fap.ToolResult{Status: fap.ToolStatusCompleted, Output: json.RawMessage(`{"action":"` + action + `","ok":true}`)}, nil
}

func (p *fakePhone) SendKlwpImage(_ context.Context, variable string, image io.Reader, mimeType string) (fap.ToolResult, error) {
	data, err := io.ReadAll(image)
	if err != nil {
		return fap.ToolResult{}, err
	}
	p.record(fmt.Sprintf("klwp %s %s %d", variable, mimeType, len(data)))
	return fap.ToolResult{Status: fap.ToolStatusCompleted, Output: json.RawMessage(`{"variable":"` + variable + `","fetched":true}`)}, nil
}

// phoneConnMgr gives runTestAgent, and no other agent, the fake phone.
type phoneConnMgr struct {
	stubConnMgr
	phone *fakePhone
}

func (m phoneConnMgr) AllForAgent(agentID string) []platform.Connection {
	if agentID != runTestAgent {
		return nil
	}
	return []platform.Connection{m.phone}
}

// runFixture is a throwaway gateway: the real mux on a real Unix socket, an
// agent whose tools the production wiring built, and the real foci and
// foci-call binaries.
type runFixture struct {
	deps      httpHandlerDeps
	model     *mockClient
	mux       *http.ServeMux
	phone     *fakePhone
	registry  *tools.Registry
	workspace string
	home      string
	binDir    string
	path      string // PATH with no foci-call on it
}

func newRunFixture(t *testing.T) *runFixture {
	t.Helper()
	for _, name := range []string{"bash", "jq"} {
		if _, err := exec.LookPath(name); err != nil {
			t.Skipf("%s not available", name)
		}
	}
	// A foci-call this machine has installed must not stand in for the one
	// built here.
	var dirs []string
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if _, err := os.Stat(filepath.Join(dir, "foci-call")); err != nil {
			dirs = append(dirs, dir)
		}
	}
	f := &runFixture{path: strings.Join(dirs, ":"), phone: &fakePhone{}, workspace: t.TempDir(), home: t.TempDir(), binDir: t.TempDir()}
	statSources(t, "foci/cmd/foci", "foci/cmd/foci-call")
	for _, name := range []string{"foci", "foci-call"} {
		if out, err := exec.Command("go", "build", "-buildvcs=false", "-o", filepath.Join(f.binDir, name), "foci/cmd/"+name).CombinedOutput(); err != nil {
			t.Fatalf("build %s: %v\n%s", name, err, out)
		}
	}

	f.deps, f.model = httpTestSetup(t, httpTestOpts{})
	p := minimalSetupParams(t, runTestAgent)
	p.acfg.Workspace = f.workspace
	p.cfg = &config.Config{Platforms: []config.PlatformConfig{{ID: "app"}}}
	p.connMgr = phoneConnMgr{phone: f.phone}
	f.registry = buildExecRegistry(p, stubWakeFn, nil, nil, nil)
	inst := &agentInstance{id: runTestAgent, ag: &agent.Agent{
		DelegatedManager: &agent.DelegatedManager{StartOpts: delegator.StartOptions{ExecRegistry: f.registry}},
	}}
	if err := f.deps.agents.commit(inst); err != nil {
		t.Fatal(err)
	}
	f.mux = newTestMux(f.deps)

	if err := os.MkdirAll(filepath.Join(f.home, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(f.home, "data", "foci-gw.sock")
	srv, err := startUnixSocket(sockPath, f.mux)
	if err != nil {
		t.Fatalf("startUnixSocket: %v", err)
	}
	t.Cleanup(func() { cleanupSocket(srv, sockPath) })
	return f
}

// statSources makes go test's result cache depend on programs a test builds and
// runs: it keys a result on the files the test stat'ed, by relative path.
func statSources(t *testing.T, pkgs ...string) {
	t.Helper()
	out, err := exec.Command("go", append([]string{"list", "-deps", "-f",
		`{{if and .Module .Module.Main}}{{$d := .Dir}}{{range .GoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{end}}`}, pkgs...)...).Output()
	if err != nil {
		t.Fatalf("go list: %v", err)
	}
	cwd, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	files := strings.Fields(string(out))
	if len(files) == 0 {
		t.Fatal("go list named no source file")
	}
	for _, file := range files {
		rel, err := filepath.Rel(cwd, file)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(rel); err != nil {
			t.Fatal(err)
		}
	}
}

// cli builds a foci command with a timer's environment: HOME and PATH only.
// foci-call is not on that PATH; it lies beside the foci binary.
func (f *runFixture) cli(args ...string) *exec.Cmd {
	cmd := exec.Command(filepath.Join(f.binDir, "foci"), args...)
	cmd.Env = []string{"HOME=" + f.home, "PATH=" + f.path}
	cmd.Dir = f.workspace
	return cmd
}

type cmdResult struct {
	stdout, stderr string
	code           int
}

func runCmd(t *testing.T, cmd *exec.Cmd) cmdResult {
	t.Helper()
	var out, errb bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &errb
	err := cmd.Run()
	var exit *exec.ExitError
	if err != nil && !errors.As(err, &exit) {
		t.Fatalf("run %v: %v", cmd.Args, err)
	}
	return cmdResult{out.String(), errb.String(), cmd.ProcessState.ExitCode()}
}

func (f *runFixture) script(t *testing.T, name, body string) string {
	t.Helper()
	path := filepath.Join(f.workspace, name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env bash\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

// TestRun_SameAsTheAgentsShell is the #3558 contract: a script outside any
// session gets from foci_client what the agent's own shell gets, for results,
// --json, refusals, the phone's switches and the file scope, and no session or
// model call results from it.
func TestRun_SameAsTheAgentsShell(t *testing.T) {
	f := newRunFixture(t)
	png := append([]byte("\x89PNG\r\n\x1a\n"), make([]byte, 32)...)
	if err := os.WriteFile(filepath.Join(f.workspace, "day.png"), png, 0o644); err != nil {
		t.Fatal(err)
	}

	bridge, err := tools.NewSessionExecBridge(f.registry, tools.WithSessionKey(context.Background(), runTestAgent+"/c1"), runTestAgent+"/c1")
	if err != nil {
		t.Fatal(err)
	}
	defer bridge.Close()

	sessionsBefore := f.sessionKeys(t)
	for _, tc := range []struct {
		command string
		code    int
		phone   string // what the fake phone receives; "" = nothing
	}{
		{"foci_client location", 0, "client location {}"},
		{"foci_client location --json", 0, "client location {}"},
		{"foci_client health steps --from 2026-12-01 --json", 0, `client health {"from":"2026-12-01","limit":100,"type":"steps"}`},
		{"foci_client klwp_image daypage --file day.png --json", 0, "klwp daypage image/png 40"},
		{"foci_client klwp_image daypage --file /etc/hosts", 1, ""},
		{"foci_client contact_lookup Ann", 1, `client contact_lookup {"name":"Ann"}`},
		{"foci_client set_alarm 24:10", 1, ""},
		{"foci_client", 1, ""},
		{"foci_client --help", 0, ""},
	} {
		t.Run(tc.command, func(t *testing.T) {
			shell := exec.Command("bash", "-c", tc.command)
			shell.Env = []string{"HOME=" + f.home, "PATH=" + f.binDir + ":" + f.path,
				"FOCI_SOCK=" + bridge.SockPath(), "BASH_ENV=" + bridge.FuncsPath()}
			shell.Dir = f.workspace
			want := runCmd(t, shell)
			before := len(f.phone.seen())
			got := runCmd(t, f.cli("run", "-a", runTestAgent, "--", f.script(t, "s.sh", tc.command)))
			if got != want {
				t.Errorf("foci run gives %+v\nthe agent's shell %+v", got, want)
			}
			if got.code != tc.code {
				t.Errorf("exit = %d, want %d (%+v)", got.code, tc.code, got)
			}
			if sent := strings.Join(f.phone.seen()[before:], "\n"); sent != tc.phone {
				t.Errorf("phone received %q, want %q", sent, tc.phone)
			}
		})
	}

	if after := f.sessionKeys(t); after != sessionsBefore {
		t.Errorf("sessions changed: %s -> %s", sessionsBefore, after)
	}
	f.model.mu.Lock()
	defer f.model.mu.Unlock()
	if len(f.model.calls) != 0 {
		t.Errorf("model calls: %+v", f.model.calls)
	}
}

func (f *runFixture) sessionKeys(t *testing.T) string {
	t.Helper()
	entries, err := f.deps.sessionIndex.Query(session.QueryOptions{})
	if err != nil {
		t.Fatal(err)
	}
	var keys []string
	for _, e := range entries {
		keys = append(keys, e.SessionKey)
	}
	return strings.Join(keys, ",")
}

// TestRun_Script covers the script's side: its arguments, streams, exit
// status, signals, and the forms the command word may take.
func TestRun_Script(t *testing.T) {
	f := newRunFixture(t)
	run := func(args ...string) cmdResult {
		return runCmd(t, f.cli(append([]string{"run", "-a", runTestAgent}, args...)...))
	}

	args := f.script(t, "args.sh", `printf '<%s>' "$@"; cat; exit 7`)
	cmd := f.cli("run", "-a", runTestAgent, args, "--addr", "h:p", "-a", "x y", "--", "-h")
	cmd.Stdin = strings.NewReader("stdin")
	if got := runCmd(t, cmd); got != (cmdResult{"<--addr><h:p><-a><x y><--><-h>stdin", "", 7}) {
		t.Errorf("arguments, stdin and exit status: %+v", got)
	}
	if got := run("--", "foci_client", "location"); got.code != 0 || !strings.Contains(got.stdout, `"ok":true`) {
		t.Errorf("a function as the command: %+v", got)
	}
	if got := run("--", "sh", "-c", `bash -c "foci_client location"`); got.code != 0 || !strings.Contains(got.stdout, `"ok":true`) {
		t.Errorf("a bash under another program: %+v", got)
	}
	if got := run("--", "./no-such-script"); got.code != 127 || !strings.Contains(got.stderr, "no-such-script") {
		t.Errorf("missing script: %+v", got)
	}
	if got := run("--", f.script(t, "kill.sh", `kill -KILL $$`)); got.code != 128+9 {
		t.Errorf("script ended by a signal: %+v", got)
	}

	// Tools off the list: no function, and the bridge refuses a direct call.
	if got := run("--", f.script(t, "todo.sh", `foci_whoami`)); got.code != 127 {
		t.Errorf("foci_whoami in a script: %+v", got)
	}
	if got := run("--", f.script(t, "call.sh", `foci-call '{"tool":"whoami","params":{}}'`)); got.code != 1 || !strings.Contains(got.stderr, "unknown tool: whoami") {
		t.Errorf("a direct call of a tool off the list: %+v", got)
	}

	// TERM reaches the script itself.
	started := filepath.Join(f.workspace, "started")
	term := f.cli("run", "-a", runTestAgent, "--",
		f.script(t, "term.sh", `trap 'echo got-term; exit 5' TERM; touch "$1"; for ((i=0; i<600; i++)); do sleep 0.05; done; exit 9`), started)
	var out bytes.Buffer
	term.Stdout = &out
	if err := term.Start(); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the script to start", func() bool { _, err := os.Stat(started); return err == nil })
	_ = term.Process.Signal(syscall.SIGTERM)
	_ = term.Wait()
	if code := term.ProcessState.ExitCode(); code != 5 || out.String() != "got-term\n" {
		t.Errorf("after TERM: exit %d, stdout %q; want 5 and the trap's output", code, out.String())
	}
}

func waitUntil(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
	}
}

// TestRun_Refusals: a refused request starts nothing and exits 1.
func TestRun_Refusals(t *testing.T) {
	f := newRunFixture(t)
	marker := filepath.Join(f.workspace, "ran")
	script := f.script(t, "mark.sh", `touch "`+marker+`"`)
	bare := t.TempDir()
	for _, tc := range []struct {
		name string
		cmd  *exec.Cmd
		want string
	}{
		{"unknown agent", f.cli("run", "-a", "nobody", "--", script), `unknown agent: "nobody"`},
		{"no agent", f.cli("run", "--", script), "-a <agent> is required"},
		{"no script", f.cli("run", "-a", runTestAgent, "--"), "a script is required"},
		{"agent with no phone tool", f.cli("run", "-a", testAgentID, "--", script), "has no tool a script may call"},
		{"no gateway", func() *exec.Cmd {
			c := f.cli("--addr", "127.0.0.1:1", "run", "-a", runTestAgent, "--", script)
			c.Env[0] = "HOME=" + bare
			return c
		}(), "gateway unreachable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := runCmd(t, tc.cmd)
			if got.code != 1 || got.stdout != "" || !strings.Contains(got.stderr, tc.want) {
				t.Errorf("got %+v, want exit 1 and stderr with %q", got, tc.want)
			}
			if _, err := os.Stat(marker); err == nil {
				t.Error("the script ran")
			}
		})
	}

	// The server names a missing agent itself, never the first one.
	resp, err := unixClient(f.home).Post("http://foci-gw/run", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("no agent: status %d, want 400", resp.StatusCode)
	}

	// TCP, even with the API key.
	tcp := httptest.NewServer(newTCPGatewayHandler("k", f.mux))
	defer tcp.Close()
	req, _ := http.NewRequest(http.MethodPost, tcp.URL+"/run", strings.NewReader(`{"agent":"`+runTestAgent+`"}`))
	req.Header.Set("Authorization", "Bearer k")
	tresp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tresp.Body.Close() }()
	if tresp.StatusCode != http.StatusForbidden {
		t.Errorf("over TCP: status %d, want 403", tresp.StatusCode)
	}
}

func unixClient(home string) *http.Client {
	return &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		return net.Dial("unix", filepath.Join(home, "data", "foci-gw.sock"))
	}}}
}

// TestRun_BridgeEndsWithTheScript: the socket and the functions file go when
// the script ends, and when the CLI is killed under it.
func TestRun_BridgeEndsWithTheScript(t *testing.T) {
	f := newRunFixture(t)
	gone := func(paths string) func() bool {
		return func() bool {
			for _, p := range strings.Fields(paths) {
				if _, err := os.Stat(p); err == nil {
					return false
				}
			}
			return true
		}
	}

	got := runCmd(t, f.cli("run", "-a", runTestAgent, "--", f.script(t, "paths.sh", `ls "$FOCI_SOCK" "$BASH_ENV"`)))
	if got.code != 0 || len(strings.Fields(got.stdout)) != 2 {
		t.Fatalf("paths script: %+v", got)
	}
	waitUntil(t, "the bridge to close after the script", gone(got.stdout))

	// A caller other than the CLI, whose body has no length: the handler must
	// still see it leave.
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, "http://foci-gw/run",
		io.MultiReader(strings.NewReader(`{"agent":"`+runTestAgent+`"}`)))
	resp, err := unixClient(f.home).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var lease runLease
	if err := json.NewDecoder(resp.Body).Decode(&lease); err != nil {
		t.Fatal(err)
	}
	if gone(lease.Sock + " " + lease.BashEnv)() {
		t.Fatal("no bridge while the request is open")
	}
	cancel()
	waitUntil(t, "the bridge to close after the caller left", gone(lease.Sock+" "+lease.BashEnv))

	note := filepath.Join(f.workspace, "note")
	cmd := f.cli("run", "-a", runTestAgent, "--", f.script(t, "hang.sh",
		`echo "$FOCI_SOCK $BASH_ENV $$" > "$1.tmp"; mv "$1.tmp" "$1"; exec sleep 60`), note)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	var data []byte
	waitUntil(t, "the script to start", func() bool { data, _ = os.ReadFile(note); return len(data) > 0 })
	fields := strings.Fields(string(data))
	paths := strings.Join(fields[:2], " ")
	if gone(paths)() {
		t.Fatal("no bridge while the script runs")
	}
	_ = cmd.Process.Kill()
	_ = cmd.Wait()
	waitUntil(t, "the bridge to close after the CLI was killed", gone(paths))
	var pid int
	if _, err := fmt.Sscan(fields[2], &pid); err == nil && pid > 1 {
		_ = syscall.Kill(pid, syscall.SIGKILL) // the sleep this test started
	}
}

// TestRun_OutlivesTheServerTimeouts: the gateway's per-request read and write
// limits do not end the connection under a longer script.
func TestRun_OutlivesTheServerTimeouts(t *testing.T) {
	f := newRunFixture(t)
	sock := filepath.Join(t.TempDir(), "gw.sock")
	ln, err := net.Listen("unix", sock)
	if err != nil {
		t.Fatal(err)
	}
	const limit = 500 * time.Millisecond
	srv := &http.Server{Handler: peerCredMiddleware(f.mux), ReadTimeout: limit, WriteTimeout: limit, ConnContext: injectPeerUID}
	go func() { _ = srv.Serve(ln) }()
	defer func() { _ = srv.Close() }()

	got := runCmd(t, f.cli("--socket", sock, "run", "-a", runTestAgent, "--",
		f.script(t, "long.sh", `sleep 2; foci_client location`)))
	if got.code != 0 || got.stderr != "" || !strings.Contains(got.stdout, `"ok":true`) {
		t.Errorf("a call after the limits: %+v", got)
	}
}

// TestRun_LogsActionsNotData: each call is logged with its agent and action,
// and no argument, result or error text at any level.
func TestRun_LogsActionsNotData(t *testing.T) {
	f := newRunFixture(t)
	logs := captureLog(t, flog.DEBUG)
	got := runCmd(t, f.cli("run", "-a", runTestAgent, "--", f.script(t, "log.sh",
		`foci_client contact_lookup SECRETNAME; foci_client set_alarm 99:SECRETTIME; foci_client SECRETACTION; foci_client location`)))
	if got.code != 0 {
		t.Fatalf("script: %+v", got)
	}
	for _, want := range []string{
		"foci run: agent=runner tool=client action=contact_lookup failed",
		"foci run: agent=runner tool=client action=set_alarm failed",
		"foci run: agent=runner tool=client action=(unknown) failed",
		"foci run: agent=runner tool=client action=location",
	} {
		if len(logs.Lines(want)) == 0 {
			t.Errorf("no log line %q in:\n%s", want, logs)
		}
	}
	if lines := logs.Lines("SECRET"); len(lines) != 0 {
		t.Errorf("data in the log: %q", lines)
	}
}
