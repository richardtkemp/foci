package browser

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image/jpeg"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"foci/internal/bitwarden"
)

const testCard = "33333333-3333-4333-8333-333333333333"

// giveCard puts one card in the vault: 5555 5555 5555 4444, 03/2031, 737.
func (r *loginRig) giveCard() {
	r.vault.cards = []bitwarden.Secrets{{
		Item: bitwarden.Item{ID: testCard, Type: bitwarden.TypeCard, Name: "Joint Visa"},
		Card: &bitwarden.Card{Holder: "R Kemp", Number: "5555 5555 5555 4444", ExpMonth: "3", ExpYear: "2031", Code: "737"},
	}}
}

// noCard fails if text holds a part of the test card.
func (r *loginRig) noCard(what, text string) {
	r.t.Helper()
	text = strings.ReplaceAll(text, ":"+r.port, "") // it can hold any three digits
	for _, s := range []string{"5555555555554444", "5555 5555 5555 4444", "5555-5555", "737", "03/31", "03 / 31", "03/2031", "2031-03", "March 2031"} {
		if strings.Contains(text, s) {
			r.t.Errorf("%s shows %q:\n%s", what, s, text)
		}
	}
}

// fillCard asks for a fill, and returns the approval and the outcome after Approve.
func (r *loginRig) fillCard(params ...string) (Approval, string) {
	r.t.Helper()
	r.do("fill_card", append([]string{"deliverTo", "1 Home Road, London"}, params...)...)
	return r.answer(true, false)
}

// values reads the fields of the page, or of the documents in its frames, past
// the tool.
func (r *loginRig) values() string {
	r.t.Helper()
	page, err := r.mgr().getPage()
	if err != nil {
		r.t.Fatal(err)
	}
	return page.MustEval(`() => {
		const all = d => [...d.querySelectorAll('input, select')].map(e => e.value).concat([...d.querySelectorAll('iframe')].flatMap(f => all(f.contentDocument)));
		return all(document).join('|');
	}`).Str()
}

const cardForm = `<h1>Total £12.50</h1><form action="/paid" method="post">
	<input aria-label="Number"><input aria-label="Expiry MM/YY"><input aria-label="CVC"><input aria-label="Name"><button>Pay</button></form>`

// A fill asks each time, with the site, the card's name, the address and a
// picture. It fills the card, places no order, and the agent sees no value.
func TestFillCard(t *testing.T) {
	r := newLoginRig(t)
	r.giveCard()
	r.page("www.shop.localhost/pay", cardForm)
	snap := r.do("navigate", "url", r.url("www.shop.localhost/pay"))
	refs := []string{"numberRef", r.field(snap, 0), "expiryRef", r.field(snap, 1), "cvcRef", r.field(snap, 2), "holderRef", r.field(snap, 3)}

	asked := r.do("fill_card", append([]string{"deliverTo", "1 Home Road, London"}, refs...)...)
	a := wait(t, r.asked, "approval")
	if got := r.vault.did("fetch"); len(got) != 0 {
		t.Errorf("the card was fetched before the approval: %v", got)
	}
	st := statement(t, a)
	if st.Action != bitwarden.ActionCard || st.Site != "http://www.shop.localhost:"+r.port+" (not encrypted)" || st.Item.Name != "Joint Visa" || st.Deliver != "1 Home Road, London" ||
		!slices.Equal(st.Fills, []string{"card number", "expiry date", "security code", "cardholder's name"}) {
		t.Errorf("the user is asked %+v", st)
	}
	if sum := sha256.Sum256(a.Picture.JPEG); st.Picture == nil || st.Picture.SHA256 != hex.EncodeToString(sum[:]) || st.Picture.Width != a.Picture.Width || st.Picture.Height != a.Picture.Height {
		t.Errorf("the statement names another picture: %+v", st.Picture)
	}
	img, err := jpeg.Decode(bytes.NewReader(a.Picture.JPEG))
	if err != nil {
		t.Fatal(err)
	}
	if b := img.Bounds(); b.Dx() != a.Picture.Width || b.Dy() != a.Picture.Height || b.Dx() < 800 {
		t.Errorf("picture is %v, said to be %dx%d", b, a.Picture.Width, a.Picture.Height)
	}
	a.OnAnswer(yes(false))
	outcome := wait(t, r.delivered, "outcome")

	if got := r.values(); got != "5555555555554444|03/31|737|R Kemp" {
		t.Errorf("the page holds %q\n%s", got, outcome)
	}
	r.noCard("the outcome", asked+outcome)
	r.noCard("a snapshot", r.do("snapshot"))
	if len(r.posted()) != 0 {
		t.Error("foci submitted the form")
	}

	// The next fill asks again.
	r.do("fill_card", append([]string{"deliverTo", "x"}, refs...)...)
	if a, out := r.answer(false, false); a.Picture == nil || !strings.Contains(out, "said no") {
		t.Errorf("second fill: %+v, %s", a, out)
	}
	if got := r.vault.did("fetch"); len(got) != 1 {
		t.Errorf("fetches = %v, want one for the one approval", got)
	}
	r.fails("no script may run", "evaluate", "script", "document.querySelector('input').value")
}

