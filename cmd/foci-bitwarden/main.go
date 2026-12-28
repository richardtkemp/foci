// Command foci-bitwarden holds the user's Bitwarden vault for foci-gw (#3570).
//
// systemd starts it (deploy/foci-bitwarden.service.tmpl) as its own system
// user, with a listening socket that only the foci-secrets group can open. It
// keeps the account in its state directory. foci-gw is the only client: see
// internal/bitwarden (protocol, client) and internal/bitwarden/helper.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"foci/internal/bitwarden/helper"
	"foci/internal/log"
)

var logger = log.NewComponentLogger("bitwarden-helper")

// listenFD is the first socket systemd hands over (sd_listen_fds(3)).
const listenFD = 3

// checkEvery is how often the login is used when nothing else uses it. A
// Vaultwarden login ends after 30 days without use, and with 2FA only the user
// can renew it.
const checkEvery = 24 * time.Hour

func main() {
	flag.Usage = func() {
		_, _ = fmt.Fprintf(flag.CommandLine.Output(), "foci-bitwarden holds the user's Bitwarden vault for foci-gw. systemd starts it (foci-bitwarden.socket).\n\n")
		flag.PrintDefaults()
	}
	bw := flag.String("bw", "/usr/bin/bw", "the Bitwarden CLI, installed with npm")
	flag.Parse()
	if err := run(*bw); err != nil {
		logger.Errorf("%v", err)
		os.Exit(1)
	}
}

func run(bw string) error {
	state := os.Getenv("STATE_DIRECTORY")
	if state == "" {
		return errors.New("STATE_DIRECTORY is not set: start foci-bitwarden through its systemd unit")
	}
	l, err := systemdListener()
	if err != nil {
		return err
	}
	v, err := helper.Open(state, bw)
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
	return helper.Serve(ctx, l, v)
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
