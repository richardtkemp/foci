package main

import (
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Started by hand, it refuses instead of running without its private directory
// or its guarded socket.
func TestRunNeedsItsService(t *testing.T) {
	o := options{bw: "/usr/bin/bw", client: -1}
	t.Setenv("STATE_DIRECTORY", "")
	if err := run(o); err == nil || !strings.Contains(err.Error(), "STATE_DIRECTORY") {
		t.Errorf("run with no state directory: %v", err)
	}
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	if err := run(o); err == nil || !strings.Contains(err.Error(), "socket") {
		t.Errorf("run with no socket: %v", err)
	}
	o.listen = filepath.Join(t.TempDir(), "s")
	if err := run(o); err == nil || !strings.Contains(err.Error(), "-client") {
		t.Errorf("run with a socket for everyone: %v", err)
	}
}

// The helper's own socket serves one user, whoever can open it, and takes the
// place of one that a killed helper left behind.
func TestOwnListener(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s")
	served := func(uid int) bool {
		t.Helper()
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		l, err := ownListener(path, uid)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = l.Close() }()
		go func() {
			for {
				c, err := l.Accept()
				if err != nil {
					return
				}
				_, _ = c.Write([]byte("ok"))
				_ = c.Close()
			}
		}()
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != 0o666 {
			t.Fatalf("socket: %v, %v", st, err)
		}
		c, err := net.Dial("unix", path)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		b, _ := io.ReadAll(c)
		return string(b) == "ok"
	}
	if !served(os.Getuid()) {
		t.Error("the user is refused")
	}
	if served(os.Getuid() + 1) {
		t.Error("another user is served")
	}
}
