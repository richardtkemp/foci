package peercred

import (
	"fmt"
	"syscall"
)

// DropGroupForGood drops group gid from this process's real, effective and
// saved group ids, so that neither this process nor any child it later starts
// can get it back (#3597). It is for macOS, where there is no per-child group
// drop (setgroups is EPERM for non-root and is not a boundary anyway): the only
// way to keep the marker group away from agents is for foci-gw to hold it only
// to register with the Bitwarden helper and then shed it entirely.
//
// It fails closed: if the group can still be regained after the drop, it
// returns an error and the caller must not proceed as if isolated.
//
// Tested on the work Mac (#3597, notes): setregid(real,real) drops the saved
// gid process-wide (all threads), a non-setgid child then has only the normal
// group, and a later setegid(gid) is refused.
func DropGroupForGood(gid uint32) error {
	real := syscall.Getgid()
	if uint32(real) == gid { //nolint:gosec // G115: a gid from the kernel
		return fmt.Errorf("peercred: the real group is already %d: foci-gw must not run with the marker group as its real group", gid)
	}
	if err := syscall.Setregid(real, real); err != nil {
		return fmt.Errorf("peercred: setregid(%d,%d): %w", real, real, err)
	}
	// Prove the saved gid is gone: a raise back to gid must now be refused.
	if err := syscall.Setegid(int(gid)); err == nil { //nolint:gosec // G115: a gid
		_ = syscall.Setegid(real) // put it back before failing, to leave a known state
		return fmt.Errorf("peercred: the group %d could still be regained after the drop; not isolated", gid)
	}
	if syscall.Getegid() != real || syscall.Getgid() != real {
		return fmt.Errorf("peercred: after the drop the group is egid=%d rgid=%d, not %d", syscall.Getegid(), syscall.Getgid(), real)
	}
	return nil
}
