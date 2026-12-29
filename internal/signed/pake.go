package signed

import (
	"bytes"
	"crypto/ecdh"
	"crypto/elliptic"
	"crypto/hkdf"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"math/big"
)

// pake.go is SPAKE2 (RFC 9382), suite P256-SHA256-HKDF-HMAC: both sides show
// that they have the same password, and a relay between them learns nothing it
// can try passwords on. The device is A, the guard is B.

const (
	pakeDevice = "foci device"
	pakeGuard  = "foci guard"
)

var (
	curve = elliptic.P256()
	order = curve.Params().N
	// The suite's constants M and N (RFC 9382, section 6).
	pakeM = constant("02886e2f97ace46e55ba9dd7242579f2993b64e16ef3dcab95afd497333d8fa12f")
	pakeN = constant("03d8bbd6c639c62937b04d997f38c3770719c629d7014d49a24b4f98baa1292b49")
)

type point struct{ x, y *big.Int }

func constant(s string) point {
	b, _ := hex.DecodeString(s)
	x, y := elliptic.UnmarshalCompressed(curve, b)
	return point{x, y}
}

// parsePoint reads an uncompressed point and checks that it is on the curve.
func parsePoint(b []byte) (point, error) {
	if _, err := ecdh.P256().NewPublicKey(b); err != nil {
		return point{}, errors.New("not a point of the curve")
	}
	return point{new(big.Int).SetBytes(b[1:33]), new(big.Int).SetBytes(b[33:])}, nil
}

func (p point) bytes() []byte {
	b := make([]byte, pointLen)
	b[0] = 4
	p.x.FillBytes(b[1:33])
	p.y.FillBytes(b[33:])
	return b
}

func (p point) times(k *big.Int) point {
	x, y := curve.ScalarMult(p.x, p.y, k.Bytes()) //nolint:staticcheck // crypto/ecdh cannot add points, which SPAKE2 needs; p is checked to be on the curve
	return point{x, y}
}

func (p point) plus(q point) point {
	x, y := curve.Add(p.x, p.y, q.x, q.y) //nolint:staticcheck // as in times
	return point{x, y}
}

func (p point) minus(q point) point {
	return p.plus(point{q.x, new(big.Int).Sub(curve.Params().P, q.y)})
}

func base(k *big.Int) point {
	x, y := curve.ScalarBaseMult(k.Bytes()) //nolint:staticcheck // as in times
	return point{x, y}
}

// passwordScalar is the number both sides make from the password. No slow
// hash: nothing on the wire can be tested against it.
func passwordScalar(password string) (*big.Int, error) {
	b, err := hkdf.Key(sha256.New, []byte(password), nil, "foci-pake-v1", 48)
	if err != nil {
		return nil, err
	}
	return new(big.Int).Mod(new(big.Int).SetBytes(b), order), nil
}

// Pake is the guard's side of one attempt.
type Pake struct {
	device, guard string // names of the two sides
	w, y          *big.Int
	share         point
}

// NewPake starts an attempt for password.
func NewPake(password string) (*Pake, error) {
	w, err := passwordScalar(password)
	if err != nil {
		return nil, err
	}
	y, err := randomScalar()
	if err != nil {
		return nil, err
	}
	return newPake(pakeDevice, pakeGuard, w, y), nil
}

func newPake(device, guard string, w, y *big.Int) *Pake {
	return &Pake{device: device, guard: guard, w: w, y: y, share: pakeN.times(w).plus(base(y))}
}

func randomScalar() (*big.Int, error) {
	k, err := rand.Int(rand.Reader, new(big.Int).Sub(order, big.NewInt(1)))
	if err != nil {
		return nil, err
	}
	return k.Add(k, big.NewInt(1)), nil
}

// Share is what the device needs from this side.
func (p *Pake) Share() []byte { return p.share.bytes() }

// ErrPassword says that the other side does not have the same password.
var ErrPassword = errors.New("the password is not the same")

// Finish checks the device's share and confirmation, which both cover bound:
// text that must reach the guard unchanged. It returns this side's own
// confirmation. A Pake is good for one Finish.
func (p *Pake) Finish(deviceShare, confirm, bound []byte) ([]byte, error) {
	a, err := parsePoint(deviceShare)
	if err != nil {
		return nil, ErrPassword
	}
	k := a.minus(pakeM.times(p.w)).times(p.y)
	if k.x.Sign() == 0 && k.y.Sign() == 0 {
		return nil, ErrPassword
	}
	keys, err := p.confirmations(a, k, bound)
	if err != nil {
		return nil, err
	}
	if !hmac.Equal(keys.device, confirm) {
		return nil, ErrPassword
	}
	return keys.guard, nil
}

type pakeConfirmations struct{ device, guard []byte }

func (p *Pake) confirmations(a, k point, bound []byte) (pakeConfirmations, error) {
	var tt bytes.Buffer
	for _, part := range [][]byte{[]byte(p.device), []byte(p.guard), a.bytes(), p.share.bytes(), k.bytes(), p.w.FillBytes(make([]byte, 32))} {
		_ = binary.Write(&tt, binary.LittleEndian, uint64(len(part))) // to memory: cannot fail
		tt.Write(part)
	}
	sum := sha256.Sum256(tt.Bytes())
	keys, err := hkdf.Key(sha256.New, sum[16:], nil, "ConfirmationKeys"+string(bound), 32)
	if err != nil {
		return pakeConfirmations{}, err
	}
	mac := func(key []byte) []byte {
		m := hmac.New(sha256.New, key)
		m.Write(tt.Bytes())
		return m.Sum(nil)
	}
	return pakeConfirmations{device: mac(keys[:16]), guard: mac(keys[16:])}, nil
}

// Bound is the text a registration's confirmations cover: the statement, the
// device's key and its body.
func Bound(statement string, a Answer) []byte {
	sum := sha256.Sum256(append(message(statement, a.Body), a.Key...))
	return sum[:]
}