// Shops that use Stripe or Shopify have the card fields in frames of another
// site, together or one frame for each.
func TestFillCardInFrames(t *testing.T) {
	r := newLoginRig(t)
	r.giveCard()
	r.page("www.shop.localhost/one", `<p>Total £9</p><iframe src="http://js.pay.localhost:{port}/outer"></iframe>`)
	r.page("js.pay.localhost/outer", `<iframe src="http://js.pay.localhost:{port}/all"></iframe>`)
	r.page("js.pay.localhost/all", cardForm)
	r.page("www.shop.localhost/each", `<p>Total £9</p><iframe src="http://js.pay.localhost:{port}/n"></iframe><iframe src="http://js.pay.localhost:{port}/e"></iframe><iframe src="http://js.pay.localhost:{port}/c"></iframe>`)
	r.page("js.pay.localhost/n", `<input aria-label="Number">`)
	r.page("js.pay.localhost/e", `<input aria-label="Expiry" maxlength=4>`)
	r.page("js.pay.localhost/c", `<input aria-label="CVC">`)
	for path, want := range map[string]string{"/one": "5555555555554444|03/31|737", "/each": "5555555555554444|0331|737"} {
		snap := r.do("navigate", "url", r.url("www.shop.localhost"+path))
		a, out := r.fillCard("numberRef", r.field(snap, 0), "expiryRef", r.field(snap, 1), "cvcRef", r.field(snap, 2))
		if !strings.Contains(a.Text, "in a form from http://js.pay.localhost") {
			t.Errorf("%s: the approval does not name the frame's site:\n%s", path, a.Text)
		}
		// Read in each frame: the page cannot look into a frame of another site.
		page, err := r.mgr().getPage()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, f := range r.mgr().LatestSnapshot().frames {
			if f != page {
				got = append(got, f.MustEval(`() => [...document.querySelectorAll('input')].map(e => e.value).join('|')`).Str())
			}
		}
		if s := strings.Trim(strings.Join(got, "|"), "|"); s != want {
			t.Errorf("%s: the frames hold %q, want %q\n%s", path, s, want, out)
		}
		r.noCard(path, out+r.do("snapshot"))
	}
}

