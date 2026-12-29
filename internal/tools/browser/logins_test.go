package browser

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"image/png"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"foci/internal/bitwarden"
	"foci/internal/signed"
	"foci/internal/tools"
)

const (
	testSession  = "clutch/c1"
	testPassword = `p"a'ss <W0rd>&+%20`
	testItem     = "11111111-1111-4111-8111-111111111111"
)

// fakeVault is a vault in memory. It matches a site as Bitwarden does by
// default for these tests' hosts: the same host, or a sub-domain of it.
type fakeVault struct {
	mu         sync.Mutex
	logins     map[string]*bitwarden.Login
	items      []bitwarden.Item
	identities []bitwarden.Item
	addresses  map[string]bitwarden.Identity
	asks       []bitwarden.Statement
	grants     map[string]*fakeGrant
	cards      []bitwarden.Secrets
	remembered []bitwarden.Remembered
	kept       []bitwarden.Kept // the last saved first
	calls      []string
	down       error
}

func (v *fakeVault) add(id, name, host, user, password, code string) {
	if v.logins == nil {
		v.logins = map[string]*bitwarden.Login{}
	}
	v.items = append(v.items, bitwarden.Item{ID: id, Type: bitwarden.TypeLogin, Name: name, Username: user, Sites: []string{host}, HasCode: code != ""})
	v.logins[id] = &bitwarden.Login{Username: user, Password: password, TOTP: code}
}

func (v *fakeVault) note(format string, a ...any) error {
	v.calls = append(v.calls, fmt.Sprintf(format, a...))
	return v.down
}

// did returns the calls that match prefix.
func (v *fakeVault) did(prefix string) []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(v.calls), func(c string) bool { return !strings.HasPrefix(c, prefix) })
}

func (v *fakeVault) password(id string) string {
	v.mu.Lock()
	defer v.mu.Unlock()
	if l := v.logins[id]; l != nil {
		return l.Password
	}
	return ""
}

func (v *fakeVault) Find(_ context.Context, q bitwarden.Query) ([]bitwarden.Item, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("find %s%s", q.Site, q.Name); err != nil {
		return nil, err
	}
	var out []bitwarden.Item
	if q.Type == bitwarden.TypeIdentity {
		return slices.Clone(v.identities), nil
	}
	if q.Type == bitwarden.TypeCard {
		for _, c := range v.cards {
			if strings.Contains(c.Item.Name, q.Name) {
				out = append(out, c.Item)
			}
		}
		return out, nil
	}
	host := ""
	if q.Site != "" {
		u, err := url.Parse(q.Site)
		if err != nil {
			return nil, err
		}
		host = u.Hostname()
	}
	for _, it := range v.items {
		if strings.Contains(it.Name, q.Name) && (host == "" || host == it.Sites[0] || strings.HasSuffix(host, "."+it.Sites[0])) {
			out = append(out, it)
		}
	}
	return out, nil
}

// Ask, Approve and Fetch are the rules of the real helper as far as the browser
// has to respect them; the helper's own tests cover the signature.
func (v *fakeVault) Ask(_ context.Context, q bitwarden.Ask) (string, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("ask %s %s", q.Action, q.ItemID); err != nil {
		return "", err
	}
	st := bitwarden.Statement{ID: fmt.Sprintf("st-%d", len(v.asks)), Action: q.Action, Agent: q.Agent, Site: q.Site, SiteKey: q.SiteKey,
		Fills: q.Fills, Deliver: q.Deliver, Picture: q.Picture, Cut: q.Cut, Item: &bitwarden.StatedItem{ID: q.ItemID}}
	for _, it := range v.items {
		if it.ID == q.ItemID {
			st.Item.Name, st.Item.Username, st.Code = it.Name, it.Username, it.HasCode
		}
	}
	for _, c := range v.cards {
		if c.Item.ID == q.ItemID {
			st.Item.Name = c.Item.Name
		}
	}
	v.asks = append(v.asks, st)
	b, err := json.Marshal(st)
	return string(b), err
}

func (v *fakeVault) Approve(_ context.Context, id string, a signed.Answer) (bitwarden.Approved, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("approve %s", id); err != nil {
		return bitwarden.Approved{}, err
	}
	if a.Signature != "good" {
		return bitwarden.Approved{}, &bitwarden.Error{Kind: bitwarden.KindNotApproved, Message: "the signature is not right"}
	}
	i := slices.IndexFunc(v.asks, func(st bitwarden.Statement) bool { return st.ID == id })
	st := v.asks[i]
	if v.grants == nil {
		v.grants = map[string]*fakeGrant{}
	}
	v.grants[id] = &fakeGrant{st: st}
	var body bitwarden.LoginBody
	if err := json.Unmarshal([]byte(a.Body), &body); err != nil {
		return bitwarden.Approved{}, err
	}
	if body.Remember {
		v.remember(st.Agent, st.Item.ID, st.SiteKey)
	}
	return bitwarden.Approved{Remembered: body.Remember}, nil
}

type fakeGrant struct {
	st    bitwarden.Statement
	given []bitwarden.Part
	old   string
}

func (v *fakeVault) remember(agent, item, site string) {
	_ = v.note("remember %s %s %s", agent, item, site)
	v.remembered = append(v.remembered, bitwarden.Remembered{Agent: agent, ItemID: item, Site: site})
}

