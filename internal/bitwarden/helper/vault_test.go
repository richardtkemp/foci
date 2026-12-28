package helper

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"foci/internal/bitwarden"
)

const (
	idA = "aaaaaaaa-0000-4000-8000-000000000001"
	idB = "bbbbbbbb-0000-4000-8000-000000000002"
)

func byName(name string) bitwarden.Request {
	return bitwarden.Request{Op: bitwarden.OpFind, Query: &bitwarden.Query{Type: bitwarden.TypeLogin, Name: name}}
}

func fetch(id string) bitwarden.Request { return bitwarden.Request{Op: bitwarden.OpFetch, ID: id} }

// The account survives a restart: a new process over the same state directory
// opens the vault with nobody entering anything.
func TestRestartOpensTheVaultAlone(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	_, dir := setUp(t, s)
	if got := must(t, open(t, dir), fetch(idA)).Secrets.Login.Password; got != "pw" {
		t.Fatalf("password after a restart = %q", got)
	}
}

// Nothing in the state directory can be read by another user: it holds the
// master password.
func TestStateFilesArePrivate(t *testing.T) {
	_, dir := setUp(t, newFakeServer(t))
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
	v := open(t, dir)
	try := func(email, password, code string, want bitwarden.Kind) {
		t.Helper()
		e := wantKind(t, v, bitwarden.Request{Op: bitwarden.OpSetup, Setup: &bitwarden.Account{Server: s.url(), Email: email, Password: password, Code: code}}, want)
		for _, value := range []string{email, password, code} {
			if value != "" && strings.Contains(e.Message, value) {
				t.Errorf("the message %q holds the typed value %q", e.Message, value)
			}
		}
	}
	try(testEmail, "wrong-password", "", bitwarden.KindBadLogin)
	try("other@example.com", testPassword, "", bitwarden.KindBadLogin)
	try(testEmail, testPassword, "", bitwarden.KindNeedsCode)
	try(testEmail, testPassword, "999999", bitwarden.KindBadCode)
	s.set("down")
	try(testEmail, testPassword, "", bitwarden.KindServer)
	s.clear("down")
	if left, _ := os.ReadDir(dir); len(left) != 0 {
		t.Errorf("failed set-ups left %v", left)
	}
	must(t, v, bitwarden.Request{Op: bitwarden.OpSetup, Setup: &bitwarden.Account{Server: s.url(), Email: testEmail, Password: testPassword, Code: testCode}})
	if st := must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status; !st.SetUp || st.Problem != nil {
		t.Errorf("status after set-up = %+v", st)
	}
}

// A failed new set-up leaves the earlier account working; a good one replaces
// it and deletes its data.
func TestSetupReplacesOnlyOnSuccess(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, dir := setUp(t, s)
	again := &bitwarden.Account{Server: s.url(), Email: testEmail, Password: "wrong"}
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpSetup, Setup: again}, bitwarden.KindBadLogin)
	must(t, v, fetch(idA))
	again.Password = testPassword
	must(t, v, bitwarden.Request{Op: bitwarden.OpSetup, Setup: again})
	must(t, v, fetch(idA))
	if entries, _ := os.ReadDir(dir); len(entries) != 2 { // account.json, one data directory
		t.Errorf("state directory after a second set-up: %v", entries)
	}
}

// Removal deletes the password and the vault copy, and works when the server
// is away.
func TestRemoveDeletesEverything(t *testing.T) {
	s := newFakeServer(t)
	v, dir := setUp(t, s)
	s.set("down")
	must(t, v, bitwarden.Request{Op: bitwarden.OpRemove})
	if left, _ := os.ReadDir(dir); len(left) != 0 {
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
	v, _ := setUp(t, s)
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

// A fetch gives the secret fields of a login (with the current code), a card
// and an identity.
func TestFetchByType(t *testing.T) {
	s := newFakeServer(t)
	withCode := login(idA, "Shop", "d", "pw", "https://shop.com")
	withCode["login"].(map[string]any)["totp"] = "SEED"
	idC := "cccccccc-0000-4000-8000-000000000003"
	s.put(withCode,
		map[string]any{"id": idB, "type": 3, "name": "Visa", "card": map[string]any{"cardholderName": "D K", "number": "4111", "expMonth": "4", "expYear": "2030", "code": "123"}},
		map[string]any{"id": idC, "type": 4, "name": "Home", "favorite": true, "identity": map[string]any{"firstName": "D", "postalCode": "SW2"}})
	v, _ := setUp(t, s)
	if got := must(t, v, fetch(idA)).Secrets.Login; *got != (bitwarden.Login{Username: "d", Password: "pw", TOTP: "654321"}) {
		t.Errorf("login = %+v", got)
	}
	if got := must(t, v, fetch(idB)).Secrets.Card; *got != (bitwarden.Card{Holder: "D K", Number: "4111", ExpMonth: "4", ExpYear: "2030", Code: "123"}) {
		t.Errorf("card = %+v", got)
	}
	got := must(t, v, fetch(idC)).Secrets
	if *got.Identity != (bitwarden.Identity{FirstName: "D", PostalCode: "SW2"}) || !got.Item.Favorite {
		t.Errorf("identity = %+v, item %+v", got.Identity, got.Item)
	}
}

// A new login can be found and fetched; a change keeps every field it does not
// name, those foci does not know included; a trashed item is gone.
func TestCreateChangeTrash(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Old", "d", "pw", "https://old.com"))
	v, _ := setUp(t, s)
	it := must(t, v, bitwarden.Request{Op: bitwarden.OpCreate, Login: &bitwarden.NewLogin{Name: "New", Site: "https://new.com", Username: "u", Password: "secret1", Notes: "made by foci"}}).Item
	if got := must(t, v, fetch(it.ID)).Secrets.Login; got.Password != "secret1" || got.Username != "u" {
		t.Errorf("the new login = %+v", got)
	}

	pw := "pw2"
	must(t, v, bitwarden.Request{Op: bitwarden.OpChange, ID: idA, Change: &bitwarden.Change{Password: &pw}})
	want := login(idA, "Old", "d", "pw2", "https://old.com")
	want["type"] = float64(1)
	if got := s.items()[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("after a password change the item is\n%v, want\n%v", got, want)
	}

	must(t, v, bitwarden.Request{Op: bitwarden.OpTrash, ID: idA})
	wantKind(t, v, fetch(idA), bitwarden.KindNotFound)
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpTrash, ID: idA}, bitwarden.KindNotFound)
	if len(must(t, v, byName("old")).Items) != 0 {
		t.Error("a trashed login is still found")
	}
	wantKind(t, v, fetch("Old"), bitwarden.KindInvalid) // bw would take it for a search
}

