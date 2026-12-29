package browser

import (
	"errors"
	"sync"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/input"
	"github.com/go-rod/rod/lib/proto"
)

// keys.go types text as a person does, one key at a time (#3574): the page
// gets the events of each key, as it does from any keyboard.

// keyOf returns the key of a US keyboard that types r, and whether Shift is
// held with it. A line break or a tab has none here: in a form these keys
// submit it, or leave the field.
func keyOf(r rune) (key input.Key, shift, ok bool) {
	if r < ' ' || r > '~' {
		return 0, false, false
	}
	return input.Key(r), needsShift[input.Key(r)], true
}

var needsShift = func() map[input.Key]bool {
	m := make(map[input.Key]bool)
	for r := ' '; r <= '~'; r++ {
		if s, ok := input.Key(r).Shift(); ok {
			m[s] = true
		}
	}
	return m
}()

// typeKeys types text into what has the focus on page. Text that no key types
// (é, Greek) goes in as one insertion, as from an input method. before runs
// ahead of each key and can end the typing. typed is the part of text that
// went in.
func typeKeys(page *rod.Page, text string, before func() error) (typed string, err error) {
	shifted := false
	shift := func(down bool) error {
		if shifted == down {
			return nil
		}
		event, modifiers := proto.InputDispatchKeyEventTypeKeyUp, 0
		if down {
			event, modifiers = proto.InputDispatchKeyEventTypeKeyDown, input.ModifierShift
		}
		shifted = down
		return input.ShiftLeft.Encode(event, modifiers).Call(page)
	}
	defer func() { err = errors.Join(err, shift(false)) }()
	runes := []rune(text)
	for i := 0; i < len(runes); {
		if before != nil {
			if err := before(); err != nil {
				return string(runes[:i]), err
			}
		}
		key, withShift, ok := keyOf(runes[i])
		if !ok {
			end := i + 1
			for end < len(runes) {
				if _, _, ok := keyOf(runes[end]); ok {
					break
				}
				end++
			}
			if err := errors.Join(shift(false), page.InsertText(string(runes[i:end]))); err != nil {
				return string(runes[:i]), err
			}
			i = end
			continue
		}
		if err := shift(withShift); err != nil {
			return string(runes[:i]), err
		}
		i++
		if err := pressKey(page, key, withShift); err != nil {
			return string(runes[:i]), err
		}
	}
	return text, nil
}

// pressKey presses key and lets it go.
func pressKey(page *rod.Page, key input.Key, shift bool) error {
	modifiers := 0
	if shift {
		modifiers = input.ModifierShift
	}
	if err := key.Encode(proto.InputDispatchKeyEventTypeKeyDown, modifiers).Call(page); err != nil {
		return err
	}
	return key.Encode(proto.InputDispatchKeyEventTypeKeyUp, modifiers).Call(page)
}

// maxKeys is the longest text that is typed. Longer text goes in at once, as
// from the clipboard: a key takes some milliseconds.
const maxKeys = 2000

// replaceText replaces what is selected in the field that has the focus.
func replaceText(page *rod.Page, text string, before func() error) (typed string, err error) {
	if before == nil && len(text) > maxKeys {
		return text, page.InsertText(text)
	}
	if text != "" {
		return typeKeys(page, text, before)
	}
	if before != nil {
		if err := before(); err != nil {
			return "", err
		}
	}
	return "", pressKey(page, input.Backspace, false)
}

// pageOf is the page of el, bound by el's own time limit.
func pageOf(el *rod.Element) *rod.Page { return el.Page().Context(el.GetContext()) }

// typingMark tells whether foci typed a hidden value during a call. While it
// does, the page can show the first half of one (a picture of the card that
// fills in as you type), which hide.go does not know. So what another call
// read from the page in that time is not returned.
type typingMark struct {
	mu     sync.Mutex
	starts int
	active int
}

var errTyping = errors.New("foci was typing a saved value into the page during this call, so what the page showed is left out: take a new snapshot")

func (t *typingMark) begin() (end func()) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.starts++
	t.active++
	return func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.active--
	}
}

// read is the mark to give to since later; -1 while foci is typing.
func (t *typingMark) read() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.active > 0 {
		return -1
	}
	return t.starts
}

// since reports whether foci typed at any time since mark was read.
func (t *typingMark) since(mark int) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return mark != t.starts
}
