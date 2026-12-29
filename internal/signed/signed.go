// Package signed is the cryptography of an approval that the user's own device
// signs (#3583, docs/BITWARDEN.md "Signed approvals").
//
// Two ends trust each other: the process that guards something (today
// foci-bitwarden) and an app with a key in its secure hardware. All that is
// between them, the gateway included, is a relay an agent may control. The
// guard writes a statement, the app shows and signs it, the guard checks it.
//
// The Kotlin side is foci-client's data/approval. testdata/vectors.json holds
// the values both sides are tested with.
package signed

import (
	"crypto/ecdh"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
)

// Answer is what a device sends for a statement. Key and Signature are
// standard base64.
type Answer struct {
	Key       string `json:"key"`  // the device's public key: P-256, uncompressed SEC1
	Body      string `json:"body"` // JSON: what the user decided or entered
	Signature string `json:"signature"`
	// Confirm proves the shared password, in a registration only (Pake).
	Confirm string `json:"confirm,omitempty"`
}

// domain keeps a signature from being good for anything else.
const domain = "foci-signed-approval-v1\n"

// message is what is signed. The length keeps a text from moving between
// statement and body.
func message(statement, body string) []byte {
	b := binary.BigEndian.AppendUint64([]byte(domain), uint64(len(statement)))
	return append(append(b, statement...), body...)
}

// ErrSignature says that the answer is not signed for the statement.
var ErrSignature = errors.New("the signature is not right for this request")

// Verify checks that a signed statement and its own body. Whether a.Key may
// decide is the caller's question.
func (a Answer) Verify(statement string) error {
	raw, err := base64.StdEncoding.DecodeString(a.Key)
	if err != nil {
		return ErrSignature
	}
	key, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), raw)
	if err != nil {
		return ErrSignature
	}
	sig, err := base64.StdEncoding.DecodeString(a.Signature)
	sum := sha256.Sum256(message(statement, a.Body))
	if err != nil || !ecdsa.VerifyASN1(key, sum[:], sig) {
		return ErrSignature
	}
	return nil
}

// KeyID is the short name of a public key as Answer.Key has it. It is "" for a
// text that is no such key.
func KeyID(key string) string {
	raw, err := base64.StdEncoding.DecodeString(key)
	if err != nil {
		return ""
	}
	if _, err := ecdh.P256().NewPublicKey(raw); err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}
