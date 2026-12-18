package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"foci/internal/delegator/hookbin"
	"foci/internal/delegator/pretool"
	"foci/internal/delegator/sessionenv"
	"foci/internal/procx"
)

// ---------------------------------------------------------------------------
// Codex PreToolUse hook — pretool rules and per-thread exec-bridge env routing
//
// PRETOOL RULES (#3491). The agent's pretool rule set (the same one its Claude
// Code sessions get: defaults, [cc_backend], per-agent backend_config) rides
// on the app-server's environment in rulesEnv, which codex passes to the hook.
// The hook denies a matching call with the rule's reason; codex returns it to
// the model as the tool's error. The matcher widens from Bash to every ruled
// tool (hookMatcher). ruleScope says which rules can apply on codex at all.
// Gaps (live, 0.169.0): write_stdin into a running interactive shell is
// never hooked, so a command typed there is unchecked; the code-mode exec
// cell is unhooked (it can reach the system only through hooked nested tools).
//
// An app-server process has ONE environment. Where foci runs one app-server
// per session that environment is right by construction; where it shares one
// across an agent's sessions (session facades) the
// FOCI_SOCK / FOCI_SESSION_KEY / BASH_ENV baked in at spawn belong to whoever
// started the process, and every other thread's bash calls quietly route to
// that thread's exec bridge — wrong chat, no error. Codex offers no per-thread
// env lever, so foci installs a PreToolUse hook that rewrites the command to
// carry the right environment (see cmd/foci-codex-hook and
// internal/delegator/sessionenv).
//
// WHERE THE CONFIG GOES. Everything below is passed as `-c` session flags on
// the app-server's own argv — the hook entry AND its trust state. Nothing is
// written to ~/.codex/config.toml. That is the whole point: the codex config
// is the USER's, shared with their own codex CLI and with every other codex
// agent on the host, and foci already learned once (#1327) that writing its
// own settings there leaks between them and races concurrent writers. Session
// flags are per-process, need no locking, and disappear with the process.
//
// TRUST — the operational trap. An untrusted hook on `codex app-server` is
// SILENTLY SKIPPED: no error, no warning, no log line, and the misrouting the
// hook exists to prevent simply continues. `--dangerously-bypass-hook-trust`
// does not exist on app-server (it is a codex exec / TUI flag). Trust is keyed
// by a hash codex computes over the hook's config ENTRY, which foci cannot
// compute itself and which changes whenever the entry changes (verified: it
// varies with the command string and with the timeout). So foci asks codex:
// a short-lived probe app-server started with the same hook flags answers
// `hooks/list` with the key and currentHash, and the real launch passes them
// back as `hooks.state`. The answer is memoised per hook-config for the life
// of the process, so this costs one extra codex spawn per foci-gw, not one per
// session. The hash covers the config entry and not the script body, so foci
// can ship a new foci-codex-hook binary without re-probing.
// ---------------------------------------------------------------------------

// hookCommandName is the helper binary foci installs as the PreToolUse hook.
const hookCommandName = "foci-codex-hook"

// envDirFlag must match cmd/foci-codex-hook/main.go's envDirFlag. Held as a
// constant in both places so a rename surfaces as a build failure.
const envDirFlag = "--env-dir"

// bashTool is the name codex's hook gives its shell tool (exec_command and
// the classic shell tool alike). The env rewrite needs every Bash call, so the
// matcher always includes it.
const bashTool = "Bash"

// rulesEnv names the app-server environment variable carrying the encoded
// pretool rules. Must match cmd/foci-codex-hook/main.go rulesEnv.
const rulesEnv = "FOCI_CODEX_PRETOOL_RULES"

