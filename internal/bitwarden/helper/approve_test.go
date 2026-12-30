package helper

import (
	"encoding/base64"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"foci/internal/bitwarden"
	"foci/internal/signed"
	"foci/internal/signed/signedtest"
)

// These tests play an agent that controls everything between the helper and
// the user's device (#3583).

func shopVault(t *testing.T) (*Vault, string, *signedtest.Device) {
	t.Helper()
	s := newFakeServer(t)
	withCode := login(idA, "Shop", "d", "pw", "https://shop.com")
	withCode["login"].(map[string]any)["totp"] = "SEED"
	s.put(withCode, login(idB, "Bank", "d", "pw", "https://bank.com"),
		map[string]any{"id": idCard, "type": 3, "name": "Visa", "card": map[string]any{"number": "4111"}})
	return setUp(t, s)
}

const idCard = "dddddddd-0000-4000-8000-000000000004"

// What the user is shown comes from the vault, not from the caller.
func TestStatement(t *testing.T) {
	v, _, dev := shopVault(t)
	st := parse(t, ask(t, v, about(bitwarden.ActionLogin, "clutch", idA, "shop.com")))
	if st.V != bitwarden.StatementVersion || len(st.ID) != 32 || st.Agent != "clutch" || st.Site != "www.shop.com" || st.SiteKey != "shop.com" ||
		*st.Item != (bitwarden.StatedItem{ID: idA, Name: "Shop", Username: "d"}) || !st.Code || !slices.Equal(st.Devices, []string{signed.KeyID(dev.Key())}) {
		t.Errorf("statement = %+v", st)
	}
	for name, change := range map[string]func(*bitwarden.Ask){
		"no agent": func(q *bitwarden.Ask) { q.Agent = "" },
		"a site the user reads and another that is allowed": func(q *bitwarden.Ask) { q.SiteKey = "bank.com" },
		"a second site not shown":                           func(q *bitwarden.Ask) { q.SiteKey += " + bank.com" },
		"no site":                                           func(q *bitwarden.Ask) { q.SiteKey = "" },
		"a card as a login":                                 func(q *bitwarden.Ask) { q.ItemID = idCard },
		"a login as a card":                                 func(q *bitwarden.Ask) { *q = about(bitwarden.ActionCard, "clutch", idA, "shop.com") },
		"a card with no picture": func(q *bitwarden.Ask) {
			*q = about(bitwarden.ActionCard, "clutch", idCard, "shop.com")
			q.Picture = nil
		},
		"an unknown action": func(q *bitwarden.Ask) { q.Action = "all" },
	} {
		q := about(bitwarden.ActionLogin, "clutch", idA, "shop.com")
		change(&q)
		if r := v.Handle(t.Context(), bitwarden.Request{Op: bitwarden.OpAsk, Ask: &q}); r.Error == nil || r.Error.Kind != bitwarden.KindInvalid {
			t.Errorf("%s: %+v", name, r)
		}
	}
}

// Without an approval nothing secret comes out, whatever is asked for.
func TestNothingWithoutApproval(t *testing.T) {
	v, _, _ := shopVault(t)
	pw := "x"
	for name, req := range map[string]bitwarden.Request{
		"a password":        fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword),
		"a code":            fetch("clutch", idA, "shop.com", "", bitwarden.PartCode),
		"a card":            fetch("clutch", idCard, "shop.com", "", bitwarden.PartCard),
		"an invented grant": fetch("clutch", idA, "shop.com", "00", bitwarden.PartPassword),
		"a change":          {Op: bitwarden.OpChange, ID: idA, Agent: "clutch", Change: &bitwarden.Change{Password: &pw}},
		"a trash":           {Op: bitwarden.OpTrash, ID: idA, Agent: "clutch"},
		"an undo":           {Op: bitwarden.OpUndo, Grant: "00"},
		"an answer":         {Op: bitwarden.OpApprove, ID: "00", Answer: &signed.Answer{}},
	} {
		if r := v.Handle(t.Context(), req); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// A pending question is no approval.
	st := parse(t, ask(t, v, about(bitwarden.ActionLogin, "clutch", idA, "shop.com")))
	wantKind(t, v, fetch("clutch", idA, "shop.com", st.ID, bitwarden.PartPassword), bitwarden.KindNotApproved)
}

