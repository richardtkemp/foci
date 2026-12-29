package browser

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/tools"
)

// signInSite is a site with every kind of sign-in: a cookie of the one host,
// one of all its hosts, one that ends with the browser, and stored data.
const signInSite = `<form id=f><input name=user aria-label=User><input name=pw type=password aria-label=Password><button>Go</button></form>
	<p id=who></p><script>
	who.textContent = 'cookies ' + document.cookie.split('; ').sort().join() + ' stored ' + localStorage.token;
	f.onsubmit = () => {
		document.cookie = 'host=1; max-age=1000; path=/';
		document.cookie = 'all=2; max-age=1000; path=/; domain=shop.localhost';
		document.cookie = 'session=3; path=/';
		document.cookie = '__Host-strict=4; path=/; secure; samesite=strict';
		localStorage.token = 'tok"en 5';
		location.reload();
		return false;
	};
	</script>`

// signedIn is what the site shows then. Older browsers take no secure cookie
// from an unencrypted site, also not on localhost.
var signedIn = regexp.MustCompile(`cookies (__Host-strict=4,)?all=2,host=1,session=3 stored tok\\?"en 5`)

// as runs an action in the browser of another session.
func (r *loginRig) as(session, action string, params ...string) string {
	r.t.Helper()
	m := map[string]any{"action": action}
	for i := 0; i+1 < len(params); i += 2 {
		m[params[i]] = params[i+1]
		if params[i+1] == "true" {
			m[params[i]] = true
		}
	}
	res, err := r.tool.Execute(tools.WithSessionKey(context.Background(), session), marshalParams(r.t, m))
	if err != nil {
		r.t.Fatalf("%s: %s %v: %v", session, action, params, err)
	}
	return res.Text
}

func (r *loginRig) keptRig(sites ...string) {
	for i, s := range sites {
		id := fmt.Sprintf("33333333-3333-4333-8333-%012d", i)
		r.vault.add(id, s, s, "d", testPassword, "")
		r.page(s+"/", signInSite)
	}
}

// signIn logs in on a site and answers the approval, ticked or not.
func (r *loginRig) signIn(site string, ticked bool) string {
	r.t.Helper()
	snap := r.do("navigate", "url", r.url(site+"/"))
	r.do("login", "usernameRef", r.field(snap, 0), "passwordRef", r.field(snap, 1), "submit", "true")
	if _, out := r.answer(true, ticked); !strings.Contains(out, "Filled the login") {
		r.t.Fatalf("premise: %q", out)
	}
	return r.whenSignedIn()
}

// whenSignedIn returns the page once the site has signed the user in.
func (r *loginRig) whenSignedIn() (snapshot string) {
	r.t.Helper()
	defer func() {
		if r.t.Failed() {
			r.t.Logf("%q", snapshot)
		}
	}()
	eventually(r.t, "the site signs the user in", func() bool {
		snapshot = r.do("snapshot")
		return strings.Contains(snapshot, "host=1") && !strings.Contains(snapshot, "undefined")
	})
	return snapshot
}

func sees(out, want string) bool { return strings.Contains(out, want) }

// A site stays signed in from browser to browser when its login was
// remembered, for that agent, until it is forgotten. Nothing of another site
// stays.
func TestKeptSignedIn(t *testing.T) {
	r := newLoginRig(t)
	r.keptRig("shop.localhost", "other.localhost")
	signedIn := signedIn.FindString(r.signIn("shop.localhost", true))
	if signedIn == "" {
		t.Fatalf("premise: not signed in:\n%s", r.do("snapshot"))
	}
	r.signIn("other.localhost", false)
	look := func(session, site string) string {
		t.Helper()
		return r.as(session, "navigate", "url", r.url(site+"/"))
	}
	// A second browser of the agent, while the first is open.
	if out := look("clutch/c2", "shop.localhost"); !sees(out, signedIn) {
		t.Errorf("another session is signed out:\n%s", out)
	}
	if out := look("clutch/c2", "other.localhost"); !sees(out, "cookies stored undefined") {
		t.Errorf("a site stayed signed in that was not remembered:\n%s", out)
	}
	if out := look("scout/c1", "shop.localhost"); !sees(out, "cookies stored undefined") {
		t.Errorf("another agent is signed in:\n%s", out)
	}
	for _, k := range r.vault.kept {
		if s := string(k.State); strings.Contains(s, "other.localhost") || k.Site != "http://shop.localhost" {
			t.Errorf("kept for %s: %s", k.Site, s)
		}
	}
	r.do("close")
	if out := r.do("start"); !strings.Contains(out, "Signed in from before") || !strings.Contains(out, "shop.localhost") || strings.Contains(out, "other") {
		t.Errorf("start = %q", out)
	}
	if out := look(testSession, "shop.localhost"); !sees(out, signedIn) {
		t.Errorf("the next browser is signed out:\n%s", out)
	}
	r.do("close")

	m := map[string]any{"action": "start", "incognito": true}
	if _, err := r.tool.Execute(tools.WithSessionKey(context.Background(), testSession), marshalParams(t, m)); err != nil {
		t.Fatal(err)
	}
	if out := look(testSession, "shop.localhost"); !sees(out, "cookies stored undefined") {
		t.Errorf("an incognito browser is signed in:\n%s", out)
	}
	r.do("close")
	r.as(testSession, "start") // incognito stays as it was
	r.do("close")

	r.vault.forget()
	r.as("clutch/c2", "navigate", "url", r.url("shop.localhost/")) // still open: it must not save again
	r.as("clutch/c2", "close")
	if len(r.vault.kept) != 0 {
		t.Errorf("kept after a forget: %+v", r.vault.kept)
	}
	if out := look("clutch/c3", "shop.localhost"); !sees(out, "cookies stored undefined") {
		t.Errorf("signed in after a forget:\n%s", out)
	}
}

