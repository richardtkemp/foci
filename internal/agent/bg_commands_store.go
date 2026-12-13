package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/session"
)

// A foci restart kills the background shell commands a delegated session
// was running (CC run_in_background Bash calls), and the session hears
// nothing until its next turn (#3347). Dick 2026-12-03 (Q19): "Wake the
// session": the restart sends the session a system message that starts a
// turn at once, so the agent can restart unattended work.
//
// The running list lives only in the backend's in-memory SubagentTracker, so
// it is mirrored here into session_metadata (session.MetaKeyBgCommands) on
// every change of the session's running commands:
//   - the process dies (a crash, a power cut): nothing runs to clear it;
//   - a shutdown: runShutdown calls Agent.MarkTurnsCut before it closes the
//     backends, which freezes the mirror (FreezeBgCommands), so the tracker's
//     ClearAll as each CC process exits does not wipe the record.
// Any other end of the CC process (a /reset, an idle close) clears the
// tracker, and so the record, while the mirror is live.
//
// At startup RestoreKilledBgCommands sends each recorded root session one
// system turn naming the killed commands (BgKilledNotify). A branch (a spawn
// or depth leaf) has its own restart resume, which takes the notice into its
// resume turn through TakeUndelivered instead.

// TriggerBgKilled labels the system turn that tells a session which of its
// background commands a restart killed. Its meta header reads via=system.
const TriggerBgKilled = "bg_killed"

// bgCommandRecord is one running background command as stored.
type bgCommandRecord struct {
	ID          string    `json:"id"`
	Description string    `json:"description,omitempty"`
	Command     string    `json:"command,omitempty"`
	Started     time.Time `json:"started"`
}

// bgProcessStart is when this process started. A recorded command started
// before it ran under the last process, which is gone; one started since is
// this process's own (a session restored early may already run one).
var bgProcessStart = time.Now()

// bgCommandCmdMax caps the command line quoted in the notice.
const bgCommandCmdMax = 300

// FreezeBgCommands stops mirroring running background commands: the shutdown
// is about to close every backend, and the record must outlive that close.
// Idempotent.
func (m *DelegatedManager) FreezeBgCommands() {
	m.bgFrozen.Store(true)
}

// noteRunning mirrors sessionKey's running background commands into its
// record. Called on every running-list change of the session's backend.
func (m *DelegatedManager) noteRunning(sessionKey string, running []delegator.RunningSubagent) {
	if m.SessionIndex == nil || sessionKey == "" || m.bgFrozen.Load() {
		return
	}
	var recs []bgCommandRecord
	for _, r := range running {
		if r.Kind != delegator.SubagentKindCommand {
			continue
		}
		recs = append(recs, bgCommandRecord{ID: r.ID, Description: r.Description, Command: r.Command, Started: r.Started})
	}
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	if m.bgFrozen.Load() {
		return
	}
	m.saveBgCommandsLocked(sessionKey, recs)
}

func (m *DelegatedManager) loadBgCommandsLocked(sessionKey string) []bgCommandRecord {
	raw, err := m.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyBgCommands)
	if err != nil {
		m.logger().Warnf("bg commands: load the record of %s: %v", sessionKey, err)
		return nil
	}
	if raw == "" {
		return nil
	}
	var recs []bgCommandRecord
	if err := json.Unmarshal([]byte(raw), &recs); err != nil {
		m.logger().Warnf("bg commands: record of %s unreadable, discarding: %v", sessionKey, err)
		return nil
	}
	return recs
}

// saveBgCommandsLocked stores recs as sessionKey's record, deleting it when
// recs is empty. It writes only on a change: the running list also changes
// for subagents, which are not recorded. Under bgMu.
func (m *DelegatedManager) saveBgCommandsLocked(sessionKey string, recs []bgCommandRecord) {
	raw, err := m.SessionIndex.GetSessionMetadata(sessionKey, session.MetaKeyBgCommands)
	if err != nil {
		m.logger().Warnf("bg commands: load the record of %s: %v", sessionKey, err)
	}
	if len(recs) == 0 {
		if raw == "" && err == nil {
			return
		}
		if err := m.SessionIndex.DeleteSessionMetadata(sessionKey, session.MetaKeyBgCommands); err != nil {
			m.logger().Warnf("bg commands: clear the record of %s: %v", sessionKey, err)
		}
		return
	}
	enc, mErr := json.Marshal(recs)
	if mErr != nil {
		m.logger().Warnf("bg commands: encode the record of %s: %v", sessionKey, mErr)
		return
	}
	if string(enc) == raw {
		return
	}
	if err := m.SessionIndex.SetSessionMetadata(sessionKey, session.MetaKeyBgCommands, string(enc)); err != nil {
		m.logger().Warnf("bg commands: persist the record of %s: %v", sessionKey, err)
	}
}