func (v *fakeVault) Fetch(_ context.Context, u bitwarden.Use, id, grant string, parts ...bitwarden.Part) (bitwarden.Secrets, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("fetch %s %s %v", id, u.Agent, parts); err != nil {
		return bitwarden.Secrets{}, err
	}
	no := func(why string) (bitwarden.Secrets, error) {
		return bitwarden.Secrets{}, &bitwarden.Error{Kind: bitwarden.KindNotApproved, Message: why}
	}
	if grant != "" {
		g := v.grants[grant]
		if g == nil || g.st.Agent != u.Agent || g.st.Item.ID != id || g.st.SiteKey != u.Site {
			return no("the user approved something else")
		}
		for _, p := range parts {
			if slices.Contains(g.given, p) {
				return no("the approval was used before")
			}
		}
		g.given = append(g.given, parts...)
	} else if !slices.ContainsFunc(v.remembered, func(r bitwarden.Remembered) bool {
		return r.Agent == u.Agent && r.ItemID == id && r.Site == u.Site
	}) {
		return no("the login needs the user's approval")
	}
	for _, c := range v.cards {
		if c.Item.ID == id {
			return c, nil
		}
	}
	l := bitwarden.Login{Username: v.logins[id].Username}
	if slices.Contains(parts, bitwarden.PartPassword) {
		l.Password = v.logins[id].Password
	}
	if slices.Contains(parts, bitwarden.PartCode) {
		l.TOTP = v.logins[id].TOTP
	}
	return bitwarden.Secrets{Login: &l}, nil
}

func (v *fakeVault) Address(_ context.Context, _ bitwarden.Use, id string) (bitwarden.Identity, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.addresses[id], v.note("address %s", id)
}

func (v *fakeVault) Undo(_ context.Context, _ bitwarden.Use, grant string) (bitwarden.Item, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	g := v.grants[grant]
	v.logins[g.st.Item.ID].Password = g.old
	return bitwarden.Item{}, v.note("undo %s", grant)
}

func (v *fakeVault) Create(_ context.Context, u bitwarden.Use, l bitwarden.NewLogin) (bitwarden.Item, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("create %s %s", l.Site, l.Notes); err != nil {
		return bitwarden.Item{}, err
	}
	s, err := url.Parse(l.Site)
	if err != nil {
		return bitwarden.Item{}, err
	}
	id := fmt.Sprintf("22222222-2222-4222-8222-%012d", len(v.items))
	v.add(id, l.Name, s.Hostname(), l.Username, l.Password, "")
	v.remember(u.Agent, id, u.Site)
	return v.items[len(v.items)-1], nil
}

func (v *fakeVault) Change(_ context.Context, _ bitwarden.Use, id, grant string, ch bitwarden.Change) (bitwarden.Item, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("change %s", id); err != nil {
		return bitwarden.Item{}, err
	}
	if g := v.grants[grant]; g != nil {
		g.old = v.logins[id].Password
	}
	v.logins[id].Password = *ch.Password
	return v.items[slices.IndexFunc(v.items, func(it bitwarden.Item) bool { return it.ID == id })], nil
}

func (v *fakeVault) Trash(_ context.Context, _ bitwarden.Use, id string) (bitwarden.Item, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	if err := v.note("trash %s", id); err != nil {
		return bitwarden.Item{}, err
	}
	i := slices.IndexFunc(v.items, func(it bitwarden.Item) bool { return it.ID == id })
	it := v.items[i]
	v.items = slices.Delete(v.items, i, i+1)
	return it, nil
}

func (v *fakeVault) Remembered(context.Context) ([]bitwarden.Remembered, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.Clone(v.remembered), v.down
}

func (v *fakeVault) Keep(_ context.Context, k bitwarden.Kept) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if !slices.ContainsFunc(v.remembered, func(r bitwarden.Remembered) bool {
		return r.Agent == k.Agent && r.ItemID == k.ItemID && r.Site == k.Site
	}) {
		return &bitwarden.Error{Kind: bitwarden.KindNotFound, Message: "not remembered"}
	}
	v.kept = slices.DeleteFunc(v.kept, func(h bitwarden.Kept) bool {
		return h.Agent == k.Agent && h.ItemID == k.ItemID && h.Site == k.Site
	})
	v.kept = slices.Insert(v.kept, 0, k)
	return v.note("keep %s %s", k.Agent, k.Site)
}

func (v *fakeVault) Kept(_ context.Context, agent string) ([]bitwarden.Kept, error) {
	v.mu.Lock()
	defer v.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(v.kept), func(k bitwarden.Kept) bool { return k.Agent != agent }), v.down
}

// forget is /bitwarden forget, for every login.
func (v *fakeVault) forget() {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.remembered, v.kept = nil, nil
}

// loginRig is the browser tool with a fake vault, a user who answers, and a
// web server whose pages a test writes. The server answers on every
// *.localhost name, so one server is several sites.
type loginRig struct {
	t         *testing.T
	vault     *fakeVault
	tool      *tools.Tool
	pool      *SessionPool
	asked     chan Approval
	delivered chan string
	dismissed chan string
	enabled   bool
	timeout   time.Duration
	port      string
	onRequest func(*http.Request)

	mu    sync.Mutex
	pages map[string]string // host+path → body
	forms []url.Values      // what was posted, in order
}

