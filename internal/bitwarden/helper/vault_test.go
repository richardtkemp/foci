package helper

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/signed/signedtest"
)

const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
)

func byName(name string) bitwarden.Request {
	return bitwarden.Request{Op: bitwarden.OpFind, Query: &bitwarden.Query{Type: bitwarden.TypeLogin, Name: name}}
}

func address(id string) bitwarden.Request { return bitwarden.Request{Op: bitwarden.OpAddress, ID: id} }

// The account survives a restart: a new process over the same state directory
// opens the vault with nobody entering anything.
func TestRestartOpensTheVaultAlone(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	_, dir, dev := setUp(t, s)
	if got := password(t, open(t, dir), dev, idA); got != "pw" {
		t.Fatalf("password after a restart = %q", got)
	}
}

// Nothing in the state directory can be read by another user: it holds the
// master password.
func TestStateFilesArePrivate(t *testing.T) {
	_, dir, _ := setUp(t, newFakeServer(t))
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || p == dir {
			return err // the directory itself is systemd's (StateDirectoryMode)
		}
		info, err := d.Info()
		if err == nil && info.Mode().Perm()&0o077 != 0 {
			t.Errorf("%s has mode %v", p, info.Mode())
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A set-up tells a wrong password, a missing code, a wrong code and a dead
// server apart, puts none of the typed values in the message, and leaves
// nothing behind; then the right values work.
func TestSetupErrorsAndRetry(t *testing.T) {
	s := newFakeServer(t)
	s.set("2fa")
	dir := t.TempDir()
	v, dev := open(t, dir), signedtest.New(t)
	try := func(password, code string, want bitwarden.Kind) {
		t.Helper()
		e := enter(t, v, dev, s.url(), password, code)
		if e == nil || e.Kind != want {
			t.Fatalf("set-up: %+v, want kind %s", e, want)
		}
		for _, value := range []string{testEmail, password, code} {
			if value != "" && strings.Contains(e.Message, value) {
				t.Errorf("the message %q holds the typed value %q", e.Message, value)
			}
		}
	}
	try("wrong-password", "", bitwarden.KindBadLogin)
	s.set("down")
	try(testPassword, "", bitwarden.KindServer)
	s.clear("down")
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpAsk, Ask: &bitwarden.Ask{Action: bitwarden.ActionSetupCode}}, bitwarden.KindNotApproved)
	try(testPassword, "", bitwarden.KindNeedsCode)
	try("", "999999", bitwarden.KindBadCode)
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != keyFile {
		t.Errorf("failed set-ups left %v", left)
	}
	if e := enter(t, v, dev, s.url(), "", testCode); e != nil {
		t.Fatalf("the right code: %+v", e)
	}
	if st := must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status; !st.SetUp || st.Problem != nil || len(st.Devices) != 1 {
		t.Errorf("status after set-up = %+v", st)
	}
}

// A failed new set-up leaves the earlier account working; a good one replaces
// it and deletes its data.
func TestSetupReplacesOnlyOnSuccess(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, dir, dev := setUp(t, s)
	if e := enter(t, v, dev, s.url(), "wrong", ""); e == nil || e.Kind != bitwarden.KindBadLogin {
		t.Fatalf("a wrong password: %+v", e)
	}
	password(t, v, dev, idA)
	if e := enter(t, v, dev, s.url(), testPassword, ""); e != nil {
		t.Fatalf("%+v", e)
	}
	password(t, v, dev, idA)
	if entries, _ := os.ReadDir(dir); len(entries) != 4 { // account, devices, key, one data directory
		t.Errorf("state directory after a second set-up: %v", entries)
	}
}

// Removal deletes the password and the vault copy, and works when the server
// is away.
func TestRemoveDeletesEverything(t *testing.T) {
	s := newFakeServer(t)
	v, dir, dev := setUp(t, s)
	s.set("down")
	allow(t, v, dev, bitwarden.Ask{Action: bitwarden.ActionRemove}, "{}")
	if left, _ := os.ReadDir(dir); len(left) != 1 || left[0].Name() != keyFile {
		t.Errorf("removal left %v", left)
	}
	wantKind(t, v, byName("x"), bitwarden.KindNotSetUp)
	wantKind(t, open(t, dir), byName("x"), bitwarden.KindNotSetUp)
}

