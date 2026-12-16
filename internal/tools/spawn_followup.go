package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
)

// spawnMessageLabel is the first line foci puts on every input a parent gives
// its spawn: its first prompt, each spawn_send message and the restated task
// after a restart. It names the parent's agent (#3357), the first segment of
// the session the spawn is keyed under, so a spawn's approval reviewer (Codex
// auto_review) can trust one named parent and not others. Its format is an
// external interface (Cam's Codex reviewer policy matches it): change it only
// with that policy. Only foci writes it, always as the first line; what the
// parent wrote follows, so a parent cannot put another agent's name first.
// A parent key that does not parse gets the unnamed label.
func spawnMessageLabel(parentSession string) string {
	if agent := agentIDOf(parentSession); agent != "" {
		return "[MESSAGE FROM YOUR PARENT AGENT: " + agent + "]\n"
	}
	return "[MESSAGE FROM YOUR PARENT AGENT]\n"
}

// spawnStatusDefaultLast is how many activity entries spawn_status shows for
// one spawn when the caller does not say.
const spawnStatusDefaultLast = 10

// SendTool is spawn_send (#2523): the parent sends a message to one of its
// clone spawns. A running spawn gets it folded into its current turn where the
// backend can do that (SpawnSteerer), else at its next step; a finished one
// is resumed on its branch with the message as a new turn, and reports one
// more [SPAWN RESULT] when that ends.
func (s *Spawner) SendTool() *Tool {
	return &Tool{
		Name:        "spawn_send",
		ExecExport:  true,
		Positional:  []string{"message"},
		LeadParam:   "id",      // `foci_spawn_send <name> <message>` too, like send_to_session (#3200)
		StdinParam:  "message", // piped stdin is the message when none is given (#3107)
		Description: "Send a message to one of your background spawns (from spawn), by its name or id. A running spawn gets it during its current work; a finished one resumes on its branch, with its earlier context, and reports a new [SPAWN RESULT] when done.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {
					"type": "string",
					"description": "The spawn's name, or its id (spawn-...) or branch key, as spawn and spawn_status print them. An id or branch key wins over a name it equals."
				},
				"message": {
					"type": "string",
					"description": "What to tell the spawn. From the shell, piped stdin (e.g. a quoted heredoc) populates it when no message is given."
				}
			},
			"required": ["id", "message"]
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				ID      string `json:"id"`
				Message string `json:"message"`
			}](params)
			if err != nil {
				return ToolResult{}, err
			}
			if p.ID == "" || strings.TrimSpace(p.Message) == "" {
				return ToolResult{}, fmt.Errorf("id and message are required")
			}
			return s.send(ctx, p.ID, p.Message)
		},
	}
}

