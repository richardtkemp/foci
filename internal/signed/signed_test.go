package signed_test

import (
	"crypto/ecdh"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"testing"

	"foci/internal/signed"
	"foci/internal/signed/signedtest"
)

// A signature is good for its own statement, body and key, and for nothing
// else: not when a text moved from the one to the other.
func TestVerify(t *testing.T) {
	d := signedtest.New(t)
	good := d.Sign(`{"id":"1"}`, `{"remember":true}`)
	if err := good.Verify(`{"id":"1"}`); err != nil {
		t.Fatal(err)
	}
	if err := d.Sign("", "").Verify(""); err != nil {
		t.Fatal(err)
	}
	other := signedtest.New(t).Key()
	for name, a := range map[string]struct {
		statement string
		change    func(*signed.Answer)
	}{
		"another statement": {`{"id":"2"}`, func(*signed.Answer) {}},
		"another body":      {`{"id":"1"}`, func(a *signed.Answer) { a.Body = `{}` }},
		"text moved over":   {`{"id":"1"}{`, func(a *signed.Answer) { a.Body = a.Body[1:] }},
		"another key":       {`{"id":"1"}`, func(a *signed.Answer) { a.Key = other }},
		"no key":            {`{"id":"1"}`, func(a *signed.Answer) { a.Key = "" }},
		"a key off the curve": {`{"id":"1"}`, func(a *signed.Answer) {
			a.Key = base64.StdEncoding.EncodeToString(append([]byte{4}, make([]byte, 64)...))
		}},
		"no signature": {`{"id":"1"}`, func(a *signed.Answer) { a.Signature = "" }},
	} {
		bad := good
		a.change(&bad)
		if err := bad.Verify(a.statement); !errors.Is(err, signed.ErrSignature) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func TestKeyID(t *testing.T) {
	a, b := signedtest.New(t).Key(), signedtest.New(t).Key()
	if len(signed.KeyID(a)) != 16 || signed.KeyID(a) == signed.KeyID(b) {
		t.Errorf("ids %q and %q", signed.KeyID(a), signed.KeyID(b))
	}
	for _, bad := range []string{"", "x", "AAAA"} {
		if id := signed.KeyID(bad); id != "" {
			t.Errorf("id of %q = %q", bad, id)
		}
	}
}

// What was sealed opens for its holder only, and only with its statement.
func TestSeal(t *testing.T) {
	key, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	other, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	box := signedtest.Seal(t, key.PublicKey(), "s", []byte("the password"))
	if got, err := signed.Open(key, "s", box); err != nil || string(got) != "the password" {
		t.Errorf("open = %q, %v", got, err)
	}
	for name, open := range map[string]func() ([]byte, error){
		"another statement": func() ([]byte, error) { return signed.Open(key, "t", box) },
		"another key":       func() ([]byte, error) { return signed.Open(other, "s", box) },
		"a cut box":         func() ([]byte, error) { return signed.Open(key, "s", box[:40]) },
	} {
		if got, err := open(); err == nil {
			t.Errorf("%s: opened %q", name, got)
		}
	}
}

// The password proof holds for the same password and the same bound text, and
// tells each side about the other.
func TestPake(t *testing.T) {
	body := func(string) string { return "b" }
	d := signedtest.New(t)
	attempt := func(typed string, change func(*signed.Answer, *string)) ([]byte, []byte, error) {
		t.Helper()
		p, err := signed.NewPake("correct horse é")
		if err != nil {
			t.Fatal(err)
		}
		var share string
		a, want := d.Prove("s", p.Share(), typed, func(s string) string { share = s; return body(s) })
		statement := "s"
		if change != nil {
			change(&a, &statement)
		}
		raw, _ := base64.StdEncoding.DecodeString(share)
		confirm, _ := base64.StdEncoding.DecodeString(a.Confirm)
		got, err := p.Finish(raw, confirm, signed.Bound(statement, a))
		return got, want, err
	}
	if got, want, err := attempt("correct horse é", nil); err != nil || string(got) != string(want) {
		t.Errorf("the right password: %v", err)
	}
	other := signedtest.New(t).Key()
	for name, f := range map[string]func() error{
		"a wrong password": func() error { _, _, err := attempt("correct horse e", nil); return err },
		"a swapped key": func() error {
			_, _, err := attempt("correct horse é", func(a *signed.Answer, _ *string) { a.Key = other })
			return err
		},
		"a changed body": func() error {
			_, _, err := attempt("correct horse é", func(a *signed.Answer, _ *string) { a.Body = "c" })
			return err
		},
		"a changed text": func() error {
			_, _, err := attempt("correct horse é", func(_ *signed.Answer, s *string) { *s = "x" })
			return err
		},
		"no confirmation": func() error {
			_, _, err := attempt("correct horse é", func(a *signed.Answer, _ *string) { a.Confirm = "" })
			return err
		},
	} {
		if err := f(); !errors.Is(err, signed.ErrPassword) {
			t.Errorf("%s: %v", name, err)
		}
	}
	p, err := signed.NewPake("x")
	if err != nil {
		t.Fatal(err)
	}
	for _, share := range [][]byte{nil, {0}, append([]byte{4}, make([]byte, 64)...)} {
		if _, err := p.Finish(share, nil, nil); !errors.Is(err, signed.ErrPassword) {
			t.Errorf("share %x: %v", share, err)
		}
	}
}
