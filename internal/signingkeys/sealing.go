package signingkeys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"
)

// KeySize is the sealing key's size: AES-256.
const KeySize = 32

// ErrUnsealable is a sealed value the sealing key does not open: another
// sealing key sealed it, or it was changed.
var ErrUnsealable = errors.New("the sealing key does not open the sealed value")

// Sealer seals values at rest with AES-256-GCM under the sealing key
// (QITS_RELEASE_SEALING_KEY), each with a fresh 12-byte nonce, which leads
// the sealed value. The purpose is authenticated with the value, so a value
// sealed for one column does not open in another.
type Sealer struct {
	aead cipher.AEAD
}

// NewSealer is a Sealer under key, which must be KeySize bytes.
func NewSealer(key []byte) (*Sealer, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("the sealing key has %d bytes, not %d", len(key), KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Sealer{aead: aead}, nil
}

// Seal is plain sealed for purpose: the nonce, then the ciphertext and tag.
func (s *Sealer) Seal(purpose string, plain []byte) ([]byte, error) {
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return s.aead.Seal(nonce, nonce, plain, []byte(purpose)), nil
}

// Open is the plain value Seal sealed for purpose, or ErrUnsealable.
func (s *Sealer) Open(purpose string, sealed []byte) ([]byte, error) {
	n := s.aead.NonceSize()
	if len(sealed) < n+s.aead.Overhead() {
		return nil, ErrUnsealable
	}
	plain, err := s.aead.Open(nil, sealed[:n], sealed[n:], []byte(purpose))
	if err != nil {
		return nil, ErrUnsealable
	}
	return plain, nil
}