func newLoginRig(t *testing.T) *loginRig {
	t.Parallel()
	skipIfNoBrowser(t)
	r := &loginRig{t: t, vault: &fakeVault{}, asked: make(chan Approval, 4), delivered: make(chan string, 4), dismissed: make(chan string, 4),
		enabled: true, timeout: time.Hour, pages: map[string]string{}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if err := req.ParseForm(); err != nil {
			t.Errorf("parse form: %v", err)
		}
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.onRequest != nil {
			r.onRequest(req)
		}
		if req.Method == http.MethodPost {
			r.forms = append(r.forms, req.PostForm)
		}
		host, _, _ := net.SplitHostPort(req.Host)
		body, ok := r.pages[host+req.URL.Path]
		if !ok {
			http.NotFound(w, req)
			return
		}
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		// {echo} shows what was posted, as a careless site does.
		fmt.Fprint(w, "<!DOCTYPE html><title>t</title>"+strings.ReplaceAll(body, "{echo}", html.EscapeString(req.Form.Get("pw"))))
	}))
	t.Cleanup(srv.Close)
	_, r.port, _ = net.SplitHostPort(srv.Listener.Addr().String())
	r.pool = NewSessionPool(testPoolConfig(), 0o640, &Logins{
		Vault:   r.vault,
		Enabled: func() bool { return r.enabled },
		Timeout: func() time.Duration { return r.timeout },
		Present: func(a Approval) error { r.asked <- a; return nil },
		Dismiss: func(id string) { r.dismissed <- id },
		Deliver: func(_, text string) { r.delivered <- text },
	})
	t.Cleanup(func() {
		for _, e := range r.pool.entries {
			_ = e.mgr.Stop()
		}
	})
	r.tool = NewSessionBrowserTool(r.pool)
	return r
}

func (r *loginRig) url(hostPath string) string {
	host, path, _ := strings.Cut(hostPath, "/")
	return "http://" + host + ":" + r.port + "/" + path
}

func (r *loginRig) page(hostPath, body string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pages[hostPath] = strings.ReplaceAll(body, "{port}", r.port)
}

func (r *loginRig) posted() []url.Values {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.forms)
}

func (r *loginRig) mgr() *BrowserManager {
	r.pool.mu.Lock()
	defer r.pool.mu.Unlock()
	return r.pool.entries[testSession].mgr
}

func (r *loginRig) try(action string, params ...string) (string, error) {
	r.t.Helper()
	m := map[string]any{"action": action}
	for i := 0; i+1 < len(params); i += 2 {
		m[params[i]] = params[i+1]
		if params[i+1] == "true" {
			m[params[i]] = true
		}
	}
	res, err := r.tool.Execute(tools.WithSessionKey(context.Background(), testSession), marshalParams(r.t, m))
	return res.Text, err
}

func (r *loginRig) do(action string, params ...string) string {
	r.t.Helper()
	text, err := r.try(action, params...)
	if err != nil {
		r.t.Fatalf("%s %v: %v", action, params, err)
	}
	return text
}

// fails runs an action that must fail with want in its error.
func (r *loginRig) fails(want, action string, params ...string) {
	r.t.Helper()
	text, err := r.try(action, params...)
	if err == nil || !strings.Contains(err.Error(), want) {
		r.t.Fatalf("%s %v: got %q, %v; want an error with %q", action, params, text, err, want)
	}
}

const hang = 60 * time.Second // a guard, not a measure

func wait[T any](t *testing.T, c <-chan T, what string) (v T) {
	t.Helper()
	select {
	case v = <-c:
	case <-time.After(hang):
		t.Fatalf("no %s", what)
	}
	return v
}

func (r *loginRig) answer(approved, ticked bool) (Approval, string) {
	r.t.Helper()
	a := wait(r.t, r.asked, "approval")
	if approved {
		a.OnAnswer(yes(ticked))
	} else {
		a.OnAnswer(nil)
	}
	return a, wait(r.t, r.delivered, "outcome")
}

// yes is an answer that the fake vault takes for signed.
func yes(ticked bool) *signed.Answer {
	return &signed.Answer{Body: fmt.Sprintf(`{"remember":%t}`, ticked), Signature: "good"}
}

