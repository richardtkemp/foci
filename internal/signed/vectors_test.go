package signed

import (
	"crypto/ecdh"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"math/big"
	"os"
	"testing"
)

func readVectors(t *testing.T, name string, into any) {
	t.Helper()
	b, err := os.ReadFile("testdata/" + name)
	if err == nil {
		err = json.Unmarshal(b, into)
	}
	if err != nil {
		t.Fatal(err)
	}
}

func unhex(t *testing.T, s string) []byte {
	t.Helper()
	b, err := hex.DecodeString(s)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// The guard's side gives the values of RFC 9382, appendix B.
func TestPakeStandardVectors(t *testing.T) {
	var vectors []struct{ A, B, W, X, Y, PA, PB, ConfirmA, ConfirmB string }
	readVectors(t, "rfc9382.json", &vectors)
	if len(vectors) != 4 {
		t.Fatalf("%d vectors", len(vectors))
	}
	number := func(s string) *big.Int { return new(big.Int).SetBytes(unhex(t, s)) }
	for i, v := range vectors {
		p := newPake(v.A, v.B, number(v.W), number(v.Y))
		if got := hex.EncodeToString(p.Share()); got != v.PB {
			t.Errorf("%d: share %s", i, got)
		}
		if got, err := p.Finish(unhex(t, v.PA), unhex(t, v.ConfirmA), nil); err != nil || hex.EncodeToString(got) != v.ConfirmB {
			t.Errorf("%d: confirmation %x, %v", i, got, err)
		}
	}
}

// The values the apps are tested with too (foci-client, SignedCryptoTest).
func TestSharedVectors(t *testing.T) {
	var v struct {
		Statement, Plain, Sealed, Password string
		GuardKey                           string // private, hex
		Answer                             Answer
		KeyID, PasswordScalar, Bound       string
		// Registration was made by the app's code: the secret in hex, else base64.
		Registration struct{ GuardSecret, GuardShare, DeviceShare, ConfirmDevice, ConfirmGuard string }
	}
	readVectors(t, "vectors.json", &v)
	guard, err := ecdh.P256().NewPrivateKey(unhex(t, v.GuardKey))
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Open(guard, v.Statement, v.Sealed); err != nil || string(got) != v.Plain {
		t.Errorf("opened %q, %v", got, err)
	}
	if err := v.Answer.Verify(v.Statement); err != nil {
		t.Error(err)
	}
	if got := KeyID(v.Answer.Key); got != v.KeyID {
		t.Errorf("key id = %s", got)
	}
	w, err := passwordScalar(v.Password)
	if err != nil || hex.EncodeToString(w.FillBytes(make([]byte, 32))) != v.PasswordScalar {
		t.Errorf("password scalar = %x, %v", w, err)
	}
	if got := base64.StdEncoding.EncodeToString(Bound(v.Statement, v.Answer)); got != v.Bound {
		t.Errorf("bound = %s", got)
	}
	r, enc := v.Registration, base64.StdEncoding
	p := newPake(pakeDevice, pakeGuard, w, new(big.Int).SetBytes(unhex(t, r.GuardSecret)))
	if got := enc.EncodeToString(p.Share()); got != r.GuardShare {
		t.Errorf("guard's share = %s", got)
	}
	share, err1 := enc.DecodeString(r.DeviceShare)
	confirm, err2 := enc.DecodeString(r.ConfirmDevice)
	proof, err := p.Finish(share, confirm, Bound(v.Statement, v.Answer))
	if err := errors.Join(err1, err2, err); err != nil || enc.EncodeToString(proof) != r.ConfirmGuard {
		t.Errorf("registration: confirmation %x, %v", proof, err)
	}
}
