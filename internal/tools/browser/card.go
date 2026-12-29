package browser

import (
	"errors"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"foci/internal/bitwarden"
	"foci/internal/tools"

	"github.com/go-rod/rod"
	"github.com/go-rod/rod/lib/proto"
)

// card.go fills in a payment card saved in the user's Bitwarden (#3572). The
// rules:
//
//   - every fill needs the user's approval, given on a picture of the page. It
//     is for one fill, and is never remembered;
//   - foci fills the fields and nothing else: it neither submits the form nor
//     presses Enter, so placing the order stays a separate act of the agent;
//   - the number, the expiry date and the security code are hidden from then on
//     (hide.go). The last two are short, so they are hidden only where they
//     stand alone: see pattern.

// The parts of a card.
const (
	partNumber   part = "card number"
	partExpiry   part = "expiry date"
	partMonth    part = "expiry month"
	partYear     part = "expiry year"
	partSecurity part = "security code"
	partHolder   part = "cardholder's name"
)

func (c *loginCall) findCard() (tools.ToolResult, error) {
	items, err := c.Vault.Find(c.ctx, bitwarden.Query{Type: bitwarden.TypeCard, Name: strings.TrimSpace(c.p.Name)})
	if err != nil {
		return tools.ToolResult{}, err
	}
	if len(items) == 0 {
		return tools.ToolResult{Text: "No saved card matches."}, nil
	}
	return tools.ToolResult{Text: describeItems(items)}, nil
}

// pickCard returns the card the agent named, or the only one.
func (c *loginCall) pickCard() (bitwarden.Item, error) {
	items, err := c.Vault.Find(c.ctx, bitwarden.Query{Type: bitwarden.TypeCard})
	if err != nil {
		return bitwarden.Item{}, err
	}
	if c.p.Item != "" {
		if i := slices.IndexFunc(items, func(it bitwarden.Item) bool { return it.ID == c.p.Item }); i >= 0 {
			return items[i], nil
		}
		return bitwarden.Item{}, errors.New("the item is not a saved card")
	}
	switch len(items) {
	case 0:
		return bitwarden.Item{}, errors.New("Bitwarden holds no card")
	case 1:
		return items[0], nil
	}
	return bitwarden.Item{}, fmt.Errorf("Bitwarden holds more than one card. Ask the user which one, then give its item:\n%s", describeItems(items))
}

func (c *loginCall) fillCard() (tools.ToolResult, error) {
	refs := map[part]string{partNumber: c.p.NumberRef, partExpiry: c.p.ExpiryRef, partMonth: c.p.MonthRef,
		partYear: c.p.YearRef, partSecurity: c.p.CVCRef, partHolder: c.p.HolderRef}
	deliverTo := strings.TrimSpace(c.p.DeliverTo)
	switch {
	case c.p.NumberRef+c.p.ExpiryRef+c.p.MonthRef+c.p.YearRef+c.p.CVCRef == "":
		return tools.ToolResult{}, errors.New("fill_card needs the fields to fill: numberRef, expiryRef (or monthRef and yearRef), cvcRef")
	case deliverTo == "":
		return tools.ToolResult{}, errors.New("fill_card needs deliverTo: the delivery address of this order, for the user to check. When nothing is delivered, say that")
	case c.p.Submit:
		return tools.ToolResult{}, errors.New("fill_card does not submit: press the shop's button yourself after the card is filled")
	}
	t, err := c.newLoginTarget(refs)
	if err != nil {
		return tools.ToolResult{}, err
	}
	it, err := c.pickCard()
	if err != nil {
		return tools.ToolResult{}, err
	}
	picture, cut, err := c.mgr.pagePicture()
	if err != nil {
		return tools.ToolResult{}, fmt.Errorf("the user was not asked, because no picture of the page could be taken: %w", err)
	}
	if err := t.unchanged(c.mgr); err != nil { // the picture is of the page that was checked
		return tools.ToolResult{}, err
	}
	var names []string
	for _, f := range t.fields {
		names = append(names, "the "+string(f.part))
	}
	below := "The picture shows the page as it is now: check the total."
	if cut {
		below += " A part of the page is not in it."
	}
	return c.ask(Approval{
		Title: "Fill in a card",
		Text: fmt.Sprintf("**%s** asks to pay with a saved card.\n\n%s\nfoci types %s into this page, once. The agent does not see them. After that the agent can place the order.\n\nThe delivery address is what the agent says. %s",
			c.agent, table("Site", t.String(), "Card", it.Name, "Deliver to", deliverTo), strings.Join(names, ", "), below),
		Picture: picture,
	}, func(bool) (tools.ToolResult, error) { return c.typeApprovedCard(t, it) })
}