// hookMatcher is the PreToolUse matcher: Bash plus every tool a pretool rule
// names, or every tool when a rule matches any tool. Codex compiles the
// matcher as a regex against the tool name, so the list is anchored: a tool
// no rule names should not pay for a hook process. pretool.ValidateLayer holds
// rule tool names to [A-Za-z0-9_], so the names need no escaping.
func hookMatcher(rules []pretool.Rule) string {
	if pretool.HasAnyTool(rules) {
		return ".*"
	}
	names := []string{bashTool}
	for _, t := range pretool.ToolNames(rules) {
		if t != bashTool {
			names = append(names, t)
		}
	}
	return "^(?:" + strings.Join(names, "|") + ")$"
}

// codexHookFields lists, for each tool codex's PreToolUse hook is known to
// send, the tool_input fields it carries (seen live, codex-cli 0.169.0,
// #3491). Bash covers exec_command; apply_patch carries the patch text in
// command. Calls the hook never sees, whatever the rules say: the code-mode
// exec cell itself, write_stdin (text typed into a running interactive
// shell), wait and request_user_input.
var codexHookFields = map[string][]string{
	bashTool:      {"command"},
	"apply_patch": {"command"},
}

// ruleScope sorts rules into those that can deny a codex call and those that
// cannot, with the reason, so foci can say which Claude Code rules do not
// carry over (#3491, requirement 4). A rule that cannot apply stays on the
// wire: it is inert (no codex call matches it), and a tool name this table
// does not know (an MCP tool, say) may still be one codex sends.
func ruleScope(rules []pretool.Rule) (applies, cannot []string) {
	for _, r := range rules {
		if r.Tool == pretool.AnyTool {
			applies = append(applies, r.Name)
			continue
		}
		fields, known := codexHookFields[r.Tool]
		if !known {
			cannot = append(cannot, fmt.Sprintf("%s (tool %s: codex's hook has not been seen to send it)", r.Name, r.Tool))
			continue
		}
		var missing []string
		for f := range r.Input {
			if !slices.Contains(fields, f) {
				missing = append(missing, f)
			}
		}
		if len(missing) > 0 {
			sort.Strings(missing)
			cannot = append(cannot, fmt.Sprintf("%s (input %s: codex's %s call has only %s)",
				r.Name, strings.Join(missing, ", "), r.Tool, strings.Join(fields, ", ")))
			continue
		}
		applies = append(applies, r.Name)
	}
	return applies, cannot
}

// rulesEnvValue encodes rules for rulesEnv, dropping any that would push the
// value past pretool.MaxEnvBytes. "" for no rules.
func rulesEnvValue(rules []pretool.Rule) (value string, kept []pretool.Rule, dropped []string, err error) {
	kept, dropped, err = pretool.Fit(rules, pretool.MaxEnvBytes, func(r pretool.Rule) string { return r.Name })
	if err != nil || len(kept) == 0 {
		return "", kept, dropped, err
	}
	value, err = pretool.Encode(kept)
	return value, kept, dropped, err
}

// hookTimeoutSeconds bounds one hook invocation. The helper does a JSON decode
// and one small file read — milliseconds — but it sits in front of every bash
// call, so the timeout is a hang guard, not a budget.
const hookTimeoutSeconds = 10

// hookProbeTimeout bounds the trust probe end to end. Failure is non-fatal
// (the launch proceeds with an untrusted, therefore inert, hook) so this only
// needs to be long enough for a cold `codex app-server` start.
const hookProbeTimeout = 30 * time.Second

// hookTrust is codex's identity for one configured hook entry.
type hookTrust struct {
	Key  string
	Hash string
}

var (
	hookTrustMu   sync.Mutex
	hookTrustMemo = map[string]hookTrust{}
)

// hookConfigArgs renders the `-c` flags that install the PreToolUse hook with
// the given matcher (hookMatcher). Returns nil when the helper binary can't be
// found, in which case the caller launches without the hook.
func hookConfigArgs(hookCmd, matcher string) []string {
	if hookCmd == "" {
		return nil
	}
	value := fmt.Sprintf(
		"hooks.PreToolUse=[{matcher=%s,hooks=[{type=\"command\",command=%s,timeout=%d}]}]",
		tomlBasicString(matcher), tomlBasicString(hookCmd), hookTimeoutSeconds)
	return []string{"-c", value}
}

