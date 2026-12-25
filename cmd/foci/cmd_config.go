package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"

	"foci/internal/config"
	"foci/internal/configapprove"
)

// cmd_config.go implements `foci config` (#479), the agent's config tool.
// foci.toml is read-only to agents (root:foci-secrets 0664), so a change is a
// REQUEST: the gateway shows the user an Approve/Deny prompt with the path,
// the old value and the new one, and the command waits for the answer.
//
//	foci config show                     the running config, secrets redacted (= /config toml)
//	foci config get <path>               the value at <path> in the config FILE, or that it is unset
//	foci config set <path> <value>       ask the user to approve setting <path>
//	foci config unset <path>             ask the user to approve removing <path>
//	foci config add <path> <value>       ask the user to approve appending one element to the array at <path>
//	foci config wait <id>                follow a request made earlier (e.g. by /config set or /agents new over HTTP)
//	foci config cancel <id>              withdraw a still-pending request this agent made (#3479)
//
// A path may end in an element selector (rules[name], rules[3],
// rules[field=value], #2938): set replaces that one element, unset removes
// it, and the prompt shows only that element. A dotted key after the
// selector (tts[groq-playai].fallback, #2991) names a key inside that
// element: get, set and unset then act on that key alone.
//
// set, unset, add and wait print exactly one outcome — applied, denied, timed out,
// withdrawn or failed (with a reason) — and exit 0 only for applied. cancel
// exits 0 only when it withdrew the request; one that had already ended is
// reported with how it ended. Stopping a waiting command withdraws nothing.

// Poll pacing, swappable in tests.
var (
	configPollSleep = time.Sleep
	configPollNow   = time.Now
)

// configRetryEvery is the pause between attempts while the gateway cannot
// be reached (it may be restarting).
const configRetryEvery = 2 * time.Second

// configWaitGrace is how much longer than the request's own timeout the CLI
// keeps polling before it gives up on a gateway that never answers.
const configWaitGrace = 30 * time.Second

// configCancelFollow is how long a cancel that came too late follows an
// approved change still being applied, to report how it ended.
const configCancelFollow = 2 * time.Minute

// cmdConfig runs `foci config` and returns the exit code.
func cmdConfig(base string, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || isHelpWord(args[0]) || wantsHelp(args[1:]) {
		configUsage(stderr)
		if len(args) == 0 {
			return 2
		}
		return 0
	}
	sub, rest := args[0], args[1:]
	switch sub {
	case "show":
		if err := cmdCommand(base, []string{"/config", "toml"}); err != nil {
			_, _ = fmt.Fprintf(stderr, "config show: %v\n", err)
			return 1
		}
		return 0
	case "get":
		return configGetCmd(rest, stdout, stderr)
	case "set", "unset", "add", "wait":
		return configRequestCmd(base, sub, rest, stdout, stderr)
	case "cancel":
		return configCancelCmd(base, rest, stdout, stderr)
	default:
		_, _ = fmt.Fprintf(stderr, "config: unknown subcommand %q\n", sub)
		configUsage(stderr)
		return 2
	}
}

// configGetCmd prints the value at a path in the config file.
func configGetCmd(args []string, stdout, stderr io.Writer) int {
	configPath, args := parseFlagValue(args, "config")
	if msg := strayFlag(args, "--config"); msg != "" {
		_, _ = fmt.Fprintf(stderr, "config get: %s\n", msg)
		return 2
	}
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: foci config get <path> [--config <file>]")
		return 2
	}
	p, err := config.ParseKeyPath(args[0])
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "config get: %v\n", err)
		return 2
	}
	if configPath == "" {
		if configPath, err = config.DefaultConfigPath(); err != nil {
			_, _ = fmt.Fprintf(stderr, "config get: %v\n", err)
			return 1
		}
	}
	data, err := os.ReadFile(configPath)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "config get: %v\n", err)
		return 1
	}
	v, ok, err := config.LookupPath(string(data), p)
	if err != nil {
		_, _ = fmt.Fprintf(stderr, "config get: %v\n", err)
		return 1
	}
	if !ok {
		_, _ = fmt.Fprintf(stdout, "%s is unset in %s (the default applies)\n", p, configPath)
		return 0
	}
	_, _ = fmt.Fprintf(stdout, "%s = %s\n", p, config.RenderTOMLValue(v))
	return 0
}