// takeKilledBgCommands returns the commands sessionKey's record holds from
// before this process started (the restart killed them) and forgets them.
// Commands this process started stay recorded.
func (m *DelegatedManager) takeKilledBgCommands(sessionKey string) []bgCommandRecord {
	if m.SessionIndex == nil {
		return nil
	}
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	var killed, live []bgCommandRecord
	for _, r := range m.loadBgCommandsLocked(sessionKey) {
		if r.Started.Before(bgProcessStart) {
			killed = append(killed, r)
		} else {
			live = append(live, r)
		}
	}
	if len(killed) > 0 || len(live) == 0 {
		m.saveBgCommandsLocked(sessionKey, live)
	}
	return killed
}

// moveBgCommands re-keys a session's record (RemapSession): the backend that
// runs the commands now answers to newKey.
func (m *DelegatedManager) moveBgCommands(oldKey, newKey string) {
	if m.SessionIndex == nil {
		return
	}
	m.bgMu.Lock()
	defer m.bgMu.Unlock()
	moved := m.loadBgCommandsLocked(oldKey)
	if len(moved) == 0 {
		return
	}
	m.saveBgCommandsLocked(newKey, append(m.loadBgCommandsLocked(newKey), moved...))
	m.saveBgCommandsLocked(oldKey, nil)
}

// bgKilledNotice is the system message telling a session which of its
// background commands a restart killed.
func bgKilledNotice(killed []bgCommandRecord) string {
	var b strings.Builder
	b.WriteString("foci restarted, and the restart killed the background command")
	if len(killed) > 1 {
		b.WriteString("s")
	}
	b.WriteString(" you had running in this conversation. ")
	if len(killed) > 1 {
		b.WriteString("They are not running any more, and no completion notice will come for them:")
	} else {
		b.WriteString("It is not running any more, and no completion notice will come for it:")
	}
	for _, r := range killed {
		desc := r.Description
		if desc == "" {
			desc = "background command"
		}
		fmt.Fprintf(&b, "\n- %s (started %s)", desc, r.Started.UTC().Format("2006-01-02 15:04 UTC"))
		if cmd := strings.TrimSpace(r.Command); cmd != "" {
			fmt.Fprintf(&b, ": %s", truncateRunes(cmd, bgCommandCmdMax))
		}
	}
	b.WriteString("\n\nIf you still need one, check what it had done, then start it again. " +
		"A background command does not survive a foci restart; a foci_remind --wake does.")
	return b.String()
}

func truncateRunes(s string, max int) string {
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + " […]"
}

// RestoreKilledBgCommands sends each of this agent's root sessions whose
// background commands the last process left running one system turn naming
// them (BgKilledNotify), and forgets them. A branch (a spawn's, a depth
// leaf's) gets no turn: its own restart resume takes the notice through
// TakeUndelivered (#2589), and one nothing resumed is dropped.
// Call once at startup, after the platforms are up and after RestoreSpawns
// and DepthRestore. Without a BgKilledNotify hook the records are kept.
func (m *DelegatedManager) RestoreKilledBgCommands() {
	if m.SessionIndex == nil || m.BgKilledNotify == nil {
		return
	}
	keys, err := m.SessionIndex.SessionKeysWithMetadata(session.MetaKeyBgCommands)
	if err != nil {
		m.logger().Warnf("bg commands: restore: %v", err)
		return
	}
	for _, sk := range keys {
		parsed, err := session.ParseSessionKey(sk)
		if err != nil || parsed.AgentID != m.AgentID {
			continue
		}
		if !parsed.IsRoot() {
			// A branch: a spawn's or depth leaf's restore took the notice
			// into its resume (TakeUndelivered), or its owner is gone and a
			// turn here would answer no one.
			if killed := m.takeKilledBgCommands(sk); len(killed) > 0 {
				m.logger().Infof("bg commands: branch %s was not resumed — dropping %d killed command(s)", sk, len(killed))
			}
			continue
		}
		killed := m.takeKilledBgCommands(sk)
		if len(killed) == 0 {
			continue
		}
		m.logger().Infof("bg commands: session %s had %d background command(s) the restart killed — telling it", sk, len(killed))
		m.BgKilledNotify(sk, bgKilledNotice(killed))
	}
}

// takeKilledBgNotice is TakeUndelivered's share of the bg-command record: the
// notice for the commands a restart killed on sessionKey, or "".
func (m *DelegatedManager) takeKilledBgNotice(sessionKey string) string {
	killed := m.takeKilledBgCommands(sessionKey)
	if len(killed) == 0 {
		return ""
	}
	m.logger().Infof("bg commands: %s had %d background command(s) the restart killed — the notice joins its resume", sessionKey, len(killed))
	return "[SYSTEM: BACKGROUND COMMANDS KILLED] " + bgKilledNotice(killed)
}
