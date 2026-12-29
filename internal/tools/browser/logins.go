package browser

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"runtime/debug"
	"slices"
	"strings"
	"time"

	"foci/internal/bitwarden"
	"foci/internal/log"
	"foci/internal/session"
	"foci/internal/tools"
)

// logins.go lets an agent use the logins in the user's Bitwarden, and save new
// ones, without seeing a password (#3571). This file is the only agent path to
// the vault's Fetch, Change and Trash, and holds the rules for them:
//
//   - Fetch and typing: only on a site the item matches (site.go), and only
//     after the user approved it or remembered it. An agent's own new login is
//     remembered for that agent.
//   - Kept and Keep: only the site of a remembered login (kept.go).
//   - Change: only after the user's approval, except for the item made in the
//     sign-up that is going on in this browser.
//   - Trash: only that item.
//   - a card: card.go.

var loginLog = log.NewComponentLogger("browser")

// Vault is the user's Bitwarden vault (*bitwarden.Client).
type Vault interface {
	Find(ctx context.Context, q bitwarden.Query) ([]bitwarden.Item, error)
	Fetch(ctx context.Context, u bitwarden.Use, id string) (bitwarden.Secrets, error)
	Create(ctx context.Context, u bitwarden.Use, l bitwarden.NewLogin) (bitwarden.Item, error)
	Change(ctx context.Context, u bitwarden.Use, id string, ch bitwarden.Change) (bitwarden.Item, error)
	Trash(ctx context.Context, u bitwarden.Use, id string) (bitwarden.Item, error)
	Remembered(ctx context.Context) ([]bitwarden.Remembered, error)
	Remember(ctx context.Context, r bitwarden.Remembered) error
	Keep(ctx context.Context, k bitwarden.Kept) error
	Kept(ctx context.Context, agent string) ([]bitwarden.Kept, error)
}

// Approval is one question to the user.
type Approval struct {
	ID    string
	Title string
	Text  string // markdown
	// Checkbox, when set, is the label of a box the user can tick with Approve.
	Checkbox string
	// Picture, when set, is shown with the text. The user must see it: when no
	// device can show it, Present fails.
	Picture  *Picture
	OnAnswer func(approved, ticked bool)
}

// Logins connects the browser tool to the vault and the user.
type Logins struct {
	Vault Vault
	// Enabled reports whether the agent may use logins now.
	Enabled func() bool
	// Timeout is how long an approval waits for the user.
	Timeout func() time.Duration
	// Present shows an approval to the user. An error means nothing can show it.
	Present func(Approval) error
	// Dismiss closes an approval nobody answered.
	Dismiss func(id string)
	// Deliver sends the outcome of an approved call to the session that made it.
	Deliver func(sessionKey, text string)
}

// part is one of the values foci types.
type part string

const (
	partUsername part = "username"
	partPassword part = "password"
	partConfirm  part = "repeated password"
	partCode     part = "two-step code"
)

// partOrder is the order the fields are typed in.
var partOrder = []part{partUsername, partPassword, partConfirm, partCode,
	partNumber, partExpiry, partMonth, partYear, partSecurity, partHolder}

// loginState is what one browser holds for logins. BrowserManager.mu guards it.
type loginState struct {
	asking  *asking // the approval that is waiting; nil when none is
	granted map[grant]bool
	saved   *savedPassword
}

// asking is an approval that waits for the user.
type asking struct{ closed chan struct{} } // closed when the browser stops

// grant is one value the user approved and foci has not typed yet: a site can
// ask for the password and the code on separate pages of one login.
type grant struct {
	itemID, site string
	part         part
}

// savedPassword is the password foci last saved to the vault from this
// browser, while it is not known whether the site took it.
type savedPassword struct {
	item bitwarden.Item
	site string
	made bool   // the item was made in this sign-up; else its password was changed
	old  string // changed: the password before
}

