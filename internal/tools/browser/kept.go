package browser

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"foci/internal/bitwarden"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// kept.go keeps a site signed in from one browser to the next (#3574), when
// the user remembered its login for this agent, and no other site. Every
// browser has a new, empty profile, so several can run at a time and nothing
// else stays behind. What makes the sign-in, the site's cookies and its local
// storage, is copied out of the browser after each action and into the next
// one before it opens a page.
//
// The copy lives with the remembered login in the vault's helper, not in a
// file of foci's: agents can read those, also another agent's.

// keeper is where an agent's sign-ins are kept.
type keeper struct {
	vault   Vault
	enabled func() bool
	agent   string
}

// keptSites is the sites one browser keeps signed in.
type keptSites struct {
	mu    sync.Mutex
	sites []*keptSite
}

// keptSite is one of them: the site a login was remembered for.
type keptSite struct {
	itemID string
	key    string // target.key()
	// storage is the local storage of each origin of the site, as last seen: it
	// can be read only while a page of the origin is open.
	storage map[string]map[string]string
	saved   string // the state last saved
	failed  bool   // the last save failed, which is in the log
}

// keptState is the State of a bitwarden.Kept.
type keptState struct {
	Cookies []*proto.NetworkCookieParam  `json:"cookies"`
	Storage map[string]map[string]string `json:"storage,omitempty"`
}

// keyParts splits what target.key made: a form can span more than one site.
func keyParts(key string) []string { return strings.Split(key, " + ") }

func (s *keptSite) hasKey(key string) bool { return slices.Contains(keyParts(s.key), key) }

// hasHost reports whether host is the site's own, or under it.
func (s *keptSite) hasHost(host string) bool {
	return slices.ContainsFunc(keyParts(s.key), func(key string) bool {
		domain := strings.TrimPrefix(key, "http://")
		return host == domain || strings.HasSuffix(host, "."+domain)
	})
}

func (k *keptSites) names() (out []string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	for _, s := range k.sites {
		out = append(out, s.key)
	}
	return out
}

// drop stops keeping every site that key shares a part with. What was saved
// of it before stays for the login it belongs to.
func (k *keptSites) drop(key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.dropLocked(key)
}

func (k *keptSites) dropLocked(key string) {
	k.sites = slices.DeleteFunc(k.sites, func(s *keptSite) bool { return slices.ContainsFunc(keyParts(key), s.hasKey) })
}

// add keeps the site of key signed in with the login itemID from now on.
func (k *keptSites) add(itemID, key string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if !slices.ContainsFunc(k.sites, func(s *keptSite) bool { return s.itemID == itemID && s.key == key }) {
		k.dropLocked(key)
		k.sites = append(k.sites, &keptSite{itemID: itemID, key: key, storage: map[string]map[string]string{}})
	}
}

func (k *keptSites) clear() {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.sites = nil
}

// keepTimeout bounds one call of the vault's helper, which can be busy.
const keepTimeout = 15 * time.Second

// keepSite keeps the site of t signed in with it from now on, when the user
// remembered it. Else it stops keeping the site: what the browser holds of it
// then belongs to a login that ends with the browser.
func (m *BrowserManager) keepSite(it bitwarden.Item, t *target, remembered bool) {
	if remembered && !m.incognito {
		m.kept.add(it.ID, t.key())
		return
	}
	m.kept.drop(t.key())
}