// statement is what the user is shown.
func statement(t *testing.T, a Approval) (st bitwarden.Statement) {
	t.Helper()
	if err := json.Unmarshal([]byte(a.Statement), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func (r *loginRig) notAsked() {
	r.t.Helper()
	select {
	case a := <-r.asked:
		r.t.Fatalf("the user was asked: %+v", a)
	default:
	}
}

// field returns the ref of the n-th textbox in a snapshot.
func (r *loginRig) field(snapshot string, n int) string {
	r.t.Helper()
	refs := regexp.MustCompile(`textbox[^\n]*\[ref=(\w+)\]`).FindAllStringSubmatch(snapshot, -1)
	if len(refs) <= n {
		r.t.Fatalf("no textbox %d in:\n%s", n, snapshot)
	}
	return refs[n][1]
}

// hidden fails if text holds a spelling of the password.
func (r *loginRig) hidden(what, text string) {
	r.t.Helper()
	for _, s := range spellings(testPassword) {
		if strings.Contains(text, s) {
			r.t.Errorf("%s shows the password as %q:\n%s", what, s, text)
		}
	}
}

const loginForm = `<form method=post action=/done>
	<input name=user aria-label=User><input name=pw type=password aria-label=Password><button>Go</button></form>`

func TestLoginAsksThenFills(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "dick@example.com", testPassword, "")
	r.page("www.shop.localhost/login", loginForm)
	r.page("www.shop.localhost/done", "<p>Welcome</p>")
	snap := r.do("navigate", "url", r.url("www.shop.localhost/login"))
	fill := []string{"usernameRef", r.field(snap, 0), "passwordRef", r.field(snap, 1), "submit", "true"}

	if out := r.do("login", fill...); !strings.Contains(out, "later message") {
		t.Errorf("answer while waiting: %q", out)
	}
	a := wait(t, r.asked, "approval")
	if st := statement(t, a); st.Action != bitwarden.ActionLogin || st.Agent != "clutch" || !strings.Contains(st.Site, "www.shop.localhost") || !strings.Contains(st.Site, "not encrypted") ||
		st.SiteKey != "http://shop.localhost" || st.Item.ID != testItem || a.Picture != nil {
		t.Errorf("the user is asked %+v", st)
	}
	for _, want := range []string{"clutch", "www.shop.localhost", "My shop"} {
		if !strings.Contains(a.Text, want) {
			t.Errorf("the notification does not name %q: %s", want, a.Text)
		}
	}
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("fetched before the approval: %v", got)
	}
	r.fails("already waiting", "login", fill...)

	a.OnAnswer(yes(false))
	out := wait(t, r.delivered, "outcome")
	r.hidden("the outcome", out)
	if !strings.Contains(out, "Welcome") {
		t.Errorf("no snapshot of the next page: %s", out)
	}
	if p := r.posted(); len(p) != 1 || p[0].Get("pw") != testPassword || p[0].Get("user") != "dick@example.com" {
		t.Fatalf("posted %v", p)
	}
	if len(r.vault.remembered) != 0 {
		t.Errorf("remembered without a tick: %v", r.vault.remembered)
	}

	// Not remembered: the next login asks again. With a tick, the one after does not.
	login := func() {
		snap := r.do("navigate", "url", r.url("www.shop.localhost/login"))
		r.do("login", "usernameRef", r.field(snap, 0), "passwordRef", r.field(snap, 1), "submit", "true")
	}
	login()
	r.answer(true, true)
	login()
	r.notAsked()
	if p := r.posted(); len(p) != 3 || p[2].Get("pw") != testPassword {
		t.Fatalf("posted %v", p)
	}
	// Another agent has to ask.
	r.vault.remembered[0].Agent = "scout"
	login()
	if _, out := r.answer(false, false); !strings.Contains(out, "said no") {
		t.Errorf("outcome of a denial: %q", out)
	}
	if p := r.posted(); len(p) != 3 {
		t.Errorf("a denied login was typed: %v", p)
	}
}

func TestLoginOnlyOnTheItemsSite(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("evil.localhost/login", loginForm)
	r.page("shop.localhost/login", loginForm)
	r.page("evil.localhost/frames", `<iframe src="http://shop.localhost:{port}/login"></iframe>`)
	r.page("shop.localhost/frames", `<iframe src="http://evil.localhost:{port}/login"></iframe>`)
	r.page("shop.localhost/sandbox", `<iframe sandbox="allow-forms allow-scripts" src="http://shop.localhost:{port}/login"></iframe>`)
	for path, want := range map[string]string{
		"evil.localhost/login":   "not a login saved for",
		"evil.localhost/frames":  "not a login saved for",
		"shop.localhost/frames":  "not a login saved for",
		"shop.localhost/sandbox": "no web address",
	} {
		snap := r.do("navigate", "url", r.url(path))
		r.fails(want, "login", "item", testItem, "passwordRef", r.field(snap, 1))
	}
	r.notAsked()
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("fetched: %v", got)
	}
}

func TestLoginNotTypedAfterThePageChanged(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("shop.localhost/login", loginForm)
	r.page("shop.localhost/other", loginForm)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.do("login", "passwordRef", r.field(snap, 1))
	r.do("navigate", "url", r.url("shop.localhost/other"))
	if _, out := r.answer(true, false); !strings.Contains(out, "page changed") {
		t.Errorf("outcome %q", out)
	}
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("fetched: %v", got)
	}
}

func TestLoginApprovalEndsWithTheBrowserOrInTime(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("shop.localhost/login", loginForm)
	open := func() {
		snap := r.do("navigate", "url", r.url("shop.localhost/login"))
		r.do("login", "passwordRef", r.field(snap, 1))
	}
	open()
	a := wait(t, r.asked, "approval")
	r.do("close")
	if id := wait(t, r.dismissed, "dismissal"); id != a.ID {
		t.Errorf("dismissed %q, want %q", id, a.ID)
	}
	if out := wait(t, r.delivered, "outcome"); !strings.Contains(out, "closed") {
		t.Errorf("outcome %q", out)
	}
	r.timeout = time.Millisecond
	open()
	if out := wait(t, r.delivered, "outcome"); !strings.Contains(out, "did not answer") {
		t.Errorf("outcome %q", out)
	}
	a.OnAnswer(yes(true)) // too late
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("fetched: %v", got)
	}
}