// typeApprovedCard fetches a card and types it, once.
func (c *loginCall) typeApprovedCard(t *target, it bitwarden.Item) (tools.ToolResult, error) {
	if err := t.unchanged(c.mgr); err != nil {
		return tools.ToolResult{}, err
	}
	s, err := c.Vault.Fetch(c.ctx, c.use(t.key(), "fill in the card"), it.ID)
	if err != nil {
		return tools.ToolResult{}, err
	}
	if s.Card == nil {
		return tools.ToolResult{}, errors.New("the item is not a card")
	}
	card := newCard(s.Card)
	for _, f := range t.fields {
		if !card.has(f.part) {
			return tools.ToolResult{}, fmt.Errorf("the saved card has no %s, so nothing was typed", f.part)
		}
	}
	if err := c.mgr.typeCard(t, card); err != nil {
		return tools.ToolResult{}, fmt.Errorf("%w. The card is not filled in completely. Another try needs a new approval", err)
	}
	return withAutoSnapshot(c.mgr, fmt.Sprintf("Filled in the card %q. The order is not placed: check the page, then press the shop's button. If the bank asks for an approval, tell the user.", it.Name)), nil
}

// card is a saved card in one form, whatever way it was entered. month and
// year (four digits) are 0 when the card has none.
type card struct {
	number, code, holder string
	month, year          int
}

func newCard(c *bitwarden.Card) card {
	k := card{number: digits(c.Number), code: digits(c.Code), holder: strings.TrimSpace(c.Holder)}
	if m, _ := strconv.Atoi(strings.TrimSpace(c.ExpMonth)); m >= 1 && m <= 12 {
		k.month = m
	}
	switch y, _ := strconv.Atoi(strings.TrimSpace(c.ExpYear)); {
	case y >= 2000 && y <= 2099:
		k.year = y
	case y >= 1 && y <= 99:
		k.year = 2000 + y
	}
	return k
}

func (k card) has(p part) bool {
	switch p {
	case partNumber:
		return k.number != ""
	case partExpiry:
		return k.month != 0 && k.year != 0
	case partMonth:
		return k.month != 0
	case partYear:
		return k.year != 0
	case partSecurity:
		return k.code != ""
	}
	return k.holder != ""
}

func digits(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= '0' && r <= '9' {
			return r
		}
		return -1
	}, s)
}

// typeCard fills the fields of t with the card's values, which are hidden from
// every output before they reach the page.
func (m *BrowserManager) typeCard(t *target, k card) error {
	if err := m.beginFill(t); err != nil {
		return err
	}
	defer m.typing.begin()()
	for _, f := range t.fields {
		el := f.el.Timeout(m.Timeout())
		if f.part == partHolder {
			if _, err := typeText(el, k.holder); err != nil {
				return fmt.Errorf("the %s: %w", f.part, err)
			}
			continue
		}
		switch f.part {
		case partNumber:
			// All browsers of the agent hide the number: a shop can show it
			// again in a later one.
			m.passwords.add(k.number)
			m.passwords.addPatterns(numberPattern(k.number))
		case partSecurity:
			m.codes.addPatterns(codePattern(k.code))
		default:
			m.codes.addPatterns(expiryPatterns(k.month, k.year)...)
		}
		if err := m.hideFilled(t, el); err != nil {
			return fmt.Errorf("the %s: %w", f.part, err)
		}
		if typed, err := typeCardPart(el, f.part, k); err != nil {
			if f.part == partNumber && len(typed) >= minHidden { // the page can show what went in
				m.passwords.addPatterns(numberPattern(typed))
			}
			return fmt.Errorf("the %s: %w", f.part, err)
		}
	}
	return nil
}

// hideFilled keeps the field's value out of snapshots and pictures. The field
// itself has to be named, because a month alone cannot be told from any other
// number.
func (m *BrowserManager) hideFilled(t *target, el *rod.Element) error {
	if _, err := el.Eval(hideFieldJS); err != nil {
		return err
	}
	node, err := el.Describe(0, false)
	if err != nil {
		return err
	}
	m.docs.hideNode(t.doc, node.BackendNodeID)
	return nil
}