func (s *Spawner) send(ctx context.Context, idOrBranch, message string) (ToolResult, error) {
	tr := s.deps.Tracker
	// parent is the session the spawn is keyed under: the caller, or the one
	// that handed the spawn over to it (#2624).
	parent, snap, err := s.lookupForCaller(SessionKeyFromContext(ctx), idOrBranch, 1)
	if errors.Is(err, errNoSpawn) {
		return ToolResult{}, s.noSpawnError(SessionKeyFromContext(ctx), idOrBranch, fmt.Sprintf("no spawn %q from this session (spawn_status lists them; a finished spawn is kept %s after it ends, and a foci restart forgets the finished ones whose result was delivered)", idOrBranch, keepLabel()), time.Now())
	}
	if err != nil {
		return ToolResult{}, err
	}
	if snap.Direct {
		return ToolResult{}, fmt.Errorf("spawn %s returns its result directly to the call that started it, so it takes no messages; spawn_stop stops it", snap.ID)
	}
	if snap.Mode == spawnModeShell {
		return ToolResult{}, fmt.Errorf("%s is a shell job (#3286): it runs a command, with no model, so it takes no messages; spawn_stop stops it", snap.ID)
	}
	text := spawnMessageLabel(parent) + message
	agent := s.agentOf(snap.RunningSpawn)
	if agent == nil {
		return ToolResult{}, fmt.Errorf("spawn_send: agent not available")
	}

	// Gated on the account the spawn runs on (its branch's, on the agent
	// that runs it), never the caller's: a raw, character or explore spawn
	// can run on another account than its spawner (#3292, #3296).
	if msg := usageHoldRefusal(agent, snap.BranchKey); msg != "" {
		return ToolResult{}, fmt.Errorf("NOT delivered to spawn %s: %s", snap.ID, msg)
	}
	if snap.Stopping {
		// A stopped spawn takes no more input (#3303): steered in, the
		// message would start its work again after the stop.
		return ToolResult{}, fmt.Errorf("NOT delivered: spawn %s is being stopped (%s). Once it has ended, spawn_send resumes it", snap.ID, spawnState(snap, time.Now()))
	}
	if snap.Running {
		if st, ok := agent.(SpawnSteerer); ok && st.SteerTurn(ctx, snap.BranchKey, text) {
			tr.appendLog(parent, snap.ID, "message", "(steered into the running turn) "+message)
			s.showFollowup(parent, snap.ID, message)
			return TextResult(fmt.Sprintf("Delivered to spawn %s: it folds into its current turn.", snap.ID)), nil
		}
		if tr.queue(parent, snap.ID, text) {
			s.showFollowup(parent, snap.ID, message)
			return TextResult(fmt.Sprintf("Queued for spawn %s: it gets the message at its next step, or as a new turn when its current one ends. Its result still comes once, as [SPAWN RESULT].", snap.ID)), nil
		}
		// It finished between the lookup and the queue: resume it instead.
	}

	// A finished spawn whose prompt cache has gone cold is not woken (Dick
	// 2026-11-02, #2491): resuming it rebuilds its whole cached prefix at full
	// price for a conversation nobody kept warm. The caller is told, and
	// nothing about the spawn changes.
	if rep, ok := agent.(SpawnCacheReporter); ok {
		now := time.Now()
		if exp := rep.CacheExpiry(snap.BranchKey, now); !exp.After(now) {
			spawnLog.Infof("spawn_send to spawn=%s branch=%s refused: prompt cache cold (expiry %s)", snap.ID, snap.BranchKey, exp.Format(time.RFC3339))
			return ToolResult{}, fmt.Errorf("NOT delivered: spawn %s has finished and its prompt cache is cold, so it was not woken (resuming it would rebuild its whole context at full price). Start a new spawn to go on with this work", snap.ID)
		}
	}

	return s.resume(ctx, agent, parent, snap.RunningSpawn, text, message)
}

// showFollowup shows the parent's message to a running spawn in the app's
// view of that spawn, after its first prompt and the text it has sent so far
// (#2822). The message is shown as the parent wrote it, without
// spawnMessageLabel, like the first prompt and a resume's message.
func (s *Spawner) showFollowup(parent, id, message string) {
	if s.deps.Observer != nil {
		s.deps.Observer.SpawnPrompt(parent, id, message)
	}
}