// The date can be two lists, two fields, or a field that formats itself or
// takes single keys only. A chosen list does not show its choice.
func TestFillCardDates(t *testing.T) {
	const months = `<option>Month</option><option value=0>January</option><option value=1>February</option><option value=2>March</option><option value=3>April</option>`
	r := newLoginRig(t)
	r.giveCard()
	for name, c := range map[string]struct {
		body, want string
		combined   bool
	}{
		"lists by name":     {`<select aria-label=M>` + months + `</select><select aria-label=Y><option>Year<option value=y30>2030<option value=y31>2031</select>`, "2|y31", false},
		"lists by number":   {`<select aria-label=M><option>MM<option>01<option>03<option>13</select><select aria-label=Y><option>YY<option>03<option>31</select>`, "03|31", false},
		"list labels":       {`<select aria-label=M><option value="">-<option value=10>10 - October<option value=3>3 - March</select><select aria-label=Y><option>2031</select>`, "3|2031", false},
		"fields":            {`<input aria-label=M><input aria-label=Y>`, "03|2031", false},
		"short year":        {`<input aria-label=M><input aria-label=Y maxlength=2>`, "03|31", false},
		"short year hint":   {`<input aria-label=M><input aria-label=Y placeholder=YY>`, "03|31", false},
		"one field":         {`<input aria-label=E placeholder="MM / YY" maxlength=7>`, "03/31", true},
		"long year":         {`<input aria-label=E placeholder=MM/YYYY>`, "03/2031", true},
		"formats itself":    {`<input aria-label=E oninput="const d = this.value.replace(/\D/g, ''); this.value = d.slice(0, 2) + ' / ' + d.slice(2)">`, "03 / 31", true},
		"single keys only":  {`<input aria-label=E oninput="if (this.value.length > (this.n || 0) + 1) this.value = ''; if (this.value.length === 2) this.value += '/'; this.n = this.value.length">`, "03/31", true},
		"month in a format": {`<input aria-label=M><input aria-label=Y oninput="this.value = this.value.slice(-2)" maxlength=2>`, "03|31", false},
	} {
		r.page("www.shop.localhost/pay", c.body)
		snap := r.do("navigate", "url", r.url("www.shop.localhost/pay"))
		refs := refRe.FindAllStringSubmatch(snap, -1)
		params := []string{"expiryRef", refs[0][1]}
		if !c.combined {
			params = []string{"monthRef", refs[0][1], "yearRef", refs[len(refs)-1][1]}
		}
		_, out := r.fillCard(params...)
		if got := r.values(); got != c.want {
			t.Errorf("%s: the page holds %q, want %q\n%s", name, got, c.want, out)
		}
		after := r.do("snapshot")
		r.noCard(name, out+after)
		if strings.Contains(after, "[selected]") || strings.Contains(after, `: "03"`) || strings.Contains(after, `: "2031"`) {
			t.Errorf("%s: the snapshot shows the choice:\n%s", name, after)
		}
	}
}

// The picture shows the total also where the page is longer than the window,
// or a part of it scrolls by itself. The window is the same afterwards.
func TestPagePicture(t *testing.T) {
	const total = `<div style="height:40px;background:#f00"></div>`
	filler := func(px int) string { return fmt.Sprintf(`<div style="height:%dpx"></div>`, px) }
	r := newLoginRig(t)
	for name, c := range map[string]struct {
		body string
		cut  bool
	}{
		"long page":  {filler(3000) + total, false},
		"side panel": {`<div style="position:fixed;top:0;right:0;width:300px;height:100vh;overflow:auto">` + filler(1500) + total + `</div>`, false},
		"small box":  {total + `<div style="height:200px;overflow:auto">` + filler(900) + `</div>`, true},
		"too long":   {total + filler(maxPictureHeight+100), true},
	} {
		r.page("www.shop.localhost/pay", `<style>*{margin:0}</style>`+c.body)
		r.do("navigate", "url", r.url("www.shop.localhost/pay"))
		page, err := r.mgr().getPage()
		if err != nil {
			t.Fatal(err)
		}
		const window = `() => innerWidth + 'x' + innerHeight`
		before := page.MustEval(window).Str()
		pic, cut, err := r.mgr().pagePicture()
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if after := page.MustEval(window).Str(); after != before {
			t.Errorf("%s: the window is %s, was %s", name, after, before)
		}
		if cut != c.cut {
			t.Errorf("%s: cut = %t", name, cut)
		}
		img, err := jpeg.Decode(bytes.NewReader(pic.JPEG))
		if err != nil {
			t.Fatal(err)
		}
		red := 0
		x := img.Bounds().Dx() - 100
		for y := range img.Bounds().Dy() {
			if cr, cg, _, _ := img.At(x, y).RGBA(); cr > 0xe000 && cg < 0x2000 {
				red++
			}
		}
		if red < 35 {
			t.Errorf("%s: the total is not in the picture (%d of 40 rows, picture %v)", name, red, img.Bounds())
		}
	}
}

