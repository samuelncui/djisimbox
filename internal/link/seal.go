package link

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"strings"
)

// Key is the secret that both ends share. Whoever forwards the connections, such as a relay or a CDN that ends
// their TLS, sees only what is sealed with keys made from it.
type Key [32]byte

// NewKey makes a random key.
func NewKey() Key {
	var k Key
	_, _ = rand.Read(k[:]) // Never fails.
	return k
}

// ParseKey reads what String wrote. Its error does not quote the text.
func ParseKey(text string) (Key, error) {
	var k Key
	raw, err := base64.StdEncoding.DecodeString(strings.TrimSpace(text))
	if err != nil || len(raw) != len(k) {
		return k, errors.New("the link key must be 32 bytes in base64, as openssl rand -base64 32 writes them")
	}
	copy(k[:], raw)
	return k, nil
}

func (k Key) String() string { return base64.StdEncoding.EncodeToString(k[:]) }

// identity names one run of the program at one end. Keys are made from those of both ends, so nothing recorded
// from an earlier run means anything to a later one.
type identity [16]byte

func newIdentity() identity {
	var id identity
	_, _ = rand.Read(id[:])
	return id
}

// cipherFor makes the cipher for one purpose. The purpose and the identities bind it to a direction and a session.
func (k Key) cipherFor(purpose string, ids ...identity) cipher.AEAD {
	info := []byte(purpose)
	for _, id := range ids {
		info = append(info, id[:]...)
	}

	// These fail only for sizes that are not used here.
	secret, err := hkdf.Key(sha256.New, k[:], nil, string(info), 32)
	if err != nil {
		panic(err)
	}
	block, err := aes.NewCipher(secret)
	if err != nil {
		panic(err)
	}
	aead, err := cipher.NewGCMWithRandomNonce(block)
	if err != nil {
		panic(err)
	}
	return aead
}
