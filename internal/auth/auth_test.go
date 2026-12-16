package auth

import (
	"context"
	"crypto"
	"crypto/hmac"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---- signed tokens

func TestSignVerify(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	now := time.Now()
	c := Claims{Kind: KindSession, Email: "sam@x.com", Audience: "notes.localhost", Expires: now.Add(time.Hour).Unix()}
	tok := Sign(key, c)

	if got, err := Verify(key, tok, KindSession, "notes.localhost", now); err != nil || got.Email != "sam@x.com" {
		t.Fatalf("valid token: %v %v", got, err)
	}
	bad := map[string]func() (string, string, string, []byte, time.Time){
		"other host": func() (string, string, string, []byte, time.Time) {
			return tok, KindSession, "wiki.localhost", key, now
		},
		"other kind": func() (string, string, string, []byte, time.Time) { return tok, KindCode, "notes.localhost", key, now },
		"expired": func() (string, string, string, []byte, time.Time) {
			return tok, KindSession, "notes.localhost", key, now.Add(2 * time.Hour)
		},
		"other key": func() (string, string, string, []byte, time.Time) {
			return tok, KindSession, "notes.localhost", []byte(strings.Repeat("z", 32)), now
		},
		"no dot": func() (string, string, string, []byte, time.Time) {
			return "abc", KindSession, "notes.localhost", key, now
		},
		"empty": func() (string, string, string, []byte, time.Time) {
			return "", KindSession, "notes.localhost", key, now
		},
	}
	for name, f := range bad {
		tk, kind, aud, k, at := f()
		if _, err := Verify(k, tk, kind, aud, at); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	// Change the email in the payload but keep the old signature.
	p, sig, _ := strings.Cut(tok, ".")
	raw, _ := b64.DecodeString(p)
	forged := b64.EncodeToString([]byte(strings.Replace(string(raw), "sam@x.com", "boss@x.com", 1))) + "." + sig
	if _, err := Verify(key, forged, KindSession, "notes.localhost", now); err == nil {
		t.Error("tampered payload accepted")
	}
}

func TestNoncesSingleUse(t *testing.T) {
	n := NewNonces()
	now := time.Now()
	if !n.Use("abc", now.Add(time.Minute), now) {
		t.Fatal("first use refused")
	}
	if n.Use("abc", now.Add(time.Minute), now) {
		t.Fatal("second use accepted")
	}
	if n.Use("", now.Add(time.Minute), now) {
		t.Fatal("empty nonce accepted")
	}
	n.Use("old", now.Add(-time.Second), now)
	n.Use("x", now.Add(time.Minute), now) // triggers pruning
	if _, still := n.seen["old"]; still {
		t.Error("expired nonce not pruned")
	}
}

func TestSecretsFile(t *testing.T) {
	dir := t.TempDir()
	s1, err := LoadOrCreateSecrets(dir)
	if err != nil {
		t.Fatal(err)
	}
	s2, err := LoadOrCreateSecrets(dir)
	if err != nil || string(s1.SessionKey) != string(s2.SessionKey) || s1.InternalToken != s2.InternalToken {
		t.Fatal("second load did not return the same secrets")
	}
	st, _ := os.Stat(filepath.Join(dir, secretsFile))
	if st.Mode().Perm() != 0o600 {
		t.Errorf("mode %v, want 0600", st.Mode().Perm())
	}
	os.Chmod(filepath.Join(dir, secretsFile), 0o644)
	if _, err := LoadSecrets(dir); err == nil || !strings.Contains(err.Error(), "readable by other users") {
		t.Errorf("world-readable secrets accepted: %v", err)
	}
}

// ---- OIDC against a fake provider

type fakeIdP struct {
	srv     *httptest.Server
	mu      sync.Mutex
	keys    map[string]*rsa.PrivateKey // published, by kid
	signKid string
	// last authorization request, and the ID token the token endpoint returns
	lastChallenge string
	idToken       string
	jwksFetches   int
}

func newIdP(t *testing.T) *fakeIdP {
	t.Helper()
	f := &fakeIdP{keys: map[string]*rsa.PrivateKey{}}
	f.rotate(t, "k1")
	mux := http.NewServeMux()
	mux.HandleFunc("/.well-known/openid-configuration", func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{
			"issuer": f.srv.URL, "authorization_endpoint": f.srv.URL + "/auth",
			"token_endpoint": f.srv.URL + "/token", "jwks_uri": f.srv.URL + "/jwks",
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.jwksFetches++
		var keys []map[string]string
		for kid, k := range f.keys {
			keys = append(keys, map[string]string{"kty": "RSA", "kid": kid, "use": "sig",
				"n": b64.EncodeToString(k.N.Bytes()), "e": b64.EncodeToString(big.NewInt(int64(k.E)).Bytes())})
		}
		json.NewEncoder(w).Encode(map[string]any{"keys": keys})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		sum := sha256.Sum256([]byte(r.Form.Get("code_verifier")))
		if r.Form.Get("code") != "good-code" || b64.EncodeToString(sum[:]) != f.lastChallenge {
			w.WriteHeader(http.StatusBadRequest)
			json.NewEncoder(w).Encode(map[string]string{"error": "invalid_grant"})
			return
		}
		json.NewEncoder(w).Encode(map[string]string{"id_token": f.idToken, "token_type": "Bearer"})
	})
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeIdP) rotate(t *testing.T, kid string) {
	k, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.keys[kid] = k
	f.signKid = kid
	f.mu.Unlock()
}

// jwt builds a token; mutate can change header or claims before signing.
func (f *fakeIdP) jwt(t *testing.T, claims map[string]any, header map[string]any) string {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	if header == nil {
		header = map[string]any{"alg": "RS256", "kid": f.signKid}
	}
	h, _ := json.Marshal(header)
	c, _ := json.Marshal(claims)
	signing := b64.EncodeToString(h) + "." + b64.EncodeToString(c)
	digest := sha256.Sum256([]byte(signing))
	sig, err := rsa.SignPKCS1v15(rand.Reader, f.keys[f.signKid], crypto.SHA256, digest[:])
	if err != nil {
		t.Fatal(err)
	}
	return signing + "." + b64.EncodeToString(sig)
}

func (f *fakeIdP) claims(nonce string) map[string]any {
	now := time.Now()
	return map[string]any{"iss": f.srv.URL, "aud": "haven-client", "sub": "123", "nonce": nonce,
		"email": "Kay@Example.com", "email_verified": true, "iat": now.Unix(), "exp": now.Add(time.Hour).Unix()}
}

func discover(t *testing.T, f *fakeIdP) *OIDC {
	t.Helper()
	o, err := Discover(context.Background(), f.srv.URL, "haven-client", "secret", "http://login.localhost:8080/oidc/callback")
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func TestOIDCFullFlow(t *testing.T) {
	f := newIdP(t)
	o := discover(t, f)
	verifier, challenge := PKCE()
	u, _ := url.Parse(o.AuthURL("st", "nonce-1", challenge))
	q := u.Query()
	for k, want := range map[string]string{"response_type": "code", "client_id": "haven-client", "state": "st",
		"nonce": "nonce-1", "code_challenge_method": "S256", "scope": "openid email"} {
		if q.Get(k) != want {
			t.Errorf("auth URL %s = %q, want %q", k, q.Get(k), want)
		}
	}
	f.mu.Lock()
	f.lastChallenge = q.Get("code_challenge")
	f.mu.Unlock()
	f.idToken = f.jwt(t, f.claims("nonce-1"), nil)

	if _, err := o.Exchange(context.Background(), "good-code", "wrong-verifier"); err == nil {
		t.Fatal("exchange worked without the right PKCE verifier")
	}
	raw, err := o.Exchange(context.Background(), "good-code", verifier)
	if err != nil {
		t.Fatal(err)
	}
	email, err := o.VerifyIDToken(context.Background(), raw, "nonce-1")
	if err != nil || email != "kay@example.com" {
		t.Fatalf("verify: %q %v", email, err)
	}
}

func TestOIDCRejectsBadTokens(t *testing.T) {
	f := newIdP(t)
	o := discover(t, f)
	good := f.claims("n")
	with := func(k string, v any) map[string]any {
		c := map[string]any{}
		for kk, vv := range good {
			c[kk] = vv
		}
		if v == nil {
			delete(c, k)
		} else {
			c[k] = v
		}
		return c
	}
	// HS256 "signed" with the provider's public key: the algorithm-confusion attack.
	f.mu.Lock()
	pubDER, _ := x509.MarshalPKIXPublicKey(&f.keys["k1"].PublicKey)
	f.mu.Unlock()
	hsHeader, _ := json.Marshal(map[string]any{"alg": "HS256", "kid": "k1"})
	hsBody, _ := json.Marshal(good)
	hsSigning := b64.EncodeToString(hsHeader) + "." + b64.EncodeToString(hsBody)
	h := hmac.New(sha256.New, pubDER)
	h.Write([]byte(hsSigning))
	hsToken := hsSigning + "." + b64.EncodeToString(h.Sum(nil))

	noneHeader, _ := json.Marshal(map[string]any{"alg": "none"})
	noneToken := b64.EncodeToString(noneHeader) + "." + b64.EncodeToString(hsBody) + "."

	valid := f.jwt(t, good, nil)
	vp := strings.Split(valid, ".")
	tamperedClaims, _ := json.Marshal(with("email", "boss@example.com"))
	tampered := vp[0] + "." + b64.EncodeToString(tamperedClaims) + "." + vp[2]

	cases := map[string]string{
		"alg none":             noneToken,
		"alg HS256 confusion":  hsToken,
		"tampered claims":      tampered,
		"other audience":       f.jwt(t, with("aud", "someone-else"), nil),
		"multi-aud, azp other": f.jwt(t, with("aud", []string{"haven-client", "x"}), nil),
		"other issuer":         f.jwt(t, with("iss", "https://evil.example"), nil),
		"expired":              f.jwt(t, with("exp", time.Now().Add(-time.Hour).Unix()), nil),
		"issued in future":     f.jwt(t, with("iat", time.Now().Add(time.Hour).Unix()), nil),
		"wrong nonce":          f.jwt(t, with("nonce", "other"), nil),
		"email not verified":   f.jwt(t, with("email_verified", false), nil),
		"no email":             f.jwt(t, with("email", nil), nil),
		"unknown key id":       f.jwt(t, good, map[string]any{"alg": "RS256", "kid": "nope"}),
		"not a JWT":            "abc.def",
	}
	for name, tok := range cases {
		email, err := o.VerifyIDToken(context.Background(), tok, "n")
		t.Logf("%-22s -> %v", name, err)
		if err == nil {
			t.Errorf("%s: accepted (email %q)", name, email)
		}
	}
	if _, err := o.VerifyIDToken(context.Background(), valid, "n"); err != nil {
		t.Errorf("valid token refused: %v", err)
	}
	if _, err := o.VerifyIDToken(context.Background(), f.jwt(t, with("aud", []string{"haven-client"}), nil), "n"); err != nil {
		t.Errorf("single-element aud list refused: %v", err)
	}
	if _, err := o.VerifyIDToken(context.Background(), f.jwt(t, with("email_verified", "true"), nil), "n"); err != nil {
		t.Errorf("email_verified as string refused: %v", err)
	}
}

func TestOIDCKeyRotation(t *testing.T) {
	f := newIdP(t)
	o := discover(t, f)
	clock := time.Now()
	o.now = func() time.Time { return clock }
	if _, err := o.VerifyIDToken(context.Background(), f.jwt(t, f.claims("n"), nil), "n"); err != nil {
		t.Fatal(err)
	}
	f.rotate(t, "k2") // provider starts signing with a new key
	clock = clock.Add(2 * time.Minute)
	if _, err := o.VerifyIDToken(context.Background(), f.jwt(t, f.claims("n"), nil), "n"); err != nil {
		t.Fatalf("token signed with the rotated key: %v", err)
	}
	// An attacker sending made-up key IDs must not make us hammer the provider.
	before := f.jwksFetches
	for i := 0; i < 20; i++ {
		o.VerifyIDToken(context.Background(), f.jwt(t, f.claims("n"), map[string]any{"alg": "RS256", "kid": "bogus"}), "n")
	}
	if f.jwksFetches-before > 1 {
		t.Errorf("unknown key IDs caused %d key fetches", f.jwksFetches-before)
	}
}

func TestDiscoveryIssuerMismatch(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		json.NewEncoder(w).Encode(map[string]string{"issuer": "https://accounts.google.com",
			"authorization_endpoint": "x", "token_endpoint": "x", "jwks_uri": "x"})
	}))
	defer srv.Close()
	if _, err := Discover(context.Background(), srv.URL, "c", "s", "r"); err == nil {
		t.Fatal("accepted a discovery document naming another issuer")
	}
}

