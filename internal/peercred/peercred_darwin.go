//go:build darwin

package peercred

import (
	"errors"
	"net"

	"golang.org/x/sys/unix"
)

// UID returns the UID of the process on the other end of conn. macOS has no
// SO_PEERCRED; its equivalent is the LOCAL_PEERCRED option at level SOL_LOCAL,
// which returns an xucred holding the peer's effective UID at connect time.
func UID(conn *net.UnixConn) (uint32, error) {
	cred, err := xucred(conn)
	if err != nil {
		return 0, err
	}
	return cred.Uid, nil
}

// GID returns the effective group of the process that made the connection, as
// it was then.
func GID(conn *net.UnixConn) (uint32, error) {
	cred, err := xucred(conn)
	if err != nil {
		return 0, err
	}
	if cred.Ngroups < 1 {
		return 0, errors.New("peercred: the peer has no group")
	}
	return cred.Groups[0], nil
}

func xucred(conn *net.UnixConn) (*unix.Xucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *unix.Xucred
	var credErr error
	controlErr := raw.Control(func(fd uintptr) {
		cred, credErr = unix.GetsockoptXucred(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERCRED)
	})
	if controlErr != nil {
		return nil, controlErr
	}
	return cred, credErr
}

// PID returns the process id of the peer connected on conn (LOCAL_PEERPID):
// the process that made the connection.
func PID(conn *net.UnixConn) (int, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return 0, err
	}
	var pid int
	var pidErr error
	controlErr := raw.Control(func(fd uintptr) {
		pid, pidErr = unix.GetsockoptInt(int(fd), unix.SOL_LOCAL, unix.LOCAL_PEERPID)
	})
	if controlErr != nil {
		return 0, controlErr
	}
	if pidErr != nil {
		return 0, pidErr
	}
	return pid, nil
}
