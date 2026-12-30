package peercred

import (
	"net"
	"syscall"
	"unsafe"
)

const (
	solLocal       = 0     // SOL_LOCAL (sys/un.h)
	localPeerToken = 0x006 // LOCAL_PEERTOKEN: the peer's audit token
)

// PeerIdentity returns the pid and pid-version of the process on the other end
// of conn, from the kernel's audit token (LOCAL_PEERTOKEN; #3597). audit_token_t
// is eight uint32; libbsm documents val[5]=pid and val[7]=pidversion.
//
// The pid-version names one run of one program image: it changes at each exec
// (so a different program on the same pid differs) and is a monotonic counter
// (so a reused pid differs from the original). Tested on the work Mac.
//
// The token reflects the process that LAST used the socket, not the one that
// connected, so the caller must read it when it handles the request: then a
// socket handed to or inherited by another process shows that process, not the
// one that opened it.
func PeerIdentity(conn *net.UnixConn) (pid int, ver uint32, err error) {
	raw, e := conn.SyscallConn()
	if e != nil {
		return 0, 0, e
	}
	var tok [8]uint32
	var cerr error
	ce := raw.Control(func(fd uintptr) {
		n := uint32(unsafe.Sizeof(tok))
		_, _, errno := syscall.Syscall6(syscall.SYS_GETSOCKOPT, fd, solLocal, localPeerToken,
			uintptr(unsafe.Pointer(&tok[0])), uintptr(unsafe.Pointer(&n)), 0)
		if errno != 0 {
			cerr = errno
		}
	})
	if ce != nil {
		return 0, 0, ce
	}
	if cerr != nil {
		return 0, 0, cerr
	}
	return int(tok[5]), tok[7], nil
}