func TestSignValue(t *testing.T) {
	key := []byte(strings.Repeat("k", 32))
	now := time.Now()
	type st struct{ Return, Verifier string }
	tok := SignValue(key, "oidc", st{"http://notes.localhost:8080/", "v"}, now.Add(time.Minute))
	var got st
	if err := VerifyValue(key, tok, "oidc", &got, now); err != nil || got.Verifier != "v" {
		t.Fatalf("%v %v", got, err)
	}
	if VerifyValue(key, tok, "csrf", &got, now) == nil {
		t.Error("other kind accepted")
	}
	if VerifyValue(key, tok, "oidc", &got, now.Add(2*time.Minute)) == nil {
		t.Error("expired accepted")
	}
	// A session token is not a value token, even with the same key.
	sess := Sign(key, Claims{Kind: KindSession, Email: "a@b.co", Audience: "x", Expires: now.Add(time.Hour).Unix()})
	if VerifyValue(key, sess, KindSession, &got, now) == nil {
		t.Error("session token accepted as a value token")
	}
}

func TestOldSecretsFileGetsMasterKey(t *testing.T) {
	dir := t.TempDir()
	old, _ := json.Marshal(map[string]any{"session_key": []byte(strings.Repeat("s", 32)), "internal_token": "hvi_x"})
	os.WriteFile(filepath.Join(dir, secretsFile), old, 0o600)
	s, err := LoadOrCreateSecrets(dir)
	if err != nil || len(s.MasterKey) != 32 || s.InternalToken != "hvi_x" {
		t.Fatalf("upgrade: %+v %v", s, err)
	}
	again, _ := LoadOrCreateSecrets(dir)
	if string(again.MasterKey) != string(s.MasterKey) {
		t.Fatal("master key changed on the next load")
	}
	if st, _ := os.Stat(filepath.Join(dir, secretsFile)); st.Mode().Perm() != 0o600 {
		t.Fatalf("mode after upgrade: %v", st.Mode().Perm())
	}
}
