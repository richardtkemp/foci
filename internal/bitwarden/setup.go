package bitwarden

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"

	"foci/internal/signed"
)

// AnswerTimeout is how long each dialog waits for the user.
const AnswerTimeout = 10 * time.Minute

// Dialog is one app-wide dialog of the user's own Bitwarden commands. What the
// user types stays in the app: it leaves it sealed, or not at all (approval.go).
type Dialog struct {
	ID    string
	Title string
	Text  string // for a dialog with a Statement: what went wrong before
	// Statement, when set, is what the user answers. Without one the dialog only
	// tells something.
	Statement string
	// Registered, when set, proves to the device that has just been registered
	// that the helper knows the password.
	Registered *Registered
	// OnAnswer takes the device's answer, nil for Cancel.
	OnAnswer func(*signed.Answer)
}

// Registered is the outcome of a registration, for the device that asked.
type Registered struct {
	StatementID string
	Confirm     string // Approved.Confirm
}

// Manager runs the user's Bitwarden dialogs, one flow at a time.
type Manager struct {
	Client *Client
	// Server returns the address of the user's Bitwarden server, as configured now.
	Server func() string
	// Present shows a dialog in the foci app. An error means no device can.
	Present func(Dialog) error
	// Dismiss closes a dialog nobody answered.
	Dismiss func(id string)
	// Timeout replaces AnswerTimeout (tests).
	Timeout time.Duration

	mu   sync.Mutex
	busy bool
}

// errStopped ends a flow the user cancelled or left unanswered.
var errStopped = errors.New("stopped")

// Setup starts the set-up dialogs. An error says why they could not start;
// after that everything the user must know is in the dialogs.
func (m *Manager) Setup(ctx context.Context) error {
	server := m.Server()
	if server == "" {
		return errors.New("set the address of your Bitwarden server first: bitwarden.server_url in Settings (for example https://vault.example.com)")
	}
	if err := CheckServerURL(server); err != nil {
		return err
	}
	return m.start(ctx, func(f *flow) error { return f.setup(server) })
}

// Register starts the dialogs that make a device able to approve.
func (m *Manager) Register(ctx context.Context) error { return m.start(ctx, (*flow).register) }

// Confirm starts the dialog that takes over the remembered logins that sleep.
func (m *Manager) Confirm(ctx context.Context) error { return m.start(ctx, (*flow).confirm) }

// Remove starts the removal dialog.
func (m *Manager) Remove(ctx context.Context) error { return m.start(ctx, (*flow).remove) }

// Unregister starts the dialog that removes the device id.
func (m *Manager) Unregister(ctx context.Context, id string) error {
	if id == "" {
		return errors.New("say which one: /bitwarden unregister <id>. /bitwarden devices shows the ids")
	}
	return m.start(ctx, func(f *flow) error { return f.unregister(id) })
}

// flow is one run of dialogs. shown is closed once the first is on a device.
type flow struct {
	*Manager
	shown chan struct{}
}

