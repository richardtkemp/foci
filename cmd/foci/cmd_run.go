package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"
)

const runUsageLine = "foci run -a <agent> [--] <script> [args...]"

// runLeaseTimeout bounds the wait for the gateway's answer. The request then
// stays open, with no limit, for as long as the script runs.
const runLeaseTimeout = 30 * time.Second

func runUsage() {
	fmt.Fprintf(os.Stderr, `Usage: %s

Run a script outside any agent session (a systemd timer, cron) with the
named agent's foci_* shell functions. No session is made and no model runs.

Functions a script gets: foci_client (actions on the user's phone). Its
options, --json output, errors and exit codes are those of the agent's own
foci_client. The app's Phone actions switches apply, and a file argument must
be one that agent's file tools may read.

The functions exist in bash only: start the script with #!/bin/bash (sh and
dash do not see them). Another language can run: bash -c 'foci_client ...'.
<script> is found as in a shell: a path, or a command on PATH. It can also be
one of the functions. The script keeps this command's working directory,
environment, stdin, stdout and stderr. The functions stop working when the
script ends.

-a/--agent (or FOCI_AGENT) is required and goes before the script. Every word
after the script belongs to it. The global flags go before "run". The gateway
must be on this host, reached over its Unix socket as the gateway's own user.

Exit status: the script's own; 128+N if signal N ended it; 127 if it was not
found, 126 if it cannot be run. If the gateway refuses or does not answer
(one try, no retry), nothing is started and the status is 1.

Examples:
  foci run -a polaris -- /home/foci/polaris/scripts/refresh-daypage.sh
  foci run -a polaris -- foci_client location --json
`, runUsageLine)
}

var runLead = leadSpec{word: "run command", landmark: "script", dashDash: true}

// runShell starts the script from a bash that has the functions. An executable
// replaces that bash, so signals reach the script itself; anything else (a
// function, or a word that is not found) runs in it.
const runShell = `if [ "$(type -t -- "$1")" = file ]; then exec "$@"; fi; "$@"`

// runLease mirrors the gateway's answer to POST /run.
type runLease struct {
	Sock    string `json:"foci_sock"`
	BashEnv string `json:"bash_env"`
}

// cmdRun runs a script with an agent's foci_* functions (#3558).
func cmdRun(base string, args []string) error {
	lead, err := scanCommandLine(args, noOwnFlags{}, runLead, true)
	if err != nil {
		return err
	}
	if lead.help {
		runUsage()
		return nil
	}
	if len(lead.rest) == 0 {
		return fmt.Errorf("a script is required (usage: %s)", runUsageLine)
	}
	if lead.agent == "" {
		return fmt.Errorf("-a <agent> is required (usage: %s)", runUsageLine)
	}
	// Not procx here or below: its populations are the daemon's. The script is
	// the caller's own, with the caller's PATH, groups and process group.
	bash, err := exec.LookPath("bash") //nolint:forbidigo // the caller's PATH
	if err != nil {
		return fmt.Errorf("foci run needs bash: %w", err)
	}

	lease, conn, err := openRunLease(base, lead.agent)
	if err != nil {
		return fmt.Errorf("foci run for agent %q: %w; the script was not started", lead.agent, err)
	}
	defer conn.close()

	cmd := exec.Command(bash, append([]string{"-c", runShell, "foci run"}, lead.rest...)...) //nolint:forbidigo,gosec // running the caller's script, as the caller, is the command's purpose
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "FOCI_SOCK="+lease.Sock, "BASH_ENV="+lease.BashEnv)
	if path := pathWithFociCall(); path != "" {
		cmd.Env = append(cmd.Env, "PATH="+path)
	}
	return runForwardingSignals(cmd, conn.lost)
}

// runConn is the open request that keeps the functions alive.
type runConn struct {
	cancel context.CancelFunc
	body   io.Closer
	lost   <-chan struct{} // closed when the gateway ends the connection
}

func (c *runConn) close() {
	c.cancel()
	_ = c.body.Close()
}

// openRunLease asks the gateway for the agent's functions. They work until the
// returned connection is closed.
func openRunLease(base, agent string) (runLease, *runConn, error) {
	var lease runLease
	body, err := json.Marshal(map[string]string{"agent": agent})
	if err != nil {
		return lease, nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	timeout := time.AfterFunc(runLeaseTimeout, cancel)
	fail := func(err error) (runLease, *runConn, error) {
		if !timeout.Stop() {
			err = fmt.Errorf("no answer within %s", runLeaseTimeout)
		}
		cancel()
		return runLease{}, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/run", bytes.NewReader(body))
	if err != nil {
		return fail(err)
	}
	req.Header.Set("Content-Type", "application/json")
	// Not the shared client: its overall timeout would end the connection
	// under a script that runs longer.
	resp, err := (&http.Client{Transport: client.Transport}).Do(req)
	if err != nil {
		return fail(fmt.Errorf("gateway unreachable: %w", err))
	}
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 64*1024))
		_ = resp.Body.Close()
		return fail(fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(msg))))
	}
	br := bufio.NewReader(resp.Body)
	line, err := br.ReadBytes('\n')
	if err == nil {
		err = json.Unmarshal(line, &lease)
	}
	if err == nil && (lease.Sock == "" || lease.BashEnv == "") {
		err = errors.New("no socket named")
	}
	if err != nil {
		_ = resp.Body.Close()
		return fail(fmt.Errorf("read the gateway's answer: %w", err))
	}
	if !timeout.Stop() {
		_ = resp.Body.Close()
		return fail(nil)
	}
	lost := make(chan struct{})
	go func() {
		defer close(lost)
		_, _ = io.Copy(io.Discard, br)
	}()
	return lease, &runConn{cancel: cancel, body: resp.Body, lost: lost}, nil
}

// pathWithFociCall returns PATH with this binary's directory added at the end
// when foci-call, which the functions call by name, lies there; "" otherwise.
// A timer's PATH can miss the install's bin directory (macOS: ~/foci/bin).
func pathWithFociCall() string {
	exe, err := executablePath()
	if err != nil {
		return ""
	}
	if real, err := filepath.EvalSymlinks(exe); err == nil {
		exe = real
	}
	dir := filepath.Dir(exe)
	if _, err := os.Stat(filepath.Join(dir, "foci-call")); err != nil {
		return ""
	}
	if cur := os.Getenv("PATH"); cur != "" { // an empty entry would mean the working directory
		return cur + string(os.PathListSeparator) + dir
	}
	return dir
}

// runForwardingSignals runs cmd and returns its exit status as an
// exitCodeError. TERM and HUP are passed on. INT and QUIT are only caught: a
// terminal sends them to the script as well.
func runForwardingSignals(cmd *exec.Cmd, lost <-chan struct{}) error {
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT)
	defer signal.Stop(sigs)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start the script: %w", err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	for {
		select {
		case s := <-sigs:
			if s == syscall.SIGTERM || s == syscall.SIGHUP {
				_ = cmd.Process.Signal(s)
			}
		case <-lost:
			lost = nil
			logStderr("foci run: the gateway closed the connection; the script goes on, but its foci_* calls now fail")
		case err := <-done:
			var exit *exec.ExitError
			switch {
			case err == nil:
				return nil
			case !errors.As(err, &exit):
				return fmt.Errorf("run the script: %w", err)
			}
			if ws, ok := exit.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				return exitCodeError{128 + int(ws.Signal())}
			}
			return exitCodeError{exit.ExitCode()}
		}
	}
}
