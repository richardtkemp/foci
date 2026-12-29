package browser

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"foci/internal/bitwarden"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/cdp"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// logins_fill.go types values into the page, and keeps a browser's login state.

// typeValues types the value of each field of t. The secret ones are hidden
// from every output before they reach the page. done hears of each value typed.
func (m *BrowserManager) typeValues(t *target, values map[part]string, done func(part)) error {
	for _, f := range t.fields {
		if values[f.part] == "" {
			return fmt.Errorf("the saved login has no %s", f.part)
		}
	}
	if err := m.beginFill(t); err != nil {
		return err
	}
	defer m.typing.begin()()
	for _, f := range t.fields {
		v := values[f.part]
		el := f.el.Timeout(m.Timeout())
		var err error
		switch f.part {
		case partUsername:
			_, err = typeText(el, v)
		case partCode:
			m.codes.add(v)
			err = m.typeCode(el, v)
		default:
			m.passwords.add(v)
			err = m.typePassword(el, v)
		}
		if err != nil {
			return fmt.Errorf("the %s: %w", f.part, err)
		}
		if done != nil {
			done(f.part)
		}
	}
	return nil
}

// beginFill readies the page of t for the user's values.
func (m *BrowserManager) beginFill(t *target) error {
	if err := m.docs.fill(t.doc); err != nil {
		return err
	}
	page, err := m.getPage()
	if err != nil {
		return err
	}
	return focusPage(page.Timeout(m.Timeout()))
}

// focusPage makes hasFocus tell which frame of page has the focus. An older
// headless browser on macOS says that none has it, and a page of another site
// loses what it was told before, so that it has to be told anew.
func focusPage(page *rod.Page) error {
	res, err := page.Eval(`() => document.hasFocus()`)
	if err == nil && !res.Value.Bool() {
		err = errors.Join(proto.EmulationSetFocusEmulationEnabled{Enabled: false}.Call(page), proto.EmulationSetFocusEmulationEnabled{Enabled: true}.Call(page))
	}
	if err != nil {
		return fmt.Errorf("focus the page: %w", err)
	}
	return nil
}

// hideFieldJS makes the snapshot engine print no value of the field, also when
// the page turns a password field into a text field.
const hideFieldJS = `function() {
	const w = this.ownerDocument.defaultView;
	(w.__fociHidden = w.__fociHidden || new WeakSet()).add(this);
}`

// focusedJS reports whether what is typed now goes into the field.
const focusedJS = `function() { return this.ownerDocument.hasFocus() && this.getRootNode().activeElement === this }`

// hasFocus is an error unless what is typed now goes into the field.
func hasFocus(el *rod.Element) error {
	ok, err := el.Eval(focusedJS)
	if err != nil {
		return fmt.Errorf("focus the field: %w", err)
	}
	if !ok.Value.Bool() {
		return errors.New("the page moved the focus away from the field")
	}
	return nil
}

// typeText replaces the field's text with v. Before each key it checks that
// the field has the focus, because the browser types into whatever has it.
// typed is the part of v that went in.
func typeText(el *rod.Element, v string) (typed string, err error) {
	if err := el.SelectAllText(); err != nil {
		return "", fmt.Errorf("focus the field: %w", err)
	}
	if err := errors.Join(el.WaitEnabled(), el.WaitWritable()); err != nil {
		return "", fmt.Errorf("the field cannot be written: %w", err)
	}
	return replaceText(pageOf(el), v, func() error { return hasFocus(el) })
}

// minHidden is the fewest characters of a value that are hidden by
// themselves. Fewer would hide half of every page, and give nothing away.
const minHidden = 4

func (m *BrowserManager) typePassword(el *rod.Element, v string) error {
	if _, err := el.Eval(hideFieldJS); err != nil {
		return err
	}
	if typed, err := typeText(el, v); err != nil {
		if len([]rune(typed)) >= minHidden { // the page can show what went in
			m.passwords.add(typed)
		}
		return err
	}
	kept, err := el.Eval(`function(v) { return this.value === v ? -1 : this.value.length }`, v)
	if err != nil {
		return fmt.Errorf("read the field back: %w", err)
	}
	if n := kept.Value.Int(); n >= 0 {
		return fmt.Errorf("the field holds something else than what was typed (%d characters of %d): the site may allow only shorter passwords", n, len([]rune(v)))
	}
	return nil
}

// codeBoxesJS hides the boxes of a code that has one box per digit, and
// returns how many there are from this one on.
const codeBoxesJS = `function() {
	const w = this.ownerDocument.defaultView;
	w.__fociHidden = w.__fociHidden || new WeakSet();
	w.__fociHidden.add(this);
	if (this.maxLength !== 1) return 1;
	const all = [...this.getRootNode().querySelectorAll('input')].filter(e => e.maxLength === 1);
	w.__fociCode = all.slice(all.indexOf(this));
	for (const e of w.__fociCode) w.__fociHidden.add(e);
	return w.__fociCode.length;
}`

