package helper

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"foci/internal/bitwarden"
	"foci/internal/log"
)

var logger = log.NewComponentLogger("bitwarden-helper")

// Vault answers requests from the account in its state directory. bw keeps
// its state in one file, so requests run one at a time.
type Vault struct {
	bw    runner
	store store
	turn  chan struct{} // holds one token; the holder may use the fields below

	acct    *account // nil: not set up
	session string   // the vault key; "" until the first use after a start
}

// Open returns the vault kept in stateDir, using the bw executable at bwPath.
// It does not contact the server.
func Open(stateDir, bwPath string) (*Vault, error) {
	v := &Vault{bw: runner{path: bwPath}, store: store{dir: stateDir}, turn: make(chan struct{}, 1)}
	a, err := v.store.load()
	if err != nil {
		// Not fatal: a new set-up from the app must still be possible.
		logger.Errorf("read the saved account: %v", err)
		return v, nil
	}
	v.acct = a
	keep := ""
	if a != nil {
		keep = a.DataDir
	}
	if err := v.store.sweep(keep); err != nil {
		return nil, err
	}
	return v, nil
}

// Handle answers one request.
func (v *Vault) Handle(ctx context.Context, req bitwarden.Request) bitwarden.Response {
	resp, err := v.handle(ctx, req)
	if err != nil {
		var e *bitwarden.Error
		if !errors.As(err, &e) {
			e = &bitwarden.Error{Kind: bitwarden.KindFailed, Message: err.Error()}
		}
		return bitwarden.Response{Error: e}
	}
	return resp
}

func (v *Vault) handle(ctx context.Context, req bitwarden.Request) (resp bitwarden.Response, err error) {
	select {
	case v.turn <- struct{}{}:
		defer func() { <-v.turn }()
	case <-ctx.Done():
		return resp, &bitwarden.Error{Kind: bitwarden.KindFailed, Message: "the Bitwarden helper is busy: nothing was done"}
	}
	switch req.Op {
	case bitwarden.OpStatus:
		resp.Status = v.status(ctx)
	case bitwarden.OpSetup:
		err = v.setup(ctx, req.Setup)
	case bitwarden.OpRemove:
		err = v.remove()
	case bitwarden.OpFind:
		resp.Items, err = v.find(ctx, req.Query)
	case bitwarden.OpFetch:
		resp.Secrets, err = v.fetch(ctx, req.ID)
	case bitwarden.OpCreate:
		resp.Item, err = v.create(ctx, req.Login)
	case bitwarden.OpChange:
		resp.Item, err = v.change(ctx, req.ID, req.Change)
	case bitwarden.OpTrash:
		resp.Item, err = v.trash(ctx, req.ID)
	case bitwarden.OpRemembered:
		resp.Remembered, err = v.store.remembered()
	case bitwarden.OpRemember:
		resp.Remembered, err = v.remember(req.Remember)
	case bitwarden.OpForget:
		resp.Remembered, err = v.forget(req.ID)
	case bitwarden.OpKeep:
		err = v.keep(req.Keep)
	case bitwarden.OpKept:
		resp.Kept, err = v.kept(req.Agent)
	default:
		err = invalid("unknown request %q", req.Op)
	}
	return resp, err
}

func invalid(format string, args ...any) error {
	return &bitwarden.Error{Kind: bitwarden.KindInvalid, Message: fmt.Sprintf(format, args...)}
}

// status tries the vault, so "set up" with no problem means a use works now.
func (v *Vault) status(ctx context.Context) *bitwarden.Status {
	if v.acct == nil {
		return &bitwarden.Status{}
	}
	st := &bitwarden.Status{SetUp: true, Server: v.acct.Server}
	if err := v.refresh(ctx); err != nil && !errors.As(err, &st.Problem) {
		st.Problem = &bitwarden.Error{Kind: bitwarden.KindFailed, Message: err.Error()}
	}
	return st
}

