package browser

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

// listening returns the TCP addresses that any of pids takes connections at.
func listening(t *testing.T, pids []int) (found []string) {
	t.Helper()
	if runtime.GOOS != "linux" {
		var list []string
		for _, pid := range pids {
			list = append(list, strconv.Itoa(pid))
		}
		out, err := exec.Command("lsof", "-nP", "-a", "-iTCP", "-sTCP:LISTEN", "-Fn", "-p", strings.Join(list, ",")).Output()
		var none *exec.ExitError // lsof ends with 1 when it finds nothing
		if err != nil && !errors.As(err, &none) {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(out), "\n") {
			if a, ok := strings.CutPrefix(line, "n"); ok {
				found = append(found, a)
			}
		}
		return found
	}
	sockets := make(map[string]string) // inode: address
	for _, f := range []string{"/proc/net/tcp", "/proc/net/tcp6"} {
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range strings.Split(string(b), "\n") {
			if f := strings.Fields(line); len(f) > 9 && f[3] == "0A" {
				sockets["socket:["+f[9]+"]"] = f[1]
			}
		}
	}
	for _, pid := range pids {
		fds, _ := filepath.Glob(fmt.Sprintf("/proc/%d/fd/*", pid))
		for _, fd := range fds {
			if link, err := os.Readlink(fd); err == nil && sockets[link] != "" {
				found = append(found, sockets[link])
			}
		}
	}
	return found
}

// browserPIDs returns the browser of mgr and every program it started.
func browserPIDs(t *testing.T, mgr *BrowserManager) (pids []int) {
	t.Helper()
	out, err := exec.Command("ps", "-A", "-o", "pid=,pgid=").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(out), "\n") {
		if f := strings.Fields(line); len(f) == 2 && f[1] == strconv.Itoa(mgr.proc.group) {
			pid, _ := strconv.Atoi(f[0])
			pids = append(pids, pid)
		}
	}
	if !slices.Contains(pids, mgr.proc.pid) || len(pids) < 3 {
		t.Fatalf("premise: the browser %d has the programs %v", mgr.proc.pid, pids)
	}
	return pids
}

// No program on the host can reach the browser's debug interface (#3584).
func TestNoPortIsOpen(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	srv := testHTMLServer(t, "<title>t</title>")
	if got := listening(t, []int{os.Getpid()}); len(got) == 0 {
		t.Fatal("premise: the port of this test's own server is not found")
	}
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		if _, err := NewBrowserTool(mgr).Execute(context.Background(), marshalParams(t, map[string]any{"action": "navigate", "url": srv.URL})); err != nil {
			t.Fatal(err)
		}
		pids := browserPIDs(t, mgr)
		if got := listening(t, pids); len(got) != 0 {
			t.Errorf("the browser listens on %q", got)
		}
		if _, err := os.Stat(filepath.Join(mgr.profileDir, "DevToolsActivePort")); err == nil {
			t.Error("the browser wrote down a debug port")
		}
		if runtime.GOOS != "linux" {
			return
		}
		// The same user can open the files and pipes of the browser, so its
		// connection has to be neither.
		if f, err := os.Open(fmt.Sprintf("/proc/%d/fd/0", mgr.proc.pid)); err != nil {
			t.Errorf("premise: a file of the browser cannot be opened: %v", err)
		} else {
			_ = f.Close()
		}
		for _, fd := range []int{3, 4} {
			name := fmt.Sprintf("/proc/%d/fd/%d", mgr.proc.pid, fd)
			if link, err := os.Readlink(name); err != nil || !strings.HasPrefix(link, "socket:") {
				t.Errorf("%s is %q, %v", name, link, err)
			}
			if f, err := os.OpenFile(name, os.O_RDWR, 0); !errors.Is(err, syscall.ENXIO) {
				_ = f.Close()
				t.Errorf("another program can open %s (%v)", name, err)
			}
		}
	})
}

