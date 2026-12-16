// Package auth holds Haven's login building blocks: signed session tokens and
// one-time codes, the platform's shared secrets, and an OpenID Connect client
// (sign in with Google or any standard provider).
package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"time"
)

// Token kinds. The kind is inside the signed payload, so a token minted for
// one purpose cannot be replayed as another.
const (
	KindSession = "session" // a signed-in browser, for one host
	KindCode    = "code"    // a one-time code that carries a login to an app's host
)

// Claims is what a token says. Audience is the hostname the token is for:
// a session for notes.localhost is useless on wiki.localhost.
type Claims struct {
	Kind     string `json:"kind"`
	Email    string `json:"email"`
	Audience string `json:"aud"`
	Expires  int64  `json:"exp"`
	Nonce    string `json:"nonce,omitempty"`
}

// ErrInvalid covers every way a token can be bad; callers learn nothing more
// specific (and neither does an attacker probing them).
var ErrInvalid = errors.New("auth: invalid or expired token")

var b64 = base64.RawURLEncoding

// Sign returns "payload.signature", both base64url, signed with HMAC-SHA256.
func Sign(key []byte, c Claims) string {
	payload, _ := json.Marshal(c)
	p := b64.EncodeToString(payload)
	return p + "." + b64.EncodeToString(mac(key, p))
}

// Verify checks the signature, kind, audience and expiry.
func Verify(key []byte, token, kind, audience string, now time.Time) (Claims, error) {
	p, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 4096 {
		return Claims{}, ErrInvalid
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, p)) { // constant-time compare
		return Claims{}, ErrInvalid
	}
	raw, err := b64.DecodeString(p)
	if err != nil {
		return Claims{}, ErrInvalid
	}
	var c Claims
	if json.Unmarshal(raw, &c) != nil || c.Kind != kind || c.Audience != audience ||
		c.Email == "" || now.Unix() >= c.Expires {
		return Claims{}, ErrInvalid
	}
	return c, nil
}

func mac(key []byte, payload string) []byte {
	h := hmac.New(sha256.New, key)
	h.Write([]byte(payload))
	return h.Sum(nil)
}

// RandomString returns n random bytes as base64url.
func RandomString(n int) string {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err) // the OS random source failing is not recoverable
	}
	return b64.EncodeToString(b)
}

// Nonces remembers one-time codes that were used, until they expire, so a
// code intercepted on its way (browser history, a proxy log) cannot be used
// a second time.
type Nonces struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

// NewNonces returns an empty set.
func NewNonces() *Nonces { return &Nonces{seen: map[string]time.Time{}} }

// Use records nonce and reports whether this is its first use.
func (n *Nonces) Use(nonce string, expires, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	for k, exp := range n.seen { // codes live a minute, so this stays small
		if now.After(exp) {
			delete(n.seen, k)
		}
	}
	if _, used := n.seen[nonce]; used || nonce == "" {
		return false
	}
	n.seen[nonce] = expires
	return true
}

// SignValue signs any JSON value with a kind and an expiry, for state that
// must survive a redirect round trip (the OIDC state cookie, form tokens).
func SignValue(key []byte, kind string, v any, expires time.Time) string {
	body, _ := json.Marshal(struct {
		Kind    string `json:"kind"`
		Expires int64  `json:"exp"`
		Value   any    `json:"v"`
	}{kind, expires.Unix(), v})
	p := b64.EncodeToString(body)
	return p + "." + b64.EncodeToString(mac(key, p))
}

// VerifyValue checks a SignValue token and decodes its value into v.
func VerifyValue(key []byte, token, kind string, v any, now time.Time) error {
	p, sig, ok := strings.Cut(token, ".")
	if !ok || len(token) > 8192 {
		return ErrInvalid
	}
	got, err := b64.DecodeString(sig)
	if err != nil || !hmac.Equal(got, mac(key, p)) {
		return ErrInvalid
	}
	raw, err := b64.DecodeString(p)
	if err != nil {
		return ErrInvalid
	}
	var env struct {
		Kind    string          `json:"kind"`
		Expires int64           `json:"exp"`
		Value   json.RawMessage `json:"v"`
	}
	if json.Unmarshal(raw, &env) != nil || env.Kind != kind || now.Unix() >= env.Expires {
		return ErrInvalid
	}
	if json.Unmarshal(env.Value, v) != nil {
		return ErrInvalid
	}
	return nil
}