// hookTrustArgs renders the `-c` flag that marks the hook trusted. Without it
// codex loads the hook and never runs it.
func hookTrustArgs(t hookTrust) []string {
	if t.Key == "" || t.Hash == "" {
		return nil
	}
	value := fmt.Sprintf("hooks.state={%s={enabled=true,trusted_hash=%s}}",
		tomlBasicString(t.Key), tomlBasicString(t.Hash))
	return []string{"-c", value}
}

// buildHookCommand composes the command string codex executes. The binary path
// is shell-quoted so a path containing spaces survives codex's `SHELL -lc`
// invocation of it.
func buildHookCommand(hookPath, envDir string) string {
	return sessionenv.ShellQuote(hookPath) + " " + envDirFlag + " " + sessionenv.ShellQuote(envDir)
}

// prepareHookArgs returns the full set of `-c` flags installing the hook in a
// trusted state, matching Bash plus every tool a rule names, or nil to launch
// without it. Every failure is a logged warning rather than an error: a codex
// session without the hook is the pre-existing behaviour (correct for the
// process's own session, misrouted for the rest, no pretool rules), and that
// is strictly better than refusing to start.
func (b *Backend) prepareHookArgs(ctx context.Context, rules []pretool.Rule) []string {
	unenforced := ""
	if len(rules) > 0 {
		unenforced = fmt.Sprintf("; the %d pretool rule(s) are NOT enforced", len(rules))
	}
	hookPath, err := hookbin.Resolve(hookCommandName)
	if err != nil {
		b.lg.Warnf("codex PreToolUse hook skipped: %v (bash tool calls will use the app-server's own bridge env%s)", err, unenforced)
		return nil
	}
	cfg := hookConfigArgs(buildHookCommand(hookPath, sessionenv.Dir()), hookMatcher(rules))
	if cfg == nil {
		return nil
	}
	trust, err := b.resolveHookTrust(ctx, cfg)
	if err != nil {
		b.lg.Warnf("codex PreToolUse hook skipped: trust probe failed: %v%s", err, unenforced)
		return nil
	}
	b.lg.Infof("codex PreToolUse hook installed (key=%s, matcher=%s)", trust.Key, hookMatcher(rules))
	return append(cfg, hookTrustArgs(trust)...)
}

// launchPreTool resolves the agent's pretool rules for an app-server launch:
// the rules, the encoded value for rulesEnv ("" for none), and a log of which
// rules can deny a codex call and which cannot. Rules are agent-level and the
// app-server is shared by the agent's sessions, so they are read once per
// launch; a later edit restarts the idle app-server (rulesChanged, recycle.go).
func (b *Backend) launchPreTool() ([]pretool.Rule, string) {
	if b.preToolRules == nil {
		return nil, ""
	}
	value, kept, dropped, err := rulesEnvValue(b.preToolRules())
	if err != nil {
		b.lg.Errorf("pretool rules not installed: %v", err)
		return nil, ""
	}
	if len(dropped) > 0 {
		b.lg.Errorf("pretool rules over the %d byte environment limit were dropped: %s", pretool.MaxEnvBytes, strings.Join(dropped, ", "))
	}
	applies, cannot := ruleScope(kept)
	b.lg.Infof("pretool rules on codex: %d apply [%s]", len(applies), strings.Join(applies, ", "))
	if len(cannot) > 0 {
		b.lg.Infof("pretool rules that cannot deny a codex call: %s", strings.Join(cannot, "; "))
	}
	return kept, value
}

// currentRulesEnv is the rulesEnv value the agent's rules encode to now, for
// the staleness check. ok=false when it cannot be computed.
func (b *Backend) currentRulesEnv() (string, bool) {
	if b.preToolRules == nil {
		return "", true
	}
	value, _, _, err := rulesEnvValue(b.preToolRules())
	return value, err == nil
}

