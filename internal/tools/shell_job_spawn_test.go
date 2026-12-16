package tools

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"foci/internal/usercmd"
)

// #3401 (Dick 2026-12-16 16:54: "spawns to get access to foci_shell_job and
// instruction on when to use it"): a stop ends every process a spawn started,
// so a command that must outlive the spawn runs as its shell job, in foci.
// Its result follows the #3163 rules for a spawn's child: folded into the
// spawn's run while it goes on, resuming the spawn once its run has ended,
// and passed up to the spawn's own spawner once the spawn was stopped.

// newShellJobWakeHarness is a wake harness (wakeGrandparent spawns the parent
// spawn) whose spawner runs shell jobs through a fake env. The parent's first
// turn holds until its gate is closed, so a test calls shell_job inside it.
func newShellJobWakeHarness(t *testing.T) (*wakeHarness, *fakeShellJobs) {
	t.Helper()
	agent := newTreeAgent()
	agent.parentGate = make(chan struct{})
	h := newWakeHarnessWith(t, 0, agent)
	jobs := newFakeShellJobs(ShellJobAllow)
	jobs.runGate = make(chan usercmd.Result, 1)
	h.s.deps.ShellJobs = jobs.env
	<-h.agent.parentTurnCh
	return h, jobs
}

// shellJob calls shell_job from session key.
func shellJobFrom(t *testing.T, s *Spawner, key, name, command string) (string, error) {
	t.Helper()
	raw, _ := json.Marshal(map[string]string{"name": name, "command": command})
	res, err := s.ShellJobTool().Execute(WithSessionKey(t.Context(), key), raw)
	if err != nil {
		return "", err
	}
	return res.Text, nil
}

// A background spawn may start a shell job. When the spawn's run has ended
// before the job does, the job's result resumes the spawn, whose new result
// reaches its own spawner.
func TestShellJob_FromBackgroundSpawnWakesItsEndedRun(t *testing.T) {
	t.Parallel()
	h, jobs := newShellJobWakeHarness(t)
	txt, err := shellJobFrom(t, h.s, h.parentKey, "night", "./night.sh")
	if err != nil {
		t.Fatalf("shell_job from a background spawn: %v", err)
	}
	if !strings.Contains(txt, "Shell job started") {
		t.Fatalf("shell_job output = %q", txt)
	}
	if got := jobs.nextRun(t); got != "./night.sh" {
		t.Fatalf("ran %q", got)
	}
	close(h.agent.parentGate)
	h.waitParentEnded(t)

	jobs.runGate <- usercmd.Result{State: usercmd.StateExited, Output: "night done\n"}
	d := h.next(t, "the woken parent's result")
	if d.session != wakeGrandparent {
		t.Fatalf("delivery went to %q (%q), want the grandparent", d.session, d.msg)
	}
	for _, want := range []string{"[SYSTEM: RESUMED BY YOUR SPAWN]", "Shell job night", "night done"} {
		if !strings.Contains(d.msg, want) {
			t.Errorf("the parent's second result lacks %q:\n%s", want, d.msg)
		}
	}
}

// A spawn's shell job outlives a stop of the spawn: the job is not cancelled,
// and its result goes to the stopped spawn's own spawner, headed by the
// pass-up note; the stopped spawn is not woken.
func TestShellJob_OutlivesItsStoppedSpawn(t *testing.T) {
	t.Parallel()
	h, jobs := newShellJobWakeHarness(t)
	if _, err := shellJobFrom(t, h.s, h.parentKey, "night", "./night.sh"); err != nil {
		t.Fatalf("shell_job from a background spawn: %v", err)
	}
	jobs.nextRun(t)
	parentID := h.s.deps.Tracker.List(wakeGrandparent)[0].ID
	gctx := WithSessionKey(t.Context(), wakeGrandparent)
	if _, err := h.s.StopTool().Execute(gctx, json.RawMessage(`{"id":"`+parentID+`"}`)); err != nil {
		t.Fatal(err)
	}
	if d := h.next(t, "the stopped parent's result"); d.session != wakeGrandparent || !strings.Contains(d.msg, "was stopped by") {
		t.Fatalf("first delivery = %q to %q, want the parent's stopped [SPAWN RESULT]", d.msg, d.session)
	}
	// The job still runs: the stop did not reach it.
	select {
	case d := <-h.delivered:
		t.Fatalf("a delivery before the job ended (was the job stopped with its spawn?): %q to %q", d.msg, d.session)
	case <-time.After(200 * time.Millisecond):
	}
	if l := runningShellJobs(h.s.deps.Tracker, wakeGrandparent); len(l) != 1 {
		t.Fatalf("the spawner's running jobs after the spawn's stop = %+v, want the shell job, handed over", l)
	}

	jobs.runGate <- usercmd.Result{State: usercmd.StateExited, Output: "night done\n"}
	d := h.next(t, "the job's result, passed up")
	if d.session != wakeGrandparent {
		t.Fatalf("delivery went to %q (%q), want the grandparent", d.session, d.msg)
	}
	for _, want := range []string{"[FROM A SPAWN OF YOUR STOPPED SPAWN]", parentID, "Shell job night", "exited with status 0", "night done"} {
		if !strings.Contains(d.msg, want) {
			t.Errorf("the passed-up result lacks %q:\n%s", want, d.msg)
		}
	}
	if in := h.agent.allParentInput(); strings.Contains(in, "RESUMED BY YOUR SPAWN") {
		t.Errorf("the stopped parent was woken; its input:\n%s", in)
	}
}

