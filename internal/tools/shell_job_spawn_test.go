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
	if l := h.s.deps.Tracker.Running(h.parentKey); len(l) != 1 || l[0].Mode != spawnModeShell {
		t.Fatalf("the spawn's running jobs after its stop = %+v, want the shell job", l)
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
