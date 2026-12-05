package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"
)

// lockScreenStartUsageLine is the synopsis of `foci lockscreen start`,
// shared by the help text and the shape errors so they cannot drift.
const lockScreenStartUsageLine = "foci lockscreen start --for <duration> [--source <name>] <message...>"

// lockScreenUsage prints the help for `foci lockscreen` (#3365).
func lockScreenUsage() {
	fmt.Fprintf(os.Stderr, `Usage: foci lockscreen <subcommand> [args...]

Cover every foci app screen with a message for a set time. Each app device
shows it over every screen until the time ends; the user can bypass it on
one device after that device's fingerprint (or Touch ID, or device
credential) check, and the other devices stay locked.

Subcommands:
  %s
        Start a lock screen. --for takes a Go duration ("20m", "1h30m"),
        at most 24h. The message is the rest of the line, at most 500
        characters. A running lock screen is replaced. --source names the
        caller in the event log (default: $FOCI_AGENT).
  status [--events N]
        Print the running lock screen (null when none), the devices that
        can show it now, and the newest N events (default 20): started,
        replaced, cancelled, ended, shown (per device), bypassed (per
        device).
  cancel [--source <name>]
        End the running lock screen now, on every device.

Every subcommand prints the gateway's JSON answer on stdout. Exits non-zero
with one stderr line on a bad argument or when the gateway or the app
provider is not running.

HTTP equivalents (same JSON):
  POST /lockscreen          {"message":"...","duration":"20m","source":"..."}
  GET  /lockscreen?events=N
  POST /lockscreen/cancel   {"source":"..."}
`, lockScreenStartUsageLine)
}

// cmdLockScreen dispatches `foci lockscreen`'s subcommands.
func cmdLockScreen(base string, args []string) error {
	if len(args) == 0 {
		lockScreenUsage()
		return errors.New("lockscreen requires a subcommand (start, status, cancel)")
	}
	if isHelpWord(args[0]) {
		lockScreenUsage()
		return nil
	}
	switch args[0] {
	case "start":
		return cmdLockScreenStart(base, args[1:])
	case "status":
		return cmdLockScreenStatus(base, args[1:])
	case "cancel":
		return cmdLockScreenCancel(base, args[1:])
	default:
		return fmt.Errorf("unknown subcommand: %s", flagName(args[0]))
	}
}

// lockScreenStartArgs is the parsed command line of `foci lockscreen start`.
type lockScreenStartArgs struct {
	duration string
	source   string
	message  string
	help     bool
}

// parseLockScreenStartArgs reads the leading flags (--for, --source, -h,
// and "--" to end them); everything from the first other word on is the
// message, verbatim, joined with single spaces like `foci send`.
func parseLockScreenStartArgs(args []string) (lockScreenStartArgs, error) {
	a := lockScreenStartArgs{source: os.Getenv("FOCI_AGENT")}
	i := 0
	for i < len(args) {
		tok := args[i]
		if tok == "--" {
			i++
			break
		}
		if isHelpWord(tok) {
			a.help = true
			return a, nil
		}
		matched := false
		for _, f := range []struct {
			name string
			dst  *string
		}{{"--for", &a.duration}, {"--source", &a.source}} {
			v, attached, ok := flagMatch(tok, f.name)
			if !ok {
				continue
			}
			matched = true
			if attached {
				*f.dst = v
				i++
			} else {
				if i+1 >= len(args) {
					return a, fmt.Errorf("%s needs a value (usage: %s)", f.name, lockScreenStartUsageLine)
				}
				*f.dst = args[i+1]
				i += 2
			}
			break
		}
		if !matched {
			break
		}
	}
	if a.duration == "" {
		return a, fmt.Errorf("--for <duration> is required (usage: %s)", lockScreenStartUsageLine)
	}
	if _, err := time.ParseDuration(a.duration); err != nil {
		return a, fmt.Errorf(`--for must be a Go duration such as "20m" or "1h30m", got %q`, a.duration)
	}
	a.message = strings.Join(args[i:], " ")
	if strings.TrimSpace(a.message) == "" {
		return a, fmt.Errorf("a message is required (usage: %s)", lockScreenStartUsageLine)
	}
	return a, nil
}

func cmdLockScreenStart(base string, args []string) error {
	a, err := parseLockScreenStartArgs(args)
	if err != nil {
		return err
	}
	if a.help {
		lockScreenUsage()
		return nil
	}
	body, err := json.Marshal(map[string]string{"message": a.message, "duration": a.duration, "source": a.source})
	if err != nil {
		return err
	}
	return lockScreenTransport(postJSONOnce(base+"/lockscreen", body))
}

func cmdLockScreenStatus(base string, args []string) error {
	n := 0
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if isHelpWord(tok) {
			lockScreenUsage()
			return nil
		}
		v, attached, ok := flagMatch(tok, "--events")
		if !ok {
			return fmt.Errorf("unknown argument: %s (usage: foci lockscreen status [--events N])", flagName(tok))
		}
		if !attached {
			if i+1 >= len(args) {
				return errors.New("--events needs a value")
			}
			i++
			v = args[i]
		}
		var err error
		if n, err = strconv.Atoi(v); err != nil || n < 0 {
			return fmt.Errorf("--events must be a non-negative integer, got %q", v)
		}
	}
	url := base + "/lockscreen"
	if n > 0 {
		url += "?events=" + strconv.Itoa(n)
	}
	resp, err := client.Get(url)
	if err != nil {
		return fmt.Errorf("gateway unreachable: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	return printResponse(resp)
}

func cmdLockScreenCancel(base string, args []string) error {
	source := os.Getenv("FOCI_AGENT")
	for i := 0; i < len(args); i++ {
		tok := args[i]
		if isHelpWord(tok) {
			lockScreenUsage()
			return nil
		}
		v, attached, ok := flagMatch(tok, "--source")
		if !ok {
			return fmt.Errorf("unknown argument: %s (usage: foci lockscreen cancel [--source <name>])", flagName(tok))
		}
		if !attached {
			if i+1 >= len(args) {
				return errors.New("--source needs a value")
			}
			i++
			v = args[i]
		}
		source = v
	}
	body, err := json.Marshal(map[string]string{"source": source})
	if err != nil {
		return err
	}
	return lockScreenTransport(postJSONOnce(base+"/lockscreen/cancel", body))
}

// lockScreenTransport names an unreachable gateway as such.
func lockScreenTransport(err error) error {
	var te *transportError
	if errors.As(err, &te) {
		return fmt.Errorf("gateway unreachable: %w", te.err)
	}
	return err
}