// resume runs a follow-up turn on a finished spawn's branch: the branch still
// holds the spawn's conversation (a delegated backend resumes its session), so
// the spawn picks up where it left off.
//
// At the spawn limit ([tools] max_concurrent_spawns) it does not wait for a
// slot (#3244, as a new background spawn does since #3235): the spawn is
// running again but queued, the call returns at once saying so, and the run
// starts when its slot comes (startWhenSlotFree). The message waits in the
// spawn's persisted pending messages, so a restart meanwhile keeps it.
func (s *Spawner) resume(ctx context.Context, agent SpawnAgent, parent string, running RunningSpawn, text, message string) (ToolResult, error) {
	if s.deps.Notifier == nil {
		return ToolResult{}, fmt.Errorf("spawn_send: no background delivery on this agent")
	}
	tr := s.deps.Tracker
	wait := s.slots.reserve() // nil: it holds a slot now
	spawnCtx, cancel := s.runContext(ctx, running, true)
	// The parent's message runs at once, even while work the spawn started
	// in the background is still pending (#3399): no #2792 hold.
	spawnCtx = WithSpawnSendRun(spawnCtx)
	ok, fromWait := tr.restart(parent, running.ID, cancel)
	if !ok {
		cancel()
		if wait != nil {
			_ = wait(spawnCtx) // spawnCtx is done: leaves the queue, or gives back a slot granted meanwhile
		} else {
			s.slots.release()
		}
		return ToolResult{}, fmt.Errorf("spawn %s started running again meanwhile; send the message again to reach it", running.ID)
	}
	if wait != nil {
		// The message is pending before the spawn is marked queued, so a
		// persisted queued resume always carries the message it waits to
		// deliver (#3250).
		tr.pushPending(parent, running.ID, text)
		tr.setQueued(parent, running.ID, false)
	}
	tr.appendLog(parent, running.ID, "message", "(resumed with) "+message)
	spawnLog.Infof("resume spawn=%s branch=%s parent=%s message=%d chars from_wait=%t queued=%t",
		running.ID, running.BranchKey, parent, len(message), fromWait, wait != nil)
	if s.deps.Observer != nil {
		if fromWait {
			// Still shown running (#2728): the message joins its entry.
			s.deps.Observer.SpawnPrompt(parent, running.ID, message)
		} else {
			s.deps.Observer.SpawnStarted(parent, running, message)
		}
		if wait != nil {
			s.showQueued(parent, running.ID, true)
		}
	}
	if wait != nil {
		held, waiting, limit := s.slots.counts()
		tr.appendLog(parent, running.ID, "message", fmt.Sprintf("(queued: %d spawn runs going, limit %d)", held, limit))
		go s.startWhenSlotFree(wait, agent, parent, running, nil, spawnCtx, cancel, false) //nolint:gosec // G118: a background spawn is detached from the tool call by design (runContext)
		was := "had finished"
		if fromWait {
			was = "had ended its turn and was waiting on work it started in the background (that work goes on)"
		}
		return TextResult(fmt.Sprintf("Spawn %s (%s) %s. Your message is QUEUED, not yet delivered: %d spawn runs are going and the limit ([tools] max_concurrent_spawns) is %d; %d spawn(s) queued, this one included. It resumes on branch %s with your message by itself when a slot frees, and a new [SPAWN RESULT] comes when it ends. spawn_status shows it as queued until then; spawn_stop takes it off the queue.",
			running.Label(), running.ID, was, held, limit, waiting, running.BranchKey)), nil
	}
	pending := fmt.Sprintf("Spawn %s (%s) had finished; it is resumed on branch %s with your message. A new [SPAWN RESULT] comes when it ends.",
		running.Label(), running.ID, running.BranchKey)
	if fromWait {
		pending = fmt.Sprintf("Spawn %s (%s) had ended its turn and was waiting on work it started in the background; it takes your message as a new turn on branch %s now (that work goes on). Its [SPAWN RESULT] comes when it ends.",
			running.Label(), running.ID, running.BranchKey)
	}
	return s.runBackground(ctx, agent, parent, running, []string{text}, spawnCtx, cancel, pending)
}

// StatusTool is spawn_status (#2523): the parent checks on its spawns, on
// demand only. With no id it lists them; with one it shows that spawn's state
// and its latest activity (its input, assistant text, tool calls).
func (s *Spawner) StatusTool() *Tool {
	return &Tool{
		Name:        "spawn_status",
		ExecExport:  true,
		Positional:  []string{"id"},
		Description: "Check on your background spawns. With no id: list them (running and recently finished). With a spawn's name or id: that spawn's state and its most recent activity — what it was told, what it said, which tools it called.",
		Parameters: json.RawMessage(`{
			"type": "object",
			"properties": {
				"id": {
					"type": "string",
					"description": "A spawn's name, or its id (spawn-...) or branch key; an id or branch key wins over a name it equals. Omit to list every spawn of this session."
				},
				"last": {
					"type": "integer",
					"description": "How many of the spawn's most recent activity entries to show (default 10)."
				}
			}
		}`),
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			p, err := UnmarshalParams[struct {
				ID   string `json:"id"`
				Last int    `json:"last"`
			}](params)
			if err != nil {
				return ToolResult{}, err
			}
			parent := SessionKeyFromContext(ctx)
			now := time.Now()
			if p.ID == "" {
				return TextResult(formatSpawnList(s.listForCaller(parent), s.deps.Tracker.droppedList(parent), now)), nil
			}
			last := p.Last
			if last <= 0 {
				last = spawnStatusDefaultLast
			}
			_, snap, err := s.lookupForCaller(parent, p.ID, last)
			if errors.Is(err, errNoSpawn) {
				return ToolResult{}, s.noSpawnError(parent, p.ID, fmt.Sprintf("no spawn %q from this session (spawn_status with no id lists them)", p.ID), now)
			}
			if err != nil {
				return ToolResult{}, err
			}
			return TextResult(formatSpawnStatus(snap, now)), nil
		},
	}
}