// fieldFormJS says which form a field wants its value in.
const fieldFormJS = `function() {
	return {
		select: this.tagName === 'SELECT',
		max: this.maxLength || -1,
		hint: [this.placeholder, this.getAttribute('aria-label'), ...[...(this.labels || [])].map(l => l.textContent)].join(' '),
	};
}`

type fieldForm struct {
	Select bool   `json:"select"`
	Max    int    `json:"max"` // the most characters it takes; -1: no limit
	Hint   string `json:"hint"`
}

var longYear = regexp.MustCompile(`(?i)yyyy|aaaa|jjjj`) // in English, French or Spanish, German
var shortYear = regexp.MustCompile(`(?i)\b(yy|aa|jj)\b`)

// spell is the text of part p for a field of form f, and the digits that are
// right to find in the field afterwards.
func (k card) spell(p part, f fieldForm) (text string, right []string) {
	month, yy, yyyy := fmt.Sprintf("%02d", k.month), fmt.Sprintf("%02d", k.year%100), strconv.Itoa(k.year)
	switch p {
	case partNumber:
		return k.number, []string{k.number}
	case partSecurity:
		return k.code, []string{k.code}
	case partMonth:
		return month, []string{month, strconv.Itoa(k.month)}
	case partYear:
		if f.Max == 2 || f.Max != 4 && shortYear.MatchString(f.Hint) {
			return yy, []string{yy}
		}
		return yyyy, []string{yyyy}
	}
	right = []string{month + yy, month + yyyy}
	switch long := longYear.MatchString(f.Hint); {
	case f.Max == 4:
		return month + yy, right
	case f.Max == 6:
		return month + yyyy, right
	case long && f.Max != 5:
		return month + "/" + yyyy, right
	}
	return month + "/" + yy, right
}

// typeCardPart types one part of the card and reads it back. typed is the part
// of its text that went in.
func typeCardPart(el *rod.Element, p part, k card) (typed string, err error) {
	res, err := el.Eval(fieldFormJS)
	if err != nil {
		return "", err
	}
	var form fieldForm
	if err := res.Value.Unmarshal(&form); err != nil {
		return "", err
	}
	if form.Select {
		return "", chooseCardPart(el, p, k)
	}
	text, right := k.spell(p, form)
	// Some fields take no separator: those get the digits alone.
	for _, t := range slices.Compact([]string{text, digits(text)}) {
		month, year, twoParts := strings.Cut(t, "/")
		if typed, err = typeText(el, month); err == nil && twoParts {
			err = typeYear(el, year)
		}
		if err != nil {
			return typed, err
		}
		ok, err := holds(el, right)
		if err != nil || ok {
			return typed, codeSent(err)
		}
	}
	return typed, errors.New("the field holds something else than what was typed")
}

// typeYear types a separator and year behind the month in the field. Many
// fields put in the separator themselves as soon as the month is there.
func typeYear(el *rod.Element, year string) error {
	res, err := el.Eval(`function() { return this.value }`)
	if err != nil {
		return err
	}
	if r, _ := utf8.DecodeLastRuneInString(res.Value.Str()); unicode.IsDigit(r) {
		year = "/" + year
	}
	_, err = typeKeys(pageOf(el), year, func() error { return hasFocus(el) })
	return err
}

// holds reports whether the field shows one of right, whatever the separators.
// A site that masks what was typed cannot be checked, and counts as right.
func holds(el *rod.Element, right []string) (bool, error) {
	res, err := el.Eval(`function() { return this.value }`)
	if err != nil {
		return false, err
	}
	v := res.Value.Str()
	return slices.Contains(right, digits(v)) || strings.ContainsAny(v, "•●*∙·"), nil
}

// chooseJS chooses the first option whose text matches, else the first whose
// value does. The text goes first: a list of months can have values from 0.
const chooseJS = `function(pattern) {
	const re = new RegExp(pattern, 'i'), all = [...this.options].filter(o => !o.disabled);
	const o = all.find(o => re.test(o.text.trim())) || all.find(o => re.test(o.value.trim()));
	if (!o) return false;
	this.focus();
	o.selected = true;
	this.dispatchEvent(new Event('input', { bubbles: true }));
	this.dispatchEvent(new Event('change', { bubbles: true }));
	return this.options[this.selectedIndex] === o;
}`

