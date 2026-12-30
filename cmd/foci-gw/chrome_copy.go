package main

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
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
// It asks once for each version, whatever comes of it. Until the user agrees,
// foci goes on with the copy it has; the next version, in a week or two, asks
// again, and the log says how to renew it before that. A request that nobody
// sees would be lost that way, so foci asks only while the user is around.

const (
	chromeCopyTick = 5 * time.Minute
	// chromeCopyPresent is how recent the user's last message must be. It is
	// more than a tick, so that every message is followed by a look.
	chromeCopyPresent = 10 * time.Minute
	// chromeCopyAsked is the version that was last asked for (system state).
	chromeCopyAsked = "chrome_copy_asked"
)

// chromeCopy asks for the renewals.
type chromeCopy struct {
	due     func(context.Context) (string, error) // the newer version, or ""
	renew   func(ctx context.Context, version string) (output string, err error)
	present func() bool // the user wrote a moment ago
	state   *session.SessionIndex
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
			return strings.TrimSpace(string(out)), err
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

// check asks for a renewal if one is due, and waits for the answer.
func (c *chromeCopy) check(ctx context.Context) {
	if !c.present() {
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
	asked, err := c.state.GetSystemState(chromeCopyAsked)
	if err != nil || asked == version {
		return
	}
	// Before the question: a restart of foci while it is open must not repeat it.
	if err := c.state.SetSystemState(chromeCopyAsked, version); err != nil {
		mainLog.Warnf("Chrome copy: not asking to renew it, because that could not be remembered: %v", err)
		return
	}
	mainLog.Infof("Chrome copy: asking the user to renew it to %s", version)
	out, err := c.renew(ctx, version)
	if err != nil {
		mainLog.Warnf("Chrome copy: not renewed to %s, so foci's browser stays as it is. foci asks again for the next version; to renew it now: sudo %s chrome. (%v) %s",
			version, filepath.Join(config.RootInstallDir, "bin", "macos-gateway.sh"), err, out)
		return
	}
	mainLog.Infof("Chrome copy: %s", out)
}