// configRequestCmd submits a set/unset request, or follows one (wait), and
// prints its outcome.
func configRequestCmd(base, sub string, args []string, stdout, stderr io.Writer) int {
	waitFlag, args := parseFlagValue(args, "wait")
	session, args := parseFlagValue(args, "session")
	if msg := strayFlag(args, "--wait", "--session"); msg != "" {
		_, _ = fmt.Fprintf(stderr, "config %s: %s\n", sub, msg)
		return 2
	}
	timeout := configapprove.DefaultTimeout
	if waitFlag != "" {
		d, err := time.ParseDuration(waitFlag)
		if err != nil || d <= 0 {
			_, _ = fmt.Fprintf(stderr, "config %s: --wait wants a duration such as 5m (got %q)\n", sub, waitFlag)
			return 2
		}
		timeout = configapprove.ClampTimeout(d)
	}

	var st configapprove.Status
	switch sub {
	case "wait":
		if len(args) != 1 {
			_, _ = fmt.Fprintln(stderr, "usage: foci config wait <request-id> [--wait <duration>]")
			return 2
		}
		st = configapprove.Status{ID: args[0], Outcome: configapprove.Pending}
	default:
		want := 2
		if sub == "unset" {
			want = 1
		}
		if len(args) != want {
			_, _ = fmt.Fprintf(stderr, "usage: foci config %s\n", map[string]string{"set": "set <path> <value> [--wait <duration>] [--session <key>]", "add": "add <path> <value> [--wait <duration>] [--session <key>]", "unset": "unset <path> [--wait <duration>] [--session <key>]"}[sub])
			return 2
		}
		if session = configSession(sub, session, stderr); session == "" {
			return 2
		}
		body := map[string]any{"session": session, "op": sub, "path": args[0], "timeout_secs": int(timeout / time.Second)}
		if sub != "unset" {
			body["value"] = args[1]
		}
		var err error
		st, err = postConfigRequest(base, body)
		if err != nil {
			return printConfigOutcome(stdout, configapprove.Status{Outcome: configapprove.Failed, Reason: err.Error()})
		}
		if st.Warning != "" {
			_, _ = fmt.Fprintln(stderr, "warning: "+st.Warning)
		}
		if st.Outcome == configapprove.Pending {
			_, _ = fmt.Fprintf(stderr, "waiting for the user to approve %s (request %s, up to %s)...\n", st.Path, st.ID, timeout)
			_, _ = fmt.Fprintf(stderr, "stopping this command does not withdraw the request; to withdraw it: foci config cancel %s\n", st.ID)
		}
	}
	if st.Outcome == configapprove.Pending {
		st = pollConfigRequest(base, st, timeout+configWaitGrace)
	}
	return printConfigOutcome(stdout, st)
}

// configSession is the session a request is made for: the --session value,
// else $FOCI_SESSION_KEY. With neither it says so on stderr and returns "".
func configSession(sub, flag string, stderr io.Writer) string {
	if flag != "" {
		return flag
	}
	session := os.Getenv("FOCI_SESSION_KEY")
	if session == "" {
		_, _ = fmt.Fprintf(stderr, "config %s: no session: run it from an agent session (FOCI_SESSION_KEY) or pass --session <key>\n", sub)
	}
	return session
}

// configCancelCmd withdraws a pending request (#3479) and prints what became
// of it. It exits 0 only when this call withdrew the request.
func configCancelCmd(base string, args []string, stdout, stderr io.Writer) int {
	session, args := parseFlagValue(args, "session")
	if msg := strayFlag(args, "--session"); msg != "" {
		_, _ = fmt.Fprintf(stderr, "config cancel: %s\n", msg)
		return 2
	}
	if len(args) != 1 {
		_, _ = fmt.Fprintln(stderr, "usage: foci config cancel <request-id> [--session <key>]")
		return 2
	}
	if session = configSession("cancel", session, stderr); session == "" {
		return 2
	}
	query := url.Values{"id": {args[0]}, "session": {session}}
	st, err := sendConfigRequest(http.MethodDelete, base+"/config/request?"+query.Encode(), nil)
	if err != nil {
		st = configapprove.Status{Outcome: configapprove.Failed, Reason: err.Error()}
	}
	if st.TooLate {
		if st.Outcome == configapprove.Pending { // approved, and still being applied
			st = pollConfigRequest(base, st, configCancelFollow)
		}
		_, _ = fmt.Fprintln(stdout, "not cancelled, the request had already been answered or ended: "+configOutcomeText(st))
		return 1
	}
	_, _ = fmt.Fprintln(stdout, configOutcomeText(st))
	if st.Outcome == configapprove.Withdrawn {
		return 0
	}
	return 1
}