// setup logs in with a fresh data directory, then makes it the account.
func (v *Vault) setup(ctx context.Context, a *bitwarden.Account) (err error) {
	if a == nil || a.Email == "" || a.Password == "" {
		return invalid("the email address and the master password are needed")
	}
	if err := bitwarden.CheckServerURL(a.Server); err != nil {
		return invalid("%v", err)
	}
	name := dataPrefix + randomHex()
	dir := filepath.Join(v.store.dir, name)
	if err := os.Mkdir(dir, 0o700); err != nil {
		return err
	}
	defer func() {
		if err != nil {
			err = errors.Join(err, os.RemoveAll(dir))
		}
	}()
	if _, err := v.bw.run(ctx, call{dataDir: dir, args: []string{"config", "server", a.Server}}); err != nil {
		return err
	}
	// Method 0 is an authenticator app. bw ignores it for an account with no 2FA.
	args := []string{"login", a.Email, "--passwordenv", passwordEnv, "--method", "0"}
	if a.Code != "" {
		args = append(args, "--code", a.Code)
	}
	data, err := v.bw.run(ctx, call{dataDir: dir, args: args, password: a.Password})
	if err != nil {
		return loginError(err, a.Code != "")
	}
	session, err := sessionOf(data)
	if err != nil {
		return err
	}
	next := account{Server: a.Server, Email: a.Email, Password: a.Password, DataDir: name}
	if err := v.store.save(next); err != nil {
		return err
	}
	v.acct, v.session = &next, session
	if err := v.store.sweep(name); err != nil {
		logger.Warnf("delete the earlier account's data: %v", err)
	}
	logger.Infof("the account is set up on %s", a.Server)
	return nil
}

// loginError gives a failed login the Kind the set-up dialogs act on.
func loginError(err error, withCode bool) error {
	var e *bitwarden.Error
	if !errors.As(err, &e) {
		return err
	}
	out := *e
	switch {
	case strings.Contains(e.Message, "password is incorrect"), strings.Contains(e.Message, "Invalid master password"):
		out = bitwarden.Error{Kind: bitwarden.KindBadLogin, Message: "the email address or the master password is wrong"}
	case strings.Contains(e.Message, "Email address is invalid"):
		out = bitwarden.Error{Kind: bitwarden.KindBadLogin, Message: "that is not an email address"}
	case e.Message == "Code is required." && !withCode:
		out = bitwarden.Error{Kind: bitwarden.KindNeedsCode, Message: "the account needs a code from an authenticator app"}
	case strings.Contains(e.Message, "No provider"):
		out.Message = "the account's two-step login is not supported: foci needs a code from an authenticator app"
	case withCode && e.Kind == bitwarden.KindFailed:
		out.Kind = bitwarden.KindBadCode
	}
	return &out
}

func (v *Vault) remove() error {
	v.acct, v.session = nil, ""
	if err := v.store.remove(); err != nil {
		return err
	}
	logger.Infof("the account was removed")
	return nil
}

// sessionOf reads the vault key from the answer of login or unlock.
func sessionOf(data json.RawMessage) (string, error) {
	var d struct {
		Raw string `json:"raw"`
	}
	if err := json.Unmarshal(data, &d); err != nil || d.Raw == "" {
		return "", &bitwarden.Error{Kind: bitwarden.KindFailed, Message: "the bw tool opened the vault but gave no session key"}
	}
	return d.Raw, nil
}

// run runs one bw command on the open vault, opening it first if needed.
func (v *Vault) run(ctx context.Context, stdin string, args ...string) (json.RawMessage, error) {
	if v.acct == nil {
		return nil, &bitwarden.Error{Kind: bitwarden.KindNotSetUp, Message: "Bitwarden is not set up: run /bitwarden setup in the foci app"}
	}
	dir := filepath.Join(v.store.dir, v.acct.DataDir)
	if v.session == "" {
		data, err := v.bw.run(ctx, call{dataDir: dir, args: []string{"unlock", "--passwordenv", passwordEnv}, password: v.acct.Password})
		if err != nil {
			return nil, v.explain(err)
		}
		if v.session, err = sessionOf(data); err != nil {
			return nil, err
		}
	}
	data, err := v.bw.run(ctx, call{dataDir: dir, args: args, stdin: stdin, session: v.session})
	if err != nil {
		if bitwarden.KindOf(err) == bitwarden.KindUnlock {
			v.session = "" // open it again at the next use
		}
		return nil, v.explain(err)
	}
	return data, nil
}

// explain puts what failed in front of bw's own words.
func (v *Vault) explain(err error) error {
	var e *bitwarden.Error
	if !errors.As(err, &e) {
		return err
	}
	out := *e
	switch e.Kind {
	case bitwarden.KindUnlock:
		out.Message = "the Bitwarden vault did not open: " + e.Message
	case bitwarden.KindLoginLost:
		out.Message = "the Bitwarden server no longer accepts foci's login; run /bitwarden setup in the foci app again"
	case bitwarden.KindServer:
		out.Message = "the Bitwarden server could not be used: " + e.Message
	}
	return &out
}

// refresh brings the vault copy up to date. Every request that reads the
// vault starts with it and fails if it fails: bw answers from its old copy
// when the server is away, and an item missing there may exist.
func (v *Vault) refresh(ctx context.Context) error {
	_, err := v.run(ctx, "", "sync", "--force")
	return err
}

