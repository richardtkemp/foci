//go:build !darwin

package peercred

import "errors"

// DropGroupForGood is macOS-only (#3597). On Linux the gateway keeps the
// security group for itself and drops it from children per-spawn (internal/procx
// with CAP_SETGID), so this whole-process drop is neither used nor wanted. The
// caller gates on runtime.GOOS == "darwin"; this stub only keeps other builds
// compiling and never runs.
func DropGroupForGood(gid uint32) error {
	return errors.New("peercred: DropGroupForGood is only for macOS")
}
