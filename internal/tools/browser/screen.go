package browser

import (
	"crypto/rand"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sync"
	"syscall"
	"time"

	"foci/internal/procx"
)

// screen.go gives a browser on Linux a screen nobody looks at (#3574): an Xvfb
// of its own, so that it can run as a normal browser with a window. Sites tell
// a headless browser from one with a window, and refuse it.

// The size of the screen, and of the browser's window on it, in pixels. A
// headless browser gets the same.
const (
	screenWidth  = 1440
	screenHeight = 900
)

// virtualScreen is one running Xvfb.
type virtualScreen struct {
	proc *process
	// env makes a program use the screen.
	env []string
}

var displayNumber = regexp.MustCompile(`^(\d+)\n`)

// screenTimeout is how long an Xvfb may take to start. It takes a tenth of a
// second, and every other browser that starts waits for it.
const screenTimeout = 20 * time.Second

// screens is locked while an Xvfb looks for a free display: two that look at
// the same time can choose the same one, and the second then ends. A failure
// holds for screenRetry, so that browsers that start together on a host where
// no Xvfb can run do not each wait for one.
var screens struct {
	sync.Mutex
	failed   error
	failedAt time.Time
}

const screenRetry = time.Minute

// startScreen starts an Xvfb. Only who can read its key in dir can use it.
func startScreen(dir string) (s *virtualScreen, err error) {
	screens.Lock()
	defer screens.Unlock()
	if screens.failed != nil && time.Since(screens.failedAt) < screenRetry {
		return nil, screens.failed
	}
	defer func() {
		if screens.failed = nil; err != nil && !errors.Is(err, exec.ErrNotFound) {
			screens.failed, screens.failedAt = err, time.Now()
		}
	}()
	// Without a socket file, a killed Xvfb leaves nothing in /tmp. It is asked
	// for again because another program can take the same display, and in the
	// end with the file, for an Xvfb that has no other socket.
	for _, more := range [][]string{{"-nolisten", "unix"}, {"-nolisten", "unix"}, nil} {
		s, failed := tryScreen(dir, more)
		if failed == nil || errors.Is(failed, exec.ErrNotFound) {
			return s, failed
		}
		err = errors.Join(err, failed)
		if errors.Is(failed, errNotReady) {
			break
		}
	}
	return nil, err
}

func tryScreen(dir string, more []string) (*virtualScreen, error) {
	bin, err := procx.LookPath(procx.Trusted, "Xvfb")
	if err != nil {
		return nil, err
	}
	keyFile := filepath.Join(dir, "xauthority")
	if err := os.WriteFile(keyFile, screenKey(), 0o600); err != nil {
		return nil, err
	}
	// Xvfb chooses a free display and writes its number to stdout (1).
	number := newOutput(func(s string) string {
		if m := displayNumber.FindStringSubmatch(s); m != nil {
			return m[1]
		}
		return ""
	})
	messages := newOutput(nil)
	proc, err := startProcess(bin, append([]string{"-displayfd", "1", "-auth", keyFile, "-nolisten", "tcp",
		"-screen", "0", fmt.Sprintf("%dx%dx24", screenWidth, screenHeight)}, more...), nil, nil, number, messages)
	if err != nil {
		return nil, fmt.Errorf("start Xvfb: %w", err)
	}
	n, err := number.ready(proc, screenTimeout)
	if err != nil {
		proc.kill()
		return nil, fmt.Errorf("start Xvfb: %w %s", err, messages)
	}
	return &virtualScreen{proc: proc, env: []string{"DISPLAY=:" + n, "XAUTHORITY=" + keyFile, "WAYLAND_DISPLAY="}}, nil
}

// stop ends the screen. Asked to end, Xvfb removes what it has in /tmp.
func (s *virtualScreen) stop() {
	s.proc.signal(syscall.SIGTERM)
	if !s.proc.waitExit(5 * time.Second) {
		s.proc.kill()
	}
}

// screenKey is an Xauthority file with one new key, for any display.
func screenKey() []byte {
	key := make([]byte, 16)
	_, _ = rand.Read(key)                           // never fails (crypto/rand)
	b := binary.BigEndian.AppendUint16(nil, 0xffff) // FamilyWild
	for _, field := range [][]byte{nil, nil, []byte("MIT-MAGIC-COOKIE-1"), key} {
		b = binary.BigEndian.AppendUint16(b, uint16(len(field))) // #nosec G115 - all short
		b = append(b, field...)
	}
	return b
}