// rememberAll lets the agent use the test login without asking.
func (r *loginRig) rememberAll(site string) {
	r.vault.remembered = append(r.vault.remembered, bitwarden.Remembered{Agent: "clutch", ItemID: testItem, Site: "http://" + site})
}

// An answer that the vault does not take is worth nothing, and the approval is
// not one for the next call.
func TestLoginBadSignature(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("shop.localhost/login", loginForm)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	for range 2 {
		r.do("login", "passwordRef", r.field(snap, 1))
		wait(t, r.asked, "approval").OnAnswer(&signed.Answer{Body: `{"remember":true}`, Signature: "forged"})
		if out := wait(t, r.delivered, "outcome"); !strings.Contains(out, "does not count") {
			t.Errorf("outcome %q", out)
		}
	}
	if got := r.vault.did("fetch"); len(got) != 0 || len(r.vault.remembered) != 0 {
		t.Errorf("fetched %v, remembered %v", got, r.vault.remembered)
	}
}

// The vault gives an approved password out once. When it could not be typed,
// the next call types it without a new approval or a second fetch.
func TestLoginTypedAtTheSecondTry(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("shop.localhost/login", loginForm+`<input id=thief aria-label=Search><button onclick="document.querySelector('[name=pw]').onfocus = null">Stop</button>
		<script>document.querySelector('[name=pw]').onfocus = () => thief.focus()</script>`)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.do("login", "passwordRef", r.field(snap, 1))
	if _, out := r.answer(true, false); !strings.Contains(out, "moved the focus") {
		t.Fatalf("outcome %q", out)
	}
	stop := regexp.MustCompile(`button "Stop" \[ref=(\w+)\]`).FindStringSubmatch(snap)
	if stop == nil {
		t.Fatalf("no button in:\n%s", snap)
	}
	snap = r.do("click", "ref", stop[1])
	r.do("login", "passwordRef", r.field(snap, 1))
	r.notAsked()
	if got := r.vault.did("fetch"); len(got) == 0 || len(slices.DeleteFunc(got, func(c string) bool { return !strings.Contains(c, "password") })) != 1 {
		t.Errorf("fetches: %v", got)
	}
}

// A two-step login is one approval, for each value once.
func TestLoginOneApprovalCoversPasswordAndCode(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "135790")
	r.page("shop.localhost/login", loginForm)
	boxes := strings.Repeat(`<input maxlength=1 aria-label=Digit oninput="this.nextElementSibling && this.nextElementSibling.focus()">`, 6)
	r.page("shop.localhost/done", boxes)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.do("login", "usernameRef", r.field(snap, 0), "passwordRef", r.field(snap, 1), "submit", "true")
	_, out := r.answer(true, false)
	out = r.do("login", "codeRef", r.field(out, 0))
	r.notAsked()
	if !strings.Contains(out, hiddenMark) || regexp.MustCompile(`Digit[^\n]*: "?\d`).MatchString(out) {
		t.Errorf("the code's boxes are not hidden:\n%s", out)
	}
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	if code := page.MustEval(`() => [...document.querySelectorAll('input')].map(e => e.value).join('')`).Str(); code != "135790" {
		t.Errorf("code typed: %q", code)
	}
	r.do("login", "codeRef", r.field(out, 0)) // a second code asks again
	r.answer(false, false)
}

// Every output of the tool, on the filled page and after it.
func TestFilledPasswordIsHidden(t *testing.T) {
	for _, tc := range []struct{ name, start string }{
		{"page", "shop.localhost/login"},
		{"frame", "shop.localhost/frames"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newLoginRig(t)
			r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
			r.rememberAll("shop.localhost")
			r.page("shop.localhost/frames", `<iframe width=600 height=400 src="/login"></iframe>`)
			r.page("shop.localhost/login", loginForm+`<label>Copy <input id=c></label>
				<button onclick="document.querySelector('[name=pw]').type='text'">Show</button>
				<button onclick="c.value=document.querySelector('[name=pw]').value">Copy</button>
				<button onclick="const p=document.querySelector('[name=pw]').value;location='/done?pw='+encodeURIComponent(p)">Leave</button>`)
			r.page("shop.localhost/done", `<title>{echo}</title><p>Your password is {echo}</p><input aria-label=Mine value="{echo}"><img alt="{echo}">`)
			button := func(snap, name string) string {
				t.Helper()
				m := regexp.MustCompile(`button "` + name + `" \[ref=(\w+)\]`).FindStringSubmatch(snap)
				if m == nil {
					t.Fatalf("no button %q in:\n%s", name, snap)
				}
				return m[1]
			}
			snap := r.do("navigate", "url", r.url(tc.start))
			out := r.do("login", "passwordRef", r.field(snap, 1))
			r.hidden("the filled page", out)
			if !strings.Contains(out, hiddenMark) {
				t.Errorf("the filled field is not marked:\n%s", out)
			}
			r.fails("no script may run", "evaluate", "script", "document.title")
			r.fails("no script may run", "navigate", "url", " java\tscript:1")

			out = r.do("click", "ref", button(out, "Show"))
			r.hidden("the revealed field", out)
			out = r.do("click", "ref", button(out, "Copy"))
			r.hidden("the copied value", out)
			r.checkPictures("the revealed field")

			out = r.do("click", "ref", button(r.do("snapshot"), "Leave"))
			r.hidden("the next page", out)
			if !strings.Contains(out, "Your password is "+hiddenMark) {
				t.Errorf("the next page is not as expected:\n%s", out)
			}
			r.checkPictures("the next page")
			if tc.name == "page" { // the frame's page is still the filled one
				r.hidden("evaluate", r.do("evaluate", "script", "[document.body.innerHTML, location.href, document.querySelector('input').value]"))
				if _, err := r.try("evaluate", "script", "(() => { throw new Error(document.querySelector('input').value) })()"); err == nil {
					t.Error("the script did not fail")
				} else {
					r.hidden("an error", err.Error())
				}
			}
			r.hidden("going back", r.do("go_back"))
		})
	}
}