// resolveHookTrust returns the key and hash codex assigns to our hook entry,
// asking a throwaway app-server the first time it sees a given config.
func (b *Backend) resolveHookTrust(ctx context.Context, cfgArgs []string) (hookTrust, error) {
	memoKey := strings.Join(cfgArgs, "\x00")
	hookTrustMu.Lock()
	if t, ok := hookTrustMemo[memoKey]; ok {
		hookTrustMu.Unlock()
		return t, nil
	}
	hookTrustMu.Unlock()

	t, err := probeHookTrust(ctx, b.codexBinary(), cfgArgs, b.workDir)
	if err != nil {
		return hookTrust{}, err
	}
	hookTrustMu.Lock()
	hookTrustMemo[memoKey] = t
	hookTrustMu.Unlock()
	return t, nil
}

// hooksListResponse is the `hooks/list` result. Only the fields identifying a
// hook entry are modelled.
type hooksListResponse struct {
	Data []struct {
		Hooks []struct {
			Key         string `json:"key"`
			EventName   string `json:"eventName"`
			Command     string `json:"command"`
			CurrentHash string `json:"currentHash"`
			TrustStatus string `json:"trustStatus"`
		} `json:"hooks"`
	} `json:"data"`
}

// probeHookTrust starts a disposable app-server with the same hook flags the
// real launch will use, asks it to enumerate the hooks it loaded, and returns
// the identity of ours. The probe never starts a thread and never touches the
// model, so it needs no credentials and costs one process start.
func probeHookTrust(ctx context.Context, bin string, cfgArgs []string, workDir string) (hookTrust, error) {
	ctx, cancel := context.WithTimeout(ctx, hookProbeTimeout)
	defer cancel()

	args := append(appServerArgs("", "", "", ""), cfgArgs...)
	// Operator: a disposable codex app-server — same binary as the real launch.
	cmd := procx.Spawn(ctx, procx.Operator, bin, args...)
	cmd.Dir = workDir
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return hookTrust{}, fmt.Errorf("stdin pipe: %w", err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return hookTrust{}, fmt.Errorf("stdout pipe: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return hookTrust{}, fmt.Errorf("start: %w", err)
	}
	defer func() {
		cancel()
		_ = cmd.Wait()
	}()

	w := NewWriter(stdin)
	if err := w.sendRequest("initialize", initializeParams{
		ClientInfo: clientInfo{Name: "foci", Title: "Foci", Version: "hook-probe"},
	}, 1); err != nil {
		return hookTrust{}, fmt.Errorf("initialize: %w", err)
	}
	if err := w.sendNotification("initialized", struct{}{}); err != nil {
		return hookTrust{}, fmt.Errorf("initialized: %w", err)
	}
	if err := w.sendRequest("hooks/list", map[string]any{"cwds": []string{workDir}}, 2); err != nil {
		return hookTrust{}, fmt.Errorf("hooks/list: %w", err)
	}

	raw, err := readRPCResult(ctx, stdout, 2)
	if err != nil {
		return hookTrust{}, err
	}
	var resp hooksListResponse
	if err := json.Unmarshal(raw, &resp); err != nil {
		return hookTrust{}, fmt.Errorf("parse hooks/list: %w", err)
	}
	for _, entry := range resp.Data {
		for _, h := range entry.Hooks {
			if h.EventName == "preToolUse" && strings.Contains(h.Command, hookCommandName) {
				if h.CurrentHash == "" {
					return hookTrust{}, errors.New("hooks/list reported our hook without a hash")
				}
				return hookTrust{Key: h.Key, Hash: h.CurrentHash}, nil
			}
		}
	}
	return hookTrust{}, errors.New("hooks/list did not report the foci hook (config rejected?)")
}

// readRPCResult scans JSON-RPC lines until the reply to wantID arrives.
// Notifications and other traffic on the way are discarded — the probe has no
// session and cares about nothing else.
func readRPCResult(ctx context.Context, r interface{ Read([]byte) (int, error) }, wantID int64) (json.RawMessage, error) {
	type reply struct {
		ID     *int64          `json:"id"`
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	type outcome struct {
		raw json.RawMessage
		err error
	}
	done := make(chan outcome, 1)
	go func() {
		sc := bufio.NewScanner(r)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			var m reply
			if err := json.Unmarshal(sc.Bytes(), &m); err != nil || m.ID == nil || *m.ID != wantID {
				continue
			}
			if m.Error != nil {
				done <- outcome{err: fmt.Errorf("rpc error: %s", m.Error.Message)}
				return
			}
			done <- outcome{raw: m.Result}
			return
		}
		err := sc.Err()
		if err == nil {
			err = errors.New("app-server closed before replying")
		}
		done <- outcome{err: err}
	}()
	select {
	case o := <-done:
		return o.raw, o.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// ---------------------------------------------------------------------------
// Per-thread binding
// ---------------------------------------------------------------------------

// bindThreadEnv publishes this session's exec-bridge environment under the
// codex thread id, which is what the hook sees as session_id. Call it from
// registerThread and nowhere else: that IS the point at which a thread becomes
// bound to a foci session, and hand-placing this next to some of
// registerThread's call sites is exactly how batch and notification-discovered
// threads ended up with no env of their own.
func (b *Backend) bindThreadEnv(threadID string) {
	if err := sessionenv.Write(threadID, b.startOpts.Env); err != nil {
		b.lg.Warnf("session-env: %v", err)
		return
	}
	b.lg.Debugf("session-env: bound thread %s to session %s", threadID, b.startOpts.SessionKey)
}

// unbindThreadEnv drops the mapping when the thread goes away. Best-effort:
// a leftover file is harmless (tempdir is wiped at gateway startup) and its
// thread id is never reused.
func (b *Backend) unbindThreadEnv(threadID string) {
	// Exactly the condition bindThreadEnv writes under (sessionenv.Write
	// returns early on a zero entry, before it resolves the temp root). Without
	// this, a session with no exec-bridge env still resolves the session-env
	// directory on every thread teardown just to unlink a file it never wrote.
	if threadID == "" || sessionenv.EntryFrom(b.startOpts.Env).IsZero() {
		return
	}
	if err := sessionenv.Remove(threadID); err != nil {
		b.lg.Debugf("session-env: %v", err)
	}
}

// hookCompletedParams is the part of codex's hook/completed notification foci
// reads (shape seen live, codex-cli 0.169.0, #3491).
type hookCompletedParams struct {
	ThreadID string `json:"threadId"`
	Run      struct {
		EventName string `json:"eventName"`
		Status    string `json:"status"`
		Entries   []struct {
			Kind string `json:"kind"`
			Text string `json:"text"`
		} `json:"entries"`
	} `json:"run"`
}

// onHookCompleted logs what foci's PreToolUse hook did to a call, where the
// hook's own stdout cannot reach foci (codex keeps it). "blocked" is a pretool
// rule's deny: its feedback entry is the reason the model was given. "failed"
// means codex ran the call anyway: it fails open on a hook that exits
// non-zero, times out or prints malformed JSON (verified live, 0.169.0), so a
// rule may have gone unenforced. "completed" is the ordinary case.
func (b *Backend) onHookCompleted(params json.RawMessage) {
	var p hookCompletedParams
	if err := json.Unmarshal(params, &p); err != nil || p.Run.EventName != "preToolUse" {
		return
	}
	texts := make([]string, 0, len(p.Run.Entries))
	for _, e := range p.Run.Entries {
		texts = append(texts, e.Text)
	}
	detail := strings.Join(texts, "; ")
	switch p.Run.Status {
	case "blocked":
		b.logInfof("pretool rule denied a tool call on thread %s: %s", p.ThreadID, detail)
	case "failed":
		b.logWarnf("PreToolUse hook failed on thread %s, so codex ran the call unchecked: %s", p.ThreadID, detail)
	}
}
