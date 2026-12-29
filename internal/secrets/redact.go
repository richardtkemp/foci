package secrets

import (
	"cmp"
	"encoding/base64"
	"encoding/json"
	"html"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"
)

// redact.go is the gateway's one redaction list (#3584): every value in
// secrets.toml, as the file is now, and every password, two-step code and card
// foci took from the user's Bitwarden since it started. Every Store of a
// gateway shares it through its source, whatever agent the Store is a view for:
// a secret of one agent must not reach another either.
//
// A value is hidden in one of three ways:
//
//   - everywhere: a secrets.toml value of 4 characters or more, a longer
//     password, a card number;
//   - where it stands alone, not inside a longer word or number: a short
//     password, and a two-step code while it can still be of use;
//   - next to its name: a card's code and expiry date, which as bare numbers
//     are in half of all output.
//
// The browser tool hides more than this in its own pages (browser/hide.go).

const redacted = "[REDACTED]"

const (
	// minRedact is the shortest value that is hidden. A shorter one would
	// rewrite ordinary text.
	minRedact = 4
	// minAnywhere is the shortest password that is hidden inside other text,
	// and the shortest value that is also hidden in its other spellings.
	minAnywhere = 8
	// minDigits is the shortest password of only digits that is hidden: a
	// shorter one is a year or a count in any output.
	minDigits = 6
	// minCard is the fewest digits a card number has.
	minCard = 12
	// codeLife is how long a two-step code is hidden. A site takes it for a
	// minute or two; after that it is a number like any other.
	codeLife = 10 * time.Minute
)

// commonPasswords are words that a password can be and every output holds.
var commonPasswords = map[string]bool{
	"password": true, "passcode": true, "secret": true, "login": true, "username": true, "user": true,
	"admin": true, "root": true, "guest": true, "test": true, "default": true, "welcome": true, "letmein": true,
}

// usedSecrets is what foci took from the user's Bitwarden.
type usedSecrets struct {
	mu        sync.Mutex
	version   int // counts the changes
	passwords []string
	cards     []usedCard
	codes     map[string]time.Time // when each was used
	now       func() time.Time     // nil: time.Now
}

type usedCard struct{ number, code, month, year string }

func (u *usedSecrets) clock() time.Time {
	if u.now != nil {
		return u.now()
	}
	return time.Now()
}

// change runs f, which reports whether it changed something.
func (u *usedSecrets) change(f func() bool) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if f() {
		u.version++
	}
}

// HidePassword puts a password of the user's vault on the redaction list.
func (s *Store) HidePassword(v string) {
	u := &s.src.used
	u.change(func() bool {
		if v == "" || slices.Contains(u.passwords, v) {
			return false
		}
		u.passwords = append(u.passwords, v)
		return true
	})
}

// HideCode puts a two-step code on the redaction list for codeLife.
func (s *Store) HideCode(v string) {
	u := &s.src.used
	u.change(func() bool {
		if len(v) < minRedact {
			return false
		}
		if u.codes == nil {
			u.codes = make(map[string]time.Time)
		}
		u.codes[v] = u.clock()
		return true
	})
}

// HideCard puts a payment card on the redaction list. month and year are as
// the vault has them.
func (s *Store) HideCard(number, code, month, year string) {
	u := &s.src.used
	card := usedCard{onlyDigits(number), onlyDigits(code), strings.TrimLeft(onlyDigits(month), "0"), onlyDigits(year)}
	u.change(func() bool {
		if slices.Contains(u.cards, card) {
			return false
		}
		u.cards = append(u.cards, card)
		return true
	})
}

func onlyDigits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

const (
	hideNot = iota
	hideAlone
	hideAnywhere
)

// passwordRule says how a password of the vault is hidden.
func passwordRule(v string) int {
	number := onlyDigits(v) == v
	switch {
	case len(v) < minRedact, number && len(v) < minDigits, IsPlaceholderValue(v), commonPasswords[strings.ToLower(v)]:
		return hideNot
	case number, len(v) < minAnywhere:
		return hideAlone
	}
	return hideAnywhere
}

// exported is the used values that are also taken out of what leaves the
// process (RedactionValues).
func (u *usedSecrets) exported() (out []string) {
	u.mu.Lock()
	defer u.mu.Unlock()
	for _, v := range u.passwords {
		if passwordRule(v) == hideAnywhere {
			out = append(out, v)
		}
	}
	for _, c := range u.cards {
		if len(c.number) >= minCard {
			out = append(out, c.number)
		}
	}
	return out
}

// redaction is the list made ready for use, for one state of the file and one
// version of the used secrets.
type redaction struct {
	state   *fileState
	version int
	expires time.Time // when the first code goes; zero: none

	values   []string // hidden everywhere, as they are
	anywhere *strings.Replacer
	numbers  []*regexp.Regexp // card numbers
	alone    []string
	named    []*regexp.Regexp // the first group is the value
}

