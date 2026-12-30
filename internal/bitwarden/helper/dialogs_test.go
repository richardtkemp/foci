package helper

import (
	"bytes"
	"context"
	"errors"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/log"
	"foci/internal/signed"
	"foci/internal/signed/signedtest"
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
	go func() { done <- Serve(ctx, l, v, nil) }()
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

// user answers the dialogs as they come, on one device.
type user struct {
	t       *testing.T
	dev     *signedtest.Device
	manager *bitwarden.Manager
	shown   chan bitwarden.Dialog
}

func newUser(t *testing.T, c *bitwarden.Client, dev *signedtest.Device, server string) *user {
	u := &user{t: t, dev: dev, shown: make(chan bitwarden.Dialog, 1)}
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

// asked is the next dialog, which must be a statement for action.
func (u *user) asked(action bitwarden.Action, want string) bitwarden.Dialog {
	u.t.Helper()
	d := u.next(want)
	if got := parse(u.t, d.Statement).Action; got != action {
		u.t.Fatalf("the dialog %q asks for %s, want %s", d.Title, got, action)
	}
	return d
}

// signs answers d with body.
func (u *user) signs(d bitwarden.Dialog, body string) {
	a := u.dev.Sign(d.Statement, body)
	d.OnAnswer(&a)
}

func (u *user) enters(d bitwarden.Dialog, e bitwarden.Entered) {
	u.t.Helper()
	e.Key = u.dev.Key()
	u.signs(d, sealed(u.t, d.Statement, e))
}

// again starts a flow once the one before it, which ends on its own goroutine,
// is over.
func (u *user) again(start func(context.Context) error) {
	u.t.Helper()
	for {
		err := start(u.t.Context())
		if err == nil {
			return
		}
		if !strings.Contains(err.Error(), "already open") {
			u.t.Fatal(err)
		}
	}
}

// The whole set-up from the app: a wrong password and a wrong code each give a
// plain message and another try. No typed value reaches the log or the gateway.
func TestSetupDialogs(t *testing.T) {
	logged := captureLog(t)
	s := newFakeServer(t)
	s.set("2fa")
	u := newUser(t, serve(t, open(t, t.TempDir())), signedtest.New(t), s.url())
	if err := u.manager.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}
	first := u.asked(bitwarden.ActionSetup, "Set up Bitwarden")
	if err := u.manager.Setup(t.Context()); err == nil || !strings.Contains(err.Error(), "already open") {
		t.Errorf("a second set-up at the same time: %v", err)
	}
	typed := bitwarden.Entered{Email: testEmail, Password: "wrong-password"}
	if body := sealed(t, first.Statement, typed); strings.Contains(body, testEmail) || strings.Contains(body, "wrong-password") {
		t.Errorf("the gateway can read what was typed: %s", body)
	}
	u.enters(first, typed)
	u.enters(u.asked(bitwarden.ActionSetup, "password is wrong"), bitwarden.Entered{Email: testEmail, Password: testPassword, Name: "Phone"})
	u.enters(u.asked(bitwarden.ActionSetupCode, "Set up Bitwarden"), bitwarden.Entered{Code: "999999"})
	u.enters(u.asked(bitwarden.ActionSetupCode, "refused"), bitwarden.Entered{Code: testCode})
	u.next("is set up").OnAnswer(nil)

	if got := u.manager.StatusText(t.Context()); !strings.HasPrefix(got, "✅") || strings.Contains(got, "⚠️") {
		t.Errorf("status = %q", got)
	}
	if got := u.manager.DevicesText(t.Context()); !strings.Contains(got, "Phone") || !strings.Contains(got, signed.KeyID(u.dev.Key())) {
		t.Errorf("devices = %q", got)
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

// A second device registers with the master password. Then the logins that
// sleep are shown, and one signature wakes them.
func TestRegisterDialogs(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, _, phone := setUp(t, s)
	allow(t, v, phone, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), remember)
	u := newUser(t, serve(t, v), phone, s.url())
	// Without its only device the vault can approve nothing, and says so.
	if err := u.manager.Unregister(t.Context(), signed.KeyID(phone.Key())); err != nil {
		t.Fatal(err)
	}
	u.signs(u.asked(bitwarden.ActionRemoveDevice, "Remove a device"), "{}")
	u.next("is removed").OnAnswer(nil)
	for what, got := range map[string]string{"status": u.manager.StatusText(t.Context()), "devices": u.manager.DevicesText(t.Context())} {
		if !strings.Contains(got, "/bitwarden register") {
			t.Errorf("%s = %q", what, got)
		}
	}
	if got := u.manager.LoginsText(t.Context()); !strings.Contains(got, "💤") || !strings.Contains(got, "/bitwarden confirm") {
		t.Errorf("logins = %q", got)
	}

	u.dev = signedtest.New(t)
	answer := func(d bitwarden.Dialog, password string) string {
		a, confirm := prove(t, u.dev, d.Statement, password, "Mac", "")
		d.OnAnswer(&a)
		return confirm
	}
	u.again(u.manager.Register)
	answer(u.asked(bitwarden.ActionRegister, "Register this device"), "wrong")
	d := u.asked(bitwarden.ActionRegister, "not the master password")
	want := bitwarden.Registered{StatementID: parse(t, d.Statement).ID, Confirm: answer(d, testPassword)}
	d = u.next("**Mac** can approve")
	if d.Registered == nil || *d.Registered != want {
		t.Errorf("the device gets %+v, want %+v", d.Registered, want)
	}
	d.OnAnswer(nil)
	u.signs(u.asked(bitwarden.ActionConfirm, "Keep the remembered logins"), "{}")
	u.next("are kept").OnAnswer(nil)
	if got := u.manager.LoginsText(t.Context()); strings.Contains(got, "💤") || !strings.Contains(got, "Shop") {
		t.Errorf("logins = %q", got)
	}
}

// What stops a flow before its first dialog is said where the command was
// sent. What stops it later is said in a dialog.
func TestDialogsThatCannotStart(t *testing.T) {
	v, _, dev := setUp(t, newFakeServer(t))
	u := newUser(t, serve(t, v), dev, "https://x")
	present := u.manager.Present
	u.manager.Present = func(bitwarden.Dialog) error { return errors.New("update the app") }
	if err := u.manager.Register(t.Context()); err == nil || !strings.Contains(err.Error(), "update the app") {
		t.Errorf("an old app: %v", err)
	}
	u.manager.Present = present
	if err := u.manager.Unregister(t.Context(), "nope"); bitwarden.KindOf(err) != bitwarden.KindNotFound {
		t.Errorf("an unknown device: %v", err)
	}
	u.again(u.manager.Remove)
	d := u.asked(bitwarden.ActionRemove, "Remove Bitwarden")
	forged := signedtest.New(t).Sign(d.Statement, "{}")
	d.OnAnswer(&forged)
	u.next("not registered").OnAnswer(nil)
}

// The user can see what is remembered, and end it.
func TestRememberedTexts(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, _, dev := setUp(t, s)
	c := serve(t, v)
	m := &bitwarden.Manager{Client: c}
	ctx := t.Context()
	if got := m.LoginsText(ctx); !strings.Contains(got, "Nothing is remembered") {
		t.Errorf("logins = %q", got)
	}
	allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), remember)
	list, err := c.Remembered(ctx)
	if err != nil || len(list) != 1 {
		t.Fatalf("remembered = %+v, %v", list, err)
	}
	for _, want := range []string{list[0].ID, "clutch", "Shop", "shop.com"} {
		if got := m.LoginsText(ctx); !strings.Contains(got, want) || strings.Contains(got, "💤") {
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
	u := newUser(t, serve(t, open(t, t.TempDir())), signedtest.New(t), newFakeServer(t).url())
	if err := u.manager.Setup(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.asked(bitwarden.ActionSetup, "Set up Bitwarden").OnAnswer(nil)
	if got := u.manager.StatusText(t.Context()); !strings.Contains(got, "not set up") {
		t.Errorf("status = %q", got)
	}
	u.again(u.manager.Setup)
	u.asked(bitwarden.ActionSetup, "Set up Bitwarden").OnAnswer(nil)
}

// Removal asks first; it is done only after the user signs.
func TestRemoveDialogs(t *testing.T) {
	v, _, dev := setUp(t, newFakeServer(t))
	u := newUser(t, serve(t, v), dev, "")
	if err := u.manager.Remove(t.Context()); err != nil {
		t.Fatal(err)
	}
	u.asked(bitwarden.ActionRemove, "Remove Bitwarden").OnAnswer(nil)
	u.again(u.manager.Remove)
	d := u.asked(bitwarden.ActionRemove, "Remove Bitwarden")
	if got := u.manager.StatusText(t.Context()); !strings.HasPrefix(got, "✅") {
		t.Errorf("status before the user confirmed = %q", got)
	}
	u.signs(d, "{}")
	u.next("is removed").OnAnswer(nil)
	if got := u.manager.StatusText(t.Context()); !strings.Contains(got, "not set up") {
		t.Errorf("status = %q", got)
	}
}

// Every fetch and write leaves exactly one log line with the agent, the item,
// the site and the purpose, a failed one too, and never a value.
func TestOneLogLinePerUse(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d-user", "s3cret-pw", "https://shop.com"))
	v, _, dev := setUp(t, s)
	c := serve(t, v)
	login := allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), "{}")
	change := allow(t, v, dev, about(bitwarden.ActionChangePassword, "clutch", idA, "shop.com"), "{}")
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
	_, err := c.Fetch(ctx, use, idA, login, bitwarden.PartPassword)
	check("fetch", `item="Shop"`, false, err)
	_, err = c.Fetch(ctx, use, idB, login, bitwarden.PartPassword)
	check("fetch", idB, true, err)
	if bitwarden.KindOf(err) != bitwarden.KindNotApproved {
		t.Errorf("kind over the socket = %s", bitwarden.KindOf(err))
	}
	made, err := c.Create(ctx, use, bitwarden.NewLogin{Name: "New", Site: "https://new.com", Username: "d-user", Password: newPassword})
	check("create", `item="New"`, false, err)
	_, err = c.Change(ctx, use, idA, change, bitwarden.Change{Password: &newPassword})
	check("change", `item="Shop"`, false, err)
	_, err = c.Undo(ctx, use, change)
	check("undo", `item="Shop"`, false, err)
	_, err = c.Trash(ctx, use, made.ID)
	check("trash", `item="New"`, false, err)
	s.set("down")
	_, err = c.Create(ctx, use, bitwarden.NewLogin{Name: "Lost", Site: "https://new.com", Username: "d-user", Password: newPassword})
	check("create", `item="Lost"`, true, err)
	if bitwarden.KindOf(err) != bitwarden.KindServer {
		t.Errorf("create with the server away = %s: %v", bitwarden.KindOf(err), err)
	}
}
