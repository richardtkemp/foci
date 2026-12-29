// Package signedtest plays the user's device in tests of signed approvals. The
// real one is in foci-client; its key is in the device's secure hardware.
package signedtest

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"math/big"
	"testing"

	"foci/internal/signed"
)

// Device is a device with a signing key.
type Device struct {
	t   testing.TB
	key *ecdsa.PrivateKey
}

// New makes a device.
func New(t testing.TB) *Device {
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	return &Device{t, key}
}

// Key is the device's public key, as an Answer has it.
func (d *Device) Key() string {
	b, err := d.key.PublicKey.Bytes()
	if err != nil {
		d.t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b)
}

// Sign answers statement with body.
func (d *Device) Sign(statement, body string) signed.Answer {
	msg := binary.BigEndian.AppendUint64([]byte("foci-signed-approval-v1\n"), uint64(len(statement)))
	sum := sha256.Sum256(append(append(msg, statement...), body...))
	sig, err := ecdsa.SignASN1(rand.Reader, d.key, sum[:])
	if err != nil {
		d.t.Fatal(err)
	}
	return signed.Answer{Key: d.Key(), Body: body, Signature: base64.StdEncoding.EncodeToString(sig)}
}

// Prove answers a registration whose guard's share is guardShare, knowing
// password. body makes the answer's body from the device's own share. It also
// returns the confirmation the guard must give.
func (d *Device) Prove(statement string, guardShare []byte, password string, body func(share string) string) (a signed.Answer, guard []byte) {
	curve := elliptic.P256()
	raw, err := hkdf.Key(sha256.New, []byte(password), nil, "foci-pake-v1", 48)
	if err != nil {
		d.t.Fatal(err)
	}
	w := new(big.Int).Mod(new(big.Int).SetBytes(raw), curve.Params().N)
	x, err := rand.Int(rand.Reader, curve.Params().N)
	if err != nil {
		d.t.Fatal(err)
	}
	constant := func(s string) (*big.Int, *big.Int) {
		b, _ := hex.DecodeString(s)
		return elliptic.UnmarshalCompressed(curve, b)
	}
	enc := func(x, y *big.Int) []byte {
		b := make([]byte, 65)
		b[0] = 4
		x.FillBytes(b[1:33])
		y.FillBytes(b[33:])
		return b
	}
	//nolint:staticcheck // SPAKE2 adds points, which crypto/ecdh cannot
	mul, add, mulBase := curve.ScalarMult, curve.Add, curve.ScalarBaseMult
	mx, my := constant("02886e2f97ace46e55ba9dd7242579f2993b64e16ef3dcab95afd497333d8fa12f")
	mx, my = mul(mx, my, w.Bytes())
	xx, xy := mulBase(x.Bytes())
	share := enc(add(mx, my, xx, xy))
	nx, ny := constant("03d8bbd6c639c62937b04d997f38c3770719c629d7014d49a24b4f98baa1292b49")
	nx, ny = mul(nx, ny, w.Bytes())
	kx, ky := add(new(big.Int).SetBytes(guardShare[1:33]), new(big.Int).SetBytes(guardShare[33:]), nx, new(big.Int).Sub(curve.Params().P, ny))
	kx, ky = mul(kx, ky, x.Bytes())

	a = d.Sign(statement, body(base64.StdEncoding.EncodeToString(share)))
	var tt bytes.Buffer
	for _, part := range [][]byte{[]byte("foci device"), []byte("foci guard"), share, guardShare, enc(kx, ky), w.FillBytes(make([]byte, 32))} {
		_ = binary.Write(&tt, binary.LittleEndian, uint64(len(part)))
		tt.Write(part)
	}
	sum := sha256.Sum256(tt.Bytes())
	keys, err := hkdf.Key(sha256.New, sum[16:], nil, "ConfirmationKeys"+string(signed.Bound(statement, a)), 32)
	if err != nil {
		d.t.Fatal(err)
	}
	mac := func(key []byte) []byte {
		m := hmac.New(sha256.New, key)
		m.Write(tt.Bytes())
		return m.Sum(nil)
	}
	a.Confirm = base64.StdEncoding.EncodeToString(mac(keys[:16]))
	return a, mac(keys[16:])
}

// Seal encrypts plain for the guard whose public key is to.
func Seal(t testing.TB, to *ecdh.PublicKey, statement string, plain []byte) string {
	t.Helper()
	check := func(err error) {
		if err != nil {
			t.Helper()
			t.Fatal(err)
		}
	}
	e, err := ecdh.P256().GenerateKey(rand.Reader)
	check(err)
	shared, err := e.ECDH(to)
	check(err)
	key, err := hkdf.Key(sha256.New, shared, nil, signed.SealInfo+string(e.PublicKey().Bytes())+string(to.Bytes()), 32)
	check(err)
	block, err := aes.NewCipher(key)
	check(err)
	box, err := cipher.NewGCM(block)
	check(err)
	nonce := make([]byte, box.NonceSize())
	//nolint:gosec // G407: the key is used once
	return base64.StdEncoding.EncodeToString(box.Seal(e.PublicKey().Bytes(), nonce, plain, []byte(statement)))
}