// focusBoxJS moves the focus to box i, unless the page did.
const focusBoxJS = `function(i) {
	const e = this.ownerDocument.defaultView.__fociCode[i];
	if (this.getRootNode().activeElement !== e) e.focus();
	e.select();
	return this.ownerDocument.hasFocus() && this.getRootNode().activeElement === e;
}`

const readCodeJS = `function(n) {
	const boxes = this.maxLength === 1 ? this.ownerDocument.defaultView.__fociCode.slice(0, n) : [this];
	return boxes.map(e => e.value).join('').replace(/[^0-9A-Za-z]/g, '');
}`

// typeCode types a two-step code into one field, or into one box per digit.
func (m *BrowserManager) typeCode(el *rod.Element, code string) error {
	n, err := el.Eval(codeBoxesJS)
	if err != nil {
		return err
	}
	if boxes := n.Value.Int(); boxes == 1 {
		if typed, err := typeText(el, code); err != nil {
			if typed == code {
				return codeSent(err)
			}
			if len(typed) >= minHidden {
				m.codes.add(typed)
			}
			return err
		}
	} else {
		if boxes < len(code) {
			return fmt.Errorf("there are %d boxes from this one on, and the code has %d digits: name the first box", boxes, len(code))
		}
		for i, digit := range strings.Split(code, "") {
			ok, err := el.Eval(focusBoxJS, i)
			if err != nil {
				return codeSent(err)
			}
			if !ok.Value.Bool() {
				return errors.New("the page moved the focus away from the boxes")
			}
			if _, err := typeKeys(pageOf(el), digit, nil); err != nil {
				return fmt.Errorf("type into the field: %w", err)
			}
		}
	}
	got, err := el.Eval(readCodeJS, len(code))
	if err != nil {
		return codeSent(err)
	}
	if got.Value.Str() != code && got.Value.Str() != "" {
		return errors.New("the page did not take the whole code")
	}
	return nil
}

// codeSent accepts that the page is gone: many sites go on by themselves once
// the last digit is there.
func codeSent(err error) error {
	var gone *rod.ObjectNotFoundError
	if errors.As(err, &gone) || errors.Is(err, cdp.ErrCtxDestroyed) || errors.Is(err, cdp.ErrCtxNotFound) || errors.Is(err, cdp.ErrObjNotFound) {
		return nil
	}
	return err
}

func pressEnter(m *BrowserManager) error {
	page, err := m.getPage()
	if err != nil {
		return err
	}
	if err := pressKey(page, input.Enter, false); err != nil {
		return fmt.Errorf("submit (Enter) failed: %w", err)
	}
	return nil
}

// beginAsk notes that an approval waits. nil: one is waiting already.
func (m *BrowserManager) beginAsk() *asking {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins.asking != nil {
		return nil
	}
	m.logins.asking = &asking{closed: make(chan struct{})}
	return m.logins.asking
}

func (m *BrowserManager) endAsk(a *asking) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins.asking == a {
		m.logins.asking = nil
	}
}

// forgetLogins ends everything that holds for one run of the browser. m.mu
// must be held.
func (m *BrowserManager) forgetLogins() {
	if m.logins.asking != nil {
		close(m.logins.asking.closed)
	}
	m.logins = loginState{}
	m.codes.clear()
	m.docs.clear()
}

// grantLogin records the approval id of one login: each value once.
func (m *BrowserManager) grantLogin(id string, it bitwarden.Item, t *target) *grant {
	g := &grant{id: id, left: map[part]bool{partUsername: true, partPassword: true}, have: map[part]string{}}
	if it.HasCode {
		g.left[partCode] = true
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins.granted == nil {
		m.logins.granted = make(map[grantKey]*grant)
	}
	m.logins.granted[grantKey{it.ID, t.key()}] = g
	return g
}

// grantFor returns the approval that covers every field of t, or nil.
func (m *BrowserManager) grantFor(itemID string, t *target) *grant {
	m.mu.Lock()
	defer m.mu.Unlock()
	g := m.logins.granted[grantKey{itemID, t.key()}]
	if g == nil || slices.ContainsFunc(t.fields, func(f field) bool { return !g.left[f.part] }) {
		return nil
	}
	return g
}

func (m *BrowserManager) endGrant(itemID string, t *target) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.logins.granted, grantKey{itemID, t.key()})
}

// dropPart ends a value that was typed.
func (m *BrowserManager) dropPart(g *grant, p part) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(g.left, p)
	delete(g.have, p)
}

func (m *BrowserManager) savedPassword() *savedPassword {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.logins.saved
}

func (m *BrowserManager) setSavedPassword(s *savedPassword) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.logins.saved = s
}

// settle ends the sign-up or change that made itemID's password.
func (m *BrowserManager) settle(itemID string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.logins.saved != nil && m.logins.saved.item.ID == itemID {
		m.logins.saved = nil
	}
}
