package browser

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"net/url"
	"slices"
	"strings"
	"sync"
	"unicode"

	"foci/internal/tools"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// hide.go keeps the values foci typed out of everything the tool returns
// (#3571). Three layers:
//
//   - the snapshot engine prints no value of a password field, nor of a field
//     foci filled (hiddenMark), whatever the page made of it;
//   - every text and error leaves through BrowserManager.redact, which replaces
//     the values wherever they turn up later (shown by the page, in an address);
//   - a screenshot or PDF is taken with the elements that show one blanked.
//
// A script could return a value in another form, so evaluate is refused in a
// document foci filled, and foci does not fill a document a script ran in.

// hiddenMark stands for a value that was taken out.
const hiddenMark = "[hidden]"

// secretSet is values that must not leave the browser tool.
type secretSet struct {
	mu       sync.Mutex
	values   []string
	patterns []pattern
}

func (s *secretSet) add(v string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(v) != "" && !slices.Contains(s.values, v) {
		s.values = append(s.values, v)
	}
}

func (s *secretSet) addPatterns(ps ...pattern) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, p := range ps {
		if !slices.ContainsFunc(s.patterns, func(have pattern) bool { return have.re.String() == p.re.String() }) {
			s.patterns = append(s.patterns, p)
		}
	}
}

func (s *secretSet) all() ([]string, []pattern) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.values), slices.Clone(s.patterns)
}

func (s *secretSet) clear() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values, s.patterns = nil, nil
}

// spellings is v in the forms a page address, JSON, YAML or HTML gives it.
func spellings(v string) []string {
	quote := func(escapeHTML bool) string {
		var b strings.Builder
		e := json.NewEncoder(&b)
		e.SetEscapeHTML(escapeHTML)
		_ = e.Encode(v) // a string always encodes
		return strings.TrimSuffix(strings.TrimPrefix(strings.TrimSpace(b.String()), `"`), `"`)
	}
	query := url.QueryEscape(v)
	// encodeURIComponent leaves these as they are.
	component := strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(query)
	return []string{
		v, quote(false), quote(true), strings.ReplaceAll(v, "'", "''"), html.EscapeString(v),
		query, component, url.PathEscape(v), url.UserPassword("", v).String()[1:],
		base64.StdEncoding.EncodeToString([]byte(v)), base64.RawStdEncoding.EncodeToString([]byte(v)),
		base64.URLEncoding.EncodeToString([]byte(v)), base64.RawURLEncoding.EncodeToString([]byte(v)),
	}
}

// secrets is every value typed in this browser, and every password and card
// number typed in any browser of the agent.
func (m *BrowserManager) secrets() ([]string, []pattern) {
	values, patterns := m.passwords.all()
	v, p := m.codes.all()
	return append(values, v...), append(patterns, p...)
}

// redact takes the hidden values out of text.
func (m *BrowserManager) redact(text string) string {
	values, patterns := m.secrets()
	for _, p := range patterns {
		text = p.hide(text)
	}
	var olds []string
	for _, v := range values {
		olds = append(olds, spellings(v)...)
	}
	if len(olds) == 0 {
		return text
	}
	// The longest first: one value can be part of another.
	slices.SortFunc(olds, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
	pairs := make([]string, 0, 2*len(olds))
	for _, o := range slices.Compact(olds) {
		pairs = append(pairs, o, hiddenMark)
	}
	return strings.NewReplacer(pairs...).Replace(text)
}

// clean is redact for a call's whole outcome.
func (m *BrowserManager) clean(r tools.ToolResult, err error) (tools.ToolResult, error) {
	r.Text = m.redact(r.Text)
	if err != nil {
		if s := m.redact(err.Error()); s != err.Error() {
			err = errors.New(s)
		}
	}
	return r, err
}

// docMarks remembers what happened in each document the browser showed.
type docMarks struct {
	mu       sync.Mutex
	filled   map[proto.NetworkLoaderID]bool
	scripted map[proto.NetworkLoaderID]bool
	// hidden is the fields to leave out of pictures, whatever they hold.
	hidden map[proto.NetworkLoaderID][]proto.DOMBackendNodeID
}

// hideNode leaves a field of doc out of every picture.
func (d *docMarks) hideNode(doc proto.NetworkLoaderID, id proto.DOMBackendNodeID) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.hidden == nil {
		d.hidden = make(map[proto.NetworkLoaderID][]proto.DOMBackendNodeID)
	}
	d.hidden[doc] = append(d.hidden[doc], id)
}

func (d *docMarks) hiddenNodes(doc proto.NetworkLoaderID) []proto.DOMBackendNodeID {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.hidden[doc])
}

