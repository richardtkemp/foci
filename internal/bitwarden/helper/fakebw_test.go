package helper

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"foci/internal/bitwarden"
	"foci/internal/signed"
	"foci/internal/signed/signedtest"
)

// The fake bw is this test binary: run() starts it with no arguments and with
// argvEnv set, which TestMain takes for "be bw". Its answers are copies of what
// bw 2026.11.2 gave against Vaultwarden 1.38.0. The fake server is a directory
// (the path of the server URL); each data directory keeps a copy of the vault
// that only a sync refreshes, as bw's does.

const (
	testEmail    = "dick@example.com"
	testPassword = "correct horse battery"
	testCode     = "123456"
)

func TestMain(m *testing.M) {
	if os.Getenv(argvEnv) != "" {
		fakeBW()
		return
	}
	os.Exit(m.Run())
}

// fakeServer is the test's side of the fake server.
type fakeServer struct {
	t   *testing.T
	dir string
}

func newFakeServer(t *testing.T) fakeServer {
	s := fakeServer{t, t.TempDir()}
	s.put()
	return s
}

func (s fakeServer) url() string { return "https://fake" + s.dir }

// put replaces the vault, as an edit in the user's own Bitwarden app does.
func (s fakeServer) put(items ...map[string]any) {
	s.t.Helper()
	if items == nil {
		items = []map[string]any{}
	}
	writeJSON(filepath.Join(s.dir, "vault"), items)
}

func (s fakeServer) items() []map[string]any { return readItems(filepath.Join(s.dir, "vault")) }

// set switches a condition of the server on: "down", "2fa", "ended" (sessions
// ended), "newpassword" (the saved password no longer opens the vault).
func (s fakeServer) set(name string) { writeJSON(filepath.Join(s.dir, name), true) }
func (s fakeServer) clear(name string) {
	_ = os.Remove(filepath.Join(s.dir, name))
}

func login(id, name, user, password, uri string) map[string]any {
	return map[string]any{"id": id, "type": 1, "name": name, "favorite": false, "customField": "kept",
		"login": map[string]any{"username": user, "password": password, "uris": []any{map[string]any{"uri": uri}}}}
}

func writeJSON(path string, v any) {
	b, err := json.Marshal(v)
	if err == nil {
		err = os.WriteFile(path, b, 0o600)
	}
	if err != nil {
		panic(err)
	}
}

func readItems(path string) (items []map[string]any) {
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &items)
	}
	if err != nil {
		panic(err)
	}
	return items
}