// Outside a spawn or a depth leaf (a chat), and in a foreground spawn (its
// result would reach a call that has ended, #3081), shell_job is refused and
// nothing runs.
func TestShellJob_RefusedOutsideBackgroundSpawn(t *testing.T) {
	t.Parallel()
	h, jobs := newShellJobWakeHarness(t)
	defer close(h.agent.parentGate)
	if _, err := shellJobFrom(t, h.s, wakeGrandparent, "x", "echo hi"); err == nil || !strings.Contains(err.Error(), "only inside a background spawn or a depth leaf") {
		t.Fatalf("from a chat: err = %v, want the refusal", err)
	}
	const direct = "wake/imain/direct-3401"
	directSpawnBatches.Store(direct, spawnLink{parent: wakeGrandparent, id: "s-direct"})
	defer directSpawnBatches.Delete(direct)
	if _, err := shellJobFrom(t, h.s, direct, "x", "echo hi"); err == nil || !strings.Contains(err.Error(), "foreground spawn") {
		t.Fatalf("from a foreground spawn: err = %v, want the refusal", err)
	}
	if r := jobs.ran(); len(r) != 0 {
		t.Fatalf("ran %v", r)
	}
}

// runningShellJobs is the running shell jobs session owns now.
func runningShellJobs(tr *SpawnTracker, session string) []RunningSpawn {
	var out []RunningSpawn
	for _, r := range tr.Running(session) {
		if r.Mode == spawnModeShell {
			out = append(out, r)
		}
	}
	return out
}