// What the user allowed for good survives a restart, is there once, ends with
// a forget or with the item, and is gone with the account.
func TestRemembered(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"), login(idB, "Bank", "d", "pw", "https://bank.com"))
	v, dir := setUp(t, s)
	add := func(agent, item, site string) bitwarden.Remembered {
		t.Helper()
		got := must(t, v, bitwarden.Request{Op: bitwarden.OpRemember, Remember: &bitwarden.Remembered{Agent: agent, ItemID: item, ItemName: "n", Site: site}}).Remembered
		if len(got) != 1 || got[0].ID == "" || got[0].Since.IsZero() {
			t.Fatalf("remember = %+v", got)
		}
		return got[0]
	}
	list := func() []bitwarden.Remembered {
		t.Helper()
		return must(t, v, bitwarden.Request{Op: bitwarden.OpRemembered}).Remembered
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
	forget := bitwarden.Request{Op: bitwarden.OpForget, ID: other.ID}
	must(t, v, forget)
	wantKind(t, v, forget, bitwarden.KindNotFound)
	must(t, v, bitwarden.Request{Op: bitwarden.OpTrash, ID: idA})
	if got := list(); !reflect.DeepEqual(got, []bitwarden.Remembered{bank}) {
		t.Errorf("after a forget and a trash: %+v", got)
	}
	wantKind(t, v, bitwarden.Request{Op: bitwarden.OpRemember, Remember: &bitwarden.Remembered{Agent: "clutch", ItemID: idB}}, bitwarden.KindInvalid)
	must(t, v, bitwarden.Request{Op: bitwarden.OpRemove})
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
	v, _ := setUp(t, s)
	if got := must(t, v, byName("shop")).Items; len(got) != 2 || !got[0].HasCode || got[1].HasCode {
		t.Errorf("find = %+v", got)
	}
}

// An edit in the user's own Bitwarden app is seen at the next use.
func TestSeesOutsideEdits(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"))
	v, _ := setUp(t, s)
	s.put(login(idA, "Shop", "d", "changed", "https://shop.com"), login(idB, "Added", "d", "x", "https://added.com"))
	if got := must(t, v, fetch(idA)).Secrets.Login.Password; got != "changed" {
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
			v, dir := setUp(t, s)
			if tc.restart {
				v = open(t, dir)
			}
			s.set(tc.condition)
			for _, req := range []bitwarden.Request{fetch(idA), fetch(idB), byName("shop"), byName("nothing"), {Op: bitwarden.OpTrash, ID: idB}} {
				wantKind(t, v, req, tc.want)
			}
			if st := must(t, v, bitwarden.Request{Op: bitwarden.OpStatus}).Status; !st.SetUp || st.Problem == nil || st.Problem.Kind != tc.want {
				t.Errorf("status = %+v", st)
			}
			s.clear(tc.condition)
			must(t, v, fetch(idA)) // works again by itself
		})
	}
}

// A bw that gives no JSON answer (missing, or a standalone binary that ignores
// NODE_OPTIONS) is a failure that names the tool.
func TestBrokenTool(t *testing.T) {
	v, err := Open(t.TempDir(), "/nonexistent/bw")
	if err != nil {
		t.Fatal(err)
	}
	e := wantKind(t, v, bitwarden.Request{Op: bitwarden.OpSetup, Setup: &bitwarden.Account{Server: "https://x", Email: testEmail, Password: testPassword}}, bitwarden.KindFailed)
	if !strings.Contains(e.Message, "/nonexistent/bw") {
		t.Errorf("message = %q", e.Message)
	}
}