// chooseCardPart chooses the month or the year in a drop-down list.
func chooseCardPart(el *rod.Element, p part, k card) error {
	pattern := fmt.Sprintf(`^(20)?%02d$`, k.year%100)
	if p == partMonth {
		name := time.Month(k.month).String()
		pattern = fmt.Sprintf(`^0?%d(\D|$)|^%s(%s)?\b`, k.month, name[:3], name[3:])
		if len(name) == 3 { // May
			pattern = fmt.Sprintf(`^0?%d(\D|$)|^%s\b`, k.month, name)
		}
	}
	ok, err := el.Eval(chooseJS, pattern)
	if err != nil {
		return codeSent(err)
	}
	if !ok.Value.Bool() {
		return errors.New("the list has no such choice, or the page did not keep it")
	}
	return nil
}

// Picture is a JPEG and its size in pixels.
type Picture struct {
	JPEG          []byte
	Width, Height int
}

// The most of a page an approval's picture shows, in CSS pixels. A phone holds
// the whole picture in memory.
const (
	maxPictureWidth  = 1920
	maxPictureHeight = 8000
)

// pageSizeJS measures the page. scroll is how much the tallest part that
// scrolls by itself (an order summary beside the form) hides now.
const pageSizeJS = `async () => {
	await new Promise(done => { requestAnimationFrame(() => requestAnimationFrame(done)); setTimeout(done, 500); });
	let scroll = 0;
	for (const e of document.querySelectorAll('body *')) {
		const over = e.scrollHeight - e.clientHeight;
		if (over > scroll && e.clientHeight > 100 && ['auto', 'scroll'].includes(getComputedStyle(e).overflowY)) scroll = over;
	}
	return { scroll, width: innerWidth, height: innerHeight, ratio: devicePixelRatio };
}`

type pageSize struct {
	Scroll int     `json:"scroll"`
	Width  int     `json:"width"`
	Height int     `json:"height"`
	Ratio  float64 `json:"ratio"`
}

func readPageSize(page *rod.Page) (s pageSize, err error) {
	res, err := page.Eval(pageSizeJS)
	if err != nil {
		return s, err
	}
	return s, res.Value.Unmarshal(&s)
}

// pagePicture takes a picture of the whole page, with hidden values blanked.
// The total can be in a part that scrolls by itself, so while the picture is
// taken the window is as high as that part needs. cut reports whether some of
// the page is still not in the picture.
func (m *BrowserManager) pagePicture() (pic *Picture, cut bool, err error) {
	page, err := m.getPage()
	if err != nil {
		return nil, false, err
	}
	size, err := readPageSize(page.Timeout(m.Timeout()))
	if err != nil {
		return nil, false, err
	}
	if size.Scroll > 0 {
		high := proto.EmulationSetDeviceMetricsOverride{Width: size.Width, Height: min(size.Height+size.Scroll, maxPictureHeight), DeviceScaleFactor: size.Ratio}
		if err := page.SetViewport(&high); err != nil {
			return nil, false, err
		}
		defer func() { err = errors.Join(err, page.SetViewport(m.emulated)) }()
	}
	err = m.takePicture(page, func() error {
		// Only here: the page must be restored even when this takes too long.
		page := page.Timeout(m.Timeout())
		now, err := readPageSize(page)
		if err != nil {
			return err
		}
		metrics, err := proto.PageGetLayoutMetrics{}.Call(page)
		if err != nil {
			return err
		}
		w, h := math.Ceil(metrics.CSSContentSize.Width), math.Ceil(metrics.CSSContentSize.Height)
		cut = w > maxPictureWidth || h > maxPictureHeight || now.Scroll > 0
		w, h = min(w, maxPictureWidth), min(h, maxPictureHeight)
		quality := 80
		res, err := proto.PageCaptureScreenshot{
			Format: proto.PageCaptureScreenshotFormatJpeg, Quality: &quality, CaptureBeyondViewport: true,
			Clip: &proto.PageViewport{Width: w, Height: h, Scale: 1 / size.Ratio},
		}.Call(page)
		if err != nil {
			return err
		}
		pic = &Picture{JPEG: res.Data, Width: int(w), Height: int(h)}
		return nil
	})
	return pic, cut, err
}