// loginActions are the actions this file serves.
var loginActions = map[string]func(*loginCall) (tools.ToolResult, error){
	"find_login":      (*loginCall).find,
	"login":           (*loginCall).login,
	"sign_up":         (*loginCall).signUp,
	"change_password": (*loginCall).changePassword,
	"undo_password":   (*loginCall).undoPassword,
	"address":         (*loginCall).address,
	"find_card":       (*loginCall).findCard,
	"fill_card":       (*loginCall).fillCard,
}

// loginCall is one call of a login action.
type loginCall struct {
	*Logins
	ctx        context.Context
	pool       *SessionPool
	mgr        *BrowserManager
	sessionKey string
	agent      string
	p          browserParams
}

// runLogin runs a login action for the session.
func (p *SessionPool) runLogin(ctx context.Context, sessionKey string, mgr *BrowserManager, params browserParams) (tools.ToolResult, error) {
	l := p.logins
	if l == nil || !l.Enabled() {
		return tools.ToolResult{}, errors.New("Bitwarden logins are switched off for this agent: the user can switch them on with `logins = true` under [browser], for every agent or for this one")
	}
	key, err := session.ParseSessionKey(sessionKey)
	if err != nil {
		return tools.ToolResult{}, fmt.Errorf("a login needs a session: %w", err)
	}
	mgr.showPage()
	c := &loginCall{Logins: l, ctx: ctx, pool: p, mgr: mgr, sessionKey: sessionKey, agent: key.AgentID, p: params}
	return loginActions[params.Action](c)
}

func (c *loginCall) use(site, purpose string) bitwarden.Use {
	return bitwarden.Use{Agent: c.agent, Site: site, Purpose: purpose}
}

// maxFound is the most logins one search shows. A wider search is refused, so
// that no search lists the vault.
const maxFound = 20

func (c *loginCall) find() (tools.ToolResult, error) {
	q := bitwarden.Query{Type: bitwarden.TypeLogin, Site: strings.TrimSpace(c.p.Site), Name: strings.TrimSpace(c.p.Name)}
	if q.Site == "" && q.Name == "" {
		t, err := newTarget(c.mgr, nil)
		if err != nil {
			return tools.ToolResult{}, fmt.Errorf("find_login needs a site or a name, or an open page: %w", err)
		}
		q.Site = t.top.url
	}
	items, err := c.Vault.Find(c.ctx, q)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if len(items) == 0 {
		return tools.ToolResult{Text: "No saved login matches."}, nil
	}
	if len(items) > maxFound {
		return tools.ToolResult{}, fmt.Errorf("%d logins match: give a more exact site or name", len(items))
	}
	return tools.ToolResult{Text: describeItems(items)}, nil
}

