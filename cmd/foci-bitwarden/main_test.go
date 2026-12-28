package main

import (
	"strings"
	"testing"
)

// Started by hand, it refuses instead of running without its private directory
// or its guarded socket.
func TestRunNeedsSystemd(t *testing.T) {
	t.Setenv("STATE_DIRECTORY", "")
	if err := run("/usr/bin/bw"); err == nil || !strings.Contains(err.Error(), "STATE_DIRECTORY") {
		t.Errorf("run with no state directory: %v", err)
	}
	t.Setenv("STATE_DIRECTORY", t.TempDir())
	if err := run("/usr/bin/bw"); err == nil || !strings.Contains(err.Error(), "socket") {
		t.Errorf("run with no socket: %v", err)
	}
}