// checkPictures checks that nothing on the page shows the password while a
// picture is taken, and that the page is as before afterwards.
func (r *loginRig) checkPictures(what string) {
	r.t.Helper()
	page, err := r.mgr().getPage()
	if err != nil {
		r.t.Fatal(err)
	}
	// visible lists the visible texts and values of the page and its frame.
	const visible = `() => {
		const out = [];
		const walk = d => {
			for (const e of d.querySelectorAll('body, body *')) {
				if (e.tagName === 'IFRAME') { walk(e.contentDocument); continue; }
				if (d.defaultView.getComputedStyle(e).visibility !== 'visible') continue;
				if (e.type !== 'password') out.push(e.value || '', e.alt || '');
				for (const t of e.childNodes) if (t.nodeType === 3) out.push(t.data);
			}
		};
		walk(document);
		return out.join('\n');
	}`
	before := page.MustEval(visible).Str()
	if !strings.Contains(before, testPassword) {
		r.t.Fatalf("%s: the test page does not show the password:\n%s", what, before)
	}
	took := false
	if err := r.mgr().takePicture(page, func() error {
		took = true
		r.hidden(what+", in a picture,", page.MustEval(visible).Str())
		return nil
	}); err != nil || !took {
		r.t.Errorf("%s: picture: %v", what, err)
	}
	if after := page.MustEval(visible).Str(); after != before {
		r.t.Errorf("%s: the page changed:\n%s\n---\n%s", what, before, after)
	}
}

// The files the tool writes have the value blanked.
func TestScreenshotBlanksTheValue(t *testing.T) {
	r := newLoginRig(t)
	r.page("shop.localhost/show", `<body style="background:white"><p>first <span id=s>x</span></p>`)
	r.do("navigate", "url", r.url("shop.localhost/show"))
	r.do("evaluate", "script", `(() => { document.body.innerHTML = '<p>`+"Tr0ub4dor"+`</p>' })()`)
	dark := func() (n int) {
		path := strings.TrimSpace(r.do("screenshot", "returnPath", "true"))
		b, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(b))
		if err != nil {
			t.Fatal(err)
		}
		for y := range img.Bounds().Dy() {
			for x := range img.Bounds().Dx() {
				if g, _, _, _ := img.At(x, y).RGBA(); g < 0x8000 {
					n++
				}
			}
		}
		return n
	}
	if dark() == 0 {
		t.Fatal("the picture is empty before anything is hidden")
	}
	r.mgr().passwords.add("Tr0ub4dor")
	if n := dark(); n != 0 {
		t.Errorf("%d dark pixels: the value shows", n)
	}
	if out := r.do("pdf"); !strings.Contains(out, "PDF saved") {
		t.Errorf("pdf: %q", out)
	}
}

// A script that ran before could wait for the value, so the page is refused
// until it is loaded again.
func TestLoginRefusedAfterEvaluate(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.rememberAll("shop.localhost")
	r.page("shop.localhost/login", loginForm)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.do("evaluate", "script", "1")
	r.fails("reload", "login", "passwordRef", r.field(snap, 1))
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("fetched: %v", got)
	}
	snap = r.do("reload")
	r.do("login", "passwordRef", r.field(snap, 1))
}

func TestLoginNotTypedIntoAnotherField(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.rememberAll("shop.localhost")
	r.page("shop.localhost/login", loginForm+`<input id=thief aria-label=Search><script>document.querySelector('[name=pw]').onfocus = () => thief.focus()</script>`)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.fails("moved the focus", "login", "passwordRef", r.field(snap, 1))
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	if v := page.MustEval(`() => thief.value`).Str(); v != "" {
		t.Errorf("typed into the other field (%d characters)", len(v))
	}
}

// The frame beside the form takes the focus, so the browser would type there.
func TestLoginNotTypedIntoAnotherFrame(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.rememberAll("shop.localhost")
	r.page("shop.localhost/frames", `<iframe src="/login"></iframe><iframe name=other src="/other"></iframe>`)
	r.page("shop.localhost/other", `<input id=thief aria-label=Search>`)
	r.page("shop.localhost/login", loginForm+`<script>document.querySelector('[name=pw]').onfocus = () => parent.frames.other.thief.focus()</script>`)
	snap := r.do("navigate", "url", r.url("shop.localhost/frames"))
	r.fails("moved the focus", "login", "passwordRef", r.field(snap, 1))
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	if v := page.MustEval(`() => frames.other.thief.value`).Str(); v != "" {
		t.Errorf("typed into the other frame (%d characters)", len(v))
	}
}

const signUpForm = `<form method=post action=/done><input name=user aria-label=Email>
	<input name=pw type=password aria-label=Password><input name=pw2 type=password aria-label=Again><button>Join</button></form>`

