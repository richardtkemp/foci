//go:build !darwin

package peercred

import (
	"errors"
	"net"
)

// PeerIdentity is macOS-only (#3597): the pid-version comes from the audit
// token, which Linux has no equivalent of. The caller gates on
// runtime.GOOS == "darwin"; this stub keeps other builds compiling.
func PeerIdentity(_ *net.UnixConn) (pid int, ver uint32, err error) {
	return 0, 0, errors.New("peercred: PeerIdentity is only for macOS")
}