// An answer counts once, for its own statement, from a registered device.
func TestApproveRefusals(t *testing.T) {
	v, _, dev := shopVault(t)
	q := about(bitwarden.ActionLogin, "clutch", idA, "shop.com")
	refused := func(name string, r bitwarden.Response) {
		t.Helper()
		if r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
			t.Errorf("%s: %+v", name, r)
		}
	}
	st := ask(t, v, q)
	good := dev.Sign(st, "{}")
	refused("an unregistered device", approve(t, v, signedtest.New(t), st, "{}"))
	forged := signedtest.New(t).Sign(st, "{}")
	forged.Key = dev.Key()
	refused("another device under the registered key", hand(t, v, st, forged))
	ticked := good
	ticked.Body = remember
	refused("a tick added on the way", hand(t, v, st, ticked))
	refused("a changed statement", approve(t, v, dev, strings.Replace(st, "www.shop.com", "www.other.com", 1), "{}"))
	other := ask(t, v, about(bitwarden.ActionLogin, "clutch", idB, "bank.com"))
	refused("the answer to another question", hand(t, v, other, good))

	// The bad answers did not use the question up.
	if r := hand(t, v, st, good); r.Error != nil || r.Approved.Remembered {
		t.Fatalf("the right answer: %+v", r)
	}
	refused("a replay", hand(t, v, st, good))
	refused("a second signature for it", approve(t, v, dev, st, "{}"))
	if n := len(must(t, v, bitwarden.Request{Op: bitwarden.OpRemembered}).Remembered); n != 0 {
		t.Errorf("%d logins are remembered", n)
	}
}

// An approval is for its agent, item, site and kind, and gives each part once.
func TestGrant(t *testing.T) {
	v, _, dev := shopVault(t)
	id := allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), "{}")
	card := allow(t, v, dev, about(bitwarden.ActionCard, "clutch", idCard, "shop.com"), "{}")
	for name, req := range map[string]bitwarden.Request{
		"another agent":        fetch("scout", idA, "shop.com", id, bitwarden.PartPassword),
		"another item":         fetch("clutch", idB, "shop.com", id, bitwarden.PartPassword),
		"another site":         fetch("clutch", idA, "bank.com", id, bitwarden.PartPassword),
		"a card with a login":  fetch("clutch", idCard, "shop.com", id, bitwarden.PartCard),
		"a login with a card":  fetch("clutch", idA, "shop.com", card, bitwarden.PartPassword),
		"without the approval": fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword),
	} {
		if r := v.Handle(t.Context(), req); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
			t.Errorf("%s: %+v", name, r)
		}
	}
	// The password now, the code on the next page.
	password, code := fetch("clutch", idA, "shop.com", id, bitwarden.PartPassword), fetch("clutch", idA, "shop.com", id, bitwarden.PartCode)
	if l := must(t, v, password).Secrets.Login; l.Password != "pw" || l.TOTP != "" {
		t.Errorf("login = %+v", l)
	}
	if l := must(t, v, code).Secrets.Login; l.Password != "" || l.TOTP != "654321" {
		t.Errorf("login = %+v", l)
	}
	wantKind(t, v, password, bitwarden.KindNotApproved)
	wantKind(t, v, code, bitwarden.KindNotApproved)
	pay := fetch("clutch", idCard, "shop.com", card, bitwarden.PartCard)
	must(t, v, pay)
	wantKind(t, v, pay, bitwarden.KindNotApproved)
}

// Neither a question nor an approval lasts, and an item that is not the one
// the user saw is not given out.
func TestApprovalsEnd(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, dir, dev := setUp(t, s)
	q := about(bitwarden.ActionLogin, "clutch", idA, "shop.com")
	use := func(id string) bitwarden.Request {
		return fetch("clutch", idA, "shop.com", id, bitwarden.PartPassword)
	}
	st := ask(t, v, q)
	v.approvals.pending[parse(t, st).ID].until = time.Now().Add(-time.Second)
	if r := approve(t, v, dev, st, "{}"); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
		t.Errorf("an old question: %+v", r)
	}
	id := allow(t, v, dev, q, "{}")
	v.approvals.grants[id].until = time.Now().Add(-time.Second)
	wantKind(t, v, use(id), bitwarden.KindNotApproved)

	id = allow(t, v, dev, q, "{}")
	s.put(login(idA, "Shop", "other-user", "pw", "https://shop.com"))
	wantKind(t, v, use(id), bitwarden.KindNotApproved)

	id = allow(t, v, dev, q, "{}")
	wantKind(t, open(t, dir), use(id), bitwarden.KindNotApproved)

	first := ask(t, v, q)
	for range maxPending {
		ask(t, v, q)
	}
	if len(v.approvals.pending) != maxPending || v.approvals.pending[parse(t, first).ID] != nil {
		t.Errorf("%d questions wait", len(v.approvals.pending))
	}
}

