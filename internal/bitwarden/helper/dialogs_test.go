package helper

import (
	"bytes"
	"context"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/log"
)

// These tests run the gateway's side (bitwarden.Client, bitwarden.Manager)
// against the real server loop and the fake bw.

// serve starts the helper on a socket and returns a client of it.
func serve(t *testing.T, v *Vault) *bitwarden.Client {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s")
	l, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- Serve(ctx, l, v) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
	})
	return bitwarden.NewClient(path)
}

// logBuffer collects the log at every level.
type logBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (l *logBuffer) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.Write(p)
}

func (l *logBuffer) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.b.String()
}

func captureLog(t *testing.T) *logBuffer {
	b := &logBuffer{}
	log.SetOutput(b)
	log.SetLevel(log.DEBUG)
	t.Cleanup(func() { log.SetOutput(nil); log.SetLevel(log.INFO) })
	return b
}

// user answers the dialogs as they come.
type user struct {
	t       *testing.T
	manager *bitwarden.Manager
	shown   chan bitwarden.Dialog
}

func newUser(t *testing.T, c *bitwarden.Client, server string) *user {
	u := &user{t: t, shown: make(chan bitwarden.Dialog, 1)}
	u.manager = &bitwarden.Manager{
		Client:  c,
		Server:  func() string { return server },
		Present: func(d bitwarden.Dialog) error { u.shown <- d; return nil },
		Dismiss: func(string) {},
	}
	return u
}

// next is the dialog on screen; its title and text must hold want.
func (u *user) next(want string) bitwarden.Dialog {
	u.t.Helper()
	d := <-u.shown
	if !strings.Contains(d.Title+"\n"+d.Text, want) {
		u.t.Fatalf("dialog = %q / %q, want it to hold %q", d.Title, d.Text, want)
	}
	return d
}

func (u *user) types(want, value string) {
	u.t.Helper()
	d := u.next(want)
	if d.Value == "" {
		u.t.Fatalf("dialog %q takes no value", d.Title)
	}
	d.OnAnswer(true, value)
}

// The whole set-up from the app: a wrong password and a wrong code each give a
// plain message and another try, and no typed value reaches the log or a dialog.
func TestSetupDialogs(t *testing.T) {
	logged := captureLog(t)
	s := newFakeServer(t)
	s.set("2fa")
	u := newUser(t, serve(t, open(t, t.TempDir())), s.url())
	if err := u.manager.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.types("email address", testEmail)
	if err := u.manager.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Errorf("a second set-up at the same time: %v", err)
	}
	u.types("master password", "wrong-password")
	u.types("password is wrong", " "+testEmail+" ")
	u.types("master password", testPassword)
	u.types("authenticator app", "999999")
	u.types("refused", "123 456")
	u.next("is set up").OnAnswer(false, "")

	if got := u.manager.StatusText(t.Context()); !strings.HasPrefix(got, "✅") {
		t.Errorf("status = %q", got)
	}
	for _, value := range []string{testEmail, testPassword, "wrong-password", testCode, "999999"} {
		if strings.Contains(logged.String(), value) {
			t.Errorf("the log holds the typed value %q:\n%s", value, logged)
		}
	}
	if !strings.Contains(logged.String(), "set up on "+s.url()) {
		t.Errorf("the set-up is not in the log (is the capture working?):\n%s", logged)
	}
}

// The email address and the code are shown as they are typed, the password is
// not, and each field says where the value goes.
func TestSetupFields(t *testing.T) {
	s := newFakeServer(t)
	s.set("2fa")
	u := newUser(t, serve(t, open(t, t.TempDir())), s.url())
	if err := u.manager.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		want, value string
		plain       bool
	}{{"email address", testEmail, true}, {"master password", testPassword, false}, {"authenticator app", testCode, true}} {
		d := u.next(step.want)
		if d.Plain != step.plain || !strings.Contains(d.Note, "Agents never see it") {
			t.Errorf("%s: plain=%t, note %q", step.want, d.Plain, d.Note)
		}
		d.OnAnswer(true, step.value)
	}
	u.next("is set up").OnAnswer(false, "")
}