// A search gives names, usernames and sites, and nothing else of an item: not
// the password, and not the rest of a saved address, which can hold a token.
func TestFindShowsNoSecret(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Sports Direct", "d@x.com", "hunter2", "https://auth.sportsdirect.com/reset?token=t0ken"),
		login(idB, "Bank", "d", "hunter3", "bank.co.uk"),
		map[string]any{"id": idB, "type": 3, "name": "Sports card", "card": map[string]any{"number": "4111"}})
	v, _, _ := setUp(t, s)
	want := []bitwarden.Item{{ID: idA, Type: bitwarden.TypeLogin, Name: "Sports Direct", Username: "d@x.com", Sites: []string{"auth.sportsdirect.com"}}}
	bySite := bitwarden.Request{Op: bitwarden.OpFind, Query: &bitwarden.Query{Type: bitwarden.TypeLogin, Site: "https://www.sportsdirect.com"}}
	for _, req := range []bitwarden.Request{byName("SPORTS"), byName("d@x"), bySite} {
		if got := must(t, v, req).Items; !reflect.DeepEqual(got, want) {
			t.Errorf("find %+v = %+v, want %+v", *req.Query, got, want)
		}
	}
	if got := must(t, v, byName("bank.co")).Items; len(got) != 1 {
		t.Errorf("find by a site saved with no scheme = %+v", got)
	}
	if got := must(t, v, byName("nothing")).Items; len(got) != 0 {
		t.Errorf("find with no match = %+v", got)
	}
	wantKind(t, v, byName(" "), bitwarden.KindInvalid) // the whole vault
}

// An approval gives the secret fields of a login or a card. An address needs
// none, and the numbers of documents stay in the vault.
func TestFetchByType(t *testing.T) {
	s := newFakeServer(t)
	withCode := login(idA, "Shop", "d", "pw", "https://shop.com")
	withCode["login"].(map[string]any)["totp"] = "SEED"
	idC := "cccccccc-0000-4000-8000-000000000003"
	s.put(withCode,
		map[string]any{"id": idB, "type": 3, "name": "Visa", "card": map[string]any{"cardholderName": "D K", "number": "4111", "expMonth": "4", "expYear": "2030", "code": "123"}},
		map[string]any{"id": idC, "type": 4, "name": "Home", "favorite": true, "identity": map[string]any{"firstName": "D", "postalCode": "SW2", "passportNumber": "PASS123", "ssn": "SSN123", "licenseNumber": "LIC123"}})
	v, _, dev := setUp(t, s)
	id := allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), "{}")
	if got := must(t, v, fetch("clutch", idA, "shop.com", id, bitwarden.PartPassword, bitwarden.PartCode)).Secrets.Login; *got != (bitwarden.Login{Username: "d", Password: "pw", TOTP: "654321"}) {
		t.Errorf("login = %+v", got)
	}
	id = allow(t, v, dev, about(bitwarden.ActionCard, "clutch", idB, "shop.com"), "{}")
	if got := must(t, v, fetch("clutch", idB, "shop.com", id, bitwarden.PartCard)).Secrets.Card; *got != (bitwarden.Card{Holder: "D K", Number: "4111", ExpMonth: "4", ExpYear: "2030", Code: "123"}) {
		t.Errorf("card = %+v", got)
	}
	r := must(t, v, address(idC))
	if *r.Identity != (bitwarden.Identity{FirstName: "D", PostalCode: "SW2"}) {
		t.Errorf("identity = %+v", r.Identity)
	}
	b, err := json.Marshal(r)
	if err != nil || strings.Contains(string(b), "123") {
		t.Errorf("the address answer holds a document number: %s, %v", b, err)
	}
	for _, other := range []string{idA, idB} {
		wantKind(t, v, address(other), bitwarden.KindInvalid)
	}
}

