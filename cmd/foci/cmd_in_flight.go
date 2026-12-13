package main

// foci status --in-flight (#3331): the read-only answer to "is anything
// running that a deploy would kill?" — every turn, backend subagent,
// background command, pending autonomous run and spawn in flight on the
// gateway (or on one agent with -a). Exit 0 when nothing is in flight, so a
// deploy gate can loop on it:
//
//	until foci status --in-flight; do sleep 30; done
//
// The gateway's GET /in-flight does the counting; this file filters out the
// caller's own session and renders the list.

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"text/tabwriter"
	"time"
)

// exitInFlightBusy is foci status --in-flight's exit code when work is in
// flight: distinct from 1 (a request or usage error), so a gate loop can
// tell "busy, wait" from "the gateway did not answer".
const exitInFlightBusy = 3

// exitCodeError makes main exit with code, its output already printed.
type exitCodeError struct{ code int }

func (e exitCodeError) Error() string { return fmt.Sprintf("exit %d", e.code) }

// inFlightItem mirrors agent.InFlightItem on the wire.
type inFlightItem struct {
	Agent   string    `json:"agent"`
	Session string    `json:"session"`
	Kind    string    `json:"kind"`
	Detail  string    `json:"detail,omitempty"`
	Trigger string    `json:"trigger,omitempty"`
	Started time.Time `json:"started,omitzero"`
	// Counted is set by the CLI: false for an item listed but not counted
	// as busy (a keepalive turn, unless --include-keepalive).
	Counted bool `json:"counted"`
}

// triggerKeepalive is a keepalive pass's turn trigger (agent.TriggerKeepalive).
const triggerKeepalive = "keepalive"

// inFlightReply mirrors the gateway's inFlightResponse.
type inFlightReply struct {
	Agents   []string       `json:"agents"`
	InFlight []inFlightItem `json:"in_flight"`
}

func inFlightUsage() {
	fmt.Fprintf(os.Stderr, `Usage: foci status --in-flight [-a agent] [--include-self] [--include-keepalive] [--json]

List the work in flight that a gateway restart (a deploy) would kill: turns,
backend subagents and background commands, pending autonomous runs, and
spawns (shell jobs included). With no -a it covers every agent on the
gateway; FOCI_AGENT is not read here, because a deploy kills them all.

Exit status: 0 when nothing is in flight, %d when something is, 1 when the
request failed. A deploy gate can loop on it:

  until foci status --in-flight; do sleep 30; done

Flags:
  -a, --agent <id>   Only this agent
  --include-self     Count the caller's own session (FOCI_SESSION_KEY) too.
                     By default its turn and its background commands are left
                     out: they are the caller running this check. Its
                     subagents and spawns are always counted.
  --include-keepalive
                     Count a keepalive turn as busy. By default it is listed,
                     marked "not counted", and does not hold the gate (Dick,
                     2026-12-11: "You don't have to wait on account of a
                     keepalive").
  --json             Print the gateway's JSON reply as it is
`, exitInFlightBusy)
}

// hasInFlightFlag reports whether args ask for the in-flight report.
func hasInFlightFlag(args []string) bool {
	for _, a := range args {
		if a == "--in-flight" {
			return true
		}
	}
	return false
}

// cmdStatusInFlight runs foci status --in-flight.
func cmdStatusInFlight(base string, args []string) error {
	if wantsHelp(args) {
		inFlightUsage()
		return nil
	}
	var agentID string
	includeSelf, includeKeepalive, asJSON := false, false, false
	for i := 0; i < len(args); i++ {
		if v, next, taken := takeAgentFlag(args, i); taken {
			agentID = v
			i = next - 1
			continue
		}
		switch args[i] {
		case "--in-flight":
		case "--include-self":
			includeSelf = true
		case "--include-keepalive":
			includeKeepalive = true
		case "--json":
			asJSON = true
		default:
			return fmt.Errorf("foci status --in-flight: unknown argument %q (see foci status --in-flight -h)", args[i])
		}
	}
	u := base + "/in-flight"
	if agentID != "" {
		u += "?agent=" + url.QueryEscape(agentID)
	}
	resp, err := client.Get(u)
	if err != nil {
		return fmt.Errorf("request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var reply inFlightReply
	if err := json.Unmarshal(body, &reply); err != nil {
		return fmt.Errorf("decode /in-flight reply: %w", err)
	}
	self := ""
	if !includeSelf {
		self = os.Getenv("FOCI_SESSION_KEY")
	}
	items, excluded := dropOwnSession(reply.InFlight, self)
	busy := markCounted(items, includeKeepalive)
	if asJSON {
		reply.InFlight = items
		out, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		fmt.Println(string(out))
	} else {
		renderInFlight(os.Stdout, reply.Agents, items, time.Now())
	}
	if excluded > 0 {
		fmt.Fprintf(os.Stderr, "left out %d item(s) of your own session %s (its turn and background commands); --include-self counts them\n", excluded, self)
	}
	if busy > 0 {
		return exitCodeError{exitInFlightBusy}
	}
	return nil
}

// dropOwnSession removes the caller's own turn and background commands
// (the caller running this check), keeping its subagents and spawns. self ""
// removes nothing.
func dropOwnSession(items []inFlightItem, self string) (kept []inFlightItem, dropped int) {
	kept = []inFlightItem{}
	for _, it := range items {
		if self != "" && it.Session == self && (it.Kind == "turn" || it.Kind == "bg_command") {
			dropped++
			continue
		}
		kept = append(kept, it)
	}
	return kept, dropped
}

// markCounted sets each item's Counted and returns how many count as busy:
// all of them, except a keepalive turn unless includeKeepalive.
func markCounted(items []inFlightItem, includeKeepalive bool) (busy int) {
	for i := range items {
		it := &items[i]
		it.Counted = includeKeepalive || it.Kind != "turn" || it.Trigger != triggerKeepalive
		if it.Counted {
			busy++
		}
	}
	return busy
}

// renderInFlight prints the report: one line per item, or one idle line. An
// item not counted is marked; with only such items the report says idle.
func renderInFlight(w io.Writer, agents []string, items []inFlightItem, now time.Time) {
	scope := strings.Join(agents, ", ")
	busy := 0
	for _, it := range items {
		if it.Counted {
			busy++
		}
	}
	switch {
	case len(items) == 0:
		_, _ = fmt.Fprintf(w, "idle: nothing in flight (agents: %s)\n", scope)
		return
	case busy == 0:
		_, _ = fmt.Fprintf(w, "idle: nothing counted in flight (agents: %s)\n", scope)
	default:
		_, _ = fmt.Fprintf(w, "in flight: %d (agents: %s)\n", busy, scope)
	}
	tw := tabwriter.NewWriter(w, 0, 0, 2, ' ', 0)
	for _, it := range items {
		age := "-"
		if !it.Started.IsZero() {
			age = now.Sub(it.Started).Truncate(time.Second).String()
		}
		detail := it.Detail
		if !it.Counted {
			detail = strings.TrimSpace(detail + " (not counted; --include-keepalive counts it)")
		}
		_, _ = fmt.Fprintf(tw, "  %s\t%s\t%s\t%s\t%s\n", it.Agent, it.Session, it.Kind, age, detail)
	}
	_ = tw.Flush()
}

// exitCodeOf returns the exit code an exitCodeError asks for.
func exitCodeOf(err error) (int, bool) {
	var e exitCodeError
	if errors.As(err, &e) {
		return e.code, true
	}
	return 0, false
}
