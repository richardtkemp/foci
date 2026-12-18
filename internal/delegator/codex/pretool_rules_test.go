package codex

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"foci/internal/delegator"
	"foci/internal/delegator/pretool"
)

// envRecordingAppServer wraps the stub app-server in a script that first
// records the rules variable it was started with, so a test can see what the
// hook (a child of the app-server, which inherits its env) would receive.
func envRecordingAppServer(t *testing.T) (bin, envFile string) {
	t.Helper()
	stub, _ := stubAppServer(t)
	dir := t.TempDir()
	envFile = filepath.Join(dir, "rules.env")
	bin = filepath.Join(dir, "codex")
	script := "#!/bin/sh\nprintf '%s' \"$" + rulesEnv + "\" > '" + envFile + "'\nexec '" + stub + "' \"$@\"\n"
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return bin, envFile
}

// The codex app-server is launched with the agent's pretool rule set on its
// environment, where codex hands it to foci-codex-hook, which denies a
// matching call with the rule's reason (proved in cmd/foci-codex-hook and
// live against codex-cli 0.169.0, #3491). This is the pretool_rules proof.
func TestLaunch_PassesPreToolRulesToHookEnv(t *testing.T) {
	bin, envFile := envRecordingAppServer(t)
	rules, skipped := pretool.Resolve(pretool.Defaults, []pretool.Rule{
		{Name: "no_rm", Tool: "Bash", Command: pretool.Patterns{`rm( |$)`}, Action: pretool.ActionDeny, Reason: "use trash"},
	})
	if len(skipped) > 0 {
		t.Fatalf("skipped: %v", skipped)
	}
	be, err := newFromConfig(map[string]any{"binary": bin})
	if err != nil {
		t.Fatal(err)
	}
	b := be.(*Backend)
	b.SetHostHooks(delegator.HostHooks{PreToolRules: func() []pretool.Rule { return rules }})
	if err := b.Start(context.Background(), delegator.StartOptions{AgentID: "pretool-" + t.Name(), SessionKey: "codex/pretool", WorkDir: t.TempDir()}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = b.Close() })

	var raw []byte
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		if raw, err = os.ReadFile(envFile); err == nil && len(raw) > 0 {
			break
		}
	}
	got, err := pretool.Decode(string(raw))
	if err != nil {
		t.Fatalf("app-server env %s=%q: %v", rulesEnv, raw, err)
	}
	if len(got) != len(rules) {
		t.Fatalf("app-server got %d rules, want %d", len(got), len(rules))
	}
	if res := pretool.Match(got, pretool.Call{Tool: "Bash", Input: []byte(`{"command":"rm -rf x"}`)}); res.Rule == nil || res.Rule.Name != "no_rm" {
		t.Errorf("decoded rules do not deny rm: %+v", res.Rule)
	}
}

// A rule edit restarts an idle, hooked app-server at the next Start, so the
// edit reaches the agent's codex sessions as it reaches its next Claude Code
// session; an unchanged set leaves it alone.
func TestRecycle_OnPreToolRuleEdit(t *testing.T) {
	u := newUpgradableCodex(t)
	rules := []pretool.Rule{{Name: "a", Tool: "Bash", Action: pretool.ActionDeny, Reason: "r"}}
	b := u.newBackend(t)
	b.SetHostHooks(delegator.HostHooks{PreToolRules: func() []pretool.Rule { return rules }})
	agent := "pretool-recycle-" + t.Name()
	u.startSession(t, b, agent, "codex/a")
	// The stub cannot answer the hook trust probe, so mark the launch hooked
	// as it is against a real codex.
	b.mu.Lock()
	b.launchHooked = true
	b.mu.Unlock()

	if recycleNow(b) {
		t.Fatal("recycled with unchanged rules")
	}
	rules = append(rules, pretool.Rule{Name: "b", Tool: "Bash", Action: pretool.ActionDeny, Reason: "r"})
	unlock := acquireLocks.Lock(agent)
	stale := b.recycleIfStaleLocked(false)
	unlock()
	if stale {
		t.Fatal("the periodic binary check (rules=false) recycled on a rule edit")
	}
	if !recycleNow(b) {
		t.Fatal("a rule edit did not recycle the idle app-server")
	}
	if b.IsRunning() {
		t.Error("retired app-server still reports running")
	}
}