// prove answers a registration.
func prove(t *testing.T, dev *signedtest.Device, statement, password, name, replaces string) (signed.Answer, string) {
	t.Helper()
	share, err := base64.StdEncoding.DecodeString(parse(t, statement).Pake)
	if err != nil {
		t.Fatal(err)
	}
	a, guard := dev.Prove(statement, share, password, func(share string) string {
		b, err := json.Marshal(bitwarden.RegisterBody{Name: name, Pake: share, Replaces: replaces})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	})
	return a, base64.StdEncoding.EncodeToString(guard)
}

var askRegister = bitwarden.Ask{Action: bitwarden.ActionRegister}

// Only the master password registers a device, and the device learns that the
// helper has it too.
func TestRegister(t *testing.T) {
	v, dir, phone := shopVault(t)
	mac := signedtest.New(t)
	kind := func(name string, r bitwarden.Response, want bitwarden.Kind) {
		t.Helper()
		if r.Error == nil || r.Error.Kind != want {
			t.Errorf("%s: %+v, want kind %s", name, r, want)
		}
	}
	names := func() (out []string) {
		t.Helper()
		for _, d := range must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status.Devices {
			out = append(out, d.Name)
		}
		return out
	}
	st := ask(t, v, askRegister)
	if parse(t, st).Devices != nil {
		t.Error("a registration names the devices that may sign it")
	}
	a, _ := prove(t, mac, st, "wrong", "Mac", "")
	kind("a wrong password", hand(t, v, st, a), bitwarden.KindBadLogin)
	a, _ = prove(t, mac, st, testPassword, "Mac", "")
	kind("the right one after it, on the same question", hand(t, v, st, a), bitwarden.KindNotApproved)

	// An agent in the middle puts its own key in, and signs with it.
	st = ask(t, v, askRegister)
	a, _ = prove(t, mac, st, testPassword, "Mac", "")
	thief := signedtest.New(t)
	swapped := thief.Sign(st, a.Body)
	swapped.Confirm = a.Confirm
	kind("a swapped key", hand(t, v, st, swapped), bitwarden.KindBadLogin)
	st = ask(t, v, askRegister)
	a, _ = prove(t, mac, st, testPassword, "Mac", "")
	kind("a registered device without the password", approve(t, v, phone, st, "{}"), bitwarden.KindBadLogin)
	if got := names(); !slices.Equal(got, []string{"Dick's phone"}) {
		t.Fatalf("devices = %q", got)
	}

	st = ask(t, v, askRegister)
	a, want := prove(t, mac, st, testPassword, " Mac `x`\n", "")
	if r := hand(t, v, st, a); r.Error != nil || r.Approved.Confirm != want {
		t.Fatalf("the right password: %+v", r)
	}
	v = open(t, dir)
	if got := names(); !slices.Equal(got, []string{"Dick's phone", "Mac x"}) {
		t.Errorf("devices = %q", got)
	}
	allow(t, v, mac, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), "{}")

	// The Mac has a new key: it takes the place of the old one.
	again := signedtest.New(t)
	st = ask(t, v, askRegister)
	a, _ = prove(t, again, st, testPassword, "Mac", signed.KeyID(mac.Key()))
	if r := hand(t, v, st, a); r.Error != nil {
		t.Fatalf("again: %+v", r)
	}
	if got := names(); !slices.Equal(got, []string{"Dick's phone", "Mac"}) {
		t.Errorf("devices = %q", got)
	}
	st = ask(t, v, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"))
	kind("the replaced key", approve(t, v, mac, st, "{}"), bitwarden.KindNotApproved)
}