// restoreKept signs a new browser in where the agent's logins are remembered.
// A failure leaves it signed out there, and the login action still works.
func (m *BrowserManager) restoreKept(browser *rod.Browser) {
	k := m.keeper
	if k == nil || m.incognito || !k.enabled() {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), keepTimeout)
	defer cancel()
	list, err := k.vault.Kept(ctx, k.agent)
	if err != nil {
		if kind := bitwarden.KindOf(err); kind != bitwarden.KindUnavailable && kind != bitwarden.KindNotSetUp {
			m.logger.Warnf("agent %s: the sites kept signed in could not be read, so this browser is signed out: %v", k.agent, err)
		}
		return
	}
	m.kept.mu.Lock()
	defer m.kept.mu.Unlock()
	storage := make(map[string]map[string]string)
	for _, kept := range list {
		if slices.ContainsFunc(m.kept.sites, func(s *keptSite) bool { return slices.ContainsFunc(keyParts(kept.Site), s.hasKey) }) {
			continue // the site has two remembered logins, and the other was used last
		}
		var state keptState
		if err := json.Unmarshal(kept.State, &state); err != nil {
			m.logger.Warnf("agent %s: the sign-in kept for %s is damaged", k.agent, kept.Site)
			continue
		}
		site := &keptSite{itemID: kept.ItemID, key: kept.Site, storage: map[string]map[string]string{}, saved: string(kept.State)}
		m.kept.sites = append(m.kept.sites, site)
		lost := 0
		for _, c := range state.Cookies {
			if c.Expires != 0 && c.Expires.Time().Before(time.Now()) {
				continue
			}
			// One by one: the browser refuses a list for one bad cookie.
			if err := browser.SetCookies([]*proto.NetworkCookieParam{c}); err != nil {
				lost++
			}
		}
		if lost > 0 {
			m.logger.Warnf("agent %s: %d of %d cookies kept for %s could not be set", k.agent, lost, len(state.Cookies), kept.Site)
		}
		for origin, items := range state.Storage {
			storage[origin], site.storage[origin] = items, items
		}
	}
	if err := restoreStorage(browser, storage, m.Timeout()); err != nil {
		m.logger.Warnf("agent %s: the stored data of the sites kept signed in could not be put back: %v", k.agent, err)
	}
}

// restoreStorage fills the local storage of each origin. The browser lets only
// a page of the origin do that.
func restoreStorage(browser *rod.Browser, storage map[string]map[string]string, timeout time.Duration) error {
	if len(storage) == 0 {
		return nil
	}
	return withBlankPage(browser, timeout, func(page *rod.Page) error {
		for origin, items := range storage {
			if err := page.Navigate(origin + "/"); err != nil {
				return fmt.Errorf("%s: %w", origin, err)
			}
			if _, err := page.Eval(`items => { for (const [k, v] of Object.entries(items)) localStorage.setItem(k, v) }`, items); err != nil {
				return fmt.Errorf("%s: %w", origin, err)
			}
		}
		return nil
	})
}

// withBlankPage gives use a page of its own, on which every address is an
// empty document that foci makes: no request leaves the browser.
func withBlankPage(browser *rod.Browser, timeout time.Duration, use func(*rod.Page) error) (err error) {
	page, err := browser.Page(proto.TargetCreateTarget{Background: true})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, page.Close()) }()
	router := page.HijackRequests()
	if err := router.Add("*", "", func(h *rod.Hijack) {
		// With no icon of its own, the browser would ask the site for one.
		h.Response.SetHeader("Content-Type", "text/html").SetBody(`<!DOCTYPE html><link rel=icon href="data:,">`)
	}); err != nil {
		return err
	}
	go router.Run()
	defer func() { err = errors.Join(err, router.Stop()) }()
	timed := page.Timeout(timeout)
	defer timed.CancelTimeout()
	return use(timed)
}

// saveNow saves what is kept after a call, which can have changed it.
func (m *BrowserManager) saveNow() {
	m.mu.Lock()
	browser, page := m.browser, m.page
	m.mu.Unlock()
	m.saveKept(browser, page)
}

// saveKept copies out what keeps the browser's sites signed in, if it changed.
func (m *BrowserManager) saveKept(browser *rod.Browser, page *rod.Page) {
	m.kept.mu.Lock()
	defer m.kept.mu.Unlock()
	if browser == nil || len(m.kept.sites) == 0 || m.keeper == nil || !m.keeper.enabled() {
		return
	}
	browser = browser.Timeout(keepTimeout)
	defer browser.CancelTimeout()
	if page != nil {
		page = page.Timeout(keepTimeout)
		defer page.CancelTimeout()
		m.kept.readStorage(page)
	}
	cookies, err := browser.GetCookies()
	if err != nil {
		m.logger.Warnf("the sites kept signed in could not be saved: %v", err)
		return
	}
	m.kept.sites = slices.DeleteFunc(m.kept.sites, func(s *keptSite) bool { return !m.saveSite(s, cookies) })
}

