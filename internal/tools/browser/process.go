package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"foci/internal/procx"
)

// process.go starts the programs a browser needs: the browser itself and, on
// Linux, its virtual screen. They end when foci dies without stopping them.
//
// They are started here and not by go-rod's launcher, because that one gives
// them foci's own system groups, foci-secrets included, and a browser opens
// file:// addresses (#3574). It also puts a process guard between foci and the
// browser that every program of the foci user can change, and that holds the
// connection to the browser (#3600).

// process is one running program.
type process struct {
	pid int
	// group is the process group of the program, what it starts and its guard.
	group int
	// exited closes when the program has ended.
	exited chan struct{}
}

// guardShell waits for the end of its input, which only foci holds open, and
// then kills its own process group. A signal to the group does not stop it.
const guardShell = `trap '' HUP INT QUIT TERM; read -r _; kill -KILL 0`

// startGuard starts a process group that ends when foci dies. The guard is the
// system's shell and gets nothing of the programs that join its group.
func startGuard() (guard *exec.Cmd, err error) {
	guard = procx.Spawn(context.Background(), procx.Trusted, "/bin/sh", "-c", guardShell)
	if _, err := guard.StdinPipe(); err != nil { // open until foci ends, or waits for the guard
		return nil, err
	}
	return guard, guard.Start()
}

// protectedEnv is all that root's copy of Chrome gets of foci's environment. An
// agent can change that one, and a browser takes orders from it: where to write
// the keys of its connections, or a copy of its memory when it crashes.
var protectedEnv = []string{"HOME", "USER", "LOGNAME", "PATH", "TMPDIR", "LANG", "LC_ALL", "LC_CTYPE", "TZ", "__CF_USER_TEXT_ENCODING"}

// childEnv is what the program bin gets of env. Any other browser gets all but
// the setting that writes the keys of its connections to a file (#3597).
func childEnv(bin string, env []string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(v string) bool {
		name, _, _ := strings.Cut(v, "=")
		if isProtected(bin) {
			return !slices.Contains(protectedEnv, name)
		}
		return name == "SSLKEYLOGFILE"
	})
}

// lastOutput is how long the output of a program that has ended is waited for:
// one that it started can hold it open.
const lastOutput = time.Second

// startProcess runs bin with env added to what it may have of foci's own
// environment (childEnv). The program
// gets files as its descriptors 3 and up, and an empty stdin.
func startProcess(bin string, args, env []string, files []*os.File, stdout, stderr io.Writer) (*process, error) {
	guard, err := startGuard()
	if err != nil {
		return nil, fmt.Errorf("start the process guard: %w", err)
	}
	group := guard.Process.Pid
	// Until the guard is waited for, no other group can have its number.
	endGroup := func() { _ = syscall.Kill(-group, syscall.SIGKILL) }

	cmd := procx.Spawn(context.Background(), procx.Trusted, bin, args...)
	cmd.SysProcAttr.Pgid = group
	cmd.Env, cmd.Stdout, cmd.Stderr, cmd.ExtraFiles = append(childEnv(bin, cmd.Env), env...), stdout, stderr, files
	cmd.WaitDelay = lastOutput
	if err := cmd.Start(); err != nil {
		endGroup()
		_ = guard.Wait()
		return nil, err
	}
	p := &process{pid: cmd.Process.Pid, group: group, exited: make(chan struct{})}
	go func() {
		_ = cmd.Wait()
		// A browser that crashes can leave its GPU process running for good.
		endGroup()
		close(p.exited)
		_ = guard.Wait()
	}()
	return p, nil
}

// running reports whether p has not ended.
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
// group's number could be another's by then.
func (p *process) signal(sig syscall.Signal) {
	if p.running() {
		_ = syscall.Kill(-p.group, sig)
	}
}

// kill ends p and waits for that.
func (p *process) kill() {
	p.signal(syscall.SIGKILL)
	<-p.exited
}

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
		return "", fmt.Errorf("it ended at once: %s", o)
	case <-timer.C:
		return "", fmt.Errorf("it was %w in %s: %s", errNotReady, limit, o)
	}
}