// strayFlag names the first flag-shaped word left in args once the
// subcommand's own flags (known) and main's global flags are taken out
// (#3199): a known flag left there had no value, anything else is unknown.
// "" when there is none. Only a "--" word counts, so a value such as -5 or
// -inf stays a value. The name is cut at "=" (flagName) so a value never
// reaches the error line.
func strayFlag(args []string, known ...string) string {
	for _, a := range args {
		if !strings.HasPrefix(a, "--") {
			continue
		}
		name := flagName(a)
		for _, k := range known {
			if name == k {
				return fmt.Sprintf("flag %s needs a value", name)
			}
		}
		if _, ok := matchGlobalFlag(a); ok {
			return fmt.Sprintf("flag %s needs a value", name)
		}
		return fmt.Sprintf("unknown flag %s (config flags: %s; global flags: --socket, --addr, --api-key)", name, strings.Join(known, ", "))
	}
	return ""
}

// postConfigRequest submits a request.
func postConfigRequest(base string, body map[string]any) (configapprove.Status, error) {
	data, err := json.Marshal(body)
	if err != nil {
		return configapprove.Status{}, err
	}
	return sendConfigRequest(http.MethodPost, base+"/config/request", data)
}

// sendConfigRequest makes one /config/request call with an optional JSON
// body. A gateway that cannot be reached is retried briefly (it may be
// restarting); a served error is final.
func sendConfigRequest(method, target string, body []byte) (configapprove.Status, error) {
	deadline := configPollNow().Add(postSendGiveUpAfter)
	for {
		req, err := http.NewRequest(method, target, bytes.NewReader(body))
		if err != nil {
			return configapprove.Status{}, err
		}
		if len(body) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := client.Do(req)
		if err != nil {
			if configPollNow().After(deadline) {
				return configapprove.Status{}, fmt.Errorf("the gateway is unreachable: %w", err)
			}
			configPollSleep(configRetryEvery)
			continue
		}
		return decodeConfigStatus(resp)
	}
}

// decodeConfigStatus reads a /config/request response.
func decodeConfigStatus(resp *http.Response) (configapprove.Status, error) {
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		return configapprove.Status{}, fmt.Errorf("read response: %w", err)
	}
	var st configapprove.Status
	if jerr := json.Unmarshal(raw, &st); jerr != nil || st.Outcome == "" {
		return configapprove.Status{}, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(raw)))
	}
	return st, nil
}

// errUnknownRequest is a 404 from the poll: the gateway no longer knows the
// request, which means it restarted.
var errUnknownRequest = errors.New("unknown request")

// pollConfigRequest long-polls until the request is no longer pending, the
// gateway forgets it (restart), or giveUp passes.
func pollConfigRequest(base string, st configapprove.Status, giveUp time.Duration) configapprove.Status {
	deadline := configPollNow().Add(giveUp)
	for configPollNow().Before(deadline) {
		resp, err := client.Get(base + "/config/request?id=" + url.QueryEscape(st.ID) + "&wait=20")
		if err != nil {
			configPollSleep(configRetryEvery) // gateway restarting: the next answer is a 404
			continue
		}
		got, derr := decodeConfigStatus(resp)
		switch {
		case resp.StatusCode == http.StatusNotFound:
			return configapprove.Status{ID: st.ID, Path: st.Path, Outcome: configapprove.Failed,
				Reason: "the gateway restarted and forgot the request (" + errUnknownRequest.Error() + "); nothing was changed — ask again"}
		case derr != nil:
			return configapprove.Status{ID: st.ID, Path: st.Path, Outcome: configapprove.Failed, Reason: derr.Error()}
		case got.Outcome != configapprove.Pending:
			return got
		}
		st = got
	}
	return configapprove.Status{ID: st.ID, Path: st.Path, Outcome: configapprove.Failed,
		Reason: "no outcome from the gateway in time; it may still be waiting for the user — follow it with: foci config wait " + st.ID + ", or withdraw it with: foci config cancel " + st.ID}
}

// printConfigOutcome prints one outcome and returns the exit code.
func printConfigOutcome(w io.Writer, st configapprove.Status) int {
	_, _ = fmt.Fprintln(w, configOutcomeText(st))
	if st.Outcome == configapprove.Applied {
		return 0
	}
	return 1
}