// #3401 (Dick 2026-12-16 20:47, "Hand job to spawner"): after its spawn is
// stopped, a shell job moves to the spawn's spawner, as the depth handover
// does (#3206): listed in its spawn_status and the [running] line, shown in
// its chat in the app, and stoppable by its spawn_stop. While the spawn runs,
// the job is the spawn's.
func TestShellJob_HandedToSpawnerWhenSpawnStopped(t *testing.T) {
	t.Parallel()
	h, jobs := newShellJobWakeHarness(t)
	obs := &ownerEventObserver{}
	h.s.deps.Observer = ownedObserver{inner: obs, t: h.s.deps.Tracker}
	if _, err := shellJobFrom(t, h.s, h.parentKey, "night", "./night.sh"); err != nil {
		t.Fatalf("shell_job from a background spawn: %v", err)
	}
	jobs.nextRun(t)
	tr := h.s.deps.Tracker
	job := runningShellJobs(tr, h.parentKey)
	if len(job) != 1 {
		t.Fatalf("the spawn's running jobs while it runs = %+v, want the shell job", tr.Running(h.parentKey))
	}
	jobID := job[0].ID
	if l := runningShellJobs(tr, wakeGrandparent); len(l) != 0 {
		t.Fatalf("the spawner owns %+v while its spawn runs, want none", l)
	}

	parentID := tr.List(wakeGrandparent)[0].ID
	gctx := WithSessionKey(t.Context(), wakeGrandparent)
	if _, err := h.s.StopTool().Execute(gctx, json.RawMessage(`{"id":"`+parentID+`"}`)); err != nil {
		t.Fatal(err)
	}
	if d := h.next(t, "the stopped parent's result"); d.session != wakeGrandparent || !strings.Contains(d.msg, "was stopped by") {
		t.Fatalf("first delivery = %q to %q, want the parent's stopped [SPAWN RESULT]", d.msg, d.session)
	}
	if l := runningShellJobs(tr, wakeGrandparent); len(l) != 1 || l[0].ID != jobID {
		t.Fatalf("the spawner's running jobs after the spawn's stop = %+v, want job %s", l, jobID)
	}
	if l := runningShellJobs(tr, h.parentKey); len(l) != 0 {
		t.Fatalf("the stopped spawn still owns %+v", l)
	}
	st, err := h.s.StatusTool().Execute(gctx, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(st.Text, jobID) || !strings.Contains(st.Text, "parent1") {
		t.Errorf("the spawner's spawn_status lacks the handed-over job %s and where it came from:\n%s", jobID, st.Text)
	}
	// The app: its entry leaves the spawn's session for the spawner's chat.
	if got := eventsFor(obs.snapshot(), "started", jobID); len(got) != 2 || !strings.HasPrefix(got[0], h.parentKey+" ") || !strings.HasPrefix(got[1], wakeGrandparent+" ") {
		t.Errorf("started events of the job = %q, want the spawn's, then the spawner's", got)
	}
	if got := eventsFor(obs.snapshot(), "ended", jobID); len(got) != 1 || got[0] != h.parentKey {
		t.Errorf("ended events of the job = %q, want its entry closed in the spawn's session", got)
	}

	// The spawner stops it by name.
	if _, err := h.s.StopTool().Execute(gctx, json.RawMessage(`{"id":"night"}`)); err != nil {
		t.Fatalf("spawn_stop of the handed-over job by the spawner: %v", err)
	}
	d := h.next(t, "the stopped job's result")
	if d.session != wakeGrandparent {
		t.Fatalf("delivery went to %q (%q), want the grandparent", d.session, d.msg)
	}
	for _, want := range []string{"Shell job night", "was stopped by"} {
		if !strings.Contains(d.msg, want) {
			t.Errorf("the stopped job's result lacks %q:\n%s", want, d.msg)
		}
	}
	if got := eventsFor(obs.snapshot(), "ended", jobID); len(got) != 2 || got[1] != wakeGrandparent {
		t.Errorf("ended events of the job = %q, want its end shown in the spawner's chat", got)
	}
}

// #3401: after its spawn's run ends, a shell job moves to the spawner too,
// and stays there when a spawn_send runs the spawn again (the handover is one
// way, as a depth handover is). The spawner's /stop stops it; its result
// still resumes the ended spawn (#3163, accepted by Dick 2026-12-16 20:47).
func TestShellJob_HandedToSpawnerWhenSpawnEnds(t *testing.T) {
	t.Parallel()
	h, jobs := newShellJobWakeHarness(t)
	if _, err := shellJobFrom(t, h.s, h.parentKey, "night", "./night.sh"); err != nil {
		t.Fatalf("shell_job from a background spawn: %v", err)
	}
	jobs.nextRun(t)
	close(h.agent.parentGate)
	h.waitParentEnded(t)
	tr := h.s.deps.Tracker
	if l := runningShellJobs(tr, wakeGrandparent); len(l) != 1 {
		t.Fatalf("the spawner's running jobs after its spawn ended = %+v, want the shell job", tr.Running(wakeGrandparent))
	}

	gctx := WithSessionKey(t.Context(), wakeGrandparent)
	if _, err := h.s.SendTool().Execute(gctx, json.RawMessage(`{"id":"parent1","message":"one more row"}`)); err != nil {
		t.Fatal(err)
	}
	if d := h.next(t, "the resumed parent's result"); d.session != wakeGrandparent || !strings.Contains(d.msg, "one more row") {
		t.Fatalf("delivery = %q to %q, want the resumed parent's result", d.msg, d.session)
	}
	if l := runningShellJobs(tr, wakeGrandparent); len(l) != 1 {
		t.Fatalf("the spawner's running jobs after the spawn ran again = %+v, want the shell job still", tr.Running(wakeGrandparent))
	}
	if l := runningShellJobs(tr, h.parentKey); len(l) != 0 {
		t.Fatalf("the job went back to the spawn: %+v", l)
	}

	if n := tr.Stop(wakeGrandparent); n != 1 {
		t.Fatalf("the spawner's /stop stopped %d, want the job", n)
	}
	d := h.next(t, "the woken parent's result")
	if d.session != wakeGrandparent {
		t.Fatalf("delivery went to %q (%q), want the grandparent", d.session, d.msg)
	}
	for _, want := range []string{"[SYSTEM: RESUMED BY YOUR SPAWN]", "Shell job night", "was stopped by the user"} {
		if !strings.Contains(d.msg, want) {
			t.Errorf("the parent's result lacks %q:\n%s", want, d.msg)
		}
	}
}

// #3401: the handover is persisted with the job, so a restart that reports
// the job lost lists it, and its record, under the spawner still.
func TestShellJob_HandoverSurvivesRestart(t *testing.T) {
	t.Parallel()
	const branch = wakeGrandparent + "/b1001"
	job := &trackedSpawn{
		info:    RunningSpawn{ID: "spawn-job1", Name: "night", Mode: spawnModeShell, Started: time.Now()},
		running: true, prompt: "./night.sh",
		handedTo: wakeGrandparent, handedFrom: "your spawn parent1 (spawn-p1)",
	}
	rec := job.record(branch, false)
	if rec == nil || rec.HandedTo != wakeGrandparent || rec.HandedFrom == "" {
		t.Fatalf("record = %+v, want the handover in it", rec)
	}
	tr := NewSpawnTracker()
	tr.adopt(*rec, false, "lost", func() {})
	l := tr.List(wakeGrandparent)
	if len(l) != 1 || l[0].ID != "spawn-job1" || l[0].Via != "your spawn parent1 (spawn-p1)" {
		t.Fatalf("the spawner's list after a restart = %+v, want the handed-over job with where it came from", l)
	}
	if l := tr.List(branch); len(l) != 0 {
		t.Fatalf("the spawn's list after a restart = %+v, want none", l)
	}
}
