package helper

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"foci/internal/bitwarden"
)

// What keeps a site signed in is kept for a remembered login only, for its
// agent only, survives a restart, and goes with the permission: at a forget,
// with the item, and with the account.
func TestKept(t *testing.T) {
	s := newFakeServer(t)
	s.put(login(idA, "Shop", "d", "pw", "https://shop.com"), login(idB, "Bank", "d", "pw", "https://bank.com"))
	v, dir, dev := setUp(t, s)
	keep := func(agent, item, site, state string) bitwarden.Request {
		return bitwarden.Request{Op: bitwarden.OpKeep, Keep: &bitwarden.Kept{Agent: agent, ItemID: item, Site: site, State: json.RawMessage(state)}}
	}
	add := func(agent, item, site string) string {
		t.Helper()
		allow(t, v, dev, about(bitwarden.ActionLogin, agent, item, site), remember)
		all := must(t, v, bitwarden.Request{Op: bitwarden.OpRemembered}).Remembered
		return all[len(all)-1].ID
	}
	want := func(when, agent string, states ...string) {
		t.Helper()
		var got []string
		for _, k := range must(t, v, bitwarden.Request{Op: bitwarden.OpKept, Agent: agent}).Kept {
			got = append(got, string(k.State))
		}
		if !reflect.DeepEqual(got, states) {
			t.Errorf("%s, kept for %s = %q, want %q", when, agent, got, states)
		}
	}
	files := func() int {
		t.Helper()
		f, err := filepath.Glob(filepath.Join(dir, keptPrefix+"*"))
		if err != nil {
			t.Fatal(err)
		}
		return len(f)
	}

	wantKind(t, v, keep("clutch", idA, "shop.com", `1`), bitwarden.KindNotFound)
	shop := add("clutch", idA, "shop.com")
	add("clutch", idB, "bank.com")
	add("scout", idA, "shop.com")
	want("before any save", "clutch")
	must(t, v, keep("clutch", idA, "shop.com", `{"n":1}`))
	must(t, v, keep("clutch", idB, "bank.com", `{"n":2}`))
	must(t, v, keep("scout", idA, "shop.com", `{"n":3}`))
	wantKind(t, v, keep("scout", idB, "bank.com", `4`), bitwarden.KindNotFound) // another agent's
	wantKind(t, v, keep("clutch", idA, "shop.com", `"`+strings.Repeat("x", bitwarden.MaxKeptState)+`"`), bitwarden.KindInvalid)
	must(t, v, keep("clutch", idA, "shop.com", `{"n":5}`))
	v = open(t, dir)
	want("after a restart", "clutch", `{"n":5}`, `{"n":2}`)
	want("after a restart", "scout", `{"n":3}`)

	must(t, v, bitwarden.Request{Op: bitwarden.OpForget, ID: shop})
	want("after a forget", "clutch", `{"n":2}`)
	want("after a forget", "scout", `{"n":3}`)
	wantKind(t, v, keep("clutch", idA, "shop.com", `6`), bitwarden.KindNotFound) // by a browser still open
	add("clutch", idA, "shop.com")
	want("remembered again", "clutch", `{"n":2}`)
	if err := v.forgetItem(idA); err != nil {
		t.Fatal(err)
	}
	want("after a trash", "scout")
	if n := files(); n != 1 {
		t.Errorf("%d files are left, want the bank's", n)
	}
	allow(t, v, dev, bitwarden.Ask{Action: bitwarden.ActionRemove}, "{}")
	if n := files(); n != 0 {
		t.Errorf("%d files are left after the removal of the account", n)
	}
}