// A new login can be used, changed and thrown away by the agent that made it,
// and by no other; a change keeps every field it does not name.
func TestMadeLogin(t *testing.T) {
	s := newFakeServer(t)
	v, dir, _ := setUp(t, s)
	it := must(t, v, bitwarden.Request{Op: bitwarden.OpCreate, Login: &bitwarden.NewLogin{Name: "New", Site: "https://new.com", Username: "u", Password: "secret1", Notes: "made by foci", Agent: "clutch", SiteKey: "new.com"}}).Item
	use := fetch("clutch", it.ID, "new.com", "", bitwarden.PartPassword)
	if got := must(t, v, use).Secrets.Login; got.Password != "secret1" || got.Username != "u" {
		t.Errorf("the new login = %+v", got)
	}
	pw := "secret2"
	change := func(agent string) bitwarden.Request {
		return bitwarden.Request{Op: bitwarden.OpChange, ID: it.ID, Agent: agent, Change: &bitwarden.Change{Password: &pw}}
	}
	trash := func(agent string) bitwarden.Request {
		return bitwarden.Request{Op: bitwarden.OpTrash, ID: it.ID, Agent: agent}
	}
	for _, req := range []bitwarden.Request{fetch("scout", it.ID, "new.com", "", bitwarden.PartPassword), fetch("clutch", it.ID, "old.com", "", bitwarden.PartPassword), change("scout"), trash("scout")} {
		wantKind(t, v, req, bitwarden.KindNotApproved)
	}
	must(t, v, change("clutch"))
	if got := must(t, v, use).Secrets.Login.Password; got != pw || s.items()[0]["notes"] != "made by foci" {
		t.Errorf("after the change: %q, %v", got, s.items()[0])
	}

	// After an hour the login is the user's to change; the agent still uses it.
	list, err := v.store.remembered()
	if err != nil {
		t.Fatal(err)
	}
	list[0].Since = list[0].Since.Add(-madeWindow)
	if err := v.store.saveRemembered(list); err != nil {
		t.Fatal(err)
	}
	v = open(t, dir)
	wantKind(t, v, change("clutch"), bitwarden.KindNotApproved)
	wantKind(t, v, trash("clutch"), bitwarden.KindNotApproved)
	must(t, v, use)

	list[0].Since = list[0].Since.Add(madeWindow)
	if err := v.store.saveRemembered(list); err != nil {
		t.Fatal(err)
	}
	must(t, v, trash("clutch"))
	wantKind(t, v, use, bitwarden.KindNotApproved)
	if len(must(t, v, byName("new")).Items) != 0 {
		t.Error("a trashed login is still found")
	}
}

// An approved change is one change of the password, and can be taken back once.
// The old password never leaves the helper.
func TestApprovedChange(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Old", "d", "pw", "https://old.com"))
	v, _, dev := setUp(t, s)
	pw, user := "pw2", "someone"
	change := func(grant string, c bitwarden.Change) bitwarden.Request {
		return bitwarden.Request{Op: bitwarden.OpChange, ID: idA, Agent: "clutch", Grant: grant, Change: &c}
	}
	wantKind(t, v, change("", bitwarden.Change{Password: &pw}), bitwarden.KindNotApproved)
	// Neither a login's approval nor a remembered login is one for a change.
	wantKind(t, v, change(allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "old.com"), remember), bitwarden.Change{Password: &pw}), bitwarden.KindNotApproved)
	wantKind(t, v, change("", bitwarden.Change{Password: &pw}), bitwarden.KindNotApproved)

	id := allow(t, v, dev, about(bitwarden.ActionChangePassword, "clutch", idA, "old.com"), "{}")
	wantKind(t, v, fetch("clutch", idA, "old.com", id, bitwarden.PartPassword), bitwarden.KindNotApproved)
	wantKind(t, v, change(id, bitwarden.Change{Username: &user, Password: &pw}), bitwarden.KindNotApproved)
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpUndo, Grant: id}, bitwarden.KindNotApproved)
	must(t, v, change(id, bitwarden.Change{Password: &pw}))
	want := login(idA, "Old", "d", "pw2", "https://old.com")
	want["type"] = float64(1)
	if got := s.items()[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("after a password change the item is\n%v, want\n%v", got, want)
	}
	wantKind(t, v, change(id, bitwarden.Change{Password: &user}), bitwarden.KindNotApproved)
	undo := must(t, v, bitwarden.Request{Op: bitwarden.OpUndo, Grant: id})
	want["login"].(map[string]any)["password"] = "pw"
	if got := s.items()[0]; !reflect.DeepEqual(got, want) || undo.Secrets != nil {
		t.Errorf("after the undo the item is\n%v, want\n%v (%+v)", got, want, undo)
	}
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpUndo, Grant: id}, bitwarden.KindNotApproved)
}