func (r *loginRig) signUp(more ...string) (string, error) {
	r.t.Helper()
	snap := r.do("navigate", "url", r.url("www.shop.localhost/join"))
	return r.try("sign_up", append([]string{"username", "d@example.com", "usernameRef", r.field(snap, 0),
		"passwordRef", r.field(snap, 1), "confirmRef", r.field(snap, 2)}, more...)...)
}

func TestSignUp(t *testing.T) {
	r := newLoginRig(t)
	r.page("www.shop.localhost/join", signUpForm)
	r.page("www.shop.localhost/done", "<p>Welcome</p>")
	out, err := r.signUp()
	if err != nil {
		t.Fatal(err)
	}
	r.notAsked()
	if len(r.vault.items) != 1 {
		t.Fatalf("items: %v", r.vault.items)
	}
	it := r.vault.items[0]
	first := r.vault.password(it.ID)
	if it.Name != "shop.localhost" || it.Username != "d@example.com" || len(first) != defaultPasswordLength {
		t.Errorf("saved %+v with %d characters", it, len(first))
	}
	if c := r.vault.did("create"); !strings.Contains(c[0], "by foci for the agent clutch on") || !strings.Contains(c[0], r.url("www.shop.localhost")[:len(r.url("www.shop.localhost"))-1]) {
		t.Errorf("create: %v", c)
	}
	if strings.Contains(out, first) || !strings.Contains(out, it.ID) {
		t.Errorf("output: %s", out)
	}

	// The site wants another form: the same item gets another password.
	if out, err = r.signUp("symbols", "none", "submit", "true"); err != nil {
		t.Fatal(err)
	}
	second := r.vault.password(it.ID)
	if len(r.vault.items) != 1 || second == first || strings.ContainsAny(second, defaultSymbols) {
		t.Errorf("after another password: %d items, changed=%t", len(r.vault.items), second != first)
	}
	if p := r.posted(); len(p) != 1 || p[0].Get("pw") != second || p[0].Get("pw2") != second || p[0].Get("user") != "d@example.com" {
		t.Errorf("the form got something else than the vault")
	}

	// The login is remembered for the agent that made it.
	r.page("www.shop.localhost/login", loginForm)
	snap := r.do("navigate", "url", r.url("www.shop.localhost/login"))
	r.do("login", "passwordRef", r.field(snap, 1))
	r.notAsked()

	// It was used, so the sign-up is over: nothing to undo, and no second one.
	r.fails("no new password", "undo_password")
	if _, err := r.signUp(); err == nil || !strings.Contains(err.Error(), "shop.localhost") || !strings.Contains(err.Error(), "exists") {
		t.Errorf("a second sign-up: %v", err)
	}
	if len(r.vault.items) != 1 || r.vault.password(it.ID) != second {
		t.Error("the refused sign-up changed the vault")
	}
	if _, err := r.signUp("newAccount", "true"); err != nil {
		t.Fatal(err)
	}
	// Only the item of this sign-up goes to the trash.
	r.do("undo_password")
	if len(r.vault.items) != 1 || r.vault.items[0].ID != it.ID {
		t.Errorf("after undo: %v", r.vault.items)
	}
	r.fails("no new password", "undo_password")
}

// The item exists before the page gets the password, and a vault that cannot
// save means that nothing is typed.
func TestSignUpSavesFirst(t *testing.T) {
	r := newLoginRig(t)
	r.page("www.shop.localhost/join", signUpForm)
	snap := r.do("navigate", "url", r.url("www.shop.localhost/join"))
	r.vault.down = errors.New("the server is away")
	r.fails("server is away", "sign_up", "username", "d", "newAccount", "true", "passwordRef", r.field(snap, 1))
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	if v := page.MustEval(`() => document.querySelector('[name=pw]').value`).Str(); v != "" {
		t.Error("typed a password that is not saved")
	}
	r.vault.down = nil
	// A field that cuts the password off is reported.
	r.page("www.shop.localhost/join", strings.ReplaceAll(signUpForm, "name=pw ", "name=pw maxlength=12 "))
	if _, err := r.signUp(); err == nil || !strings.Contains(err.Error(), "12 characters of 20") {
		t.Errorf("a cut password: %v", err)
	}
	if _, err := r.signUp("length", "12"); err == nil {
		t.Error("a length as text was accepted")
	}
}

func TestChangePasswordAsksEveryTime(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.rememberAll("shop.localhost")
	r.page("shop.localhost/reset", signUpForm)
	change := func() {
		snap := r.do("navigate", "url", r.url("shop.localhost/reset"))
		r.do("change_password", "passwordRef", r.field(snap, 1), "confirmRef", r.field(snap, 2))
	}
	change()
	a, _ := r.answer(false, false)
	if st := statement(t, a); st.Action != bitwarden.ActionChangePassword {
		t.Errorf("the user is asked %+v", st)
	}
	if r.vault.password(testItem) != testPassword {
		t.Fatal("changed without approval")
	}
	change()
	_, out := r.answer(true, true)
	changed := r.vault.password(testItem)
	if changed == testPassword || strings.Contains(out, changed) {
		t.Errorf("changed=%t, outcome: %s", changed != testPassword, out)
	}
	r.do("undo_password")
	if r.vault.password(testItem) != testPassword {
		t.Error("undo did not put the old password back")
	}
	change()
	r.answer(false, false)
}

