package auth

import (
	"context"
	"crypto"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// OIDC is an OpenID Connect client for the authorization code flow with PKCE
// (RFC 7636), the flow recommended for every kind of client today. It uses
// only the standard library, so every check is visible here:
//
//  1. AuthURL sends the browser to the provider with a random state (ties the
//     answer to this browser, against CSRF), a nonce (ties the ID token to
//     this login, against replay) and a PKCE challenge (so a stolen code is
//     useless without our verifier).
//  2. Exchange trades the code for tokens, sending the PKCE verifier.
//  3. VerifyIDToken checks the ID token: RS256 signature against the
//     provider's published keys, issuer, audience, expiry, nonce and a
//     verified email.
type OIDC struct {
	Issuer       string
	ClientID     string
	ClientSecret string
	RedirectURL  string

	authEndpoint  string
	tokenEndpoint string
	jwksURI       string
	http          *http.Client

	mu        sync.Mutex
	keys      map[string]*rsa.PublicKey // by key ID
	keysFetch time.Time
	now       func() time.Time // for tests
}

// Discover reads the provider's configuration from
// issuer/.well-known/openid-configuration.
func Discover(ctx context.Context, issuer, clientID, clientSecret, redirectURL string) (*OIDC, error) {
	o := &OIDC{Issuer: strings.TrimRight(issuer, "/"), ClientID: clientID, ClientSecret: clientSecret,
		RedirectURL: redirectURL, http: &http.Client{Timeout: 10 * time.Second}, keys: map[string]*rsa.PublicKey{}, now: time.Now}
	var meta struct {
		Issuer        string `json:"issuer"`
		Authorization string `json:"authorization_endpoint"`
		Token         string `json:"token_endpoint"`
		JWKS          string `json:"jwks_uri"`
	}
	if err := o.getJSON(ctx, o.Issuer+"/.well-known/openid-configuration", &meta); err != nil {
		return nil, fmt.Errorf("oidc: discovery: %w", err)
	}
	// The document must name the issuer we asked for (OpenID Discovery §4.3),
	// or a compromised endpoint could point us at someone else's keys.
	if strings.TrimRight(meta.Issuer, "/") != o.Issuer || meta.Authorization == "" || meta.Token == "" || meta.JWKS == "" {
		return nil, fmt.Errorf("oidc: discovery document for %s is incomplete or names issuer %q", o.Issuer, meta.Issuer)
	}
	o.authEndpoint, o.tokenEndpoint, o.jwksURI = meta.Authorization, meta.Token, meta.JWKS
	return o, nil
}

// PKCE returns a random verifier and its S256 challenge.
func PKCE() (verifier, challenge string) {
	verifier = RandomString(32)
	sum := sha256.Sum256([]byte(verifier))
	return verifier, b64.EncodeToString(sum[:])
}

// AuthURL is where to send the browser to sign in.
func (o *OIDC) AuthURL(state, nonce, challenge string) string {
	q := url.Values{
		"response_type":         {"code"},
		"client_id":             {o.ClientID},
		"redirect_uri":          {o.RedirectURL},
		"scope":                 {"openid email"},
		"state":                 {state},
		"nonce":                 {nonce},
		"code_challenge":        {challenge},
		"code_challenge_method": {"S256"},
	}
	sep := "?"
	if strings.Contains(o.authEndpoint, "?") {
		sep = "&"
	}
	return o.authEndpoint + sep + q.Encode()
}

// Exchange trades an authorization code for the raw ID token.
func (o *OIDC) Exchange(ctx context.Context, code, verifier string) (string, error) {
	form := url.Values{
		"grant_type":    {"authorization_code"},
		"code":          {code},
		"redirect_uri":  {o.RedirectURL},
		"client_id":     {o.ClientID},
		"client_secret": {o.ClientSecret},
		"code_verifier": {verifier},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Accept", "application/json")
	resp, err := o.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("oidc: token request: %w", err)
	}
	defer resp.Body.Close()
	var out struct {
		IDToken string `json:"id_token"`
		Error   string `json:"error"`
		Desc    string `json:"error_description"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil {
		return "", fmt.Errorf("oidc: token response: %w", err)
	}
	if resp.StatusCode != http.StatusOK || out.IDToken == "" {
		return "", fmt.Errorf("oidc: token endpoint refused: %s %s", out.Error, out.Desc)
	}
	return out.IDToken, nil
}

// clockSkew tolerates small differences between our clock and the provider's.
const clockSkew = 2 * time.Minute

// VerifyIDToken checks an ID token and returns the user's email, lowercased.
func (o *OIDC) VerifyIDToken(ctx context.Context, raw, nonce string) (string, error) {
	parts := strings.Split(raw, ".")
	if len(parts) != 3 {
		return "", errors.New("oidc: ID token is not a JWT")
	}
	var header struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := decodeSegment(parts[0], &header); err != nil {
		return "", err
	}
	// Only RS256. Accepting the token's own "alg" is a classic hole:
	// "none" skips the signature, and "HS256" with the public key as the
	// secret lets anyone forge tokens.
	if header.Alg != "RS256" {
		return "", fmt.Errorf("oidc: ID token algorithm %q not accepted", header.Alg)
	}
	key, err := o.key(ctx, header.Kid)
	if err != nil {
		return "", err
	}
	sig, err := b64.DecodeString(parts[2])
	if err != nil {
		return "", errors.New("oidc: bad signature encoding")
	}
	digest := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	if err := rsa.VerifyPKCS1v15(key, crypto.SHA256, digest[:], sig); err != nil {
		return "", errors.New("oidc: ID token signature does not verify")
	}

	var claims struct {
		Iss           string          `json:"iss"`
		Aud           json.RawMessage `json:"aud"`
		Azp           string          `json:"azp"`
		Exp           int64           `json:"exp"`
		Iat           int64           `json:"iat"`
		Nonce         string          `json:"nonce"`
		Email         string          `json:"email"`
		EmailVerified any             `json:"email_verified"`
	}
	if err := decodeSegment(parts[1], &claims); err != nil {
		return "", err
	}
	now := o.now()
	switch {
	case strings.TrimRight(claims.Iss, "/") != o.Issuer:
		return "", fmt.Errorf("oidc: issuer %q is not %q", claims.Iss, o.Issuer)
	case !audienceOK(claims.Aud, claims.Azp, o.ClientID):
		return "", errors.New("oidc: ID token was issued for another app")
	case now.Add(-clockSkew).Unix() >= claims.Exp:
		return "", errors.New("oidc: ID token expired")
	case claims.Iat > now.Add(clockSkew).Unix():
		return "", errors.New("oidc: ID token issued in the future")
	case nonce == "" || claims.Nonce != nonce:
		return "", errors.New("oidc: ID token nonce does not match this login")
	case claims.Email == "":
		return "", errors.New("oidc: no email in ID token (is the email scope allowed?)")
	case claims.EmailVerified != true && claims.EmailVerified != "true":
		return "", errors.New("oidc: email address is not verified by the provider")
	}
	return strings.ToLower(claims.Email), nil
}

// audienceOK: aud is a string or a list that must contain our client ID; with
// several audiences, the authorized party must be us (OpenID Core §3.1.3.7).
func audienceOK(raw json.RawMessage, azp, clientID string) bool {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return one == clientID
	}
	var many []string
	if json.Unmarshal(raw, &many) != nil {
		return false
	}
	found := false
	for _, a := range many {
		found = found || a == clientID
	}
	return found && (len(many) == 1 || azp == clientID)
}

// key returns the signing key with ID kid, refetching the provider's key set
// when it sees an unknown ID (providers rotate keys), at most once a minute.
func (o *OIDC) key(ctx context.Context, kid string) (*rsa.PublicKey, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if k, ok := o.keys[kid]; ok {
		return k, nil
	}
	if !o.keysFetch.IsZero() && o.now().Sub(o.keysFetch) < time.Minute {
		return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
	}
	var set struct {
		Keys []struct {
			Kty string `json:"kty"`
			Kid string `json:"kid"`
			Use string `json:"use"`
			N   string `json:"n"`
			E   string `json:"e"`
		} `json:"keys"`
	}
	if err := o.getJSON(ctx, o.jwksURI, &set); err != nil {
		return nil, fmt.Errorf("oidc: fetching signing keys: %w", err)
	}
	o.keysFetch = o.now()
	keys := map[string]*rsa.PublicKey{}
	for _, k := range set.Keys {
		if k.Kty != "RSA" || (k.Use != "" && k.Use != "sig") {
			continue
		}
		n, err1 := b64.DecodeString(k.N)
		e, err2 := b64.DecodeString(k.E)
		if err1 != nil || err2 != nil || len(e) > 4 {
			continue
		}
		pub := &rsa.PublicKey{N: new(big.Int).SetBytes(n), E: int(new(big.Int).SetBytes(e).Int64())}
		if pub.N.BitLen() < 2048 {
			continue // refuse weak keys
		}
		keys[k.Kid] = pub
	}
	o.keys = keys
	if k, ok := keys[kid]; ok {
		return k, nil
	}
	return nil, fmt.Errorf("oidc: unknown signing key %q", kid)
}

func (o *OIDC) getJSON(ctx context.Context, u string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return err
	}
	resp, err := o.http.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: %s", u, resp.Status)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(v)
}

func decodeSegment(seg string, v any) error {
	raw, err := b64.DecodeString(seg)
	if err != nil {
		return errors.New("oidc: bad JWT encoding")
	}
	if err := json.Unmarshal(raw, v); err != nil {
		return errors.New("oidc: bad JWT JSON")
	}
	return nil
}
