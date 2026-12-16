// Package vault encrypts app secrets at rest with envelope encryption, the
// scheme cloud key services use (AWS KMS, Google Cloud KMS):
//
//   - each app has its own random data key, which encrypts that app's values;
//   - a single master key encrypts ("wraps") the data keys.
//
// Rotating the master key re-wraps a few small keys instead of re-encrypting
// every secret, and one app's data key never decrypts another app's values.
// Everything is AES-256-GCM, which also authenticates: a tampered ciphertext
// fails to open. Each ciphertext is bound to where it belongs through the
// additional authenticated data (the app, and for values the secret's name),
// so a ciphertext copied to another app or name is rejected too.
package vault

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// ErrDecrypt hides why decryption failed (wrong key, tampering, wrong place).
var ErrDecrypt = errors.New("vault: cannot decrypt")

// Vault holds the master key.
type Vault struct{ master cipher.AEAD }

// New returns a vault for a 32-byte master key.
func New(masterKey []byte) (*Vault, error) {
	aead, err := newAEAD(masterKey)
	if err != nil {
		return nil, err
	}
	return &Vault{master: aead}, nil
}

func newAEAD(key []byte) (cipher.AEAD, error) {
	if len(key) != 32 {
		return nil, fmt.Errorf("vault: key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// seal returns base64(nonce || ciphertext). Nonces are random: with 96-bit
// nonces that is safe far beyond the number of secrets Haven will store.
func seal(aead cipher.AEAD, plaintext, aad []byte) string {
	nonce := make([]byte, aead.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		panic(err)
	}
	return base64.StdEncoding.EncodeToString(aead.Seal(nonce, nonce, plaintext, aad))
}

func open(aead cipher.AEAD, sealed string, aad []byte) ([]byte, error) {
	raw, err := base64.StdEncoding.DecodeString(sealed)
	if err != nil || len(raw) < aead.NonceSize()+aead.Overhead() {
		return nil, ErrDecrypt
	}
	out, err := aead.Open(nil, raw[:aead.NonceSize()], raw[aead.NonceSize():], aad)
	if err != nil {
		return nil, ErrDecrypt
	}
	return out, nil
}

// NewAppKey makes a data key for app and returns it wrapped by the master key.
func (v *Vault) NewAppKey(app string) string {
	dk := make([]byte, 32)
	if _, err := rand.Read(dk); err != nil {
		panic(err)
	}
	return seal(v.master, dk, []byte("app-key\x00"+app))
}

// AppKey unwraps an app's data key.
func (v *Vault) AppKey(app, wrapped string) (*AppKey, error) {
	dk, err := open(v.master, wrapped, []byte("app-key\x00"+app))
	if err != nil {
		return nil, err
	}
	aead, err := newAEAD(dk)
	if err != nil {
		return nil, err
	}
	return &AppKey{app: app, aead: aead}, nil
}

// Rewrap moves a wrapped data key from this vault's master key to next's.
func (v *Vault) Rewrap(app, wrapped string, next *Vault) (string, error) {
	dk, err := open(v.master, wrapped, []byte("app-key\x00"+app))
	if err != nil {
		return "", err
	}
	return seal(next.master, dk, []byte("app-key\x00"+app)), nil
}

// AppKey encrypts and decrypts one app's values.
type AppKey struct {
	app  string
	aead cipher.AEAD
}

func (k *AppKey) aad(name string) []byte { return []byte("value\x00" + k.app + "\x00" + name) }

// Seal encrypts value for the secret called name.
func (k *AppKey) Seal(name, value string) string { return seal(k.aead, []byte(value), k.aad(name)) }

// Open decrypts the secret called name.
func (k *AppKey) Open(name, sealed string) (string, error) {
	b, err := open(k.aead, sealed, k.aad(name))
	return string(b), err
}

// ---- names and limits

var nameRE = regexp.MustCompile(`^[A-Z_][A-Z0-9_]{0,63}$`)

// reservedNames are set by Haven or the system and cannot be overridden.
var reservedNames = map[string]bool{"PORT": true, "PATH": true, "HOME": true, "USER": true, "LANG": true,
	"TMPDIR": true, "SSL_CERT_FILE": true, "PYTHONUNBUFFERED": true, "LD_PRELOAD": true, "LD_LIBRARY_PATH": true,
	"PYTHONPATH": true, "NODE_OPTIONS": true}

// Limits per app.
const (
	MaxValueBytes = 32 << 10
	MaxSecrets    = 100
)

// ValidName checks a secret's name: an environment variable name, not one
// Haven or the system relies on.
func ValidName(name string) error {
	switch {
	case !nameRE.MatchString(name):
		return fmt.Errorf("secret name %q must be UPPER_CASE letters, digits and _ (like DATABASE_PASSWORD)", name)
	case reservedNames[name] || strings.HasPrefix(name, "HAVEN_"):
		return fmt.Errorf("secret name %q is reserved", name)
	}
	return nil
}