// saveSite saves one site, and reports whether it is still to be kept.
func (m *BrowserManager) saveSite(s *keptSite, cookies []*proto.NetworkCookie) bool {
	state := keptState{Cookies: s.cookies(cookies), Storage: s.storage}
	b, err := json.Marshal(state)
	if err == nil && len(b) > bitwarden.MaxKeptState {
		state.Storage = nil
		b, err = json.Marshal(state)
	}
	if err != nil {
		m.logger.Warnf("the sign-in on %s could not be saved: %v", s.key, err)
		return false
	}
	if string(b) == s.saved {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), keepTimeout)
	defer cancel()
	err = m.keeper.vault.Keep(ctx, bitwarden.Kept{Agent: m.keeper.agent, ItemID: s.itemID, Site: s.key, State: b})
	switch {
	case err == nil:
		s.saved, s.failed = string(b), false
	case bitwarden.KindOf(err) == bitwarden.KindNotFound:
		m.logger.Infof("agent %s: %s is not kept signed in any more: its login was forgotten", m.keeper.agent, s.key)
		return false
	case !s.failed:
		s.failed = true
		m.logger.Warnf("agent %s: the sign-in on %s could not be saved: %v", m.keeper.agent, s.key, err)
	}
	return true
}

// cookies returns the site's own cookies in the form that sets them again.
func (s *keptSite) cookies(all []*proto.NetworkCookie) []*proto.NetworkCookieParam {
	out := []*proto.NetworkCookieParam{}
	for _, c := range all {
		host := strings.TrimPrefix(c.Domain, ".")
		if !s.hasHost(host) || c.PartitionKeyOpaque {
			continue
		}
		if c.PartitionKey != nil {
			// A cookie the site has inside another site's page is not this sign-in.
			if u, err := url.Parse(c.PartitionKey.TopLevelSite); err != nil || !s.hasHost(u.Hostname()) {
				continue
			}
		}
		p := &proto.NetworkCookieParam{Name: c.Name, Value: c.Value, Path: c.Path, Secure: c.Secure, HTTPOnly: c.HTTPOnly,
			SameSite: c.SameSite, Priority: c.Priority, PartitionKey: c.PartitionKey}
		if !c.Session {
			p.Expires = c.Expires
		}
		if host != c.Domain {
			p.Domain = c.Domain
		} else {
			// A cookie of this one host: a domain would give it to the hosts
			// under it too, and the browser refuses that for some.
			scheme := "http"
			if c.Secure || c.SourceScheme == proto.NetworkCookieSourceSchemeSecure {
				scheme = "https"
			}
			p.URL = scheme + "://" + host + c.Path
		}
		out = append(out, p)
	}
	slices.SortFunc(out, func(a, b *proto.NetworkCookieParam) int {
		return cmp.Or(cmp.Compare(a.Domain+a.URL, b.Domain+b.URL), cmp.Compare(a.Path, b.Path), cmp.Compare(a.Name, b.Name))
	})
	return out
}

// readStorage reads the local storage of the kept origins that page shows now.
func (k *keptSites) readStorage(page *rod.Page) {
	frames, _, err := frameTree(page)
	if err != nil {
		return // the page is just changing: the next action reads it
	}
	for _, f := range frames {
		u, err := url.Parse(f.URL)
		if err != nil || !slices.ContainsFunc(k.sites, func(s *keptSite) bool { return s.hasHost(u.Hostname()) }) {
			continue
		}
		// In a script world the page cannot reach, as in readSite.
		world, err := proto.PageCreateIsolatedWorld{FrameID: f.ID}.Call(page)
		if err != nil {
			continue
		}
		res, err := proto.RuntimeEvaluate{Expression: `({ origin: self.origin, items: { ...localStorage } })`, ContextID: world.ExecutionContextID, ReturnByValue: true}.Call(page)
		if err != nil || res.ExceptionDetails != nil {
			continue // a sandboxed frame has no storage
		}
		var got struct {
			Origin string            `json:"origin"`
			Items  map[string]string `json:"items"`
		}
		if res.Result.Value.Unmarshal(&got) != nil {
			continue
		}
		at, err := newSite(got.Origin, f.URL)
		if err != nil {
			continue
		}
		for _, s := range k.sites {
			if !s.hasKey(at.key) {
				continue
			}
			if len(got.Items) == 0 {
				delete(s.storage, at.origin)
			} else {
				s.storage[at.origin] = got.Items
			}
		}
	}
}