// What the user allowed for good survives a restart, is there once, ends with
// a forget or with the item, and is gone with the account.
func TestRemembered(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"), login(idB, "Bank", "d", "pw", "https://bank.com"))
	v, dir, dev := setUp(t, s)
	list := func() []bitwarden.Remembered {
		t.Helper()
		return must(t, v, bitwarden.Request{Op: bitwarden.OpRemembered}).Remembered
	}
	add := func(agent, item, site string) bitwarden.Remembered {
		t.Helper()
		allow(t, v, dev, about(bitwarden.ActionLogin, agent, item, site), remember)
		all := list()
		i := slices.IndexFunc(all, func(r bitwarden.Remembered) bool { return r.Agent == agent && r.ItemID == item && r.Site == site })
		if i < 0 || all[i].ID == "" || all[i].Since.IsZero() || all[i].Asleep || all[i].ItemName == "" {
			t.Fatalf("remembered = %+v", all)
		}
		return all[i]
	}
	if got := list(); len(got) != 0 {
		t.Errorf("remembered at first: %+v", got)
	}
	first := add("clutch", idA, "shop.com")
	if again := add("clutch", idA, "shop.com"); again != first {
		t.Errorf("the same login twice: %+v and %+v", first, again)
	}
	other := add("scout", idA, "shop.com")
	bank := add("clutch", idB, "bank.com")
	v = open(t, dir)
	if got := list(); !reflect.DeepEqual(got, []bitwarden.Remembered{first, other, bank}) {
		t.Errorf("after a restart: %+v", got)
	}
	use := fetch("scout", idA, "shop.com", "", bitwarden.PartPassword)
	must(t, v, use)
	must(t, v, use) // as often as it likes
	forget := bitwarden.Request{Op: bitwarden.OpForget, ID: other.ID}
	must(t, v, forget)
	wantKind(t, v, forget, bitwarden.KindNotFound)
	wantKind(t, v, use, bitwarden.KindNotApproved)
	if err := v.forgetItem(idA); err != nil {
		t.Fatal(err)
	}
	if got := list(); !reflect.DeepEqual(got, []bitwarden.Remembered{bank}) {
		t.Errorf("after a forget and a trash: %+v", got)
	}
	allow(t, v, dev, bitwarden.Ask{Action: bitwarden.ActionRemove}, "{}")
	if got := list(); len(got) != 0 {
		t.Errorf("after the removal of the account: %+v", got)
	}
}

// A search says which logins can make a two-step code.
func TestFindSaysWhichHaveACode(t *testing.T) {
	s := newFakeServer(t)
	withCode := login(idA, "Shop", "d", "pw", "https://shop.com")
	withCode["login"].(map[string]any)["totp"] = "SEED"
	s.put(withCode, login(idB, "Shop 2", "d", "pw", "https://shop.com"))
	v, _, _ := setUp(t, s)
	if got := must(t, v, byName("shop")).Items; len(got) != 2 || !got[0].HasCode || got[1].HasCode {
		t.Errorf("find = %+v", got)
	}
}

// An edit in the user's own Bitwarden app is seen at the next use.
func TestSeesOutsideEdits(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, _, dev := setUp(t, s)
	allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), remember)
	s.put(login(idA, "Shop", "d", "changed", "https://shop.com"), login(idB, "Added", "d", "x", "https://added.com"))
	if got := must(t, v, fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword)).Secrets.Login.Password; got != "changed" {
		t.Errorf("password = %q", got)
	}
	if len(must(t, v, byName("added")).Items) != 1 {
		t.Error("the added login is not found")
	}
}

// A vault that cannot be read is reported as that, for an item that exists and
// for one that does not: never as "no such item" or an empty search.
func TestFailuresAreNotNotFound(t *testing.T) {
	for _, tc := range []struct {
		condition string
		restart   bool // the condition shows only when the vault is opened
		want      bitwarden.Kind
	}{
		{"down", false, bitwarden.KindServer},
		{"ended", false, bitwarden.KindLoginLost},
		{"newpassword", true, bitwarden.KindUnlock},
	} {
		t.Run(tc.condition, func(t *testing.T) {
			s := newFakeServer(t)
			s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
			v, dir, dev := setUp(t, s)
			allow(t, v, dev, about(bitwarden.ActionLogin, "clutch", idA, "shop.com"), remember)
			use := fetch("clutch", idA, "shop.com", "", bitwarden.PartPassword)
			if tc.restart {
				v = open(t, dir)
			}
			s.set(tc.condition)
			for _, req := range []bitwarden.Request{use, address(idB), byName("shop"), byName("nothing")} {
				wantKind(t, v, req, tc.want)
			}
			if st := must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status; !st.SetUp || st.Problem == nil || st.Problem.Kind != tc.want {
				t.Errorf("status = %+v", st)
			}
			s.clear(tc.condition)
			must(t, v, use) // works again by itself
		})
	}
}

// A bw that gives no JSON answer (missing, or a standalone binary that ignores
// NODE_OPTIONS) is a failure that names the tool.
func TestBrokenTool(t *testing.T) {
	v, err := Open(t.TempDir(), "/nonexistent/bw", true)
	if err != nil {
		t.Fatal(err)
	}
	e := enter(t, v, signedtest.New(t), "https://x", testPassword, "")
	if e == nil || e.Kind != bitwarden.KindFailed || !strings.Contains(e.Message, "/nonexistent/bw") {
		t.Errorf("error = %+v", e)
	}
}