// redaction returns the list as it is now.
func (src *source) redaction() *redaction {
	state := src.current()
	u := &src.used
	u.mu.Lock()
	defer u.mu.Unlock()
	now := u.clock()
	if r := src.ready; r != nil && r.state == state && r.version == u.version && (r.expires.IsZero() || now.Before(r.expires)) {
		return r
	}
	r := &redaction{state: state, version: u.version}
	var anywhere []string
	hide := func(v string) {
		r.values = append(r.values, v)
		anywhere = append(anywhere, v)
		if len(v) >= minAnywhere {
			anywhere = append(anywhere, Spellings(v)...)
		}
	}
	for _, v := range state.redactionValuesFor("") {
		if len(v) >= minRedact && !IsPlaceholderValue(v) {
			hide(v)
		}
	}
	for _, v := range u.passwords {
		switch passwordRule(v) {
		case hideAlone:
			r.alone = append(r.alone, Spellings(v)...)
		case hideAnywhere:
			hide(v)
		}
	}
	for code, used := range u.codes {
		end := used.Add(codeLife)
		if !now.Before(end) {
			delete(u.codes, code)
			continue
		}
		if r.expires.IsZero() || end.Before(r.expires) {
			r.expires = end
		}
		half := len(code) / 2
		r.alone = append(r.alone, code, code[:half]+" "+code[half:], code[:half]+"-"+code[half:])
	}
	for _, c := range u.cards {
		if len(c.number) >= minCard {
			r.values = append(r.values, c.number)
			r.numbers = append(r.numbers, regexp.MustCompile(strings.Join(strings.Split(c.number, ""), cardGap)))
		}
		if c.code != "" {
			r.named = append(r.named, regexp.MustCompile(codeName+`(`+c.code+`)(?:\D|$)`))
		}
		if c.month != "" && len(c.year) >= 2 {
			r.named = append(r.named, regexp.MustCompile(expiryName+`(0?`+c.month+`\s*(?:[/.-]|%2F)\s*(?:20)?`+c.year[len(c.year)-2:]+`)(?:\D|$)`))
		}
	}
	longestFirst(anywhere)
	longestFirst(r.alone)
	pairs := make([]string, 0, 2*len(anywhere))
	for _, v := range slices.Compact(anywhere) {
		pairs = append(pairs, v, redacted)
	}
	r.anywhere = strings.NewReplacer(pairs...)
	r.alone = slices.Compact(r.alone)
	src.ready = r
	return r
}

// longestFirst sorts vs, because one value can be a part of another.
func longestFirst(vs []string) {
	slices.SortFunc(vs, func(a, b string) int { return cmp.Or(cmp.Compare(len(b), len(a)), cmp.Compare(a, b)) })
}

const (
	// cardGap is what is written between the digits of a card.
	cardGap = `(?:[\s\x{a0}._+-]|%20|&nbsp;)*`
	is      = `["']?\s*(?:[=:]|%3D|%3A|is\b)?\s*["']?`
	// codeName and expiryName are what stands before a card's code and date.
	codeName   = `(?i)(?:cvc|cvv|cvn|csc|card code|security[ _-]?code)2?` + is
	expiryName = `(?i)\b(?:exp|expiry|expires|expiration|valid (?:thru|until|to))(?:[ _-]?date)?` + is
)

// strong hides the values that no other data holds by chance.
func (r *redaction) strong(text string) string {
	text = r.anywhere.Replace(text)
	for _, n := range r.numbers {
		text = n.ReplaceAllLiteralString(text, redacted)
	}
	return text
}

func (r *redaction) all(text string) string {
	text = r.strong(text)
	for _, v := range r.alone {
		text = replaceAlone(text, v)
	}
	for _, n := range r.named {
		text = replaceGroup(text, n)
	}
	return text
}

// replaceGroup hides the first group of every match of re.
func replaceGroup(text string, re *regexp.Regexp) string {
	var b strings.Builder
	last := 0
	for _, m := range re.FindAllStringSubmatchIndex(text, -1) {
		b.WriteString(text[last:m[2]] + redacted)
		last = m[3]
	}
	return b.String() + text[last:]
}

// replaceAlone hides v where it is not a piece of a longer word or number.
func replaceAlone(text, v string) string {
	var b strings.Builder
	last := 0
	for from := 0; ; {
		at := strings.Index(text[from:], v)
		if at < 0 {
			break
		}
		start, end := from+at, from+at+len(v)
		if goesOn(text[:start], utf8.DecodeLastRuneInString, 1) || goesOn(text[end:], utf8.DecodeRuneInString, 0) {
			from = start + 1
			continue
		}
		b.WriteString(text[last:start] + redacted)
		last, from = end, end
	}
	return b.String() + text[last:]
}

// goesOn reports whether a word or number goes on in text, which stands
// directly before (skip 1) or after (skip 0) it. next reads the nearest rune.
func goesOn(text string, next func(string) (rune, int), skip int) bool {
	r, n := next(text)
	if unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_' {
		return true
	}
	if r != '.' && r != ',' { // of a decimal number
		return false
	}
	if skip == 1 {
		text = text[:len(text)-n]
	} else {
		text = text[n:]
	}
	r, _ = next(text)
	return unicode.IsDigit(r)
}

// Spellings is v in the forms a page address, JSON, YAML or HTML gives it.
func Spellings(v string) []string {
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

// Redact takes every value of the gateway's redaction list out of text.
func (s *Store) Redact(text string) string { return s.src.redaction().all(text) }

// HoldsSecret reports whether data, which cannot be redacted because it is not
// text, holds a value of the list. Codes and short passwords do not count:
// data can hold those digits by chance.
func (s *Store) HoldsSecret(data string) bool { return s.src.redaction().strong(data) != data }

// PictureSecrets is the values to look for in a page before a picture of it is
// taken. Shorter ones are left out: a page can hold them by chance, and a
// picture then has holes.
func (s *Store) PictureSecrets() []string {
	return slices.DeleteFunc(slices.Clone(s.src.redaction().values), func(v string) bool { return len(v) < minAnywhere })
}