func spawnState(snap SpawnSnapshot, now time.Time) string {
	resumed := ""
	if snap.Resumes > 0 {
		resumed = fmt.Sprintf(", resumed %d time(s) after a foci restart", snap.Resumes)
	}
	if snap.Queued {
		// #3235/#3244: started or resumed at the spawn limit; its run has
		// not begun.
		since := snap.QueuedSince
		if since.IsZero() {
			since = snap.Started
		}
		st := "queued " + spawnAge(now.Sub(since)) + ", waiting for a free spawn slot ([tools] max_concurrent_spawns)"
		if snap.Pending > 0 {
			st += fmt.Sprintf(", %d message(s) waiting", snap.Pending)
		}
		return st + resumed
	}
	if snap.Running && snap.UsagePaused {
		// #3381: the usage hold pauses it; nothing runs until it lifts.
		st := "paused by the usage hold until " + FormatUsageLift(snap.PauseLift)
		if !snap.PausedSince.IsZero() {
			st += ", paused " + spawnAge(now.Sub(snap.PausedSince))
		}
		st += ", started " + spawnAge(now.Sub(snap.Started)) + " ago"
		if snap.Pending > 0 {
			st += fmt.Sprintf(", %d message(s) waiting", snap.Pending)
		}
		if snap.Stopping {
			st += ", being stopped"
		}
		return st + resumed
	}
	if snap.Running {
		st := "running " + spawnAge(now.Sub(snap.Started))
		if snap.Awaiting != "" {
			// #2728: its turn ended; its result waits for this work.
			st += ", its turn ended and it waits on work it started in the background (" + snap.Awaiting + "); its result comes when that work ends"
		}
		if snap.Pending > 0 {
			st += fmt.Sprintf(", %d message(s) waiting", snap.Pending)
		}
		if snap.Stopping {
			st += ", being stopped"
		}
		return st + resumed
	}
	if snap.Stopping {
		// #3372: its run ended, its gentle stop still interrupts its backend.
		resumed += ", its backend still being stopped"
	}
	return fmt.Sprintf("%s %s ago%s", snap.Outcome, spawnAge(now.Sub(snap.Ended)), resumed)
}

// spawnKind describes how a spawn runs: its mode, whether it returns
// directly or runs in the background, and the agent it runs as when that is
// another one (#2662).
func spawnKind(sp SpawnSnapshot) string {
	parts := []string{}
	if sp.Mode != "" {
		parts = append(parts, sp.Mode)
	}
	if sp.Direct {
		parts = append(parts, "direct")
	} else {
		parts = append(parts, "background")
	}
	if sp.Agent != "" {
		parts = append(parts, "as "+sp.Agent)
	}
	return strings.Join(parts, ", ")
}

// spawnWhere is where a spawn runs, for listing: its branch, or nothing for a
// direct spawn (whose session the caller cannot reach).
func spawnWhere(sp SpawnSnapshot) string {
	if sp.BranchKey == "" {
		return ""
	}
	return "  branch " + sp.BranchKey
}

func formatSpawnList(spawns []SpawnSnapshot, dropped []droppedSpawn, now time.Time) string {
	note := formatDroppedSpawns(dropped, now) // #3217
	if len(spawns) == 0 {
		if note != "" {
			return "No spawns from this session are known now.\n\n" + note
		}
		return "No spawns from this session."
	}
	var b strings.Builder
	for _, sp := range spawns {
		fmt.Fprintf(&b, "%s  %s  %s  (%s)%s\n  %s\n", sp.ID, sp.Label(), spawnState(sp, now), spawnKind(sp), spawnWhere(sp), sp.Description)
	}
	if note != "" {
		b.WriteString("\n" + note)
	}
	return strings.TrimRight(b.String(), "\n")
}

