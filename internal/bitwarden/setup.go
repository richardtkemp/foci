package bitwarden

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"
	"time"
)

// AnswerTimeout is how long each dialog waits for the user.
const AnswerTimeout = 10 * time.Minute

// Dialog is one app-wide dialog of the set-up or the removal. The user's
// values go from the app to the gateway in the dialog's answer and from there
// only to the helper: never to an agent, a log or a chat.
type Dialog struct {
	ID    string
	Title string
	Text  string
	// Confirm is the label of the button that goes on, empty for a dialog that
	// only tells the user something.
	Confirm string
	// Value, when set, is the label of a field shown after Confirm; Note is the
	// text above it. The field is masked unless Plain.
	Value, Note string
	Plain       bool
	// OnAnswer takes the user's answer: ok is false for Cancel.
	OnAnswer func(ok bool, value string)
}

// Manager runs the set-up and removal dialogs, one at a time.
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
	return m.start(ctx, func() error { return m.setup(server) })
}

// Remove starts the removal dialog.
func (m *Manager) Remove(ctx context.Context) error { return m.start(ctx, m.remove) }

// start checks that the helper answers, then runs flow in the background.
func (m *Manager) start(ctx context.Context, flow func() error) error {
	if _, err := m.Client.Status(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.busy {
		return errors.New("a Bitwarden dialog is already open in the foci app: answer or cancel it first")
	}
	m.busy = true
	go func() {
		defer func() {
			if r := recover(); r != nil {
				logger.Errorf("recovered panic in the Bitwarden dialogs: %v\n%s", r, debug.Stack())
			}
			m.mu.Lock()
			m.busy = false
			m.mu.Unlock()
		}()
		if err := flow(); err != nil && !errors.Is(err, errStopped) {
			logger.Warnf("Bitwarden dialogs: %v", err)
		}
	}()
	return nil
}

// setup asks for the email address, the password and, if the account wants
// one, the code, and starts again at the step whose value was refused.
func (m *Manager) setup(server string) error {
	a := Account{Server: server}
	problem := ""
	for {
		if a.Email == "" {
			email, err := m.ask("Set up Bitwarden: email", problem, fmt.Sprintf("foci will log in to **%s** and keep your master password on this host, where agents cannot read it.\n\nFirst, the email address of your Bitwarden account.", server), "Email address", true)
			if err != nil {
				return err
			}
			a.Email, problem = strings.TrimSpace(email), ""
		}
		if a.Password == "" {
			pw, err := m.ask("Set up Bitwarden: master password", problem, "Now your Bitwarden master password.", "Master password", false)
			if err != nil {
				return err
			}
			a.Password, problem = pw, ""
		}
		err := m.Client.setup(context.Background(), a)
		a.Code = ""
		switch KindOf(err) {
		case "":
			logger.Infof("Bitwarden is set up on %s", server)
			return m.tell("Bitwarden is set up", "foci can use your vault now.")
		case KindNeedsCode, KindBadCode:
			if KindOf(err) == KindBadCode {
				problem = "The code was refused: " + err.Error()
			}
			code, askErr := m.ask("Set up Bitwarden: code", problem, "Your account uses two-step login. The code your authenticator app shows now.", "6-digit code", true)
			if askErr != nil {
				return askErr
			}
			a.Code, problem = strings.ReplaceAll(strings.TrimSpace(code), " ", ""), ""
		default:
			logger.Warnf("Bitwarden set-up on %s failed: %s: %v", server, KindOf(err), err)
			problem = "That did not work: " + err.Error()
			a.Email, a.Password = "", ""
		}
	}
}

func (m *Manager) remove() error {
	if _, err := m.show(Dialog{Title: "Remove Bitwarden", Confirm: "Remove",
		Text: "foci forgets your master password and deletes its copy of the vault from this host. Nothing changes in Bitwarden itself."}); err != nil {
		return err
	}
	if err := m.Client.remove(context.Background()); err != nil {
		logger.Warnf("Bitwarden removal failed: %v", err)
		return m.tell("Bitwarden was not removed", "❌ "+err.Error())
	}
	logger.Infof("Bitwarden was removed")
	return m.tell("Bitwarden is removed", "✅ foci no longer has your master password or your vault.")
}

// valueNote is the text above every field.
const valueNote = "Agents never see it."

// ask shows one step that takes a value. problem says what went wrong before.
func (m *Manager) ask(title, problem, text, label string, plain bool) (string, error) {
	if problem != "" {
		text = "❌ " + problem + "\n\n" + text
	}
	return m.show(Dialog{Title: title, Text: text, Confirm: "Continue", Value: label, Note: valueNote, Plain: plain})
}

func (m *Manager) tell(title, text string) error {
	_, err := m.show(Dialog{Title: title, Text: text})
	return err
}

// show shows d and waits for the answer.
func (m *Manager) show(d Dialog) (string, error) {
	type answer struct {
		ok    bool
		value string
	}
	got := make(chan answer, 1)
	d.ID = "bitwarden-" + rand.Text()
	d.OnAnswer = func(ok bool, value string) {
		select {
		case got <- answer{ok, value}:
		default:
		}
	}
	if err := m.Present(d); err != nil {
		return "", err
	}
	timeout := m.Timeout
	if timeout <= 0 {
		timeout = AnswerTimeout
	}
	t := time.NewTimer(timeout)
	defer t.Stop()
	select {
	case a := <-got:
		if !a.ok {
			return "", errStopped
		}
		return a.value, nil
	case <-t.C:
		m.Dismiss(d.ID)
		return "", errStopped
	}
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
	return fmt.Sprintf("✅ Bitwarden is set up on %s. The vault opens and is up to date.", st.Server)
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
	for _, r := range list {
		fmt.Fprintf(&b, "| `%s` | %s | %s | %s | %s |\n", r.ID, r.Agent, strings.ReplaceAll(r.ItemName, "|", " "), r.Site, r.Since.Local().Format("2 Jan 2006"))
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
