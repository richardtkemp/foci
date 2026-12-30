//go:build linux

package peercred

import (
	"net"
	"syscall"
)

// UID returns the UID of the process on the other end of conn using SO_PEERCRED.
func UID(conn *net.UnixConn) (uint32, error) {
	cred, err := ucred(conn)
	if err != nil {
		return 0, err
	}
	return cred.Uid, nil
}

// GID returns the effective group of the process that made the connection, as
// it was then.
func GID(conn *net.UnixConn) (uint32, error) {
	cred, err := ucred(conn)
	if err != nil {
		return 0, err
	}
	return cred.Gid, nil
}

// PID returns the process id of the peer connected on conn (SO_PEERCRED):
// the process that made the connection.
func PID(conn *net.UnixConn) (int, error) {
	cred, err := ucred(conn)
	if err != nil {
		return 0, err
	}
	return int(cred.Pid), nil
}

func ucred(conn *net.UnixConn) (*syscall.Ucred, error) {
	raw, err := conn.SyscallConn()
	if err != nil {
		return nil, err
	}
	var cred *syscall.Ucred
	var credErr error
	controlErr := raw.Control(func(fd uintptr) {
		cred, credErr = syscall.GetsockoptUcred(int(fd), syscall.SOL_SOCKET, syscall.SO_PEERCRED)
	})
	if controlErr != nil {
		return nil, controlErr
	}
	return cred, credErr
}