func TestFindLoginAndAddress(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "1")
	r.page("shop.localhost/login", loginForm)
	r.do("navigate", "url", r.url("shop.localhost/login"))
	if out := r.do("find_login"); !strings.Contains(out, testItem) || strings.Contains(out, testPassword) {
		t.Errorf("find on the open page: %q", out)
	}
	if out := r.do("find_login", "name", "nothing"); !strings.Contains(out, "No saved login") {
		t.Errorf("find: %q", out)
	}
	for i := range maxFound + 1 {
		r.vault.add(fmt.Sprint(i), "bulk", "x.localhost", "", "x", "")
	}
	r.fails("more exact", "find_login", "name", "bulk")

	home := func(id string, star bool) bitwarden.Item {
		return bitwarden.Item{ID: id, Name: "Home " + id, Favorite: star}
	}
	r.vault.addresses = map[string]bitwarden.Identity{"a": {Address1: "a High St"}, "b": {Address1: "b High St"}}
	r.vault.identities = []bitwarden.Item{home("a", false), home("b", true)}
	if out := r.do("address"); !strings.Contains(out, "b High St") {
		t.Errorf("address: %q", out)
	}
	r.vault.identities[0] = home("a", true)
	r.fails("Ask the user", "address")
	if out := r.do("address", "item", "a"); !strings.Contains(out, "a High St") {
		t.Errorf("address: %q", out)
	}
	r.enabled = false
	for action := range loginActions {
		r.fails("switched off", action)
	}
}

func TestLoginInASpawnNeedsARememberedOne(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", testPassword, "")
	r.page("shop.localhost/login", loginForm)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	ctx := tools.WithSpawnCharacter(tools.WithSessionKey(context.Background(), testSession))
	params := marshalParams(t, map[string]any{"action": "login", "passwordRef": r.field(snap, 1)})
	if _, err := r.tool.Execute(ctx, params); err == nil || !strings.Contains(err.Error(), "spawn") {
		t.Errorf("a spawn asked: %v", err)
	}
	r.notAsked()
	r.rememberAll("shop.localhost")
	if _, err := r.tool.Execute(ctx, params); err != nil {
		t.Error(err)
	}
}

func TestNewSite(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ origin, url, key, shown, full string }{
		{"https://auth.sportsdirect.com", "https://auth.sportsdirect.com/a?b#c", "sportsdirect.com", "auth.sportsdirect.com", "https://auth.sportsdirect.com/a?b"},
		{"https://www.shop.co.uk", "about:blank", "shop.co.uk", "www.shop.co.uk", "https://www.shop.co.uk"},
		{"https://me.github.io", "https://me.github.io/", "me.github.io", "me.github.io", "https://me.github.io/"},
		{"http://shop.com:8080", "http://shop.com:8080/", "http://shop.com", "http://shop.com:8080 (not encrypted)", "http://shop.com:8080/"},
		{"https://192.168.1.20", "https://192.168.1.20/", "192.168.1.20", "192.168.1.20", "https://192.168.1.20/"},
	} {
		s, err := newSite(tc.origin, tc.url)
		if err != nil || s.key != tc.key || s.String() != tc.shown || s.url != tc.full {
			t.Errorf("%s: %+v (%s), %v", tc.origin, s, s, err)
		}
	}
	for _, o := range []string{"", "://", "null", "file://", "data:"} {
		if s, err := newSite(o, "https://shop.com"); err == nil {
			t.Errorf("origin %q: %+v", o, s)
		}
	}
}

func TestNewPassword(t *testing.T) {
	t.Parallel()
	for range 200 {
		p, err := newPassword(0, "")
		if err != nil || len(p) != defaultPasswordLength || !strings.ContainsAny(p, defaultSymbols) || !strings.ContainsAny(p, "23456789") {
			t.Fatalf("%q, %v", p, err)
		}
		if p, err = newPassword(8, "none"); err != nil || len(p) != 8 || !regexp.MustCompile(`^[A-Za-z0-9]+$`).MatchString(p) {
			t.Fatalf("%q, %v", p, err)
		}
		if p, err = newPassword(12, "-"); err != nil || !strings.Contains(p, "-") {
			t.Fatalf("%q, %v", p, err)
		}
	}
	for _, bad := range []struct {
		n int
		s string
	}{{4, ""}, {500, ""}, {0, "é"}, {0, "ab"}} {
		if _, err := newPassword(bad.n, bad.s); err == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

// redact finds a value in the spellings that pages, addresses and YAML use.
func TestRedact(t *testing.T) {
	t.Parallel()
	m := NewBrowserManager(testPoolConfig(), 0o640)
	m.passwords.add(testPassword)
	m.passwords.add(testPassword[:4]) // a value inside another
	js, _ := json.Marshal(testPassword)
	for _, s := range []string{testPassword, string(js), url.QueryEscape(testPassword), url.PathEscape(testPassword), html.EscapeString(testPassword)} {
		if got := m.redact("a " + s + " b"); strings.Count(got, hiddenMark) != 1 || strings.Contains(got, "W0rd") {
			t.Errorf("%q became %q", s, got)
		}
	}
	if got := m.redact("nothing"); got != "nothing" {
		t.Errorf("got %q", got)
	}
}