// KeepAlive uses the login once, so that the server does not end it for want
// of use. Does nothing when no account is set up.
func (v *Vault) KeepAlive() {
	ctx, cancel := context.WithTimeout(context.Background(), requestTimeout)
	defer cancel()
	resp := v.Handle(ctx, bitwarden.Request{Op: bitwarden.OpStatus})
	switch {
	case resp.Error != nil:
		logger.Warnf("check of the vault: %v", resp.Error)
	case resp.Status.Problem != nil:
		logger.Warnf("check of the vault: %v", resp.Status.Problem)
	case resp.Status.SetUp:
		logger.Infof("check of the vault: it opens and is up to date")
	}
}

// Close waits for the running request and refuses any later one, so that a
// stop never cuts bw off while it writes its files.
func (v *Vault) Close() { v.turn <- struct{}{} }

// rawItem is the part of bw's item JSON foci reads.
type rawItem struct {
	ID          string             `json:"id"`
	Type        bitwarden.ItemType `json:"type"`
	Name        string             `json:"name"`
	Favorite    bool               `json:"favorite"`
	DeletedDate *string            `json:"deletedDate"`
	Login       *struct {
		Username string `json:"username"`
		Password string `json:"password"`
		TOTP     string `json:"totp"`
		URIs     []struct {
			URI string `json:"uri"`
		} `json:"uris"`
	} `json:"login"`
	Card     *bitwarden.Card     `json:"card"`
	Identity *bitwarden.Identity `json:"identity"`
}

// public is the item without its secret fields.
func (r rawItem) public() bitwarden.Item {
	it := bitwarden.Item{ID: r.ID, Type: r.Type, Name: r.Name, Favorite: r.Favorite}
	if r.Login != nil {
		it.Username, it.HasCode = r.Login.Username, r.Login.TOTP != ""
		for _, u := range r.Login.URIs {
			if h := siteOf(u.URI); h != "" && !slices.Contains(it.Sites, h) {
				it.Sites = append(it.Sites, h)
			}
		}
	}
	return it
}

// siteOf is the host of a saved address. The rest of it is left out: a path or
// a query can hold a token.
func siteOf(uri string) string {
	if !strings.Contains(uri, "://") {
		uri = "https://" + uri
	}
	u, err := url.Parse(uri)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func (v *Vault) find(ctx context.Context, q *bitwarden.Query) ([]bitwarden.Item, error) {
	if q == nil || !slices.Contains([]bitwarden.ItemType{bitwarden.TypeLogin, bitwarden.TypeCard, bitwarden.TypeIdentity}, q.Type) {
		return nil, invalid("a search needs an item type")
	}
	name := strings.ToLower(strings.TrimSpace(q.Name))
	site := strings.TrimSpace(q.Site)
	if q.Type == bitwarden.TypeLogin && name == "" && site == "" {
		return nil, invalid("a search for logins needs a site or a name")
	}
	if site != "" && q.Type != bitwarden.TypeLogin {
		return nil, invalid("only logins can be searched by site")
	}
	args := []string{"list", "items"}
	if site != "" {
		if !strings.Contains(site, "://") {
			site = "https://" + site
		}
		if siteOf(site) == "" {
			return nil, invalid("%q is not a web address", q.Site)
		}
		args = append(args, "--url", site)
	}
	if err := v.refresh(ctx); err != nil {
		return nil, err
	}
	data, err := v.run(ctx, "", args...)
	if err != nil {
		return nil, err
	}
	var list struct {
		Data []rawItem `json:"data"`
	}
	if err := json.Unmarshal(data, &list); err != nil {
		return nil, unreadable()
	}
	var out []bitwarden.Item
	for _, r := range list.Data {
		if it := r.public(); r.Type == q.Type && r.DeletedDate == nil && matchesName(it, name) {
			out = append(out, it)
		}
	}
	return out, nil
}

// matchesName reports whether q (lower case) is part of what may be shown of it.
func matchesName(it bitwarden.Item, q string) bool {
	return slices.ContainsFunc(append([]string{it.Name, it.Username}, it.Sites...), func(s string) bool {
		return strings.Contains(strings.ToLower(s), q)
	})
}

// unreadable replaces a JSON error, which could quote the item.
func unreadable() error {
	return &bitwarden.Error{Kind: bitwarden.KindFailed, Message: "the bw tool's answer could not be read"}
}

// itemID is the form of an item's id. bw takes any other text as a search.
var itemID = regexp.MustCompile(`^[0-9a-fA-F]{8}(-[0-9a-fA-F]{4}){3}-[0-9a-fA-F]{12}$`)

// item reads one item from the up-to-date vault, as bw gives it. An item in
// the trash, which bw would return, counts as not found.
func (v *Vault) item(ctx context.Context, id string) (rawItem, json.RawMessage, error) {
	if !itemID.MatchString(id) {
		return rawItem{}, nil, invalid("%q is not an item id", id)
	}
	if err := v.refresh(ctx); err != nil {
		return rawItem{}, nil, err
	}
	data, err := v.run(ctx, "", "get", "item", id)
	var r rawItem
	if err == nil && json.Unmarshal(data, &r) != nil {
		return rawItem{}, nil, unreadable()
	}
	if bitwarden.KindOf(err) == bitwarden.KindNotFound || (err == nil && r.DeletedDate != nil) {
		return rawItem{}, nil, &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: "there is no such item in the vault"}
	}
	return r, data, err
}