func fakeBW() {
	answer := func(ok bool, msg string, data any) {
		b, _ := json.Marshal(map[string]any{"success": ok, "message": msg, "data": data})
		fmt.Println(string(b))
		if !ok {
			os.Exit(1)
		}
		os.Exit(0)
	}
	fail := func(msg string) { answer(false, msg, nil) }
	opened := func() {
		answer(true, "", map[string]any{"title": "open", "raw": "SESSION-KEY"})
	}
	if len(os.Args) > 1 {
		fail("the arguments are on the command line: " + strings.Join(os.Args[1:], " "))
	}
	var args []string
	if err := json.Unmarshal([]byte(os.Getenv(argvEnv)), &args); err != nil {
		fail(err.Error())
	}
	data := os.Getenv("BITWARDENCLI_APPDATA_DIR")
	if args[0] == "config" {
		if err := os.WriteFile(filepath.Join(data, "server"), []byte(strings.TrimPrefix(args[2], "https://fake")), 0o600); err != nil {
			fail(err.Error())
		}
		answer(true, "", nil)
	}
	b, err := os.ReadFile(filepath.Join(data, "server"))
	if err != nil {
		fail("no server")
	}
	server, vaultCopy := string(b), filepath.Join(data, "copy")
	is := func(name string) bool { _, err := os.Stat(filepath.Join(server, name)); return err == nil }
	refresh := func() { writeJSON(vaultCopy, readItems(filepath.Join(server, "vault"))) }

	switch args[0] {
	case "login":
		switch {
		case is("down"):
			fail("FetchError: request to https://fake/identity failed, reason: connect ECONNREFUSED")
		case args[1] != testEmail || os.Getenv(passwordEnv) != testPassword:
			fail("Username or password is incorrect. Try again")
		case is("2fa") && !slices.Contains(args, "--code"):
			fail("Code is required.")
		case is("2fa") && args[len(args)-1] != testCode:
			fail("Invalid TOTP code! Server time: 2026-12-28 (" + args[len(args)-1] + ")")
		}
		refresh()
		opened()
	case "unlock":
		if os.Getenv(passwordEnv) != testPassword || is("newpassword") {
			fail("Cryptography error, The decryption operation failed")
		}
		opened()
	}
	if os.Getenv("BW_SESSION") != "SESSION-KEY" {
		fail("Vault is locked.")
	}
	if is("ended") {
		fail("You are not logged in.")
	}
	if args[0] == "sync" {
		if is("down") {
			fail("Syncing failed: FetchError: request to https://fake/api failed, reason: connect ECONNREFUSED")
		}
		refresh()
		answer(true, "", nil)
	}

	items := readItems(vaultCopy)
	find := func(id string) int {
		i := slices.IndexFunc(items, func(m map[string]any) bool { return m["id"] == id })
		if i < 0 {
			fail("Not found.")
		}
		return i
	}
	store := func() {
		if is("down") {
			fail("CreateCipherError: error in reqwest-middleware: error sending request")
		}
		writeJSON(filepath.Join(server, "vault"), items)
		refresh()
	}
	stdinItem := func() (m map[string]any) {
		in, _ := io.ReadAll(os.Stdin)
		b, err := base64.StdEncoding.DecodeString(string(in))
		if err != nil || json.Unmarshal(b, &m) != nil {
			fail("Error parsing the encoded request data.")
		}
		return m
	}
	switch strings.Join(args[:2], " ") {
	case "list items":
		out := []any{}
		for _, m := range items {
			b, _ := json.Marshal(m)
			host := strings.TrimPrefix(args[len(args)-1], "https://www.")
			if m["deletedDate"] == nil && (len(args) == 2 || strings.Contains(string(b), host)) {
				out = append(out, m)
			}
		}
		answer(true, "", map[string]any{"object": "list", "data": out})
	case "get item":
		answer(true, "", items[find(args[2])])
	case "get totp":
		answer(true, "", map[string]any{"object": "string", "data": "654321"})
	case "create item":
		m := stdinItem()
		m["id"] = fmt.Sprintf("00000000-0000-4000-8000-%012d", len(items)+1)
		items = append(items, m)
		store()
		answer(true, "", m)
	case "edit item":
		i := find(args[2])
		items[i] = stdinItem()
		store()
		answer(true, "", items[i])
	case "delete item":
		items[find(args[2])]["deletedDate"] = "2026-12-28T20:00:00Z"
		store()
		answer(true, "", nil)
	}
	fail("unknown command")
}

// open starts a vault over stateDir with the fake bw.
func open(t *testing.T, stateDir string) *Vault {
	t.Helper()
	v, err := Open(stateDir, os.Args[0], true)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

// setUp is a vault already set up on s, its state directory, and the device it
// was set up on.
func setUp(t *testing.T, s fakeServer) (*Vault, string, *signedtest.Device) {
	t.Helper()
	dir := t.TempDir()
	v, dev := open(t, dir), signedtest.New(t)
	if e := enter(t, v, dev, s.url(), testPassword, ""); e != nil {
		t.Fatalf("set-up: %+v", e)
	}
	return v, dir, dev
}

// enter answers a set-up, and with a code the question for it, on dev.
func enter(t *testing.T, v *Vault, dev *signedtest.Device, server, password, code string) *bitwarden.Error {
	t.Helper()
	q, e := bitwarden.Ask{Action: bitwarden.ActionSetup, Server: server}, bitwarden.Entered{Email: testEmail, Password: password, Key: dev.Key(), Name: "Dick's phone"}
	if code != "" {
		q, e = bitwarden.Ask{Action: bitwarden.ActionSetupCode}, bitwarden.Entered{Code: code, Key: dev.Key()}
	}
	st := ask(t, v, q)
	return approve(t, v, dev, st, sealed(t, st, e)).Error
}

// sealed is the body that carries e to the helper that made the statement.
func sealed(t *testing.T, statement string, e bitwarden.Entered) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(parse(t, statement).Helper)
	if err != nil {
		t.Fatal(err)
	}
	to, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return `{"sealed":"` + signedtest.Seal(t, to, statement, plain) + `"}`
}

