package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"

	"foci/internal/procinfo"
)

const (
	testUID, testGID = 501, 400
	normalGID        = 20 // what a dropped foci-gw and the agents carry
)

func testRegistrar(t *testing.T) *registrar {
	return newRegistrar(testUID, testGID, filepath.Join(t.TempDir(), registeredFile))
}

// child starts a process that runs until the test, or stop, ends it.
func child(t *testing.T) (pid int, stop func()) {
	t.Helper()
	cmd := exec.Command("sleep", "600") //nolint:forbidigo // test helper child
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	stop = sync.OnceFunc(func() { _ = cmd.Process.Kill(); _ = cmd.Wait() })
	t.Cleanup(stop)
	return cmd.Process.Pid, stop
}

// The registrar records one genuine gateway and serves only it. These are real
// processes, looked up in the real way (#3597).
func TestRegistrar(t *testing.T) {
	r := testRegistrar(t)
	first, stopFirst := child(t)
	second, _ := child(t)

	if r.authorized(first, 5) {
		t.Fatal("authorized before registration")
	}
	// Only the set-group-id binary carries the marker group (#3579).
	if err := r.register(first, 5, normalGID); err == nil {
		t.Fatal("a register with the normal group was accepted")
	}
	if err := r.register(first, 5, testGID); err != nil {
		t.Fatalf("first register: %v", err)
	}
	if !r.authorized(first, 5) {
		t.Fatal("the registered gateway is not authorized")
	}
	if r.authorized(second, 5) || r.authorized(first, 6) {
		t.Fatal("another pid or version was authorized")
	}
	if err := r.register(second, 9, testGID); err == nil {
		t.Fatal("a second registration was accepted while the first gateway runs")
	}
	if err := r.register(first, 5, testGID); err != nil {
		t.Fatalf("the same gateway again: %v", err)
	}

	// A helper restart: a new registrar serves the same gateway.
	r = newRegistrar(testUID, testGID, r.file)
	if !r.authorized(first, 5) {
		t.Fatal("a restarted helper lost the registration")
	}

	stopFirst()
	if err := r.register(second, 9, testGID); err != nil {
		t.Fatalf("register after the old gateway ended: %v", err)
	}
	if !r.authorized(second, 9) || r.authorized(first, 5) {
		t.Fatal("the new registration did not replace the old one")
	}
	// A second run of a program under the same pid replaces the first.
	if err := r.register(second, 10, testGID); err != nil || !r.authorized(second, 10) || r.authorized(second, 9) {
		t.Fatalf("the same pid with a new version: %v", err)
	}
}

// The helper's user is not foci's. A registered gateway of another user holds
// its place while it runs; pid 1 stands in for it.
func TestRegistrarSeesOtherUsers(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root may signal and read every process")
	}
	r := testRegistrar(t)
	if err := r.register(1, 5, testGID); err != nil {
		t.Fatal(err)
	}
	pid, _ := child(t)
	if err := r.register(pid, 9, testGID); err == nil {
		t.Fatal("a second gateway took the place of a running one of another user")
	}

	// The recorded gateway is gone and its number now names another process: it
	// holds no place, and it is not the gateway even with the same version, which
	// a reboot makes possible.
	start, err := procinfo.StartStamp(1)
	if err != nil {
		t.Fatal(err)
	}
	if err := r.write(regID{Pid: 1, Ver: 5, Start: start + 1}); err != nil {
		t.Fatal(err)
	}
	if r.authorized(1, 5) {
		t.Fatal("a later process with the same pid and version was authorized")
	}
	if err := r.register(pid, 9, testGID); err != nil {
		t.Fatalf("a reused pid kept the gateway out: %v", err)
	}
}

// Of several gateways that register at once, one is recorded.
func TestRegistrarTakesOneAtOnce(t *testing.T) {
	var pids []int
	for range 8 {
		pid, _ := child(t)
		pids = append(pids, pid)
	}
	for range 50 {
		r := testRegistrar(t)
		var wg sync.WaitGroup
		var mu sync.Mutex
		var took []int
		start := make(chan struct{})
		for _, pid := range pids {
			wg.Go(func() {
				<-start
				if r.register(pid, 5, testGID) == nil {
					mu.Lock()
					took = append(took, pid)
					mu.Unlock()
				}
			})
		}
		close(start)
		wg.Wait()
		if len(took) != 1 || !r.authorized(took[0], 5) {
			t.Fatalf("registered at once: %v, want one, and that one recorded", took)
		}
	}
}

// A -caller that is written wrongly stops the helper: it must not fall back to
// serving every program.
func TestGatekeeperOption(t *testing.T) {
	o := options{listen: "/s", client: testUID}
	if gk, err := gatekeeper(o, "/state"); gk != nil || err != nil {
		t.Errorf("no -caller: %v, %v; want an untyped nil", gk, err)
	}
	o.remember = true
	if _, err := gatekeeper(o, "/state"); err == nil {
		t.Error("logins are remembered while every program is served")
	}
	o.caller = "group:400"
	if gk, err := gatekeeper(o, "/state"); gk == nil || err != nil {
		t.Errorf("group:400: %v, %v", gk, err)
	}
	for _, s := range []string{"400", "group", "group:", "group:x", "group:-1", "user:1", "program:/usr/bin/true"} {
		o.caller = s
		if _, err := gatekeeper(o, "/state"); err == nil {
			t.Errorf("%q was taken", s)
		}
	}
	if _, err := gatekeeper(options{listen: "/s", client: testUID, caller: "group:400"}, "/state"); err == nil {
		t.Error("-caller without -remember was taken")
	}
	// Linux: systemd's socket is closed to agents.
	if gk, err := gatekeeper(options{client: -1, remember: true}, "/state"); gk != nil || err != nil {
		t.Errorf("systemd's socket: %v, %v", gk, err)
	}
	if _, err := gatekeeper(options{client: -1, caller: "group:400"}, "/state"); err == nil {
		t.Error("-caller without -listen was taken")
	}
}
