package agent

import (
	"slices"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/session"
)

// The in-flight report (#3331): every piece of work this agent has running
// that a gateway restart (a deploy) would kill, so a deploy can wait until
// there is none instead of guessing from log quiet. It reads the same
// trackers the shutdown drain, the [running] statusline line and
// spawn_status read; it starts, resumes or creates nothing.

// In-flight item kinds.
const (
	InFlightTurn          = "turn"           // a turn executing (TurnDetail, or an adopted autonomous run)
	InFlightSubagent      = "subagent"       // a backend Agent-tool subagent
	InFlightBgCommand     = "bg_command"     // a backend background shell command
	InFlightAutonomousRun = "autonomous_run" // a backend holding for an autonomous run (pending or in its grace)
	InFlightSpawn         = "spawn"          // a spawn or shell job (spawn tracker), running or queued
)

// InFlightItem is one piece of work in flight.
type InFlightItem struct {
	Agent   string `json:"agent"`
	Session string `json:"session"`
	Kind    string `json:"kind"`
	Detail  string `json:"detail,omitempty"` // turn: trigger (and tool); subagent/command/spawn: its label
	// Trigger is a registered turn's trigger ("user", "keepalive", ...), ""
	// for every other item. The CLI does not count a keepalive turn as busy
	// unless asked to (Dick 2026-12-11: "You don't have to wait on account
	// of a keepalive").
	Trigger string    `json:"trigger,omitempty"`
	Started time.Time `json:"started,omitzero"`
}

// inFlightKeys returns the session keys with a turn counted in inFlight.
func (a *Agent) inFlightKeys() []string {
	a.inFlightMu.Lock()
	defer a.inFlightMu.Unlock()
	var keys []string
	for k, n := range a.inFlight {
		if n > 0 {
			keys = append(keys, k)
		}
	}
	return keys
}

// liveBackendKeys returns the session keys of the agent's live delegated
// backends, or nil for an API agent.
func (m *DelegatedManager) liveBackendKeys() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	keys := make([]string, 0, len(m.backends))
	for k := range m.backends {
		keys = append(keys, k)
	}
	return keys
}

// InFlightWork lists the work this agent has in flight now (#3331): its
// executing turns, its live backends' background subagents, background
// commands and pending autonomous runs, and the running spawns (shell jobs
// included) that a session of this agent owns. Sorted by session, then kind,
// then start.
func (a *Agent) InFlightWork() []InFlightItem {
	if a == nil {
		return nil
	}
	var out []InFlightItem
	add := func(sk, kind, detail string, started time.Time) {
		out = append(out, InFlightItem{Agent: a.AgentID, Session: sk, Kind: kind, Detail: detail, Started: started})
	}

	// Turns: the registered TurnDetails carry the trigger. A session counted
	// in inFlight with no detail is an adopted autonomous run (it marks
	// in-flight without registering a turn), or a turn between the two.
	described := map[string]bool{}
	for _, d := range a.ProcessingDetails() {
		detail := d.Trigger
		if d.ToolName != "" {
			detail = strings.TrimSpace(detail + " tool=" + d.ToolName)
		}
		add(d.SessionKey, InFlightTurn, detail, d.StartTime)
		out[len(out)-1].Trigger = d.Trigger
		described[d.SessionKey] = true
	}
	for _, k := range a.inFlightKeys() {
		if !described[k] {
			add(k, InFlightTurn, "autonomous", time.Time{})
			described[k] = true
		}
	}

	// Live backends: a backend-side turn the agent does not count (an
	// autonomous run not yet adopted), background subagents and commands,
	// and a hold for an autonomous run.
	if m := a.DelegatedManager; m != nil {
		for _, k := range m.liveBackendKeys() {
			if !described[k] && m.BackendTurnInFlight(k) {
				add(k, InFlightTurn, "backend", time.Time{})
				described[k] = true
			}
			subs := m.RunningSubagents(k)
			for _, r := range subs {
				if r.Kind == delegator.SubagentKindCommand {
					desc := r.Description
					if desc == "" {
						desc = r.Command
					}
					add(k, InFlightBgCommand, oneLineDetail(desc), r.Started)
				} else {
					add(k, InFlightSubagent, oneLineDetail(r.Description), r.Started)
				}
			}
			if len(subs) == 0 && m.BackendAwaitingAutonomousRun(k) {
				add(k, InFlightAutonomousRun, "", time.Time{})
			}
		}
	}

	// Spawns (and shell jobs) owned by one of this agent's sessions.
	for _, s := range a.spawnTracker().RunningAll() {
		if session.AgentIDFromKey(s.Owner) != a.AgentID {
			continue
		}
		detail := s.Label()
		if s.Mode != "" {
			detail += " (" + s.Mode + ")"
		}
		add(s.Owner, InFlightSpawn, detail, s.Started)
	}

	slices.SortStableFunc(out, func(x, y InFlightItem) int {
		if c := strings.Compare(x.Session, y.Session); c != 0 {
			return c
		}
		if c := strings.Compare(x.Kind, y.Kind); c != 0 {
			return c
		}
		return x.Started.Compare(y.Started)
	})
	return out
}

// oneLineDetail collapses whitespace and bounds a label's length.
func oneLineDetail(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	const maxLen = 80
	if r := []rune(s); len(r) > maxLen {
		return string(r[:maxLen-1]) + "…"
	}
	return s
}