// The user can see what is remembered, and end it.
func TestRememberedTexts(t *testing.T) {
	v, _ := setUp(t, newFakeServer(t))
	c := serve(t, v)
	m := &bitwarden.Manager{Client: c}
	ctx := t.Context()
	if got := m.LoginsText(ctx); !strings.Contains(got, "Nothing is remembered") {
		t.Errorf("logins = %q", got)
	}
	if err := c.Remember(ctx, bitwarden.Remembered{Agent: "clutch", ItemID: idA, ItemName: "Shop", Site: "shop.com"}); err != nil {
		t.Fatal(err)
	}
	list, err := c.Remembered(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("remembered = %+v, %v", list, err)
	}
	for _, want := range []string{list[0].ID, "clutch", "Shop", "shop.com"} {
		if got := m.LoginsText(ctx); !strings.Contains(got, want) {
			t.Errorf("logins lacks %q: %q", want, got)
		}
	}
	if got := m.ForgetText(ctx, "zz"); !strings.HasPrefix(got, "❌") {
		t.Errorf("forget of an unknown id = %q", got)
	}
	if got := m.ForgetText(ctx, list[0].ID); !strings.HasPrefix(got, "✅") {
		t.Errorf("forget = %q", got)
	}
	if got := m.LoginsText(ctx); !strings.Contains(got, "Nothing is remembered") {
		t.Errorf("logins after the forget = %q", got)
	}
}

// Cancel ends the set-up with nothing stored, and a new one can start.
func TestSetupCancel(t *testing.T) {
	u := newUser(t, serve(t, open(t, t.TempDir())), newFakeServer(t).url())
	if err := u.manager.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.types("email address", testEmail)
	u.next("master password").OnAnswer(false, "")
	if got := u.manager.StatusText(t.Context()); !strings.Contains(got, "not set up") {
		t.Errorf("status = %q", got)
	}
	// The flow ends just after the answer, on its own goroutine.
	for u.manager.Setup(t.Context()) != nil {
	}
	u.next("email address").OnAnswer(false, "")
}

// Removal asks first; it is done only after the user confirms.
func TestRemoveDialogs(t *testing.T) {
	v, _ := setUp(t, newFakeServer(t))
	u := newUser(t, serve(t, v), "")
	if err := u.manager.Remove(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.next("Remove Bitwarden").OnAnswer(false, "")
	for u.manager.Remove(t.Context()) != nil {
	}
	d := u.next("Remove Bitwarden")
	if got := u.manager.StatusText(t.Context()); !strings.HasPrefix(got, "✅") {
		t.Errorf("status before the user confirmed = %q", got)
	}
	d.OnAnswer(true, "")
	u.next("is removed").OnAnswer(false, "")
	if got := u.manager.StatusText(t.Context()); !strings.Contains(got, "not set up") {
		t.Errorf("status = %q", got)
	}
}

// Every fetch and write leaves exactly one log line with the agent, the item,
// the site and the purpose, a failed one too, and never a value.
func TestOneLogLinePerUse(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d-user", "s3cret-pw", "https://shop.com"))
	v, _ := setUp(t, s)
	c := serve(t, v)
	logged := captureLog(t)
	ctx := t.Context()
	use := bitwarden.Use{Agent: "clutch", Site: "shop.com", Purpose: "log in"}
	newPassword := "n3w-pw"
	check := func(what, item string, wantErr bool, err error) {
		t.Helper()
		if (err != nil) != wantErr {
			t.Fatalf("%s: err = %v", what, err)
		}
		out := logged.String()
		if n := strings.Count(out, "\n"); n != 1 {
			t.Errorf("%s left %d log lines:\n%s", what, n, out)
		}
		for _, part := range []string{"vault " + what, "agent=clutch", item, `site="shop.com"`, `purpose="log in"`} {
			if !strings.Contains(out, part) {
				t.Errorf("%s: the log line lacks %q: %s", what, part, out)
			}
		}
		for _, value := range []string{"s3cret-pw", newPassword, "d-user"} {
			if strings.Contains(out, value) {
				t.Errorf("%s: the log line holds %q: %s", what, value, out)
			}
		}
		logged.mu.Lock()
		logged.b.Reset()
		logged.mu.Unlock()
	}
	_, err := c.Fetch(ctx, use, idA)
	check("fetch", `item="Shop"`, false, err)
	_, err = c.Fetch(ctx, use, idB)
	check("fetch", idB, true, err)
	if bitwarden.KindOf(err) != bitwarden.KindNotFound {
		t.Errorf("kind over the socket = %s", bitwarden.KindOf(err))
	}
	_, err = c.Create(ctx, use, bitwarden.NewLogin{Name: "New", Site: "https://new.com", Username: "d-user", Password: newPassword})
	check("create", `item="New"`, false, err)
	_, err = c.Change(ctx, use, idA, bitwarden.Change{Password: &newPassword})
	check("change", `item="Shop"`, false, err)
	_, err = c.Trash(ctx, use, idA)
	check("trash", `item="Shop"`, false, err)
	s.set("down")
	_, err = c.Create(ctx, use, bitwarden.NewLogin{Name: "Lost", Site: "https://new.com", Username: "d-user", Password: newPassword})
	check("create", `item="Lost"`, true, err)
	if bitwarden.KindOf(err) != bitwarden.KindServer {
		t.Errorf("create with the server away = %s: %v", bitwarden.KindOf(err), err)
	}
}
