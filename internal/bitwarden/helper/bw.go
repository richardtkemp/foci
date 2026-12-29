// Package helper is the process that holds the user's Bitwarden vault (#3570,
// cmd/foci-bitwarden). It runs as its own system user, keeps the account in
// its private state directory, and alone runs the `bw` tool. See
// internal/bitwarden for the protocol and the reason for the split.
package helper

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"foci/internal/bitwarden"
	"foci/internal/procx"
)

// runTimeout bounds one bw run. A run takes 1-2 s with a server that answers.
const runTimeout = 45 * time.Second

// argvEnv carries bw's arguments, and argvPreload appends them to process.argv
// before bw starts. A process's command line is readable by every user of the
// host (ps), its environment only by its own user and root, and
// `bw login` takes the email address and the 2FA code as arguments only. So no
// argument of any run goes on the command line. bw must be the Node.js script
// that npm installs; a standalone bw binary ignores NODE_OPTIONS, gets no
// arguments and fails without having shown anything.
const (
	argvEnv     = "FOCI_BW_ARGV"
	argvPreload = "--import=data:text/javascript,process.argv.push(...JSON.parse(process.env." + argvEnv + "))"
	// passwordEnv names the variable that `--passwordenv` reads.
	passwordEnv = "FOCI_BW_PASSWORD"
)

// runner runs bw against one data directory.
type runner struct {
	path string // the bw executable
}

// call is one bw run.
type call struct {
	dataDir  string
	args     []string
	stdin    string
	session  string // the vault key, for a command that needs an open vault
	password string // for a command with --passwordenv
}

// reply is bw's own JSON answer (BW_RESPONSE=true).
type reply struct {
	Success bool            `json:"success"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

// run runs bw and returns its data, or a *bitwarden.Error.
func (r runner) run(ctx context.Context, c call) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, runTimeout)
	defer cancel()
	argv, err := json.Marshal(c.args)
	if err != nil {
		return nil, err
	}
	env := []string{
		"PATH=" + os.Getenv("PATH"), // from systemd or launchd: where bw finds node
		"HOME=" + c.dataDir,
		"BITWARDENCLI_APPDATA_DIR=" + c.dataDir,
		"BW_NOINTERACTION=true",
		"BW_RESPONSE=true",
		"NODE_OPTIONS=" + argvPreload,
		argvEnv + "=" + string(argv),
	}
	if c.session != "" {
		env = append(env, "BW_SESSION="+c.session)
	}
	if c.password != "" {
		env = append(env, passwordEnv+"="+c.password)
	}
	// A server with a private certificate authority: set on the unit.
	if ca := os.Getenv("NODE_EXTRA_CA_CERTS"); ca != "" {
		env = append(env, "NODE_EXTRA_CA_CERTS="+ca)
	}
	var stdout, stderr bytes.Buffer
	runErr := procx.RunWithETXTBSYRetry(ctx, func() *exec.Cmd {
		stdout.Reset()
		stderr.Reset()
		cmd := procx.Spawn(ctx, procx.Trusted, r.path)
		cmd.Env = env
		cmd.Dir = c.dataDir
		cmd.Stdin = strings.NewReader(c.stdin)
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		cmd.WaitDelay = time.Second // bw's own children must not hold the pipes
		return cmd
	})
	if ctx.Err() != nil {
		return nil, &bitwarden.Error{Kind: bitwarden.KindServer, Message: "the Bitwarden server did not answer in time"}
	}
	rep, ok := lastReply(stdout.Bytes())
	if !ok {
		return nil, &bitwarden.Error{Kind: bitwarden.KindFailed, Message: c.clean(fmt.Sprintf("the bw tool (%s) gave no usable answer: %v: %s", r.path, runErr, lastLine(stderr.String())))}
	}
	if !rep.Success {
		msg := c.clean(strings.TrimSpace(rep.Message))
		return nil, &bitwarden.Error{Kind: classify(msg), Message: msg}
	}
	return rep.Data, nil
}

// lastReply reads bw's answer: the last line of its output that is one.
func lastReply(out []byte) (reply, bool) {
	lines := bytes.Split(bytes.TrimSpace(out), []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		var probe struct {
			Success *bool `json:"success"`
		}
		var r reply
		if json.Unmarshal(lines[i], &probe) == nil && probe.Success != nil && json.Unmarshal(lines[i], &r) == nil {
			return r, true
		}
	}
	return reply{}, false
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	return s[strings.LastIndexByte(s, '\n')+1:]
}

// clean removes this run's own secrets, whole or in the encoded form bw got
// them, from a message, and bounds its length: messages are logged and shown.
func (c call) clean(msg string) string {
	secrets := []string{c.password, c.session, c.stdin}
	if len(c.args) > 0 && c.args[0] == "login" {
		secrets = append(secrets, c.args[1]) // the email address
		if n := len(c.args); c.args[n-2] == "--code" {
			secrets = append(secrets, c.args[n-1])
		}
	}
	for _, s := range secrets {
		if s != "" {
			msg = strings.ReplaceAll(msg, s, "…")
		}
	}
	if r := []rune(msg); len(r) > 300 {
		msg = string(r[:300]) + "…"
	}
	return msg
}

// classify maps bw's message to a Kind. The texts are bw 2026.11.2's, seen
// live against Vaultwarden 1.38.0, except where noted.
func classify(msg string) bitwarden.Kind {
	has := func(parts ...string) bool {
		for _, p := range parts {
			if strings.Contains(msg, p) {
				return true
			}
		}
		return false
	}
	switch {
	case msg == "Not found.":
		return bitwarden.KindNotFound
	case has("You are not logged in", "invalid_grant", "session has expired"):
		return bitwarden.KindLoginLost
	case has("Vault is locked", "decryption operation failed", "Invalid master password"):
		return bitwarden.KindUnlock
	// "FetchError: request to … failed", "error sending request" (the two
	// network layers in bw), "Syncing failed: …".
	case has("FetchError", "error sending request", "Syncing failed"):
		return bitwarden.KindServer
	}
	return bitwarden.KindFailed
}