func formatSpawnStatus(snap SpawnSnapshot, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Spawn %s: %s (%s)\n", snap.ID, spawnState(snap, now), spawnKind(snap))
	fmt.Fprintf(&b, "Name: %s\n", snap.Label())
	if snap.BranchKey != "" {
		fmt.Fprintf(&b, "Branch: %s\n", snap.BranchKey)
	}
	fmt.Fprintf(&b, "Task: %s\n", snap.Description)
	if len(snap.Log) == 0 {
		b.WriteString("\nNo activity yet.")
		return b.String()
	}
	fmt.Fprintf(&b, "\nLatest %d activity entr%s, oldest first:\n", len(snap.Log), map[bool]string{true: "y", false: "ies"}[len(snap.Log) == 1])
	for _, e := range snap.Log {
		fmt.Fprintf(&b, "\n[%s ago] %s: %s\n", spawnAge(now.Sub(e.At)), e.Kind, e.Text)
	}
	return strings.TrimRight(b.String(), "\n")
}

// FormatUsageLift renders when a usage hold lifts, as the hold's own notices
// do (agent.formatLift): local "Mon 2 Jan 15:04", or "the window resets"
// when no lift time is known (#3381).
func FormatUsageLift(t time.Time) string {
	if t.IsZero() {
		return "the window resets"
	}
	return t.Local().Format("Mon 2 Jan 15:04")
}

// spawnAge is a coarse duration: 42s, 3m10s, 2h05m.
func spawnAge(d time.Duration) string {
	d = d.Round(time.Second)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	default:
		return fmt.Sprintf("%dh%02dm", int(d.Hours()), int(d.Minutes())%60)
	}
}

// StopTool is spawn_stop (#2656): the caller stops one of its running spawns,
// of any mode, by id, or all of them. A background spawn then reports
// [SPAWN RESULT] stopped; a direct one's call returns as stopped. The stop is
// gentle (#3372); a second one of a spawn still being stopped kills it.
func (s *Spawner) StopTool() *Tool {
	return &Tool{
		Name:        "spawn_stop",
		ExecExport:  true,
		Positional:  []string{"id"},
		Description: "Stop one of your running spawns, of any mode, by its name or id: a background one reports [SPAWN RESULT] as stopped; one that returns directly ends its call as stopped. The stop is gentle: it drops the messages waiting for the spawn and interrupts it until it is idle, then ends it, and every process it started ends with it (its background shells, what they run, and their children); the output names them. A message it had already queued can still run a tool call before it is idle. A command the spawn started with shell_job runs in foci and is not ended: it passes to you, so spawn_stop stops it by its name. A second spawn_stop while it is still being stopped kills it, as spawn_kill does. spawn_status lists them, their names and their ids. id 'all' stops every running spawn of this session.",
		Parameters:  spawnStopParams,
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			id, err := spawnStopID(params)
			if err != nil {
				return ToolResult{}, err
			}
			return s.stop(SessionKeyFromContext(ctx), id, stopGentle)
		},
	}
}

// KillTool is spawn_kill (#3372): the caller ends one of its running spawns,
// or all of them, at once: its backend's process is killed (#3303), with its
// background shells and subagents, and the input it had not consumed is
// dropped. A background spawn then reports [SPAWN RESULT] stopped; a later
// spawn_send resumes its conversation.
func (s *Spawner) KillTool() *Tool {
	return &Tool{
		Name:        "spawn_kill",
		ExecExport:  true,
		Positional:  []string{"id"},
		Description: "Kill one of your running spawns, of any mode, by its name or id: its process ends at once, with its subagents and every process it started (its background shells, what they run, and their children; the output names them; not its shell_job commands), and the messages it had not taken are dropped. Use it when spawn_stop is not enough: the spawn must make no further tool call, or it is still running after a spawn_stop. A background one reports [SPAWN RESULT] as stopped, and spawn_send can resume it later. id 'all' kills every running spawn of this session.",
		Parameters:  spawnStopParams,
		Execute: func(ctx context.Context, params json.RawMessage) (ToolResult, error) {
			id, err := spawnStopID(params)
			if err != nil {
				return ToolResult{}, err
			}
			return s.stop(SessionKeyFromContext(ctx), id, stopKill)
		},
	}
}

