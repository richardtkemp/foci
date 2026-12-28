package browser

import (
	"errors"
	"fmt"
	"net/url"
	"strings"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
	"golang.org/x/net/publicsuffix"
)

// site.go says where a field is, as the browser itself reports it over CDP
// (#3571): neither the agent nor a script in the page can change the answer.

// site is the origin of one document.
type site struct {
	url    string // the document's address, for Bitwarden's matching
	origin string // scheme://host[:port]
	host   string
	// key names the site for what the user allowed: the registrable domain
	// (sportsdirect.com for auth.sportsdirect.com), as Bitwarden matches by
	// default. An unencrypted site has a key of its own.
	key string
}

// String is the site as the user sees it.
func (s site) String() string {
	if strings.HasPrefix(s.origin, "https://") {
		return strings.TrimPrefix(s.origin, "https://")
	}
	return s.origin + " (not encrypted)"
}

// readSite reads the origin of the document in f. It asks the document itself,
// in a script world the page cannot reach: CDP's Frame.securityOrigin gives a
// sandboxed frame the origin it would have without the sandbox.
func readSite(page *rod.Page, f *proto.PageFrame) (site, error) {
	world, err := proto.PageCreateIsolatedWorld{FrameID: f.ID}.Call(page)
	if err != nil {
		return site{}, fmt.Errorf("read the page's site: %w", err)
	}
	res, err := proto.RuntimeEvaluate{Expression: "self.origin", ContextID: world.ExecutionContextID, ReturnByValue: true}.Call(page)
	if err != nil {
		return site{}, fmt.Errorf("read the page's site: %w", err)
	}
	return newSite(res.Result.Value.Str(), f.URL)
}

// newSite is the site of a document with this origin and address. A document
// with no web origin (a sandboxed frame, a data: page) is an error.
func newSite(origin, address string) (site, error) {
	o, err := url.Parse(origin)
	if err != nil || o.Hostname() == "" || (o.Scheme != "https" && o.Scheme != "http") {
		return site{}, errors.New("the page, or the frame the field is in, has no web address of its own")
	}
	s := site{origin: o.Scheme + "://" + o.Host, host: strings.ToLower(o.Hostname())}
	// An about:blank frame has the origin of the page that made it.
	s.url = s.origin
	if u, err := url.Parse(address); err == nil && u.Scheme == o.Scheme && u.Host == o.Host {
		u.Fragment = ""
		s.url = u.String()
	}
	s.key = s.host
	if d, err := publicsuffix.EffectiveTLDPlusOne(s.host); err == nil && strings.ContainsAny(s.host, "abcdefghijklmnopqrstuvwxyz") {
		s.key = d
	}
	if o.Scheme == "http" {
		s.key = "http://" + s.key
	}
	return s, nil
}

// frameTree returns page's frames, by id, and the document in its top frame.
func frameTree(page *rod.Page) (frames map[proto.PageFrameID]*proto.PageFrame, top *proto.PageFrame, err error) {
	res, err := proto.PageGetFrameTree{}.Call(page)
	if err != nil {
		return nil, nil, fmt.Errorf("read the page's frames: %w", err)
	}
	frames = make(map[proto.PageFrameID]*proto.PageFrame)
	var walk func(*proto.PageFrameTree)
	walk = func(t *proto.PageFrameTree) {
		frames[t.Frame.ID] = t.Frame
		for _, c := range t.ChildFrames {
			walk(c)
		}
	}
	walk(res.FrameTree)
	return frames, res.FrameTree.Frame, nil
}

// field is a form field the agent named for one value.
type field struct {
	part part
	el   *rod.Element
}

// target is the fields of one fill and where they are.
type target struct {
	fields []field
	top    site
	// sites holds the page's own site first, then that of each other host
	// whose frame holds a field.
	sites []site
	docs  map[proto.PageFrameID]proto.NetworkLoaderID // the documents involved
	doc   proto.NetworkLoaderID                       // the top one
}

// newTarget resolves the fields and reads their sites.
func newTarget(mgr *BrowserManager, refs map[part]string) (*target, error) {
	page, err := mgr.getPage()
	if err != nil {
		return nil, err
	}
	frames, top, err := frameTree(page)
	if err != nil {
		return nil, err
	}
	t := &target{doc: top.LoaderID, docs: map[proto.PageFrameID]proto.NetworkLoaderID{top.ID: top.LoaderID}}
	if t.top, err = readSite(page, top); err != nil {
		return nil, err
	}
	t.sites = []site{t.top}
	for _, p := range partOrder {
		if refs[p] == "" {
			continue
		}
		el, err := resolveRef(mgr, refs[p])
		if err != nil {
			return nil, err
		}
		ok, err := el.Timeout(mgr.Timeout()).Eval(isFieldJS, p == partMonth || p == partYear)
		if err != nil {
			return nil, fmt.Errorf("read the %s field: %w", p, err)
		}
		if !ok.Value.Bool() {
			return nil, fmt.Errorf("%s is not a text field: name the field itself for the %s", refs[p], p)
		}
		f := frames[el.Page().FrameID]
		if f == nil {
			return nil, fmt.Errorf("the frame of the %s field is gone: take a new snapshot", p)
		}
		s, err := readSite(page, f)
		if err != nil {
			return nil, err
		}
		t.docs[f.ID] = f.LoaderID
		known := false
		for _, have := range t.sites {
			known = known || have.origin == s.origin
		}
		if !known {
			t.sites = append(t.sites, s)
		}
		t.fields = append(t.fields, field{p, el})
	}
	return t, nil
}

// isFieldJS accepts what a person can type a line into, and a drop-down list
// where one is possible.
const isFieldJS = `function(list) {
	if (this instanceof this.ownerDocument.defaultView.HTMLSelectElement) return list && !this.multiple;
	return this instanceof this.ownerDocument.defaultView.HTMLInputElement &&
		!['button', 'submit', 'reset', 'image', 'checkbox', 'radio', 'file', 'color', 'range', 'hidden'].includes(this.type)
}`

// unchanged reports an error when a document of t was left since t was made:
// what is there now is not what was checked, or not what the user approved.
func (t *target) unchanged(mgr *BrowserManager) error {
	page, err := mgr.getPage()
	if err != nil {
		return err
	}
	frames, _, err := frameTree(page)
	if err != nil {
		return err
	}
	for id, doc := range t.docs {
		if f := frames[id]; f == nil || f.LoaderID != doc {
			return errors.New("the page changed in the meantime, so nothing was typed: take a new snapshot and ask again")
		}
	}
	return nil
}

// key is what a remembered login is remembered for.
func (t *target) key() string {
	keys := []string{t.top.key}
	for _, s := range t.sites[1:] {
		if s.key != t.top.key {
			keys = append(keys, s.key)
		}
	}
	return strings.Join(keys, " + ")
}

// String names the sites, for the user.
func (t *target) String() string {
	s := t.top.String()
	for _, f := range t.sites[1:] {
		s += ", in a form from " + f.String()
	}
	return s
}
