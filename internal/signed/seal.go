package signed

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/sha256"
	"encoding/base64"
	"errors"
)

// seal.go opens what a device encrypted for the guard, so that a relay cannot
// read it. The box is an ephemeral P-256 key and AES-256-GCM output. The key is
// used once, so the nonce is all zero. The statement is the associated data: a
// box opens only with the statement it answers.

// SealInfo starts the HKDF info of a box; the ephemeral and the guard's public
// key follow.
const SealInfo = "foci-seal-v1\n"

// pointLen is the length of an uncompressed P-256 point.
const pointLen = 65

// Open returns what a device sealed for key.
func Open(key *ecdh.PrivateKey, statement, sealed string) ([]byte, error) {
	bad := errors.New("the entered values could not be opened")
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < pointLen {
		return nil, bad
	}
	e, err := ecdh.P256().NewPublicKey(raw[:pointLen])
	if err != nil {
		return nil, bad
	}
	shared, err := key.ECDH(e)
	if err != nil {
		return nil, bad
	}
	k, err := hkdf.Key(sha256.New, shared, nil, SealInfo+string(e.Bytes())+string(key.PublicKey().Bytes()), 32)
	if err != nil {
		return nil, err
	}
	block, err := aes.NewCipher(k)
	if err != nil {
		return nil, err
	}
	box, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	plain, err := box.Open(nil, make([]byte, box.NonceSize()), raw[pointLen:], []byte(statement))
	if err != nil {
		return nil, bad
	}
	return plain, nil
}