// pattern finds a hidden value that is written in many ways, or is so short
// that it counts only where it stands alone.
type pattern struct {
	re *regexp.Regexp // the value is its first group; without one, the match
	// short values are skipped inside a longer word or number, and in a price.
	short bool
}

// find returns where p's value is in text. edge, when set, reports whether an
// element of the page ends at a position: a word does not go on past it.
func (p pattern) find(text string, edge func(int) bool) (found [][2]int) {
	for from := 0; from < len(text); {
		loc := p.re.FindStringSubmatchIndex(text[from:])
		if loc == nil {
			break
		}
		start, end := from+loc[0], from+loc[1]
		if len(loc) > 2 {
			start, end = from+loc[2], from+loc[3]
		}
		if p.short && !alone(text, start, end, edge) {
			_, n := utf8.DecodeRuneInString(text[from+loc[0]:])
			from += loc[0] + n
			continue
		}
		found = append(found, [2]int{start, end})
		from = end
	}
	return found
}

func (p pattern) hide(text string) string {
	var b strings.Builder
	last := 0
	for _, f := range p.find(text, nil) {
		b.WriteString(text[last:f[0]] + hiddenMark)
		last = f[1]
	}
	return b.String() + text[last:]
}

var (
	// What may stand directly before a short value: an escaped character of an
	// address, or the value's own name.
	beforeAlone = regexp.MustCompile(`(?i)(%[0-9a-f]{2}|cvc|cvv|cvn|csc|code|exp|expiry|expires)$`)
	moneyBefore = regexp.MustCompile(`([£$€¥]\s*|\d[.,])$`)
	moneyAfter  = regexp.MustCompile(`^([.,]\d|\s*[£$€¥])`)
	dateBefore  = regexp.MustCompile(`(^|\D)(19|20)\d\d[-/.]$`)
	dateAfter   = regexp.MustCompile(`^[-/.](19|20)\d\d(\D|$)`)
)

// alone reports whether text[start:end] is a value of its own: not a piece of
// a word, a number, a price or a longer date.
func alone(text string, start, end int, edge func(int) bool) bool {
	before, after := text[max(0, start-16):start], text[end:min(len(text), end+16)]
	word := func(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }
	if moneyBefore.MatchString(before) || moneyAfter.MatchString(after) {
		return false
	}
	if edge == nil || !edge(start) {
		if r, _ := utf8.DecodeLastRuneInString(before); word(r) && !beforeAlone.MatchString(before) || dateBefore.MatchString(before) {
			return false
		}
	}
	if edge == nil || !edge(end) {
		if r, _ := utf8.DecodeRuneInString(after); word(r) || dateAfter.MatchString(after) {
			return false
		}
	}
	return true
}

// gap is what sites put between the digits of a card.
const gap = `(?:[\s\x{a0}\x{2000}-\x{200b}._+-]|%20|&nbsp;|&#160;)*`

func numberPattern(number string) pattern {
	return pattern{re: regexp.MustCompile(strings.Join(strings.Split(number, ""), gap))}
}

func codePattern(code string) pattern { return pattern{re: regexp.MustCompile(code), short: true} }

// expiryPatterns finds the date as a whole, and a month or year next to a word
// that says what it is. A month or year anywhere else says nothing.
func expiryPatterns(month, year int) []pattern {
	if month == 0 || year == 0 {
		return nil
	}
	m, y := strconv.Itoa(month), fmt.Sprintf("(?:%d|%02d)", year, year%100)
	if month < 10 {
		m = "0?" + m
	}
	name := time.Month(month).String()
	space := `(?:\s|\x{a0}|%20|&nbsp;|\+)*`
	sep := space + `(?:[/\\|.–-]|%2F|&#x2F;|&#47;)*` + space
	named := `(?i)(?:exp|month|year)[\w\[\] .%-]{0,30}["']?\s*(?:[=:]|%3D|%3A)\s*["']?`
	return []pattern{
		{re: regexp.MustCompile(`(?i)` + m + sep + y), short: true},
		{re: regexp.MustCompile(`(?i)` + strconv.Itoa(year) + sep + fmt.Sprintf("%02d", month)), short: true},
		{re: regexp.MustCompile(`(?i)` + name[:3] + `[a-z]*[.,]?` + sep + `['’]?` + y), short: true},
		{re: regexp.MustCompile(named + `(` + m + `)`), short: true},
		{re: regexp.MustCompile(named + `(` + y + `)`), short: true},
	}
}