func ask(t *testing.T, v *Vault, q bitwarden.Ask) string {
	t.Helper()
	return must(t, v, bitwarden.Request{Op: bitwarden.OpAsk, Ask: &q}).Statement
}

func parse(t *testing.T, statement string) (st bitwarden.Statement) {
	t.Helper()
	if err := json.Unmarshal([]byte(statement), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

// approve answers a statement on dev.
func approve(t *testing.T, v *Vault, dev *signedtest.Device, statement, body string) bitwarden.Response {
	t.Helper()
	return hand(t, v, statement, dev.Sign(statement, body))
}

// hand gives the helper an answer as it is.
func hand(t *testing.T, v *Vault, statement string, a signed.Answer) bitwarden.Response {
	t.Helper()
	return v.Handle(t.Context(), bitwarden.Request{Op: bitwarden.OpApprove, ID: parse(t, statement).ID, Answer: &a})
}

// about is an agent's question.
func about(action bitwarden.Action, agent, item, site string) bitwarden.Ask {
	q := bitwarden.Ask{Action: action, Agent: agent, ItemID: item, Site: "www." + site, SiteKey: site}
	if action == bitwarden.ActionCard {
		q.Fills, q.Deliver, q.Picture = []string{"card number"}, "Home", &bitwarden.PictureHash{SHA256: strings.Repeat("ab", 32), Width: 1, Height: 1}
	}
	return q
}

// allow has the user approve q, and returns the approval's id.
func allow(t *testing.T, v *Vault, dev *signedtest.Device, q bitwarden.Ask, body string) string {
	t.Helper()
	st := ask(t, v, q)
	if r := approve(t, v, dev, st, body); r.Error != nil {
		t.Fatalf("approve %s: %+v", q.Action, r.Error)
	}
	return parse(t, st).ID
}

const remember = `{"remember":true}`

func fetch(agent, item, site, grant string, parts ...bitwarden.Part) bitwarden.Request {
	return bitwarden.Request{Op: bitwarden.OpFetch, Fetch: &bitwarden.Fetch{Agent: agent, ItemID: item, Site: site, Grant: grant, Parts: parts}}
}

// password reads a login's password with an approval of its own.
func password(t *testing.T, v *Vault, dev *signedtest.Device, item string) string {
	t.Helper()
	id := allow(t, v, dev, about(bitwarden.ActionLogin, "test", item, "shop.com"), "{}")
	return must(t, v, fetch("test", item, "shop.com", id, bitwarden.PartPassword)).Secrets.Login.Password
}

func must(t *testing.T, v *Vault, req bitwarden.Request) bitwarden.Response {
	t.Helper()
	r := v.Handle(t.Context(), req)
	if r.Error != nil {
		t.Fatalf("%s: %s: %s", req.Op, r.Error.Kind, r.Error.Message)
	}
	return r
}

// wantKind runs req and requires it to fail with kind.
func wantKind(t *testing.T, v *Vault, req bitwarden.Request, kind bitwarden.Kind) *bitwarden.Error {
	t.Helper()
	r := v.Handle(t.Context(), req)
	if r.Error == nil || r.Error.Kind != kind {
		t.Fatalf("%s: error = %+v, want kind %s", req.Op, r.Error, kind)
	}
	return r.Error
}
