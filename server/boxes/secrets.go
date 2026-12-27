package boxes

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
)

// secrets.go: values in the secrets table are encrypted with AES-256-GCM using SECRETS_KEY (32 bytes, base64); the nonce is the first 12 bytes of the ciphertext.

var SecretNameRe = regexp.MustCompile(`^[A-Z][A-Z0-9_]{0,127}$`)

type Cipher struct {
	aead cipher.AEAD
}

func NewCipher(keyBase64 string) (*Cipher, error) {
	key, err := base64.StdEncoding.DecodeString(keyBase64)
	if err != nil {
		key, err = base64.RawStdEncoding.DecodeString(keyBase64)
	}
	if err != nil {
		return nil, fmt.Errorf("SECRETS_KEY is not base64: %w", err)
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("SECRETS_KEY must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &Cipher{aead: aead}, nil
}

func (c *Cipher) Encrypt(plaintext string) ([]byte, error) {
	nonce := make([]byte, c.aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, err
	}
	return c.aead.Seal(nonce, nonce, []byte(plaintext), nil), nil
}

func (c *Cipher) Decrypt(ciphertext []byte) (string, error) {
	n := c.aead.NonceSize()
	if len(ciphertext) < n+c.aead.Overhead() {
		return "", errors.New("ciphertext too short")
	}
	out, err := c.aead.Open(nil, ciphertext[:n], ciphertext[n:], nil)
	if err != nil {
		return "", errors.New("ciphertext does not authenticate")
	}
	return string(out), nil
}