func (d *docMarks) clear() {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.filled, d.scripted, d.hidden = nil, nil, nil
}

// script notes that a script of the agent runs in doc.
func (d *docMarks) script(doc proto.NetworkLoaderID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.filled[doc] {
		return errors.New("foci typed a saved value into this page, so no script may run in it. It works again on the next page, or after reload")
	}
	if d.scripted == nil {
		d.scripted = make(map[proto.NetworkLoaderID]bool)
	}
	d.scripted[doc] = true
	return nil
}

var errScripted = errors.New("evaluate ran in this page, so foci does not type a saved value into it: reload, then ask again")

// canFill reports whether foci may type a value into doc.
func (d *docMarks) canFill(doc proto.NetworkLoaderID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.scripted[doc] {
		return errScripted
	}
	return nil
}

// fill notes that foci types a value into doc.
func (d *docMarks) fill(doc proto.NetworkLoaderID) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.scripted[doc] {
		return errScripted
	}
	if d.filled == nil {
		d.filled = make(map[proto.NetworkLoaderID]bool)
	}
	d.filled[doc] = true
	return nil
}

// noteScript records that a script of the agent runs in page's document now,
// or says why it may not.
func (m *BrowserManager) noteScript(page *rod.Page) error {
	_, top, err := frameTree(page)
	if err != nil {
		return err
	}
	return m.docs.script(top.LoaderID)
}

// isScriptURL reports whether opening u runs it as a script in the page.
// Browsers skip control characters and spaces in a scheme.
func isScriptURL(u string) bool {
	u = strings.Map(func(r rune) rune {
		if r <= ' ' {
			return -1
		}
		return unicode.ToLower(r)
	}, u)
	return strings.HasPrefix(u, "javascript:")
}

// pictureTries is how often a picture is taken again because the page put a
// hidden value on the screen while it was taken.
const pictureTries = 3

// takePicture runs take with every element that shows a hidden value blanked,
// in every frame, and puts the elements back.
func (m *BrowserManager) takePicture(page *rod.Page, take func() error) error {
	// The first half of a value that foci is typing now cannot be found and
	// blanked, so such a picture is not used.
	mark, picture := m.typing.read(), take
	take = func() error {
		if err := picture(); err != nil {
			return err
		}
		if m.typing.since(mark) {
			return errTyping
		}
		return nil
	}
	values, patterns := m.secrets()
	if len(values)+len(patterns) == 0 {
		return take()
	}
	_, top, err := frameTree(page)
	if err != nil {
		return err
	}
	blanked := make(map[proto.DOMBackendNodeID]bool)
	var undo []func()
	defer func() {
		for _, f := range slices.Backward(undo) {
			f()
		}
	}()
	// blank covers what is shown now and reports whether anything was new.
	// An element that could not be blanked stays new.
	blank := func() (bool, error) {
		snap, err := proto.DOMSnapshotCaptureSnapshot{ComputedStyles: []string{}}.Call(page)
		if err != nil {
			return false, fmt.Errorf("look for hidden values: %w", err)
		}
		found := false
		for _, id := range nodesShowing(snap, values, patterns) {
			if blanked[id] {
				continue
			}
			found = true
			if restore, ok := blankNode(page, id); ok {
				blanked[id] = true
				undo = append(undo, restore)
			}
		}
		return found, nil
	}
	for _, id := range m.docs.hiddenNodes(top.LoaderID) {
		if restore, ok := blankNode(page, id); ok { // else the page removed the field
			blanked[id] = true
			undo = append(undo, restore)
		}
	}
	if _, err := blank(); err != nil {
		return err
	}
	for range pictureTries {
		if err := take(); err != nil {
			return err
		}
		if again, err := blank(); err != nil || !again {
			return err
		}
	}
	return errors.New("the page keeps showing a hidden value in new places, so no picture was taken")
}

// blankJS hides the element of a node and returns what its style was; null
// when it has none to hide.
const blankJS = `function() {
	const e = this.nodeType === Node.ELEMENT_NODE ? this : this.parentElement || (this.parentNode && this.parentNode.host);
	if (!e || !e.style) return null;
	const old = ['transition', 'visibility'].map(p => [p, e.style.getPropertyValue(p), e.style.getPropertyPriority(p)]);
	e.style.setProperty('transition', 'none', 'important');
	e.style.setProperty('visibility', 'hidden', 'important');
	return old;
}`

const unblankJS = `function(old) {
	const e = this.nodeType === Node.ELEMENT_NODE ? this : this.parentElement || (this.parentNode && this.parentNode.host);
	if (e) for (const [p, value, priority] of old) e.style.setProperty(p, value, priority);
}`