// Only the browser holds its end of the connection. A program between foci and
// the browser would hold it too, and one that agents can change could read what
// foci types (#3600).
func TestOnlyTheBrowserHoldsTheConnection(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	if runtime.GOOS != "linux" {
		t.Skip("finds the holders through /proc")
	}
	eachMode(t, func(t *testing.T, mgr *BrowserManager) {
		if _, err := mgr.getPage(); err != nil {
			t.Fatal(err)
		}
		connection, err := os.Readlink(fmt.Sprintf("/proc/%d/fd/3", mgr.proc.pid))
		if err != nil || !strings.HasPrefix(connection, "socket:") {
			t.Fatalf("premise: the browser's connection is %q, %v", connection, err)
		}
		fds, err := filepath.Glob("/proc/[0-9]*/fd/*")
		if err != nil {
			t.Fatal(err)
		}
		holders := map[string]string{}
		for _, fd := range fds {
			if link, err := os.Readlink(fd); err == nil && link == connection {
				pid := strings.Split(fd, "/")[2]
				holders[pid], _ = os.Readlink("/proc/" + pid + "/exe")
			}
		}
		browser := strconv.Itoa(mgr.proc.pid)
		if holders[browser] == "" {
			t.Fatalf("premise: the browser %s is not among the holders %v", browser, holders)
		}
		for pid, exe := range holders {
			if pid != browser {
				t.Errorf("process %s, which runs %s, holds the browser's connection", pid, exe)
			}
		}
	})
}

// The other programs that foci starts get no end of the connection.
func TestPipeIsNotInherited(t *testing.T) {
	ours, theirs, err := newBrowserPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer ours.close()
	out, err := exec.Command("sh", "-c", "cat >/dev/null & wait").CombinedOutput()
	if err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	sleeper := exec.Command("sleep", "60")
	if err := sleeper.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sleeper.Process.Kill(); _ = sleeper.Wait() })
	_ = theirs.Close()
	// The end is seen only when no other program holds the other side.
	ended := make(chan error, 1)
	go func() { _, err := ours.Read(); ended <- err }()
	if err := wait(t, ended, "the end of the connection"); err == nil {
		t.Error("the connection goes on")
	}
}

// A message is as long as it is, and each arrives whole.
func TestPipeMessages(t *testing.T) {
	t.Parallel()
	ours, theirs, err := newBrowserPipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { ours.close(); _ = theirs.Close() }()
	long := bytes.Repeat([]byte("0123456789"), 1<<20)
	go func() {
		for _, m := range [][]byte{[]byte("a"), long, []byte("b")} {
			_, _ = theirs.Write(append(bytes.Clone(m), 0))
		}
	}()
	for _, want := range [][]byte{[]byte("a"), long, []byte("b")} {
		if got, err := ours.Read(); err != nil || !bytes.Equal(got, want) {
			t.Fatalf("read %d bytes, %v; want %d", len(got), err, len(want))
		}
	}
	if err := ours.Send([]byte("{}")); err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 3)
	if _, err := theirs.Read(b); err != nil || string(b) != "{}\x00" {
		t.Errorf("the browser got %q, %v", b, err)
	}
}

// A picture shows no value of the gateway's redaction list, also one that this
// browser did not type.
func TestPicturesHideTheGatewaysSecrets(t *testing.T) {
	r := newLoginRig(t)
	var list []string
	r.pool.PictureSecrets = func() []string { return list }
	r.page("shop.localhost/key", `<p>Your key: <b>key-of-3584</b></p><input value="key-of-3584"><p>and more</p>`)
	r.do("navigate", "url", r.url("shop.localhost/key"))
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	shown := func() (hidden string) {
		if err := r.mgr().takePicture(page, func() error {
			hidden = page.MustEval(`() => [...document.querySelectorAll('b, input, p')].map(e => getComputedStyle(e).visibility).join(' ')`).Str()
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		return hidden
	}
	if got := shown(); strings.Contains(got, "hidden") {
		t.Fatalf("premise: %s", got)
	}
	list = []string{"key-of-3584"}
	if got := shown(); got != "visible hidden hidden visible" {
		t.Errorf("in the picture: %s", got)
	}
}
