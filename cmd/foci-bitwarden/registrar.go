package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"foci/internal/bitwarden/helper"
	"foci/internal/peercred"
	"foci/internal/procinfo"
)

// registrar is the macOS gatekeeper for the helper socket (#3597). On macOS
// foci-gw and the agents are one user, so the user alone does not tell them
// apart. A set-group-id foci-gw connects once at startup (its effective group
// is the marker group), the helper records which process that was in a protected
// file, and foci-gw then sheds the group for good. Every later request is served
// only if it comes from the recorded process, by the audit token read WHEN THE
// REQUEST IS HANDLED.
//
// Why this is sound: the pid-version names one run of one program image, so an
// exec after connect cannot forge it, and a reused pid differs from the original.
// Reading the token at request time, not at connect, means a socket handed to or
// inherited by another process shows that process, not foci-gw. The file lets the
// helper survive its own restart without a new registration.
type registrar struct {
	uid, gid uint32
	file     string     // the protected record, in the helper's state dir
	mu       sync.Mutex // makes register's look and write one step
}

func newRegistrar(uid, gid uint32, file string) *registrar {
	return &registrar{uid: uid, gid: gid, file: file}
}

// regID is the persisted identity of the genuine gateway. Start tells whether
// that process still runs: the kernel gives it for a pid of any user, without a
// connection. It also keeps a record from before a reboot, where pid-versions
// start again, from matching a later process.
type regID struct {
	Pid   int    `json:"pid"`
	Ver   uint32 `json:"ver"`
	Start int64  `json:"start"` // procinfo.StartStamp
}

// identify returns the identity of the running process pid with pid-version ver.
func identify(pid int, ver uint32) (regID, error) {
	start, err := procinfo.StartStamp(pid)
	if err == nil && start == 0 {
		err = fmt.Errorf("process %d is gone", pid)
	}
	return regID{pid, ver, start}, err
}

func (r *registrar) read() (regID, bool) {
	b, err := os.ReadFile(r.file)
	if err != nil {
		return regID{}, false
	}
	var id regID
	if json.Unmarshal(b, &id) != nil || id.Pid == 0 || id.Start == 0 {
		return regID{}, false
	}
	return id, true
}

func (r *registrar) write(id regID) error {
	b, err := json.Marshal(id)
	if err != nil {
		return err
	}
	tmp := r.file + ".new"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, r.file) // atomic: a reader sees the old file or the new one
}

// register records the process as the genuine gateway. It accepts only a
// connection whose effective group is the marker group (a genuine set-group-id
// foci-gw), and it is first-come: while another recorded gateway runs, it
// refuses. The recorded pid itself may register again: whatever ran under that
// number before is gone.
func (r *registrar) register(pid int, ver, egid uint32) error {
	if egid != r.gid {
		return fmt.Errorf("register refused: the caller's group is %d, not the marker group %d", egid, r.gid)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if cur, ok := r.read(); ok && cur.Pid != pid {
		start, err := procinfo.StartStamp(cur.Pid)
		if err != nil {
			return fmt.Errorf("register refused: cannot tell if the registered gateway still runs: %w", err)
		}
		if start == cur.Start {
			return fmt.Errorf("register refused: the gateway pid %d is already registered and runs", cur.Pid)
		}
	}
	id, err := identify(pid, ver)
	if err != nil {
		return fmt.Errorf("register refused: %w", err)
	}
	return r.write(id)
}

// authorized reports whether the process is the recorded gateway.
func (r *registrar) authorized(pid int, ver uint32) bool {
	cur, ok := r.read()
	if !ok || cur.Pid != pid || cur.Ver != ver {
		return false
	}
	id, err := identify(pid, ver)
	return err == nil && id == cur
}

// Register handles an OpRegister connection. It reads the identity from the
// kernel, so nothing the caller sends can change it.
func (r *registrar) Register(conn *net.UnixConn) error {
	uid, err := peercred.UID(conn)
	if err != nil {
		return err
	}
	if uid != r.uid {
		return fmt.Errorf("register refused: not from user %d", r.uid)
	}
	egid, err := peercred.GID(conn)
	if err != nil {
		return err
	}
	pid, ver, err := peercred.PeerIdentity(conn)
	if err != nil {
		return err
	}
	return r.register(pid, ver, egid)
}

// Authorized reports whether conn is the registered gateway. It reads the audit
// token now, at request-handling time, so a handed-off socket shows its current
// holder.
func (r *registrar) Authorized(conn *net.UnixConn) bool {
	uid, err := peercred.UID(conn)
	if err != nil || uid != r.uid {
		return false
	}
	pid, ver, err := peercred.PeerIdentity(conn)
	if err != nil {
		return false
	}
	return r.authorized(pid, ver)
}

// registeredFile is the name of the record in the helper's state dir.
const registeredFile = "registered.json"

// gatekeeper reads -caller. Empty is no gatekeeper: every program of the user is
// served. A value it cannot use is an error, never a weaker check, and so is one
// of -remember and -caller alone: a remembered login needs no approval, so every
// program that is served could collect it.
func gatekeeper(o options, stateDir string) (helper.Gatekeeper, error) {
	if o.listen != "" && o.remember != (o.caller != "") {
		return nil, errors.New("with -listen, -remember=true and -caller=group:ID go together")
	}
	if o.caller == "" {
		return nil, nil
	}
	id, ok := strings.CutPrefix(o.caller, "group:")
	gid, err := strconv.ParseUint(id, 10, 32)
	if !ok || err != nil || o.listen == "" || o.client < 0 {
		return nil, fmt.Errorf("-caller=%s: want group:ID, with -listen and -client", o.caller)
	}
	return newRegistrar(uint32(o.client), uint32(gid), filepath.Join(stateDir, registeredFile)), nil //nolint:gosec // G115: a uid
}
