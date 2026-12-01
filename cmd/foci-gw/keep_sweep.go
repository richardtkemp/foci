package main

import (
	"time"

	"foci/internal/display"
	"foci/internal/tempdir"
)

// keepSweepInterval is how often the kept-artifact sweep runs after the one
// at startup. Retention is 14 days, so a few hours' lag is immaterial.
const keepSweepInterval = 6 * time.Hour

// toolResultPatterns are the names foci writes into tools.temp_dir: the
// result guard's spills (internal/agent/guard.go) and the shell and
// http_request spill writers (internal/tools/spill). Only these are swept,
// because an operator may point temp_dir at a directory that holds other
// files.
var toolResultPatterns = []string{"tool-result-*", "foci-spill-*"}

// startKeepSweep ages out kept debugging artifacts (#3204): every class dir
// under the keep root (/var/tmp/foci/<class>: spawn results, nightly run
// logs, ...) and foci's own files in tools.temp_dir, each after
// tempdir.KeepRetention. Nothing else prunes /var/tmp on the live host. It
// sweeps once now, then every keepSweepInterval, independent of log
// rotation. The returned func stops the ticker.
func startKeepSweep(toolResultsDir string) func() {
	sweep := func() {
		var total tempdir.SweepResult
		add := func(r tempdir.SweepResult) {
			total.Removed += r.Removed
			total.Bytes += r.Bytes
			total.Failed += r.Failed
		}
		add(tempdir.SweepKeep(tempdir.KeepRootDir(), tempdir.KeepRetention))
		if toolResultsDir != "" {
			for _, p := range toolResultPatterns {
				add(tempdir.SweepFiles(toolResultsDir, p, tempdir.KeepRetention))
			}
		}
		if total.Removed > 0 || total.Failed > 0 {
			keepLog.Infof("kept artifacts: removed %d files older than %s (%s), %d failed",
				total.Removed, tempdir.KeepRetention, display.FormatBytes(total.Bytes), total.Failed)
		}
	}
	sweep()
	stop := make(chan struct{})
	go func() {
		t := time.NewTicker(keepSweepInterval)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				sweep()
			case <-stop:
				return
			}
		}
	}()
	return func() { close(stop) }
}