// blankNode hides a node's element. ok is false when it could not: the node is
// gone, or has nothing to hide.
func blankNode(page *rod.Page, id proto.DOMBackendNodeID) (restore func(), ok bool) {
	node, err := proto.DOMResolveNode{BackendNodeID: id}.Call(page)
	if err != nil {
		return nil, false
	}
	call := func(js string, args ...*proto.RuntimeCallArgument) (*proto.RuntimeRemoteObject, error) {
		res, err := proto.RuntimeCallFunctionOn{ObjectID: node.Object.ObjectID, FunctionDeclaration: js, Arguments: args, ReturnByValue: true}.Call(page)
		if err != nil {
			return nil, err
		}
		if res.ExceptionDetails != nil {
			return nil, errors.New("the page refused")
		}
		return res.Result, nil
	}
	old, err := call(blankJS)
	if err != nil || old.Value.Nil() {
		return nil, false
	}
	return func() { _, _ = call(unblankJS, &proto.RuntimeCallArgument{Value: old.Value}) }, true
}

// nodeText is the text of a document in one string, and where the part of each
// node ends in it.
type nodeText struct {
	strings.Builder
	ends []int
	ids  []proto.DOMBackendNodeID
}

func (t *nodeText) add(id proto.DOMBackendNodeID, s string) {
	if s != "" {
		t.Builder.WriteString(s)
		t.ends, t.ids = append(t.ends, t.Len()), append(t.ids, id)
	}
}

// edge reports whether a node's part starts or ends at pos.
func (t *nodeText) edge(pos int) bool {
	_, ok := slices.BinarySearch(t.ends, pos)
	return ok || pos == 0
}

// nodes returns the nodes that hold a part of the text from start to end.
func (t *nodeText) nodes(start, end int) []proto.DOMBackendNodeID {
	first, _ := slices.BinarySearch(t.ends, start+1)
	last, _ := slices.BinarySearch(t.ends, end)
	return t.ids[first : last+1]
}

// nodesShowing returns the nodes of every document in snap whose text, or
// field value, shows one of secrets or patterns. A value spread over nodes that follow
// each other (one box per digit, one element per letter) counts, and spaces
// do not. A password field shows dots, so it does not count.
func nodesShowing(snap *proto.DOMSnapshotCaptureSnapshotResult, secrets []string, patterns []pattern) []proto.DOMBackendNodeID {
	str := func(i proto.DOMSnapshotStringIndex) string {
		if int(i) < 0 || int(i) >= len(snap.Strings) {
			return ""
		}
		return snap.Strings[i]
	}
	squeeze := func(s string) string { return strings.Join(strings.Fields(s), "") }
	var wanted []string
	for _, s := range secrets {
		wanted = append(wanted, squeeze(s))
	}
	hits := make(map[proto.DOMBackendNodeID]bool)
	var out []proto.DOMBackendNodeID
	hit := func(id proto.DOMBackendNodeID) {
		if !hits[id] {
			hits[id] = true
			out = append(out, id)
		}
	}
	for _, doc := range snap.Documents {
		n := doc.Nodes
		values := make(map[int]string)
		for _, rare := range []*proto.DOMSnapshotRareStringData{n.InputValue, n.TextValue} {
			if rare == nil {
				continue
			}
			for k, i := range rare.Index {
				values[i] = str(rare.Value[k])
			}
		}
		var text, squeezed nodeText
		for i, id := range n.BackendNodeID {
			attrs := make(map[string]string)
			if i < len(n.Attributes) {
				a := n.Attributes[i]
				for k := 0; k+1 < len(a); k += 2 {
					attrs[str(a[k])] = str(a[k+1])
				}
			}
			if strings.EqualFold(attrs["type"], "password") {
				continue
			}
			for _, name := range []string{"placeholder", "alt", "value", "label"} {
				for _, w := range wanted {
					if strings.Contains(squeeze(attrs[name]), w) {
						hit(id)
					}
				}
				for _, p := range patterns {
					if len(p.find(attrs[name], nil)) > 0 {
						hit(id)
					}
				}
			}
			s := values[i]
			if s == "" && i < len(n.NodeValue) {
				s = str(n.NodeValue[i])
			}
			text.add(id, s)
			squeezed.add(id, squeeze(s))
		}
		for _, p := range patterns {
			for _, f := range p.find(text.String(), text.edge) {
				for _, id := range text.nodes(f[0], f[1]) {
					hit(id)
				}
			}
		}
		all := squeezed.String()
		for _, w := range wanted {
			for from := 0; ; {
				at := strings.Index(all[from:], w)
				if at < 0 {
					break
				}
				for _, id := range squeezed.nodes(from+at, from+at+len(w)) {
					hit(id)
				}
				from += at + 1
			}
		}
	}
	return out
}