// Signing out is kept too.
func TestKeptSignOut(t *testing.T) {
	r := newLoginRig(t)
	r.keptRig("shop.localhost")
	r.page("shop.localhost/out", `<script>for (const c of ['host=', '__Host-strict=; secure', 'session=', 'all=; domain=shop.localhost']) document.cookie = c + '; max-age=0; path=/'; localStorage.clear()</script>`)
	r.signIn("shop.localhost", true)
	r.do("navigate", "url", r.url("shop.localhost/out"))
	r.do("close")
	if out := r.do("navigate", "url", r.url("shop.localhost/")); !sees(out, "cookies stored undefined") {
		t.Errorf("signed in after a sign-out:\n%s", out)
	}
}

// A login that is not remembered ends the keeping of its site, so that its
// sign-in is not saved for the one that is.
func TestKeptOnlyForTheRememberedLogin(t *testing.T) {
	r := newLoginRig(t)
	r.keptRig("shop.localhost")
	r.vault.add(testItem, "Second", "shop.localhost", "e", testPassword, "")
	r.vault.remembered = []bitwarden.Remembered{{Agent: "clutch", ItemID: r.vault.items[0].ID, Site: "http://shop.localhost"}}
	snap := r.do("navigate", "url", r.url("shop.localhost/"))
	r.do("login", "item", r.vault.items[0].ID, "passwordRef", r.field(snap, 1))
	r.notAsked()
	before := len(r.vault.did("keep"))
	r.do("login", "item", testItem, "passwordRef", r.field(snap, 1), "submit", "true")
	r.answer(true, false)
	r.whenSignedIn()
	r.do("close")
	if n := len(r.vault.did("keep")); n != before {
		t.Errorf("saved %d times after the other login", n-before)
	}
}

// The browser takes back what was kept without asking the site.
func TestRestoreSendsNoRequest(t *testing.T) {
	r := newLoginRig(t)
	id := "33333333-3333-4333-8333-000000000000"
	r.vault.remembered = []bitwarden.Remembered{{Agent: "clutch", ItemID: id, Site: "http://shop.localhost"}}
	state, err := json.Marshal(keptState{Storage: map[string]map[string]string{"http://shop.localhost:" + r.port: {"token": "5"}}})
	if err != nil {
		t.Fatal(err)
	}
	r.vault.kept = []bitwarden.Kept{{Agent: "clutch", ItemID: id, Site: "http://shop.localhost", State: state}}
	asked := make(chan string, 8)
	r.onRequest = func(req *http.Request) { asked <- req.Host + req.URL.Path }
	r.do("start")
	select {
	case a := <-asked:
		t.Errorf("a request to %s", a)
	default:
	}
	r.page("shop.localhost/", signInSite)
	if out := r.do("navigate", "url", r.url("shop.localhost/")); !sees(out, "stored 5") {
		t.Errorf("the stored data is not back:\n%s", out)
	}
}

func TestKeptSiteHosts(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		key, host string
		want      bool
	}{
		{"shop.com", "shop.com", true},
		{"shop.com", "auth.shop.com", true},
		{"shop.com", "myshop.com", false},
		{"shop.com", "com", false},
		{"shop.com + login.net", "id.login.net", true},
		{"http://shop.com", "shop.com", true},
	} {
		if got := (&keptSite{key: tc.key}).hasHost(tc.host); got != tc.want {
			t.Errorf("%s has %s: %t", tc.key, tc.host, got)
		}
	}
}