func TestFillCardRefusals(t *testing.T) {
	r := newLoginRig(t)
	r.page("www.shop.localhost/pay", cardForm+`<select aria-label=L><option>a</select>`)
	r.page("www.shop.localhost/other", cardForm)
	snap := r.do("navigate", "url", r.url("www.shop.localhost/pay"))
	number := []string{"deliverTo", "x", "numberRef", r.field(snap, 0)}
	list := listRe.FindStringSubmatch(snap)[1]

	r.fails("holds no card", "fill_card", number...)
	r.giveCard()
	r.fails("needs deliverTo", "fill_card", number[2:]...)
	r.fails("needs the fields", "fill_card", "deliverTo", "x")
	r.fails("does not submit", "fill_card", append(number, "submit", "true")...)
	r.fails("not a saved card", "fill_card", append(number, "item", testItem)...)
	r.fails("not a text field", "fill_card", "deliverTo", "x", "numberRef", list)
	r.notAsked()

	// Two cards: the user says which.
	second := r.vault.cards[0]
	second.Item.ID, second.Item.Name = "44444444-4444-4444-8444-444444444444", "Old Amex"
	second.Card = &bitwarden.Card{Number: "378282246310005"}
	r.vault.cards = append(r.vault.cards, second)
	r.fails("more than one card", "fill_card", number...)
	if out := r.do("find_card", "name", "Amex"); !strings.Contains(out, second.Item.ID) || strings.Contains(out, testCard) || strings.Contains(out, "3782") {
		t.Errorf("find_card: %s", out)
	}

	// A card without a code is not typed in part.
	if _, out := r.fillCard("numberRef", r.field(snap, 0), "cvcRef", r.field(snap, 2), "item", second.Item.ID); !strings.Contains(out, "has no security code") {
		t.Errorf("outcome: %s", out)
	}
	if got := r.values(); strings.Trim(got, "|a") != "" {
		t.Errorf("the page holds %q", got)
	}
	r.vault.cards = r.vault.cards[:1]

	// The page changed, or nobody answers.
	r.do("fill_card", number...)
	r.do("navigate", "url", r.url("www.shop.localhost/other"))
	if _, out := r.answer(true, false); !strings.Contains(out, "page changed") {
		t.Errorf("after the page changed: %s", out)
	}
	snap = r.do("snapshot")
	r.timeout = time.Millisecond
	r.do("fill_card", "deliverTo", "x", "numberRef", r.field(snap, 0))
	if out := wait(t, r.delivered, "outcome"); !strings.Contains(out, "did not answer") {
		t.Errorf("without an answer: %s", out)
	}
	if got := r.vault.did("fetch " + testCard); len(got) != 0 {
		t.Errorf("fetches = %v, want none", got)
	}

	// No device can show the picture.
	r.pool.logins.Present = func(Approval) error { return errors.New("no device") }
	r.fails("could not be asked: no device", "fill_card", "deliverTo", "x", "numberRef", r.field(r.do("snapshot"), 0))

	// A script of the agent ran in the page.
	r.do("evaluate", "script", "1")
	r.fails("evaluate ran in this page", "fill_card", "deliverTo", "x", "numberRef", r.field(r.do("snapshot"), 0))
}

// The next page of a careless shop repeats the card. No text shows it, and no
// picture does; the price and the other text stay.
func TestFilledCardIsHiddenLater(t *testing.T) {
	const echo = `<p id=n>5555 5555 5555 4444</p><p>5555-5555-5555-4444</p><p id=e>Expires <b>03</b>/<b>2031</b></p><p>CVC <i>737</i></p>
		<p id=keep>Total £737.00, item s737e1, 1737 sold, ends 4444, 2026-03-31</p><a href="/x?cc=5555%205555%205555%204444&exp-month=03&exp-year=31&cvc=737">link</a>
		<input aria-label=Again value="5555 5555 5555 4444">`
	r := newLoginRig(t)
	r.giveCard()
	r.page("www.shop.localhost/pay", cardForm)
	r.page("www.shop.localhost/review", echo)
	snap := r.do("navigate", "url", r.url("www.shop.localhost/pay"))
	_, out := r.fillCard("numberRef", r.field(snap, 0), "expiryRef", r.field(snap, 1), "cvcRef", r.field(snap, 2))
	r.noCard("the outcome", out)

	mgr := r.mgr()
	page, err := mgr.getPage()
	if err != nil {
		t.Fatal(err)
	}
	const shown = `() => [...document.querySelectorAll('input, p, b, i')].filter(e => getComputedStyle(e).visibility === 'visible').map(e => (e.value || '') + ' ' + [...e.childNodes].filter(n => n.nodeType === 3).map(n => n.data).join('')).join('\n')`
	picture := func(what string) string {
		t.Helper()
		var got string
		if err := mgr.takePicture(page, func() error { got = page.MustEval(shown).Str(); return nil }); err != nil {
			t.Fatal(err)
		}
		return got
	}
	if got := picture("the form"); strings.ContainsAny(got, "0123456789") {
		t.Errorf("a picture of the form shows:\n%s", got)
	}

	// A year and a month apart from each other look like any other number, so
	// only the fields themselves say what to blank.
	r.page("www.shop.localhost/split", `<label>Year <input></label><p>and</p><label>Month <input></label>`)
	snap = r.do("navigate", "url", r.url("www.shop.localhost/split"))
	r.fillCard("yearRef", r.field(snap, 0), "monthRef", r.field(snap, 1))
	if got := picture("the split date"); strings.ContainsAny(got, "0123456789") {
		t.Errorf("a picture of the split date shows:\n%s", got)
	}

	review := r.do("navigate", "url", r.url("www.shop.localhost/review?cc=5555%205555%205555%204444&exp-month=03&cvc=737"))
	keep := "Total £737.00, item s737e1, 1737 sold, ends 4444, 2026-03-31"
	if !strings.Contains(review, keep) {
		t.Errorf("text that is not the card is hidden:\n%s", review)
	}
	r.noCard("the review page", strings.ReplaceAll(review, keep, ""))
	if strings.Contains(review, "month=03") {
		t.Errorf("the address shows the month:\n%s", review)
	}
	got := picture("the review page")
	if !strings.Contains(got, keep) {
		t.Errorf("the picture lost the price:\n%s", got)
	}
	got = strings.ReplaceAll(got, keep, "")
	r.noCard("a picture of the review page", got)
	if strings.Contains(got, "03") || strings.Contains(got, "2031") {
		t.Errorf("the picture shows the date:\n%s", got)
	}
}

