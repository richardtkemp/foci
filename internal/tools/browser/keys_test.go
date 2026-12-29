package browser

import (
	"context"
	"encoding/json"
	"errors"
	"regexp"
	"slices"
	"strings"
	"testing"
)

const recorder = `<input aria-label=A><textarea aria-label=B></textarea><script>
	seen = [];
	for (const type of ['keydown', 'keyup', 'input', 'change']) document.addEventListener(type, e =>
		seen.push([type, e.key || '', e.code || '', !!e.shiftKey, e.isTrusted].join(' ')), true);
</script>`

// Text arrives as the events of real keys, and only text without a key as an
// insertion.
func TestFillPressesKeys(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	mgr := testBrowserManager(t)
	tool := NewBrowserTool(mgr)
	snapshot, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "navigate", "url": testHTMLServer(t, recorder).URL}))
	if err != nil {
		t.Fatal(err)
	}
	refs := extractAllRefs(t, snapshot.Text, "textbox")
	page, err := mgr.getPage()
	if err != nil {
		t.Fatal(err)
	}
	fill := func(ref, value string) (got string, events []string) {
		t.Helper()
		page.MustEval(`() => { seen = [] }`)
		if _, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "fill", "ref": ref, "value": value})); err != nil {
			t.Fatalf("fill %q: %v", value, err)
		}
		if err := json.Unmarshal([]byte(page.MustEval(`() => seen`).JSON("", "")), &events); err != nil {
			t.Fatal(err)
		}
		return page.MustEval(`() => document.activeElement.value`).Str(), events
	}

	got, events := fill(refs[0], "aB é")
	want := []string{
		"keydown a KeyA false true", "input   false true", "keyup a KeyA false true",
		"keydown Shift ShiftLeft true true", "keydown B KeyB true true", "input   false true", "keyup B KeyB true true", "keyup Shift ShiftLeft false true",
		"keydown   Space false true", "input   false true", "keyup   Space false true",
		"input   false true",
	}
	if got != "aB é" || !slices.Equal(events, want) {
		t.Errorf("the field holds %q after\n%s\nwant\n%s", got, strings.Join(events, "\n"), strings.Join(want, "\n"))
	}

	var ascii strings.Builder
	for r := ' '; r <= '~'; r++ {
		ascii.WriteRune(r)
	}
	got, events = fill(refs[0], ascii.String()) // it replaces what was there
	if got != ascii.String() {
		t.Errorf("the field holds\n%q, want\n%q", got, ascii.String())
	}
	if n := len(slices.DeleteFunc(events, func(e string) bool { return !strings.HasPrefix(e, "input") })); n != ascii.Len() {
		t.Errorf("%d characters came in %d inputs", ascii.Len(), n)
	}

	// Enter would send a form or a chat message, and Tab leave the field.
	const lines = "Γειά σου, Θαλεία!\n\t2 lines 👋🏽"
	if got, events = fill(refs[1], lines); got != lines || slices.ContainsFunc(events, func(e string) bool { return strings.Contains(e, "Enter") || strings.Contains(e, "Tab") }) {
		t.Errorf("the text area holds %q after\n%s", got, strings.Join(events, "\n"))
	}
	long := strings.Repeat("long text ", maxKeys/10+1) // as pasted
	if got, events = fill(refs[1], long); got != long || len(events) != 1 {
		t.Errorf("%d of %d characters in %d events", len(got), len(long), len(events))
	}
	if got, _ = fill(refs[1], ""); got != "" {
		t.Errorf("emptied, the text area holds %q", got)
	}
}

// A key that is pressed is also let go.
func TestPressLetsGo(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	mgr := testBrowserManager(t)
	page, err := mgr.getPage()
	if err != nil {
		t.Fatal(err)
	}
	page.MustNavigate(testHTMLServer(t, recorder).URL).MustWaitLoad()
	if _, err := browserPress(mgr, browserParams{Key: "ArrowDown"}); err != nil {
		t.Fatal(err)
	}
	if got := page.MustEval(`() => seen.join()`).Str(); got != "keydown ArrowDown ArrowDown false true,keyup ArrowDown ArrowDown false true" {
		t.Errorf("events: %s", got)
	}
}

