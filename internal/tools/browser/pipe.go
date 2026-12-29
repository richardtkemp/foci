package browser

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/go-rod/rod/lib/cdp"
)

// pipe.go is the private connection to the browser (#3584). With a debug port,
// which go-rod uses, every program on the host can control the browser and
// read its pages. Here the browser takes its commands from a connection that
// only foci and the browser hold (--remote-debugging-pipe).
//
// It is a pair of sockets and not of pipes: on Linux a program of the same
// user can open another's pipe through /proc/<pid>/fd, but not its socket.

// browserPipe is foci's end of the connection. go-rod speaks through it as
// through a websocket: a message is JSON, and ends with a zero byte.
type browserPipe struct {
	conn net.Conn
	in   *bufio.Reader
	mu   sync.Mutex // one message at a time
}

// newBrowserPipe returns the connection and the browser's end of it, which the
// caller closes once the browser has it.
func newBrowserPipe() (ours *browserPipe, theirs *os.File, err error) {
	// No program that starts now may get either end.
	syscall.ForkLock.RLock()
	fds, err := syscall.Socketpair(syscall.AF_UNIX, syscall.SOCK_STREAM, 0)
	if err == nil {
		syscall.CloseOnExec(fds[0])
		syscall.CloseOnExec(fds[1])
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, nil, fmt.Errorf("make the connection to the browser: %w", err)
	}
	f, theirs := os.NewFile(uintptr(fds[0]), "foci"), os.NewFile(uintptr(fds[1]), "browser")
	defer func() { _ = f.Close() }() // FileConn has a copy
	conn, err := net.FileConn(f)
	if err != nil {
		_ = theirs.Close()
		return nil, nil, fmt.Errorf("make the connection to the browser: %w", err)
	}
	return &browserPipe{conn: conn, in: bufio.NewReaderSize(conn, 64<<10)}, theirs, nil
}

// Send implements cdp.WebSocketable.
func (p *browserPipe) Send(msg []byte) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	_, err := p.conn.Write(append(bytes.Clone(msg), 0))
	return err
}

// Read implements cdp.WebSocketable. After an error, which is the end of the
// browser, the connection is closed.
func (p *browserPipe) Read() ([]byte, error) {
	msg, err := p.in.ReadBytes(0)
	if err != nil {
		p.close()
		return nil, fmt.Errorf("the connection to the browser ended: %w", err)
	}
	return msg[:len(msg)-1], nil
}

func (p *browserPipe) close() { _ = p.conn.Close() }

// pipeShell starts the program in its arguments with the connection, which is
// its stdin, where a browser looks for it: 3 for commands, 4 for answers. The
// process guard between foci and the browser hands on only stdin, stdout and
// stderr.
const pipeShell = `exec 3<&0 4>&0 </dev/null; exec "$0" "$@"`

// startBrowser runs bin with the private connection, and waits until it
// answers. p is set once the process runs, also with an error.
func startBrowser(bin string, args, env []string) (p *process, client *cdp.Client, err error) {
	ours, theirs, err := newBrowserPipe()
	if err != nil {
		return nil, nil, err
	}
	out := newOutput(nil)
	p, err = startProcess("/bin/sh", append([]string{"-c", pipeShell, bin}, args...), env, theirs, out, out)
	_ = theirs.Close()
	if err != nil {
		ours.close()
		return nil, nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), startTimeout)
	defer cancel()
	go func() {
		select {
		case <-p.exited:
			cancel()
		case <-ctx.Done():
		}
	}()
	client = cdp.New().Start(ours)
	if _, err := client.Call(ctx, "", "Browser.getVersion", nil); err != nil {
		ours.close()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return p, nil, fmt.Errorf("it was %w in %s: %s", errNotReady, startTimeout, out)
		}
		if p.exited != nil && p.waitExit(time.Second) {
			time.Sleep(100 * time.Millisecond) // its last words can still be on their way
			return p, nil, fmt.Errorf("it ended at once: %s", out)
		}
		return p, nil, fmt.Errorf("it does not take commands: %w %s", err, out)
	}
	return p, client, nil
}