func TestPatterns(t *testing.T) {
	ps := append(expiryPatterns(3, 2031), codePattern("737"), numberPattern("5555555555554444"))
	hide := func(s string) string {
		for _, p := range ps {
			s = p.hide(s)
		}
		return s
	}
	for in, want := range map[string]string{
		"5555.5555.5555.4444":         "[hidden]",
		"n=5555+5555+5555+4444&x":     "n=[hidden]&x",
		"03/31":                       "[hidden]",
		"3 / 2031.":                   "[hidden].",
		"0331":                        "[hidden]",
		"2031-03":                     "[hidden]",
		"Mar 2031":                    "[hidden]",
		"valid to March '31":          "valid to [hidden]",
		"exp%2F03%2F31":               "exp%2F[hidden]",
		`"expMonth":"3","expYear":31`: `"expMonth":"[hidden]","expYear":[hidden]`,
		"Expiry month: 03":            "Expiry month: [hidden]",
		"code 737, 737":               "code [hidden], [hidden]",
		"CVC737":                      "CVC[hidden]",
		"cvc%3D737":                   "cvc%3D[hidden]",
		"£737":                        "£737",
		"737.50":                      "737.50",
		"1,737":                       "1,737",
		"737 €":                       "737 €",
		"[ref=s1e737]":                "[ref=s1e737]",
		"[ref=f3s1e31]":               "[ref=f3s1e31]",
		"2026-03-31":                  "2026-03-31",
		"03/31/2026":                  "03/31/2026",
		"13/31":                       "13/31",
		"£3.31":                       "£3.31",
		"ends 4444":                   "ends 4444",
	} {
		if got := hide(in); got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

func TestNewCard(t *testing.T) {
	for _, c := range []struct {
		in   bitwarden.Card
		want card
	}{
		{bitwarden.Card{Holder: " A B ", Number: "4242-4242 4242.4242", ExpMonth: "03", ExpYear: "28", Code: " 123 "}, card{number: "4242424242424242", code: "123", holder: "A B", month: 3, year: 2028}},
		{bitwarden.Card{ExpMonth: "12", ExpYear: "2028"}, card{month: 12, year: 2028}},
		{bitwarden.Card{ExpMonth: "13", ExpYear: "x"}, card{}},
	} {
		if got := newCard(&c.in); got != c.want {
			t.Errorf("%+v: got %+v, want %+v", c.in, got, c.want)
		}
	}
	k := card{month: 3, year: 2028}
	has := slices.DeleteFunc(slices.Clone(partOrder), func(p part) bool { return !k.has(p) })
	if !slices.Equal(has, []part{partExpiry, partMonth, partYear}) {
		t.Errorf("has %v", has)
	}
}

// refRe finds every field and list of a snapshot, listRe the first list.
var (
	refRe  = regexp.MustCompile(`(?:textbox|combobox)[^\n]*\[ref=(\w+)\]`)
	listRe = regexp.MustCompile(`combobox[^\n]*\[ref=(\w+)\]`)
)
