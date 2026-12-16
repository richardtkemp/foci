package ccstream

import (
	"strings"
	"time"

	"foci/internal/delegator"
	"foci/internal/proctree"
)

// A stopped spawn ends with every process it started (#3401, Dick
// 2026-12-16: "Shells die, whole tree, stop names them"). CC runs each Bash
// call, background ones included, as a child of its own process, so the
// processes a spawn started are CC's descendants: Kill and EndAll walk them
// while CC still runs and end them once it has exited (closeInner).

var _ delegator.ProcessEnder = (*Backend)(nil)

// processEndGrace is how long the processes a stopped spawn started get to
// exit on SIGTERM before they are killed. A var so a test can shrink it.
var processEndGrace = 2 * time.Second

// Processes names the processes CC started that run now, descendants
// included (delegator.ProcessEnder).
func (b *Backend) Processes() []string {
	pid := b.pid()
	if pid <= 0 {
		return nil
	}
	return proctree.Strings(proctree.Descendants(pid))
}

// EndAll closes the backend as Close does, then ends every process CC had
// started, and names those it ended (delegator.ProcessEnder). A backend
// closed already ends nothing more.
func (b *Backend) EndAll() []string {
	b.mu.Lock()
	b.endTree = true
	b.mu.Unlock()
	_ = b.Close()
	return b.Ended()
}

// Ended names the processes Kill or EndAll ended (delegator.ProcessEnder).
func (b *Backend) Ended() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]string(nil), b.ended...)
}

// pid is CC's process id, 0 before it started.
func (b *Backend) pid() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.cmd == nil || b.cmd.Process == nil {
		return 0
	}
	return b.cmd.Process.Pid
}

// endProcessTree ends tree, the processes CC (pid) had started, walked
// before CC was closed, with anything they started since, and records and
// logs what it ended.
func (b *Backend) endProcessTree(pid int, tree []proctree.Proc) {
	ended := proctree.Strings(proctree.End(tree, processEndGrace))
	b.mu.Lock()
	b.ended = ended
	b.mu.Unlock()
	if len(ended) == 0 {
		b.logger().Infof("CC subprocess (pid=%d) left no process of its own running", pid)
		return
	}
	b.logger().Infof("ended %d process(es) CC subprocess (pid=%d) had started (a stopped spawn, #3401): %s", len(ended), pid, strings.Join(ended, "; "))
}