// start runs a flow in the background and returns when its first dialog shows.
// An error is why none could: the user reads it where the command was sent.
func (m *Manager) start(ctx context.Context, run func(*flow) error) error {
	if _, err := m.Client.Status(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	if m.busy {
		m.mu.Unlock()
		return errors.New("a Bitwarden dialog is already open in the foci app: answer or cancel it first")
	}
	m.busy = true
	m.mu.Unlock()
	f := &flow{Manager: m, shown: make(chan struct{})}
	ended := make(chan error, 1)
	go func() {
		err := errors.New("the dialogs failed inside foci")
		defer func() {
			if r := recover(); r != nil {
				logger.Errorf("recovered panic in the Bitwarden dialogs: %v\n%s", r, debug.Stack())
			}
			m.mu.Lock()
			m.busy = false
			m.mu.Unlock()
			ended <- err
		}()
		if err = run(f); err != nil && !errors.Is(err, errStopped) {
			logger.Warnf("Bitwarden dialogs: %v", err)
		}
	}()
	select {
	case <-f.shown:
		return nil
	case err := <-ended:
		return err
	}
}

// setup asks for the account, and for the two-step code if the server wants
// one, until both are right.
func (f *flow) setup(server string) error {
	st, err := f.Client.Status(context.Background())
	if err != nil {
		return err
	}
	q, problem := Ask{Action: ActionSetup, Server: server}, ""
	for {
		err := f.approve(q, "Set up Bitwarden", problem)
		if errors.As(err, new(notAsked)) && q.Action == ActionSetup {
			return f.failed("Bitwarden was not set up", err)
		}
		switch KindOf(err) {
		case "":
			logger.Infof("Bitwarden is set up on %s", server)
			text := "foci can use your vault now."
			if len(st.Devices) == 0 {
				text += " Requests are approved on the device you did this on. For another one, send `/bitwarden register` there."
			}
			return f.tell("Bitwarden is set up", text, nil)
		case KindNeedsCode:
			q.Action, problem = ActionSetupCode, ""
		case KindBadCode:
			q.Action, problem = ActionSetupCode, "The code was refused: "+err.Error()
		default:
			if errors.Is(err, errStopped) || errors.Is(err, errNotShown) {
				return err
			}
			logger.Warnf("Bitwarden set-up on %s failed: %s: %v", server, KindOf(err), err)
			q.Action, problem = ActionSetup, "That did not work: "+err.Error()
		}
	}
}

func (f *flow) register() error {
	problem := ""
	for {
		var body RegisterBody
		a, done, err := f.approveWith(Ask{Action: ActionRegister}, "Register this device", problem)
		switch {
		case err == nil:
			_ = json.Unmarshal([]byte(a.Body), &body) // the helper has read it
			logger.Infof("the device %q can approve Bitwarden requests", body.Name)
			if err := f.tell("A device is registered", fmt.Sprintf("**%s** can approve Bitwarden requests now. `/bitwarden devices` lists all that can. If this was not you, remove it there.", plainText(body.Name)), done); err != nil && !errors.Is(err, errStopped) {
				return err
			}
			if err := f.confirm(); KindOf(err) != KindNotFound {
				return err
			}
			return nil
		case KindOf(err) == KindBadLogin:
			problem = "That did not work: " + err.Error()
		default:
			return f.failed("The device was not registered", err)
		}
	}
}

func (f *flow) confirm() error {
	err := f.approve(Ask{Action: ActionConfirm}, "Keep the remembered logins", "")
	switch {
	case err == nil:
		return f.tell("The remembered logins are kept", "Agents use them without asking you, as before.", nil)
	case KindOf(err) == KindNotFound:
		return err
	}
	return f.failed("The remembered logins are not confirmed", err)
}

func (f *flow) remove() error {
	if err := f.approve(Ask{Action: ActionRemove}, "Remove Bitwarden", ""); err != nil {
		return f.failed("Bitwarden was not removed", err)
	}
	logger.Infof("Bitwarden was removed")
	return f.tell("Bitwarden is removed", "✅ foci no longer has your master password or your vault.", nil)
}

func (f *flow) unregister(id string) error {
	if err := f.approve(Ask{Action: ActionRemoveDevice, DeviceID: id}, "Remove a device", ""); err != nil {
		return f.failed("The device was not removed", err)
	}
	return f.tell("The device is removed", "✅ It cannot approve any more. Remembered logins it had signed ask again, until you send `/bitwarden confirm`.", nil)
}

// failed tells the user why a flow ended, if a dialog of it was seen. Else the
// caller of start does.
func (f *flow) failed(title string, err error) error {
	if errors.Is(err, errStopped) || errors.Is(err, errNotShown) {
		return err
	}
	select {
	case <-f.shown:
		logger.Warnf("%s: %v", title, err)
		return f.tell(title, "❌ "+err.Error(), nil)
	default:
		return err
	}
}

// approve gets a signature for q and hands it in. problem says what went wrong
// before.
func (f *flow) approve(q Ask, title, problem string) error {
	_, _, err := f.approveWith(q, title, problem)
	return err
}

// notAsked is an error from before the user saw anything: another try would
// fail the same way.
type notAsked struct{ error }

func (e notAsked) Unwrap() error { return e.error }

func (f *flow) approveWith(q Ask, title, problem string) (*signed.Answer, *Registered, error) {
	q.Wait = f.timeout()
	ctx := context.Background()
	statement, err := f.Client.Ask(ctx, q)
	if err != nil {
		return nil, nil, notAsked{err}
	}
	id, err := StatementID(statement)
	if err != nil {
		return nil, nil, notAsked{err}
	}
	if problem != "" {
		problem = "❌ " + problem
	}
	a, err := f.show(Dialog{Title: title, Text: problem, Statement: statement})
	if err != nil {
		return nil, nil, err
	}
	if a == nil {
		return nil, nil, errStopped
	}
	r, err := f.Client.Approve(ctx, id, *a)
	return a, &Registered{StatementID: id, Confirm: r.Confirm}, err
}

func (f *flow) tell(title, text string, r *Registered) error {
	_, err := f.show(Dialog{Title: title, Text: text, Registered: r})
	return err
}

// errNotShown is a dialog that no device can show.
var errNotShown = errors.New("the foci app cannot show the dialog")

func (m *Manager) timeout() time.Duration {
	if m.Timeout > 0 {
		return m.Timeout
	}
	return AnswerTimeout
}

// show shows d and waits for the answer.
func (f *flow) show(d Dialog) (*signed.Answer, error) {
	got := make(chan *signed.Answer, 1)
	d.ID = "bitwarden-" + rand.Text()
	d.OnAnswer = func(a *signed.Answer) {
		select {
		case got <- a:
		default:
		}
	}
	if err := f.Present(d); err != nil {
		return nil, fmt.Errorf("%w: %w", errNotShown, err)
	}
	select {
	case <-f.shown:
	default:
		close(f.shown)
	}
	t := time.NewTimer(f.timeout())
	defer t.Stop()
	select {
	case a := <-got:
		return a, nil
	case <-t.C:
		f.Dismiss(d.ID)
		return nil, errStopped
	}
}

// plainText keeps a name from carrying markdown.
func plainText(s string) string {
	return strings.Map(func(r rune) rune {
		if strings.ContainsRune("`*_|[]<>\r\n", r) {
			return ' '
		}
		return r
	}, s)
}

// StatusText is /bitwarden status.
func (m *Manager) StatusText(ctx context.Context) string {
	st, err := m.Client.Status(ctx)
	switch {
	case err != nil:
		return "❌ " + err.Error()
	case !st.SetUp:
		return "Bitwarden is not set up. Run /bitwarden setup: the dialogs open in the foci app."
	case st.Problem != nil:
		return fmt.Sprintf("❌ Bitwarden is set up on %s but cannot be used now: %v", st.Server, st.Problem)
	}
	text := fmt.Sprintf("✅ Bitwarden is set up on %s. The vault opens and is up to date.", st.Server)
	if len(st.Devices) == 0 {
		return text + "\n\n⚠️ No device can approve requests yet. " + registerHint
	}
	return text + fmt.Sprintf(" Devices that can approve: %d.", len(st.Devices))
}

// registerHint says how a device gets to approve.
const registerHint = "Send `/bitwarden register` in the foci app, on the device that will approve. It asks for your master password and your fingerprint."

// DevicesText is /bitwarden devices.
func (m *Manager) DevicesText(ctx context.Context) string {
	st, err := m.Client.Status(ctx)
	if err != nil {
		return "❌ " + err.Error()
	}
	if len(st.Devices) == 0 {
		return "No device can approve Bitwarden requests. " + registerHint
	}
	var b strings.Builder
	b.WriteString("These devices can approve Bitwarden requests. `/bitwarden unregister <id>` removes one.\n\n| Id | Device | Since |\n|---|---|---|\n")
	for _, d := range st.Devices {
		fmt.Fprintf(&b, "| `%s` | %s | %s |\n", d.ID, plainText(d.Name), d.Added.Local().Format("2 Jan 2006"))
	}
	return b.String()
}

// LoginsText is /bitwarden logins.
func (m *Manager) LoginsText(ctx context.Context) string {
	list, err := m.Client.Remembered(ctx)
	if err != nil {
		return "❌ " + err.Error()
	}
	if len(list) == 0 {
		return "Agents ask you before every use of a login. Nothing is remembered."
	}
	var b strings.Builder
	b.WriteString("These logins are used without asking you, and their sites stay signed in. `/bitwarden forget <id>` ends both for one.\n\n| Id | Agent | Login | Site | Since |\n|---|---|---|---|---|\n")
	asleep := false
	for _, r := range list {
		mark := ""
		if r.Asleep {
			asleep, mark = true, " 💤"
		}
		fmt.Fprintf(&b, "| `%s`%s | %s | %s | %s | %s |\n", r.ID, mark, r.Agent, strings.ReplaceAll(r.ItemName, "|", " "), r.Site, r.Since.Local().Format("2 Jan 2006"))
	}
	if asleep {
		b.WriteString("\n💤 No registered device has signed these, so they ask you each time. `/bitwarden confirm` wakes them all.\n")
	}
	return b.String()
}

// ForgetText is /bitwarden forget.
func (m *Manager) ForgetText(ctx context.Context, id string) string {
	if id == "" {
		return "Say which one: /bitwarden forget <id>. /bitwarden logins shows the ids."
	}
	r, err := m.Client.Forget(ctx, id)
	if err != nil {
		return "❌ " + err.Error()
	}
	return fmt.Sprintf("✅ %s asks you again before it uses the login %q on %s. A browser it has open now stays signed in there until it closes.", r.Agent, r.ItemName, r.Site)
}