// configOutcomeText words an ended request's outcome.
func configOutcomeText(st configapprove.Status) string {
	var line string
	switch st.Outcome {
	case configapprove.Applied:
		line = fmt.Sprintf("applied: %s = %s (was %s)", st.Path, st.New, st.Old)
		if st.Result != "" { // an approved action (e.g. /agents new over HTTP, #3122): its report
			line = "applied: " + st.Path + "\n" + st.Result
		}
		if st.Restart != "" { // written, but the running gateway did not pick it up (#3227)
			line += "\nrestart needed: " + st.Restart
		}
		if st.Live != "" { // applied live, but reaches some consumers later (#3439)
			line += "\nlive: " + st.Live
		}
	case configapprove.Denied:
		line = fmt.Sprintf("denied: the user did not approve %s; nothing was changed", st.Path)
	case configapprove.TimedOut:
		line = fmt.Sprintf("timed out: nobody answered the approval prompt for %s; nothing was changed", st.Path)
	case configapprove.Withdrawn:
		line = fmt.Sprintf("withdrawn: the agent cancelled the request for %s; nothing was changed", st.Path)
	default:
		line = "failed: " + st.Reason
	}
	return line
}

func configUsage(w io.Writer) {
	_, _ = fmt.Fprintf(w, `Usage: foci config <show|get|set|unset|add|wait|cancel> [args]

foci.toml is read-only to agents. A change is a request: the user sees the
setting, its current value and the new value in chat, and taps Approve or
Deny. Nothing changes unless they approve.

Subcommands:
  show                       The running config, secrets redacted (same as /config toml)
  get <path>                 The value at <path> in the config file, or that it is unset
  set <path> <value>         Ask the user to approve setting <path> to <value>
  unset <path>               Ask the user to approve removing <path> (its default applies)
  add <path> <value>         Ask the user to approve appending one element to the array at <path>
  wait <request-id>          Follow a request made earlier (e.g. by /config set or
                             /agents new <name> ... over HTTP, via foci command)
  cancel <request-id>        Withdraw a request you made that is still waiting for
                             the user: its prompt closes as withdrawn

Cancel a request as soon as you no longer want it. Stopping a waiting set,
unset, add or wait does NOT withdraw the request: the prompt stays live, and
the user can still approve it. An agent can cancel only its own requests.

Paths are TOML dotted keys; agents[<id>] selects one agent's block:
  agent_loop.max_tool_loops   agents[main].nudge.enable   models."claude.fast".id

A path may end in a selector that names ONE element of an array (an array
of tables included). set then replaces only that element, unset removes it
(with the comment lines directly above it), and the prompt shows only it:
  rules[my_rule]      the table whose name (else id) is my_rule, or the
                      string element "my_rule"
  rules[tool=Bash]    the table whose tool is "Bash" (must match one)
  rules[3]            the element at index 3, counting from 0
  paths["/tmp/x"]     quote a value that is not a bare word
A dotted key after the selector names one key inside that element; get, set
and unset then act on that key alone, and the element's other keys keep
their text:
  foci config unset 'tts[groq-playai].fallback'
  foci config set 'tts[groq-playai].max_chars' 300
  foci config unset 'agents[main].backend_config.pretool_rules[old_rule]'
  foci config add 'agents[main].backend_config.pretool_rules' '{name = "x", tool = "Bash", command = "y"}'

Values are TOML values: "text", 42, 1.5, true, 2026-11-01T10:00:00Z,
["a", "b"], {key = "v"}, or [{path = "/x"}, {path = "/y"}] for a whole array
of tables. A bare word set on a registered string, duration or schedule
field is quoted for you (logging.level DEBUG writes "DEBUG"). A whole array
set to a new array changes only the elements that differ: the others keep
their layout and comments. Quote the value for your
shell, and quote a path holding [...] (the brackets are a shell glob):
  foci config set 'agents[main].model' '"opus"'

set, unset, add and wait print one outcome: applied, denied, timed out,
withdrawn, or failed with a reason. Exit 0 only for applied. cancel exits 0
only when it withdrew the request; for one that had already ended it says how.

Flags:
  --wait <duration>          How long the user has to answer (default %s, at most %s)
  --session <key>            The requesting session (default: $FOCI_SESSION_KEY)
  --config <path>            For get: the config file (default: $FOCI_CONFIG, else <install root>/config/foci.toml, else the one beside the binary)
`, configapprove.DefaultTimeout, configapprove.MaxTimeout)
}