// The master password cannot be guessed: a few wrong ones stop registrations,
// also after a restart.
func TestRegisterGuesses(t *testing.T) {
	v, dir, _ := shopVault(t)
	early := ask(t, v, askRegister)
	for range maxWrong {
		st := ask(t, v, askRegister)
		a, _ := prove(t, signedtest.New(t), st, "guess", "x", "")
		if r := hand(t, v, st, a); r.Error == nil || r.Error.Kind != bitwarden.KindBadLogin {
			t.Fatalf("a guess: %+v", r)
		}
	}
	req := bitwarden.Request{Op: bitwarden.OpAsk, Ask: &askRegister}
	wantKind(t, v, req, bitwarden.KindNotApproved)
	a, _ := prove(t, signedtest.New(t), early, testPassword, "x", "")
	if r := hand(t, v, early, a); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
		t.Errorf("a question from before the guesses: %+v", r)
	}
	v = open(t, dir)
	wantKind(t, v, req, bitwarden.KindNotApproved)
	d, err := v.store.devices()
	if err != nil {
		t.Fatal(err)
	}
	for i := range d.Wrong {
		d.Wrong[i] = d.Wrong[i].Add(-wrongWindow)
	}
	if err := v.store.saveDevices(d); err != nil {
		t.Fatal(err)
	}
	must(t, v, req)
}

// The first set-up is open to any device. After it, a set-up, a removal and
// the removal of a device need a registered one.
func TestSetUpIsGuarded(t *testing.T) {
	s := newFakeServer(t)
	v, _, phone := setUp(t, s)
	thief := signedtest.New(t)
	if e := enter(t, v, thief, s.url(), testPassword, ""); e == nil || e.Kind != bitwarden.KindNotApproved {
		t.Errorf("a set-up by another device: %+v", e)
	}
	for _, q := range []bitwarden.Ask{{Action: bitwarden.ActionRemove}, {Action: bitwarden.ActionRemoveDevice, DeviceID: signed.KeyID(phone.Key())}} {
		st := ask(t, v, q)
		if r := approve(t, v, thief, st, "{}"); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
			t.Errorf("%s by another device: %+v", q.Action, r)
		}
	}
	// A set-up must carry the key that signs it, and open with its statement.
	st := ask(t, v, bitwarden.Ask{Action: bitwarden.ActionSetup, Server: s.url()})
	body := sealed(t, st, bitwarden.Entered{Email: testEmail, Password: testPassword, Key: thief.Key()})
	if r := approve(t, v, phone, st, body); r.Error == nil || r.Error.Kind != bitwarden.KindInvalid {
		t.Errorf("another device's box: %+v", r)
	}
	st = ask(t, v, bitwarden.Ask{Action: bitwarden.ActionSetup, Server: s.url()})
	body = sealed(t, st, bitwarden.Entered{Email: testEmail, Password: testPassword, Key: phone.Key()})
	st = ask(t, v, bitwarden.Ask{Action: bitwarden.ActionSetup, Server: s.url()})
	if r := approve(t, v, phone, st, body); r.Error == nil || r.Error.Kind != bitwarden.KindInvalid {
		t.Errorf("a box for another statement: %+v", r)
	}

	// A wrong first set-up registers nobody.
	v = open(t, t.TempDir())
	if e := enter(t, v, thief, s.url(), "wrong", ""); e == nil {
		t.Fatal("a wrong password was taken")
	}
	if n := len(must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status.Devices); n != 0 {
		t.Errorf("%d devices after a failed set-up", n)
	}
}

// The code of a set-up must come from the device that started it.
func TestSetupCodeFromTheSameDevice(t *testing.T) {
	s := newFakeServer(t)
	s.set("2fa")
	v, phone := open(t, t.TempDir()), signedtest.New(t)
	if e := enter(t, v, phone, s.url(), testPassword, ""); e == nil || e.Kind != bitwarden.KindNeedsCode {
		t.Fatalf("%+v", e)
	}
	if e := enter(t, v, signedtest.New(t), s.url(), "", testCode); e == nil || e.Kind != bitwarden.KindNotApproved {
		t.Errorf("the code from another device: %+v", e)
	}
	if e := enter(t, v, phone, s.url(), "", testCode); e != nil {
		t.Errorf("the code: %+v", e)
	}
}