// Fields with a picker take their value in one form, whatever the language.
func TestFillFieldsWithAPicker(t *testing.T) {
	t.Parallel()
	skipIfNoBrowser(t)
	mgr := testBrowserManager(t)
	tool := NewBrowserTool(mgr)
	res, err := tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "navigate",
		"url": testHTMLServer(t, `<input type=date aria-label=D onchange="out.textContent = 'day ' + this.value"><input type=time aria-label=T><p id=out></p>`).URL}))
	if err != nil {
		t.Fatal(err)
	}
	refs := extractAllRefs(t, res.Text, "textbox")
	res, err = tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "fill",
		"fields": []map[string]string{{"ref": refs[0], "value": "2027-03-04"}, {"ref": refs[1], "value": "13:45"}}}))
	if err != nil || !strings.Contains(res.Text, "day 2027-03-04") || !strings.Contains(res.Text, ": 13:45") && !strings.Contains(res.Text, `: "13:45"`) {
		t.Errorf("fill = %v\n%s", err, res.Text)
	}
	if _, err = tool.Execute(context.Background(), marshalParams(t, map[string]any{"action": "fill", "ref": refs[0], "value": "4 March"})); err == nil || !strings.Contains(err.Error(), "2027-03-04") {
		t.Errorf("a date in words: %v", err)
	}
}

// When the page takes the focus away half way, no more goes in, and the part
// that did is hidden.
func TestPasswordStopsWhenTheFocusMoves(t *testing.T) {
	r := newLoginRig(t)
	r.vault.add(testItem, "My shop", "shop.localhost", "d", "abcdefghij", "")
	r.rememberAll("shop.localhost")
	r.page("shop.localhost/login", loginForm+`<input id=thief aria-label=Search><p id=out></p><script>
		const pw = document.querySelector('[name=pw]');
		pw.oninput = () => { out.textContent = 'so far ' + pw.value; if (pw.value.length === 6) thief.focus() }</script>`)
	snap := r.do("navigate", "url", r.url("shop.localhost/login"))
	r.fails("moved the focus", "login", "passwordRef", r.field(snap, 1))
	page, err := r.mgr().getPage()
	if err != nil {
		t.Fatal(err)
	}
	if v := page.MustEval(`() => thief.value`).Str(); v != "" {
		t.Errorf("typed into the other field: %q", v)
	}
	if out := r.do("snapshot"); strings.Contains(out, "abcd") || !strings.Contains(out, "so far "+hiddenMark) {
		t.Errorf("the part that was typed shows:\n%s", out)
	}
}

// A page can show a card while it is typed. The first digits alone are not a
// card number to any pattern, so nothing leaves the page during that time.
func TestNothingLeavesThePageWhileTyping(t *testing.T) {
	r := newLoginRig(t)
	r.giveCard()
	r.page("shop.localhost/pay", `<input aria-label=Number><p id=out>-</p><script>
		const field = document.querySelector('input');
		field.oninput = () => { out.textContent = field.value; const end = performance.now() + 40; while (performance.now() < end); }</script>`)
	snap := r.do("navigate", "url", r.url("shop.localhost/pay"))
	r.do("fill_card", "numberRef", r.field(snap, 0), "deliverTo", "nobody")
	a := wait(t, r.asked, "approval")
	stop, looked := make(chan struct{}), make(chan int)
	partial := regexp.MustCompile(`paragraph[^\n]*: "?\d`)
	go func() {
		refused := 0
		defer func() { looked <- refused }()
		for {
			out, err := r.try("snapshot")
			if errors.Is(err, errTyping) {
				refused++
			}
			if partial.MatchString(out) {
				t.Errorf("a snapshot shows the first digits:\n%s", out)
				return
			}
			select {
			case <-stop:
				return
			default:
			}
		}
	}()
	a.OnAnswer(true, false)
	out := wait(t, r.delivered, "outcome")
	close(stop)
	if refused := <-looked; refused == 0 {
		t.Error("premise: no snapshot was taken while foci typed")
	}
	r.noCard("the outcome", out)
	if !strings.Contains(out, "Filled in the card") {
		t.Errorf("outcome: %s", out)
	}
}