// spawnStopParams are spawn_stop's and spawn_kill's parameters.
var spawnStopParams = json.RawMessage(`{
	"type": "object",
	"properties": {
		"id": {
			"type": "string",
			"description": "The spawn's name, or its id (spawn-...) or branch key, as spawn_status prints them (an id or branch key wins over a name it equals); 'all' for every running spawn of this session."
		}
	},
	"required": ["id"]
}`)

// spawnStopID is the spawn a spawn_stop or spawn_kill call names.
func spawnStopID(params json.RawMessage) (string, error) {
	p, err := UnmarshalParams[struct {
		ID string `json:"id"`
	}](params)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(p.ID)
	if id == "" {
		return "", fmt.Errorf("id is required: a spawn's name or id (spawn_status lists your spawns)")
	}
	return id, nil
}

// stop is spawn_stop (mode stopGentle) and spawn_kill (stopKill).
func (s *Spawner) stop(caller, id string, mode stopMode) (ToolResult, error) {
	tr := s.deps.Tracker
	by, verb := stoppedBySpawnStop, "stop"
	if mode == stopKill {
		by, verb = stoppedBySpawnKill, "kill"
	}
	if id == "all" {
		// Named before the stop, while they run (#3401).
		var notes strings.Builder
		for _, info := range tr.stoppable(caller) {
			notes.WriteString(s.stopProcessNote(info, "when it ends"))
		}
		n := tr.stopAll(caller, by, mode) // the ones it owns now, handed over included (#3206)
		if n == 0 {
			return TextResult(fmt.Sprintf("No running spawns to %s.", verb)), nil
		}
		if mode == stopKill {
			return TextResult(fmt.Sprintf("Killing %d spawn(s): their processes end now, with every process they started.%s", n, notes.String())), nil
		}
		return TextResult(fmt.Sprintf("Stopping %d spawn(s): each is interrupted until idle (one already being stopped is killed), then ends with every process it started.%s", n, notes.String())), nil
	}
	parent, snap, err := s.lookupForCaller(caller, id, 0)
	if errors.Is(err, errNoSpawn) {
		return ToolResult{}, s.noSpawnError(caller, id, fmt.Sprintf("no spawn %q from this session (spawn_status lists them)", id), time.Now())
	}
	if err != nil {
		return ToolResult{}, err
	}
	// Named before the stop, while they run (#3401).
	procs := s.stopProcessNote(snap.RunningSpawn, "now")
	if mode == stopGentle && !snap.Stopping {
		procs = s.stopProcessNote(snap.RunningSpawn, "once it is idle")
	}
	_, act := tr.stopOne(parent, snap.ID, mode)
	switch {
	case act == stopNone:
		return TextResult(fmt.Sprintf("Spawn %s is not running (%s).", snap.ID, spawnState(snap, time.Now()))), nil
	case act == stopKilled && mode == stopGentle:
		// Stopped already, and still being stopped (#3166): a second
		// stop kills it (#3372).
		return TextResult(fmt.Sprintf("Spawn %s was already being stopped (%s): killed it, ending its process now, with every process it started.%s", snap.ID, spawnState(snap, time.Now()), procs)), nil
	}
	end := "its [SPAWN RESULT] will say it was stopped."
	if snap.Direct && snap.Resumes == 0 {
		end = "its call returns as stopped."
	}
	if act == stopKilled {
		return TextResult(fmt.Sprintf("Killing spawn %s: its process ends now, with every process it started; %s%s", snap.ID, end, procs)), nil
	}
	return TextResult(fmt.Sprintf("Stopping spawn %s: it is interrupted until idle, then it ends with every process it started; %s spawn_kill ends it at once.%s", snap.ID, end, procs)), nil
}
