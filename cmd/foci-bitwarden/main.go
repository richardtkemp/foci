// Command foci-bitwarden holds the user's Bitwarden vault for foci-gw (#3570).
//
// It runs as its own system user and keeps the account in its state directory.
// foci-gw is the only client: see internal/bitwarden (protocol, client) and
// internal/bitwarden/helper.
//
// On Linux systemd starts it (deploy/foci-bitwarden.service.tmpl) with a
// listening socket that only the foci-secrets group can open. On macOS launchd
// starts it (deploy/foci-bitwarden.launchd.plist.tmpl); it then makes the socket
// itself and answers one user only (#3585).
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"foci/internal/bitwarden/helper"
	"foci/internal/log"
	"foci/internal/peercred"
)

var logger = log.NewComponentLogger("bitwarden-helper")

// listenFD is the first socket systemd hands over (sd_listen_fds(3)).
const listenFD = 3

// checkEvery is how often the login is used when nothing else uses it. A
// Vaultwarden login ends after 30 days without use, and with 2FA only the user
// can renew it.
const checkEvery = 24 * time.Hour

// options are the command line.
type options struct {
	bw       string
	listen   string
	client   int
	caller   string
	remember bool
}

func main() {
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "foci-bitwarden holds the user's Bitwarden vault for foci-gw. systemd (foci-bitwarden.socket) or launchd starts it.\n\n")
		flag.PrintDefaults()
	}
	var o options
	flag.StringVar(&o.bw, "bw", "/usr/bin/bw", "the Bitwarden CLI, installed with npm")
	flag.StringVar(&o.listen, "listen", "", "make the socket at this path, instead of taking systemd's; needs -client")
	flag.IntVar(&o.client, "client", -1, "with -listen: the id of the only user who may connect")
	flag.StringVar(&o.caller, "caller", "", "with -listen: group:ID serves only the foci-gw that registered with this marker group (registrar.go); without it, every program of that user")
	flag.BoolVar(&o.remember, "remember", true, "let the user allow a login for good; off, each login is asked for")
	flag.Parse()
	if err := run(o); err != nil {
		logger.Errorf("%v", err)
		os.Exit(1)
	}
}

func run(o options) error {
	state := os.Getenv("STATE_DIRECTORY")
	if state == "" {
		return errors.New("STATE_DIRECTORY is not set: start foci-bitwarden through systemd or launchd")
	}
	gk, err := gatekeeper(o, state)
	if err != nil {
		return err
	}
	l, err := listener(o)
	if err != nil {
		return err
	}
	v, err := helper.Open(state, o.bw, o.remember)
	if err != nil {
		return err
	}
	defer v.Close()
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGTERM, syscall.SIGINT)
	defer stop()
	go func() {
		tick := time.NewTicker(checkEvery)
		defer tick.Stop()
		for {
			v.KeepAlive()
			select {
			case <-tick.C:
			case <-ctx.Done():
				return
			}
		}
	}()
	return helper.Serve(ctx, l, v, gk)
}

func listener(o options) (net.Listener, error) {
	if o.listen == "" {
		return systemdListener()
	}
	if o.client < 0 {
		return nil, errors.New("-listen needs -client: the user who may connect")
	}
	return ownListener(o.listen, o.client)
}

// systemdListener returns the socket systemd passed to this process.
func systemdListener() (net.Listener, error) {
	pid, _ := strconv.Atoi(os.Getenv("LISTEN_PID"))
	if n, _ := strconv.Atoi(os.Getenv("LISTEN_FDS")); pid != os.Getpid() || n != 1 {
		return nil, errors.New("no socket from systemd: start foci-bitwarden.socket")
	}
	f := os.NewFile(listenFD, "foci-bitwarden.sock")
	defer f.Close()
	return net.FileListener(f)
}

// ownListener listens at path for the user with the id uid. Everyone can open
// the socket, because macOS has no group that holds foci-gw's user alone; the
// kernel says who did.
func ownListener(path string, uid int) (net.Listener, error) {
	// One that a killed helper left behind.
	if err := os.Remove(path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, err
	}
	l, err := net.Listen("unix", path)
	if err != nil {
		return nil, err
	}
	if err := os.Chmod(path, 0o666); err != nil { //nolint:gosec // G302: Accept checks the user
		return nil, errors.Join(err, l.Close())
	}
	return userListener{l, uint32(uid)}, nil //nolint:gosec // G115: a user id, not negative (listener)
}

// userListener gives only the connections of one user.
type userListener struct {
	net.Listener
	uid uint32
}

func (l userListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		ok, err := peercred.Matches(conn.(*net.UnixConn), l.uid)
		if ok {
			return conn, nil
		}
		if err == nil {
			err = fmt.Errorf("it is not from user %d", l.uid)
		}
		logger.Warnf("a connection was refused: %v", err)
		_ = conn.Close()
	}
}
