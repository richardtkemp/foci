package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"sync"
	"syscall"
	"time"

	"foci/internal/procx"

	"github.com/ysmood/leakless"
)

// process.go starts the programs a browser needs: the browser itself and, on
// Linux, its virtual screen. Both run behind go-rod's leakless guard, which
// kills them when foci dies without stopping them.
//
// They are started here and not by go-rod's launcher, because that one gives
// them foci's own system groups, foci-secrets included, and a browser opens
// file:// addresses (#3574).

// process is one running program.
type process struct {
	pid int
	// exited closes when the program ends; nil when that cannot be watched.
	exited <-chan struct{}
}

// startProcess runs bin with env added to foci's own environment. A nil stdin
// is empty.
func startProcess(bin string, args, env []string, stdin *os.File, stdout, stderr io.Writer) (*process, error) {
	ctx := context.Background()
	setUp := func(cmd *exec.Cmd) {
		cmd.Env, cmd.Stdout, cmd.Stderr = append(cmd.Env, env...), stdout, stderr
		if stdin != nil { // a nil *os.File is not a nil Reader
			cmd.Stdin = stdin
		}
	}
	if !leakless.Support() {
		cmd := procx.Spawn(ctx, procx.Trusted, bin, args...)
		setUp(cmd)
		if err := cmd.Start(); err != nil {
			return nil, err
		}
		go func() { _ = cmd.Wait() }()
		return watchProcess(cmd.Process.Pid), nil
	}
	guard := leakless.New()
	guarded := guard.Command(bin, args...)
	cmd := procx.Spawn(ctx, procx.Trusted, guarded.Path, guarded.Args[1:]...)
	setUp(cmd)
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	ended := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(ended)
	}()
	var pid int
	select {
	case pid = <-guard.Pid():
	case <-ended:
		// A program that ended at once can still have sent its pid.
		select {
		case pid = <-guard.Pid():
		case <-time.After(time.Second):
			return nil, errors.New("the process guard ended before it started the program")
		}
	}
	if pid == 0 {
		return nil, errors.New(guard.Err())
	}
	return watchProcess(pid), nil
}

func watchProcess(pid int) *process {
	exited, err := watchExit(pid)
	if errors.Is(err, syscall.ESRCH) { // it has ended already
		c := make(chan struct{})
		close(c)
		exited = c
	} else if err != nil {
		loginLog.Warnf("cannot watch process %d, so its stop is not waited for: %v", pid, err)
	}
	return &process{pid: pid, exited: exited}
}

// running reports whether p has not ended, as far as that can be seen.
func (p *process) running() bool {
	select {
	case <-p.exited:
		return false
	default:
		return true
	}
}

// waitExit waits at most d for the end of p, and reports whether it came.
func (p *process) waitExit(d time.Duration) bool {
	if p.exited == nil {
		return false
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-p.exited:
		return true
	case <-timer.C:
		return false
	}
}

// signal sends sig to p and the programs it started, unless p has ended: its
// pid could be another program's by then.
func (p *process) signal(sig syscall.Signal) {
	if p.running() {
		_ = syscall.Kill(-p.pid, sig) // the guard starts p in a group of its own
	}
}

// kill ends p and waits for that.
func (p *process) kill() {
	p.signal(syscall.SIGKILL)
	if p.exited != nil {
		<-p.exited
		p.sweep()
	}
}

// sweep ends what p started and left behind, right after p has ended: a
// browser that crashes can leave its GPU process running for good. No new
// program can have p's number while one of its group is there.
func (p *process) sweep() { _ = syscall.Kill(-p.pid, syscall.SIGKILL) }

// output collects the start of what a program prints, for an error message,
// and hands on the first match of find in it.
type output struct {
	mu    sync.Mutex
	buf   bytes.Buffer
	find  func(string) string
	found chan string
}

// maxOutput is as much of a program's output as is kept.
const maxOutput = 16 << 10

// maxQuoted is as much of it as an error message quotes.
const maxQuoted = 1000

func newOutput(find func(string) string) *output {
	return &output{find: find, found: make(chan string, 1)}
}

func (o *output) Write(b []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.buf.Len() < maxOutput {
		o.buf.Write(b)
		if o.find != nil {
			if s := o.find(o.buf.String()); s != "" {
				o.found <- s
				o.find = nil
			}
		}
	}
	return len(b), nil
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	s := o.buf.String()
	if len(s) > maxQuoted {
		s = s[:maxQuoted] + "…"
	}
	return strings.TrimSpace(s)
}

// startTimeout is how long the browser may take until it says it is ready. It
// only ends a start that hangs: a loaded host can take long.
const startTimeout = 2 * time.Minute

var errNotReady = errors.New("not ready")

// ready waits until p has printed what o looks for.
func (o *output) ready(p *process, limit time.Duration) (string, error) {
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case s := <-o.found:
		return s, nil
	case <-p.exited:
		time.Sleep(100 * time.Millisecond) // its last words can still be on their way
		return "", fmt.Errorf("it ended at once: %s", o)
	case <-timer.C:
		return "", fmt.Errorf("it was %w in %s: %s", errNotReady, limit, o)
	}
}
