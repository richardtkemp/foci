package main

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"

	"foci/internal/config"
	"foci/internal/procx"
	"foci/internal/session"
)

// chrome_copy.go: on a Mac where root installed the gateway, foci's browser is
// a copy of Chrome that only root can change (scripts/macos-gateway.sh). When
// the Chrome in /Applications has updated itself, foci asks the user, through
// sudo, to let root renew the copy (#3597, Q-B).
//
// Only a refusal ends the asking for a version. A request that ended in any
// other way (nobody answered, it was dismissed, foci or sudo restarted) comes
// back the next time the user is around: they were away since, or foci
// restarted. Until they agree, foci goes on with the copy it has.

const (
	chromeCopyTick = 5 * time.Minute
	// chromeCopyPresent is how recent the user's last message must be. It is
	// more than a tick, so that every message is followed by a look.
	chromeCopyPresent = 10 * time.Minute
	// chromeCopyRefused is the version the user last refused (system state).
	chromeCopyRefused = "chrome_copy_refused"
	// sudoRefused is what sudo (aisudo) ends with when the user pressed Deny,
	// and only then (its tests/endings.rs). Its exit code does not tell: after
	// an approval that is the script's own.
	sudoRefused = "\x1b[31msudo: request denied by user\x1b[0m"
)

// errRefused: the user said no.
var errRefused = errors.New("the user refused")

// chromeCopy asks for the renewals.
type chromeCopy struct {
	due     func(context.Context) (string, error) // the newer version, or ""
	renew   func(ctx context.Context, version string) (output string, err error)
	present func() bool // the user wrote a moment ago
	state   *session.SessionIndex

	open  atomic.Bool // a request waits for its answer
	asked bool        // the user was asked since they were last away
}

// startChromeCopy starts the checks, where there is a copy to renew.
func startChromeCopy(ctx context.Context, cfg *config.Config, idx *session.SessionIndex) {
	if !config.RootInstalled() || idx == nil {
		return
	}
	script := filepath.Join(config.RootInstallDir, "bin", "macos-gateway.sh")
	c := &chromeCopy{
		state: idx,
		due: func(ctx context.Context) (string, error) {
			out, err := procx.Spawn(ctx, procx.Trusted, script, "chrome-due").Output()
			return strings.TrimSpace(string(out)), err
		},
		renew: func(ctx context.Context, version string) (string, error) {
			out, err := procx.Spawn(ctx, procx.Trusted, config.ResolvePath("bin/sudo"), "-r",
				fmt.Sprintf("Chrome updated itself to %s. Renew foci's protected copy of it?", version),
				script, "chrome").CombinedOutput()
			return renewalResult(string(out), err)
		},
		present: func() bool {
			for _, a := range cfg.Agents {
				if at, ok := idx.LastUserActivityForAgent(a.ID); ok && time.Since(at) < chromeCopyPresent {
					return true
				}
			}
			return false
		},
	}
	go func() {
		t := time.NewTicker(chromeCopyTick)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				c.check(ctx)
			}
		}
	}()
}

// renewalResult reads what sudo said about a renewal.
func renewalResult(out string, err error) (string, error) {
	out = strings.TrimSpace(out)
	if err != nil && strings.HasSuffix(out, sudoRefused) {
		err = errRefused
	}
	return out, err
}

// check asks for a renewal if one is due and the user is there. It does not
// wait for the answer, so that the next checks see the user leave meanwhile.
func (c *chromeCopy) check(ctx context.Context) {
	if !c.present() {
		c.asked = false
		return
	}
	if c.asked || c.open.Load() {
		return
	}
	version, err := c.due(ctx)
	if err != nil {
		mainLog.Warnf("Chrome copy: look for a newer Chrome: %v", err)
		return
	}
	if version == "" {
		return
	}
	refused, err := c.state.GetSystemState(chromeCopyRefused)
	if err != nil || refused == version {
		return
	}
	c.asked = true
	c.open.Store(true)
	go func() {
		defer c.open.Store(false)
		c.ask(ctx, version)
	}()
}

// ask puts the request to the user, and remembers a refusal.
func (c *chromeCopy) ask(ctx context.Context, version string) {
	mainLog.Infof("Chrome copy: asking the user to renew it to %s", version)
	out, err := c.renew(ctx, version)
	if ctx.Err() != nil {
		return // foci stops, which took the request away: whatever it says, nobody refused
	}
	byHand := fmt.Sprintf("to renew it now: sudo %s chrome", filepath.Join(config.RootInstallDir, "bin", "macos-gateway.sh"))
	switch {
	case err == nil:
		mainLog.Infof("Chrome copy: %s", out)
	case errors.Is(err, errRefused):
		mainLog.Infof("Chrome copy: the user refused %s, so foci's browser stays as it is until the next version; %s", version, byHand)
		if err := c.state.SetSystemState(chromeCopyRefused, version); err != nil {
			mainLog.Warnf("Chrome copy: the refusal could not be remembered, so foci will ask again: %v", err)
		}
	default:
		mainLog.Warnf("Chrome copy: not renewed to %s, so foci's browser stays as it is. foci asks again when the user is next around; %s. (%v) %s",
			version, byHand, err, out)
	}
}