// The state of a vault from before devices signed: it still opens, nobody can
// approve, and its remembered logins sleep. One registration and one signature
// bring all of it back.
func TestUpgrade(t *testing.T) {
	v, dir, _ := shopVault(t)
	if err := os.Remove(filepath.Join(dir, devicesFile)); err != nil {
		t.Fatal(err)
	}
	old := `[{"id":"a1","agent":"clutch","itemId":"` + idA + `","itemName":"Shop","site":"shop.com","since":"2026-12-28T20:00:00Z"},
		{"id":"b2","agent":"scout","itemId":"` + idB + `","itemName":"Bank","site":"bank.com","since":"2026-12-28T20:00:00Z"},
		{"id":"c3","agent":"scout","itemId":"eeeeeeee-0000-4000-8000-000000000005","itemName":"Gone","site":"gone.com","since":"2026-12-28T20:00:00Z"}]`
	if err := os.WriteFile(filepath.Join(dir, rememberedFile), []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, keptFile("a1")), []byte(`{"agent":"clutch","itemId":"`+idA+`","site":"shop.com","saved":"2026-12-28T20:00:00Z","state":{"n":1}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	v = open(t, dir)
	asleep := func() (n int) {
		t.Helper()
		for _, r := range must(t, v, bitwarden.Request{Op: bitwarden.OpRemembered}).Remembered {
			if r.Asleep {
				n++
			}
		}
		return n
	}
	use := fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword)
	kept := bitwarden.Request{Op: bitwarden.OpKept, Agent: "clutch"}
	if st := must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status; !st.SetUp || st.Problem != nil || len(st.Devices) != 0 || asleep() != 3 {
		t.Errorf("status = %+v, %d asleep", st, asleep())
	}
	wantKind(t, v, use, bitwarden.KindNotApproved)
	if got := must(t, v, kept).Kept; len(got) != 0 {
		t.Errorf("a sign-in is given out: %v", got)
	}
	for _, q := range []bitwarden.Ask{about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), {Action: bitwarden.ActionConfirm}, {Action: bitwarden.ActionRemove}, {Action: bitwarden.ActionSetup, Server: "https://x"}} {
		if e := wantKind(t, v, bitwarden.Request{Op: bitwarden.OpAsk, Ask: &q}, bitwarden.KindNoDevice); !strings.Contains(e.Message, "/bitwarden register") {
			t.Errorf("%s: %q", q.Action, e.Message)
		}
	}

	phone := signedtest.New(t)
	st := ask(t, v, askRegister)
	a, _ := prove(t, phone, st, testPassword, "Phone", "")
	if r := hand(t, v, st, a); r.Error != nil {
		t.Fatalf("register: %+v", r)
	}
	wantKind(t, v, use, bitwarden.KindNotApproved)
	st = ask(t, v, bitwarden.Ask{Action: bitwarden.ActionConfirm})
	if got := parse(t, st).Logins; len(got) != 2 || got[0] != (bitwarden.StatedLogin{Agent: "clutch", ItemID: idA, Name: "Shop", Username: "d", SiteKey: "shop.com"}) {
		t.Errorf("logins to confirm = %+v", got)
	}
	if r := approve(t, v, phone, st, "{}"); r.Error != nil {
		t.Fatalf("confirm: %+v", r)
	}
	v = open(t, dir)
	must(t, v, use)
	if got := must(t, v, kept).Kept; len(got) != 1 || string(got[0].State) != `{"n":1}` {
		t.Errorf("kept = %v", got)
	}
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpAsk, Ask: &bitwarden.Ask{Action: bitwarden.ActionConfirm}}, bitwarden.KindNotFound)
}

// A standing permission holds only as long as its signature does: not when the
// file was changed, and not without the device. Another device can take it over.
func TestStandingPermissionIsChecked(t *testing.T) {
	v, dir, phone := shopVault(t)
	allow(t, v, phone, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), remember)
	use := fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword, bitwarden.PartCode)
	must(t, v, use)
	path := filepath.Join(dir, rememberedFile)
	good, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for name, change := range map[string][2]string{
		"another agent": {`"agent":"clutch"`, `"agent":"scout"`},
		"another item":  {`"itemId":"` + idA, `"itemId":"` + idB},
		"another site":  {`"site":"shop.com"`, `"site":"bank.com"`},
		"no tick":       {`remember`, `forgotten`},
	} {
		bad := strings.ReplaceAll(string(good), change[0], change[1])
		if bad == string(good) {
			t.Fatalf("%s: nothing changed in %s", name, good)
		}
		if err := os.WriteFile(path, []byte(bad), 0o600); err != nil {
			t.Fatal(err)
		}
		for _, req := range []bitwarden.Request{use, fetch("scout", idA, "shop.com", "", bitwarden.PartPassword), fetch("clutch", idB, "shop.com", "", bitwarden.PartPassword), fetch("clutch", idA, "bank.com", "", bitwarden.PartPassword)} {
			if r := v.Handle(t.Context(), req); r.Error == nil || r.Error.Kind != bitwarden.KindNotApproved {
				t.Errorf("%s: %+v gave %+v", name, req.Fetch, r)
			}
		}
	}
	// The signature of another device under the registered key: all else is right.
	var list []entry
	if err := json.Unmarshal(good, &list); err != nil {
		t.Fatal(err)
	}
	list[0].Proof.Answer.Signature = signedtest.New(t).Sign(list[0].Proof.Statement, list[0].Proof.Answer.Body).Signature
	if err := v.store.saveRemembered(list); err != nil {
		t.Fatal(err)
	}
	wantKind(t, v, use, bitwarden.KindNotApproved)
	if err := os.WriteFile(path, good, 0o600); err != nil {
		t.Fatal(err)
	}
	must(t, v, use)

	mac := signedtest.New(t)
	st := ask(t, v, askRegister)
	a, _ := prove(t, mac, st, testPassword, "Mac", "")
	if r := hand(t, v, st, a); r.Error != nil {
		t.Fatalf("register: %+v", r)
	}
	allow(t, v, mac, bitwarden.Ask{Action: bitwarden.ActionRemoveDevice, DeviceID: signed.KeyID(phone.Key())}, "{}")
	wantKind(t, v, use, bitwarden.KindNotApproved)
	allow(t, v, mac, bitwarden.Ask{Action: bitwarden.ActionConfirm}, "{}")
	must(t, v, use)
}

// When a Mac loses its protected gateway, nothing is remembered any more, and
// then every program can ask the helper. What was allowed for good before that
// must not go out to them, nor the sign-ins kept for it. It counts again after.
func TestRememberedSleepsWhileNothingIsRemembered(t *testing.T) {
	v, _, dev := shopVault(t)
	if r := approve(t, v, dev, ask(t, v, about(bitwarden.ActionLogin, "clutch", idA, "shop.com")), remember); r.Error != nil || !r.Approved.Remembered {
		t.Fatalf("remember: %+v", r)
	}
	use := fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword)
	keep := bitwarden.Request{Op: bitwarden.OpKeep, Keep: &bitwarden.Kept{Agent: "clutch", ItemID: idA, Site: "shop.com", State: []byte("{}")}}
	keptNow := func() int {
		t.Helper()
		list, err := v.kept("clutch")
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}
	must(t, v, use)
	must(t, v, keep)
	if n := keptNow(); n != 1 {
		t.Fatalf("%d sign-ins are kept, want 1", n)
	}

	v.remembers = false
	wantKind(t, v, use, bitwarden.KindNotApproved)
	wantKind(t, v, keep, bitwarden.KindNotFound)
	if n := keptNow(); n != 0 {
		t.Errorf("%d kept sign-ins are given out", n)
	}
	if list, err := v.listRemembered(); err != nil || len(list) != 1 || !list[0].Asleep {
		t.Errorf("listed as %+v, %v; want one that sleeps", list, err)
	}

	v.remembers = true
	must(t, v, use)
	if n := keptNow(); n != 1 {
		t.Errorf("%d sign-ins are kept after it, want 1", n)
	}
}

// Where nothing is remembered (macOS), the statement says so, a tick that comes
// all the same allows one login, and the next one asks again.
func TestAlwaysAsk(t *testing.T) {
	v, _, dev := shopVault(t)
	q := about(bitwarden.ActionLogin, "clutch", idA, "shop.com")
	if st := parse(t, ask(t, v, q)); st.AlwaysAsk {
		t.Error("alwaysAsk where a login can be remembered")
	}
	v.remembers = false
	if st := parse(t, ask(t, v, about(bitwarden.ActionChangePassword, "clutch", idA, "shop.com"))); st.AlwaysAsk {
		t.Error("alwaysAsk on a password change")
	}
	text := ask(t, v, q)
	st := parse(t, text)
	if !st.AlwaysAsk {
		t.Error("the statement does not say that every login is asked for")
	}
	if r := approve(t, v, dev, text, remember); r.Error != nil || r.Approved.Remembered || r.Approved.NotRemembered == "" {
		t.Fatalf("a ticked login: %+v", r)
	}
	must(t, v, fetch("clutch", idA, "shop.com", st.ID, bitwarden.PartPassword))
	wantKind(t, v, fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword), bitwarden.KindNotApproved)
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpKeep, Keep: &bitwarden.Kept{Agent: "clutch", ItemID: idA, Site: "shop.com", State: []byte("{}")}}, bitwarden.KindNotFound)
}