func (v *Vault) fetch(ctx context.Context, id string) (*bitwarden.Secrets, error) {
	r, _, err := v.item(ctx, id)
	if err != nil {
		return nil, err
	}
	s := &bitwarden.Secrets{Item: r.public()}
	switch {
	case r.Type == bitwarden.TypeLogin && r.Login != nil:
		s.Login = &bitwarden.Login{Username: r.Login.Username, Password: r.Login.Password}
		if r.Login.TOTP != "" {
			data, err := v.run(ctx, "", "get", "totp", id)
			if err != nil {
				return nil, err
			}
			var code struct {
				Data string `json:"data"`
			}
			if json.Unmarshal(data, &code) != nil || code.Data == "" {
				return nil, unreadable()
			}
			s.Login.TOTP = code.Data
		}
	case r.Type == bitwarden.TypeCard && r.Card != nil:
		s.Card = r.Card
	case r.Type == bitwarden.TypeIdentity && r.Identity != nil:
		s.Identity = r.Identity
	default:
		return nil, invalid("the item is not a login, a card or an identity")
	}
	return s, nil
}

func (v *Vault) create(ctx context.Context, l *bitwarden.NewLogin) (*bitwarden.Item, error) {
	if l == nil || l.Name == "" || l.Password == "" || siteOf(l.Site) == "" {
		return nil, invalid("a new login needs a name, a site and a password")
	}
	return v.put(ctx, map[string]any{
		"type":  bitwarden.TypeLogin,
		"name":  l.Name,
		"notes": l.Notes,
		"login": map[string]any{
			"username": l.Username,
			"password": l.Password,
			"uris":     []any{map[string]any{"uri": l.Site}},
		},
	}, "create", "item")
}

func (v *Vault) change(ctx context.Context, id string, c *bitwarden.Change) (*bitwarden.Item, error) {
	if c == nil || *c == (bitwarden.Change{}) {
		return nil, invalid("nothing to change")
	}
	r, data, err := v.item(ctx, id)
	if err != nil {
		return nil, err
	}
	// Edit bw's own JSON, so the fields foci does not know stay as they are.
	var item map[string]any
	if json.Unmarshal(data, &item) != nil {
		return nil, unreadable()
	}
	set := func(m map[string]any, key string, val *string) {
		if val != nil {
			m[key] = *val
		}
	}
	set(item, "name", c.Name)
	set(item, "notes", c.Notes)
	if c.Username != nil || c.Password != nil {
		login, ok := item["login"].(map[string]any)
		if r.Type != bitwarden.TypeLogin || !ok {
			return nil, invalid("only a login has a username and a password")
		}
		set(login, "username", c.Username)
		set(login, "password", c.Password)
	}
	return v.put(ctx, item, "edit", "item", id)
}

// put sends an item to bw on its stdin and returns it as stored.
func (v *Vault) put(ctx context.Context, item map[string]any, args ...string) (*bitwarden.Item, error) {
	b, err := json.Marshal(item)
	if err != nil {
		return nil, err
	}
	data, err := v.run(ctx, base64.StdEncoding.EncodeToString(b), args...)
	if err != nil {
		return nil, err
	}
	var r rawItem
	if json.Unmarshal(data, &r) != nil || r.ID == "" {
		return nil, unreadable()
	}
	it := r.public()
	return &it, nil
}

func (v *Vault) trash(ctx context.Context, id string) (*bitwarden.Item, error) {
	r, _, err := v.item(ctx, id)
	if err != nil {
		return nil, err
	}
	if _, err := v.run(ctx, "", "delete", "item", id); err != nil {
		return nil, err
	}
	if err := v.forgetItem(id); err != nil {
		logger.Warnf("forget the trashed login %q: %v", r.Name, err)
	}
	it := r.public()
	return &it, nil
}

func randomHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:]) // never fails (crypto/rand)
	return hex.EncodeToString(b[:])
}