func describeItems(items []bitwarden.Item) string {
	var b strings.Builder
	for _, it := range items {
		fmt.Fprintf(&b, "- %q item=%s", it.Name, it.ID)
		if it.Username != "" {
			fmt.Fprintf(&b, " username=%q", it.Username)
		}
		if len(it.Sites) > 0 {
			fmt.Fprintf(&b, " sites=%s", strings.Join(it.Sites, ","))
		}
		if it.HasCode {
			b.WriteString(" (has a two-step code)")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// matching returns the logins that match every site of t.
func (c *loginCall) matching(t *target) ([]bitwarden.Item, error) {
	var items []bitwarden.Item
	for i, s := range t.sites {
		found, err := c.Vault.Find(c.ctx, bitwarden.Query{Type: bitwarden.TypeLogin, Site: s.url})
		if err != nil {
			return nil, err
		}
		if i == 0 {
			items = found
			continue
		}
		items = slices.DeleteFunc(items, func(it bitwarden.Item) bool {
			return !slices.ContainsFunc(found, func(f bitwarden.Item) bool { return f.ID == it.ID })
		})
	}
	return items, nil
}

// pick returns the login the agent named, if it matches the site of t, or the
// only one that does.
func (c *loginCall) pick(t *target) (bitwarden.Item, error) {
	items, err := c.matching(t)
	if err != nil {
		return bitwarden.Item{}, err
	}
	if c.p.Item != "" {
		for _, it := range items {
			if it.ID == c.p.Item {
				return it, nil
			}
		}
		return bitwarden.Item{}, fmt.Errorf("the item is not a login saved for %s, so it is not used there", t)
	}
	switch {
	case len(items) == 0:
		return bitwarden.Item{}, fmt.Errorf("no login is saved for %s", t)
	case len(items) == 1:
		return items[0], nil
	case len(items) > maxFound:
		return bitwarden.Item{}, fmt.Errorf("%d logins are saved for %s: use find_login with a name, then give the item", len(items), t)
	}
	return bitwarden.Item{}, fmt.Errorf("more than one login is saved for %s. Ask the user which one, then give its item:\n%s", t, describeItems(items))
}

// newLoginTarget is newTarget for a call that types secrets.
func (c *loginCall) newLoginTarget(refs map[part]string) (*target, error) {
	t, err := newTarget(c.mgr, refs)
	if err != nil {
		return nil, err
	}
	return t, c.mgr.docs.canFill(t.doc)
}

func (c *loginCall) login() (tools.ToolResult, error) {
	refs := map[part]string{partUsername: c.p.UsernameRef, partPassword: c.p.PasswordRef, partCode: c.p.CodeRef}
	if refs[partUsername] == "" && refs[partPassword] == "" && refs[partCode] == "" {
		return tools.ToolResult{}, errors.New("login needs the field to fill: usernameRef, passwordRef or codeRef")
	}
	t, err := c.newLoginTarget(refs)
	if err != nil {
		return tools.ToolResult{}, err
	}
	it, err := c.pick(t)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if refs[partCode] != "" && !it.HasCode {
		return tools.ToolResult{}, fmt.Errorf("the login %q makes no two-step code: ask the user for the code", it.Name)
	}
	if c.mgr.hasGrants(it.ID, t) {
		return c.typeLogin(t, it)
	}
	list, err := c.Vault.Remembered(c.ctx)
	if err != nil {
		return tools.ToolResult{}, err
	}
	for _, r := range list {
		if r.Agent == c.agent && r.ItemID == it.ID && r.Site == t.key() {
			loginLog.Infof("login %q on %s: agent=%s: remembered", it.Name, t.key(), c.agent)
			c.mgr.keepSite(it, t, true)
			return c.typeLogin(t, it)
		}
	}
	covers := "the username and the password"
	if it.HasCode {
		covers = "the username, the password and the two-step code"
	}
	return c.ask(Approval{
		Title: "Log in",
		Text: fmt.Sprintf("**%s** asks to log in with a saved login.\n\n%s\nfoci types %s, once each. The agent does not see the password.",
			c.agent, table("Site", t.String(), "Login", it.Name, "Username", it.Username), covers),
		Checkbox: fmt.Sprintf("Do not ask again, and stay signed in: %s, this login, on %s", c.agent, t.key()),
	}, func(ticked bool) (tools.ToolResult, error) {
		note := ""
		if ticked {
			if err := c.remember(it, t.key()); err != nil {
				ticked = false
				note = "\n(It could not be remembered, so the next login asks again: " + err.Error() + ")"
			}
		}
		c.mgr.keepSite(it, t, ticked)
		c.mgr.grantLogin(it, t)
		res, err := c.typeLogin(t, it)
		res.Text += note
		return res, err
	})
}

func (c *loginCall) remember(it bitwarden.Item, site string) error {
	return c.Vault.Remember(c.ctx, bitwarden.Remembered{Agent: c.agent, ItemID: it.ID, ItemName: it.Name, Site: site})
}

// typeLogin fetches an approved login and types it.
func (c *loginCall) typeLogin(t *target, it bitwarden.Item) (tools.ToolResult, error) {
	if err := t.unchanged(c.mgr); err != nil {
		return tools.ToolResult{}, err
	}
	s, err := c.Vault.Fetch(c.ctx, c.use(t.key(), "log in"), it.ID)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if s.Login == nil {
		return tools.ToolResult{}, errors.New("the item is not a login")
	}
	values := map[part]string{partUsername: s.Login.Username, partPassword: s.Login.Password, partCode: s.Login.TOTP}
	if err := c.mgr.typeValues(t, values, func(p part) { c.mgr.dropGrant(it.ID, t, p) }); err != nil {
		return tools.ToolResult{}, err
	}
	// The site is asked with the password now saved, so nothing is left to undo.
	if c.p.PasswordRef != "" {
		c.mgr.settle(it.ID)
	}
	return c.typed(fmt.Sprintf("Filled the login %q.", it.Name))
}

// typed ends a call that typed values: Enter if asked for, and a snapshot.
func (c *loginCall) typed(text string) (tools.ToolResult, error) {
	if c.p.Submit {
		if err := pressEnter(c.mgr); err != nil {
			return tools.ToolResult{}, fmt.Errorf("%s But %w", text, err)
		}
		text += " Submitted."
	}
	return withAutoSnapshot(c.mgr, text), nil
}

func (c *loginCall) signUp() (tools.ToolResult, error) {
	username := strings.TrimSpace(c.p.Username)
	if c.p.PasswordRef == "" || username == "" {
		return tools.ToolResult{}, errors.New("sign_up needs passwordRef and username (the email address or name the account gets)")
	}
	password, err := newPassword(c.p.Length, c.p.Symbols)
	if err != nil {
		return tools.ToolResult{}, err
	}
	t, err := c.newLoginTarget(map[part]string{partUsername: c.p.UsernameRef, partPassword: c.p.PasswordRef, partConfirm: c.p.ConfirmRef})
	if err != nil {
		return tools.ToolResult{}, err
	}
	for _, s := range t.sites {
		if s.key != t.top.key {
			return tools.ToolResult{}, fmt.Errorf("the form on %s is of another site, %s: a login saved for one does not work on the other. Open the form's own page", t.top, s)
		}
	}
	// From here a call that is cut off must not leave a half-done sign-up.
	c.ctx = context.WithoutCancel(c.ctx)
	saved := c.mgr.savedPassword()
	if saved != nil && saved.made && saved.site == t.key() {
		if saved.item, err = c.Vault.Change(c.ctx, c.use(t.key(), "sign up: another password"), saved.item.ID,
			bitwarden.Change{Username: &username, Password: &password}); err != nil {
			return tools.ToolResult{}, err
		}
	} else {
		if !c.p.NewAccount {
			items, err := c.matching(t)
			if err != nil {
				return tools.ToolResult{}, err
			}
			if len(items) > 0 {
				return tools.ToolResult{}, fmt.Errorf("a login for %s exists: use it with the login action. Make a second account only if the user asked for one, with newAccount.\n%s", t, describeItems(items[:min(len(items), maxFound)]))
			}
		}
		it, err := c.Vault.Create(c.ctx, c.use(t.key(), "sign up"), bitwarden.NewLogin{
			Name:     strings.TrimPrefix(t.top.host, "www."),
			Site:     t.top.origin,
			Username: username,
			Password: password,
			Notes:    fmt.Sprintf("Made by foci for the agent %s on %s.", c.agent, time.Now().Format("2 January 2006, 15:04")),
		})
		if err != nil {
			return tools.ToolResult{}, err
		}
		saved = &savedPassword{item: it, site: t.key(), made: true}
	}
	c.mgr.setSavedPassword(saved)
	note := ""
	err = c.remember(saved.item, t.key())
	if err != nil {
		note = " (A later login with it asks the user first: " + err.Error() + ")"
	}
	c.mgr.keepSite(saved.item, t, err == nil)
	return c.typeNewPassword(t, username, password, fmt.Sprintf("Saved the new login %q (item=%s) in Bitwarden.%s", saved.item.Name, saved.item.ID, note),
		"If the site refuses the password's form, call sign_up again (length, symbols): it changes this same login. If the sign-up fails, call undo_password. When the account exists, tell the user about it.")
}

// typeNewPassword types a password that is already saved.
func (c *loginCall) typeNewPassword(t *target, username, password, done, next string) (tools.ToolResult, error) {
	err := t.unchanged(c.mgr)
	if err == nil {
		err = c.mgr.typeValues(t, map[part]string{partUsername: username, partPassword: password, partConfirm: password}, nil)
	}
	if err != nil {
		return tools.ToolResult{}, fmt.Errorf("%s But it was not typed completely: %w. %s", done, err, next)
	}
	return c.typed(done + " Filled it. " + next)
}

func (c *loginCall) changePassword() (tools.ToolResult, error) {
	if c.p.PasswordRef == "" {
		return tools.ToolResult{}, errors.New("change_password needs passwordRef, the field for the new password")
	}
	if _, err := newPassword(c.p.Length, c.p.Symbols); err != nil {
		return tools.ToolResult{}, err
	}
	t, err := c.newLoginTarget(map[part]string{partPassword: c.p.PasswordRef, partConfirm: c.p.ConfirmRef})
	if err != nil {
		return tools.ToolResult{}, err
	}
	it, err := c.pick(t)
	if err != nil {
		return tools.ToolResult{}, err
	}
	return c.ask(Approval{
		Title: "Change a saved password",
		Text: fmt.Sprintf("**%s** asks to give a saved login a new password.\n\n%s\nfoci makes the password, saves it in Bitwarden, then types it on the site. If the site refuses it, the agent can put the old one back.",
			c.agent, table("Site", t.String(), "Login", it.Name, "Username", it.Username)),
	}, func(bool) (tools.ToolResult, error) {
		if err := t.unchanged(c.mgr); err != nil {
			return tools.ToolResult{}, err
		}
		old, err := c.Vault.Fetch(c.ctx, c.use(t.key(), "change password: keep the old one"), it.ID)
		if err != nil {
			return tools.ToolResult{}, err
		}
		if old.Login == nil {
			return tools.ToolResult{}, errors.New("the item is not a login")
		}
		password, err := newPassword(c.p.Length, c.p.Symbols)
		if err != nil {
			return tools.ToolResult{}, err
		}
		if _, err := c.Vault.Change(c.ctx, c.use(t.key(), "change password"), it.ID, bitwarden.Change{Password: &password}); err != nil {
			return tools.ToolResult{}, err
		}
		c.mgr.setSavedPassword(&savedPassword{item: it, site: t.key(), old: old.Login.Password})
		return c.typeNewPassword(t, "", password, fmt.Sprintf("Saved a new password in the login %q.", it.Name),
			"If the site refuses it, call undo_password to put the old one back, or change_password again for another one.")
	})
}

// undoPassword takes back the last password saved from this browser.
func (c *loginCall) undoPassword() (tools.ToolResult, error) {
	s := c.mgr.savedPassword()
	if s == nil {
		return tools.ToolResult{}, errors.New("there is no new password to undo in this browser: a login made or changed earlier is the user's to change")
	}
	text := ""
	if s.made {
		if _, err := c.Vault.Trash(c.ctx, c.use(s.site, "undo a failed sign-up"), s.item.ID); err != nil {
			return tools.ToolResult{}, err
		}
		text = fmt.Sprintf("Moved the new login %q to Bitwarden's trash.", s.item.Name)
	} else {
		if _, err := c.Vault.Change(c.ctx, c.use(s.site, "undo a password change"), s.item.ID, bitwarden.Change{Password: &s.old}); err != nil {
			return tools.ToolResult{}, err
		}
		text = fmt.Sprintf("Put the old password back in the login %q.", s.item.Name)
	}
	c.mgr.setSavedPassword(nil)
	return tools.ToolResult{Text: text}, nil
}

// address returns the user's name and address: the starred identity in the
// vault. With none or several starred, the user says which.
func (c *loginCall) address() (tools.ToolResult, error) {
	all, err := c.Vault.Find(c.ctx, bitwarden.Query{Type: bitwarden.TypeIdentity})
	if err != nil {
		return tools.ToolResult{}, err
	}
	if len(all) == 0 {
		return tools.ToolResult{}, errors.New("Bitwarden holds no identity: ask the user for the address")
	}
	starred := slices.DeleteFunc(slices.Clone(all), func(it bitwarden.Item) bool { return !it.Favorite })
	id := ""
	switch {
	case len(starred) == 1:
		id = starred[0].ID
	case c.p.Item != "" && slices.ContainsFunc(all, func(it bitwarden.Item) bool { return it.ID == c.p.Item }):
		id = c.p.Item
	default:
		return tools.ToolResult{}, fmt.Errorf("%d identities are starred in Bitwarden, so foci cannot tell which address is the current one. Ask the user which of these, then call address with its item:\n%s", len(starred), describeItems(all))
	}
	s, err := c.Vault.Fetch(c.ctx, c.use("", "address"), id)
	if err != nil {
		return tools.ToolResult{}, err
	}
	i := s.Identity
	if i == nil {
		return tools.ToolResult{}, errors.New("the item is not an identity")
	}
	// The passport, licence and insurance numbers stay out.
	var b strings.Builder
	for _, f := range [][2]string{{"Title", i.Title}, {"First name", i.FirstName}, {"Middle name", i.MiddleName}, {"Last name", i.LastName},
		{"Company", i.Company}, {"Address 1", i.Address1}, {"Address 2", i.Address2}, {"Address 3", i.Address3}, {"Town", i.City},
		{"County", i.State}, {"Postcode", i.PostalCode}, {"Country", i.Country}, {"Email", i.Email}, {"Phone", i.Phone}} {
		if f[1] != "" {
			fmt.Fprintf(&b, "%s: %s\n", f[0], f[1])
		}
	}
	return tools.ToolResult{Text: b.String()}, nil
}

// ask shows a to the user and returns at once: the answer can take long, and
// the agent's shell would give up. After Approve, act runs, and its outcome
// goes to the agent's session as a message.
func (c *loginCall) ask(a Approval, act func(ticked bool) (tools.ToolResult, error)) (tools.ToolResult, error) {
	if tools.IsSpawnCharacter(c.ctx) {
		return tools.ToolResult{}, errors.New("this needs the user's approval, and a spawn cannot wait for it: put it in your result, so that the agent that started you does it")
	}
	type answer struct{ approved, ticked bool }
	answered := make(chan answer, 1)
	waiting := c.mgr.beginAsk()
	if waiting == nil {
		return tools.ToolResult{}, errors.New("an approval for this browser is already waiting for the user: its outcome arrives as a message")
	}
	a.ID = "browser-" + randomID()
	a.OnAnswer = func(approved, ticked bool) {
		select {
		case answered <- answer{approved, ticked}:
		default:
		}
	}
	what := strings.ToLower(a.Title)
	if err := c.Present(a); err != nil {
		c.mgr.endAsk(waiting)
		return tools.ToolResult{}, fmt.Errorf("the user could not be asked: %w", err)
	}
	loginLog.Infof("approval %s: agent=%s asks to %s", a.ID, c.agent, what)
	// The call ends now; its context must not end the work after it.
	c.ctx = context.WithoutCancel(c.ctx)
	c.pool.acquire(c.sessionKey) // keep the browser while the user decides
	timeout := c.Timeout()
	go func() {
		defer c.pool.release(c.sessionKey)
		defer c.mgr.endAsk(waiting)
		say := func(outcome string) {
			c.Deliver(c.sessionKey, fmt.Sprintf("[browser] Request to %s: %s", what, outcome))
		}
		defer func() {
			if r := recover(); r != nil {
				// Not the panic's text: it could quote a value.
				loginLog.Errorf("recovered panic after approval %s\n%s", a.ID, debug.Stack())
				say("failed inside foci. Take a snapshot to see the page's state.")
			}
		}()
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		var got answer
		select {
		case got = <-answered:
		case <-timer.C:
			c.mgr.endAsk(waiting)
			c.Dismiss(a.ID)
			loginLog.Infof("approval %s: no answer in %s", a.ID, timeout)
			say(fmt.Sprintf("the user did not answer within %s. Nothing was typed or changed.", timeout))
			return
		case <-waiting.closed:
			c.Dismiss(a.ID)
			loginLog.Infof("approval %s: the browser was closed", a.ID)
			say("withdrawn, because the browser was closed.")
			return
		}
		loginLog.Infof("approval %s: agent=%s approved=%t remember=%t", a.ID, c.agent, got.approved, got.approved && got.ticked)
		if !got.approved {
			c.mgr.endAsk(waiting)
			say("the user said no. Nothing was typed or changed. Do not ask again unless the user wants it.")
			return
		}
		res, err := c.mgr.clean(act(got.ticked && a.Checkbox != ""))
		c.mgr.saveNow()
		c.mgr.endAsk(waiting)
		if err != nil {
			say("the user approved, but it failed: " + err.Error())
			return
		}
		say("approved. " + res.Text)
	}()
	return tools.ToolResult{Text: "The user is asked in the foci app. The outcome arrives as a later message. Leave this page as it is until then: if it changes, nothing is typed."}, nil
}

// table is a two-column markdown table of name and value pairs. The values
// come from pages, agents and the vault, so they cannot carry markdown.
func table(pairs ...string) string {
	var b strings.Builder
	b.WriteString("| | |\n|---|---|\n")
	for i := 0; i+1 < len(pairs); i += 2 {
		v := strings.Map(func(r rune) rune {
			if r < ' ' || r == '`' || r == '|' {
				return ' '
			}
			return r
		}, pairs[i+1])
		if strings.TrimSpace(v) == "" {
			v = "-"
		}
		fmt.Fprintf(&b, "| %s | `%s` |\n", pairs[i], v)
	}
	return b.String()
}

func randomID() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return hex.EncodeToString(b[:])
}

// The form of a new password when the agent asks for no other.
const (
	defaultPasswordLength = 20
	minPasswordLength     = 8
	maxPasswordLength     = 128
	defaultSymbols        = "!@#$%*-_"
)

// newPassword makes a password with at least one lower-case letter, capital,
// digit and, unless symbols is "none", one of symbols.
func newPassword(length int, symbols string) (string, error) {
	length = cmp.Or(length, defaultPasswordLength)
	symbols = cmp.Or(symbols, defaultSymbols)
	if length < minPasswordLength || length > maxPasswordLength {
		return "", fmt.Errorf("the password's length must be %d to %d", minPasswordLength, maxPasswordLength)
	}
	classes := []string{"abcdefghijkmnopqrstuvwxyz", "ABCDEFGHJKLMNPQRSTUVWXYZ", "23456789"}
	if symbols != "none" {
		if strings.ContainsFunc(symbols, func(r rune) bool { return !strings.ContainsRune("!\"#$%&'()*+,-./:;<=>?@[\\]^_`{|}~", r) }) {
			return "", errors.New(`symbols lists the symbols the password may use, e.g. "!-_", or is "none"`)
		}
		classes = append(classes, symbols)
	}
	all := strings.Join(classes, "")
	for {
		b := make([]byte, length)
		for i := range b {
			b[i] = all[randomInt(len(all))]
		}
		// Draw again until every class is there: any password that fits is
		// then equally likely.
		if !slices.ContainsFunc(classes, func(class string) bool { return !strings.ContainsAny(string(b), class) }) {
			return string(b), nil
		}
	}
}

// randomInt returns a random number under n (n <= 256), each equally likely.
func randomInt(n int) int {
	limit := 256 - 256%n
	var b [1]byte
	for {
		_, _ = rand.Read(b[:]) // never fails (crypto/rand)
		if int(b[0]) < limit {
			return int(b[0]) % n
		}
	}
}
