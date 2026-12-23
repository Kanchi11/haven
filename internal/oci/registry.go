package oci

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Limits keep a hostile or broken registry from filling the disk.
var (
	MaxManifest = int64(4 << 20)
	MaxConfig   = int64(4 << 20)
	MaxLayer    = int64(2 << 30)
	MaxImage    = int64(4 << 30) // all layers together, compressed
)

// Client talks to registries.
type Client struct {
	HTTP      *http.Client
	PlainHTTP bool // every registry over plain HTTP: tests only
	// PlainHosts are registries on this machine reached over plain HTTP
	// (development); see LocalPlainHosts.
	PlainHosts []string

	mu     sync.Mutex
	tokens map[string]string // registry+repo -> bearer token
}

func (c *Client) http() *http.Client {
	if c.HTTP != nil {
		return c.HTTP
	}
	return http.DefaultClient
}

func (c *Client) url(r Ref, kind, ref string) string {
	scheme := "https"
	if c.plain(r.Registry) {
		scheme = "http"
	}
	return fmt.Sprintf("%s://%s/v2/%s/%s/%s", scheme, r.Registry, r.Repo, kind, ref)
}

// get makes a GET, fetching an anonymous bearer token once if the registry
// asks for one.
func (c *Client) get(ctx context.Context, r Ref, u string, accept []string) (*http.Response, error) {
	key := r.Registry + "/" + r.Repo
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return nil, err
		}
		for _, a := range accept {
			req.Header.Add("Accept", a)
		}
		c.mu.Lock()
		tok := c.tokens[key]
		c.mu.Unlock()
		if tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		resp, err := c.http().Do(req)
		if err != nil {
			return nil, err
		}
		if resp.StatusCode != http.StatusUnauthorized || attempt == 1 {
			return resp, nil
		}
		challenge := resp.Header.Get("WWW-Authenticate")
		resp.Body.Close()
		tok, err = c.token(ctx, challenge)
		if err != nil {
			return nil, err
		}
		c.mu.Lock()
		if c.tokens == nil {
			c.tokens = map[string]string{}
		}
		c.tokens[key] = tok
		c.mu.Unlock()
	}
	return nil, errors.New("oci: unreachable")
}

// token answers a "Bearer realm=...,service=...,scope=..." challenge
// anonymously.
func (c *Client) token(ctx context.Context, challenge string) (string, error) {
	params, ok := strings.CutPrefix(challenge, "Bearer ")
	if !ok {
		return "", fmt.Errorf("oci: registry wants %q authentication; only public images are supported", strings.SplitN(challenge, " ", 2)[0])
	}
	kv := map[string]string{}
	for _, part := range splitParams(params) {
		k, v, _ := strings.Cut(part, "=")
		kv[strings.TrimSpace(k)] = strings.Trim(strings.TrimSpace(v), `"`)
	}
	realm, err := url.Parse(kv["realm"])
	if err != nil || (realm.Scheme != "https" && !c.plain(realm.Host)) || realm.Host == "" {
		return "", fmt.Errorf("oci: bad token realm %q", kv["realm"])
	}
	q := realm.Query()
	for _, k := range []string{"service", "scope"} {
		if kv[k] != "" {
			q.Set(k, kv[k])
		}
	}
	realm.RawQuery = q.Encode()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, realm.String(), nil)
	if err != nil {
		return "", err
	}
	resp, err := c.http().Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oci: token: %s (is the image public?)", resp.Status)
	}
	var t struct {
		Token       string `json:"token"`
		AccessToken string `json:"access_token"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&t); err != nil {
		return "", fmt.Errorf("oci: token: %w", err)
	}
	if t.Token == "" {
		t.Token = t.AccessToken
	}
	if t.Token == "" {
		return "", errors.New("oci: empty token")
	}
	return t.Token, nil
}

// splitParams splits a=b,c="d,e" on commas outside quotes.
func splitParams(s string) []string {
	var out []string
	var cur strings.Builder
	quoted := false
	for _, ch := range s {
		switch {
		case ch == '"':
			quoted = !quoted
			cur.WriteRune(ch)
		case ch == ',' && !quoted:
			out = append(out, cur.String())
			cur.Reset()
		default:
			cur.WriteRune(ch)
		}
	}
	return append(out, cur.String())
}

var manifestTypes = []string{MediaOCIIndex, MediaOCIManifest, MediaDockerList, MediaDockerV2}

// fetchManifest gets one manifest (or index) and checks it against the
// digest it was asked by, if any. It returns the body's own digest.
func (c *Client) fetchManifest(ctx context.Context, r Ref, ref string) (Manifest, string, error) {
	resp, err := c.get(ctx, r, c.url(r, "manifests", ref), manifestTypes)
	if err != nil {
		return Manifest{}, "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return Manifest{}, "", fmt.Errorf("oci: %s not found", r.Repo+":"+ref)
	}
	if resp.StatusCode != http.StatusOK {
		return Manifest{}, "", fmt.Errorf("oci: manifest %s: %s", ref, resp.Status)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, MaxManifest+1))
	if err != nil {
		return Manifest{}, "", err
	}
	if int64(len(body)) > MaxManifest {
		return Manifest{}, "", errors.New("oci: manifest too large")
	}
	sum := sha256.Sum256(body)
	got := "sha256:" + hex.EncodeToString(sum[:])
	if strings.HasPrefix(ref, "sha256:") && got != ref {
		return Manifest{}, "", fmt.Errorf("oci: manifest digest %s, asked for %s", got, ref)
	}
	var m Manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return Manifest{}, "", fmt.Errorf("oci: manifest: %w", err)
	}
	if m.MediaType == "" {
		m.MediaType = resp.Header.Get("Content-Type")
	}
	return m, got, nil
}

// Resolve finds the manifest of r for one platform (os/arch, such as
// linux/arm64): from a tag or digest, through an index if there is one. It
// returns that manifest and its digest, which pins the image.
func (c *Client) Resolve(ctx context.Context, r Ref, os, arch string) (Manifest, string, error) {
	m, digest, err := c.fetchManifest(ctx, r, r.reference())
	if err != nil {
		return Manifest{}, "", err
	}
	if len(m.Manifests) > 0 || m.MediaType == MediaOCIIndex || m.MediaType == MediaDockerList {
		var pick *Descriptor
		for i := range m.Manifests {
			d := &m.Manifests[i]
			if d.Platform != nil && d.Platform.OS == os && d.Platform.Architecture == arch {
				pick = d
				break
			}
		}
		if pick == nil {
			return Manifest{}, "", fmt.Errorf("%w: no %s/%s variant of %s", ErrUnsupported, os, arch, r)
		}
		m, digest, err = c.fetchManifest(ctx, r, pick.Digest)
		if err != nil {
			return Manifest{}, "", err
		}
	}
	if len(m.Layers) == 0 || !digestRE.MatchString(m.Config.Digest) {
		return Manifest{}, "", fmt.Errorf("%w: %s has no layers or no config", ErrUnsupported, r)
	}
	var total int64
	for _, l := range m.Layers {
		if !digestRE.MatchString(l.Digest) {
			return Manifest{}, "", fmt.Errorf("oci: bad layer digest %q", l.Digest)
		}
		switch l.MediaType {
		case MediaOCILayerGzip, MediaOCILayer, MediaDockerLayer:
		case MediaOCILayerZstd:
			return Manifest{}, "", fmt.Errorf("%w: zstd layers", ErrUnsupported)
		default:
			return Manifest{}, "", fmt.Errorf("%w: layer type %q", ErrUnsupported, l.MediaType)
		}
		if l.Size > MaxLayer {
			return Manifest{}, "", fmt.Errorf("oci: a layer of %d bytes is over the limit", l.Size)
		}
		total += l.Size
	}
	if total > MaxImage {
		return Manifest{}, "", fmt.Errorf("oci: image of %d bytes is over the limit", total)
	}
	return m, digest, nil
}

// FetchBlob downloads d into dir/<hex>, unless it is already there, and
// checks the bytes against d's digest and size. It returns the file's path.
func (c *Client) FetchBlob(ctx context.Context, r Ref, d Descriptor, dir string, limit int64) (string, error) {
	if !digestRE.MatchString(d.Digest) {
		return "", fmt.Errorf("oci: bad digest %q", d.Digest)
	}
	final := filepath.Join(dir, strings.TrimPrefix(d.Digest, "sha256:"))
	if _, err := os.Stat(final); err == nil {
		return final, nil // only verified blobs are ever renamed into place
	}
	resp, err := c.get(ctx, r, c.url(r, "blobs", d.Digest), nil)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oci: blob %s: %s", d.Digest[:19], resp.Status)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(dir, ".part-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	h := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmp, h), io.LimitReader(resp.Body, limit+1))
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", err
	}
	if err := check(h, n, d, limit); err != nil {
		return "", err
	}
	return final, os.Rename(tmp.Name(), final)
}

func check(h hash.Hash, n int64, d Descriptor, limit int64) error {
	if n > limit {
		return fmt.Errorf("oci: %s is over the size limit", d.Digest[:19])
	}
	if d.Size > 0 && n != d.Size {
		return fmt.Errorf("oci: %s: got %d bytes, the manifest says %d", d.Digest[:19], n, d.Size)
	}
	if got := "sha256:" + hex.EncodeToString(h.Sum(nil)); got != d.Digest {
		return fmt.Errorf("oci: content does not match its digest: got %s, want %s", got[:19], d.Digest[:19])
	}
	return nil
}

// Pin returns r fixed to the digest its tag points at now (an index's for
// multi-platform images, so each machine still picks its own platform).
func (c *Client) Pin(ctx context.Context, r Ref) (Ref, error) {
	if r.Digest != "" {
		if _, _, err := c.fetchManifest(ctx, r, r.Digest); err != nil {
			return Ref{}, err
		}
		return r, nil
	}
	_, digest, err := c.fetchManifest(ctx, r, r.Tag)
	if err != nil {
		return Ref{}, err
	}
	return r.Pinned(digest), nil
}

func (c *Client) plain(host string) bool {
	if c.PlainHTTP {
		return true
	}
	for _, h := range c.PlainHosts {
		if h == host {
			return true
		}
	}
	return false
}

// LocalPlainHosts parses a comma-separated list of registries to reach over
// plain HTTP, refusing any that is not on this machine: images from
// elsewhere must come over HTTPS.
func LocalPlainHosts(list string) ([]string, error) {
	var out []string
	for _, h := range strings.Split(list, ",") {
		if h = strings.TrimSpace(h); h == "" {
			continue
		}
		name := h
		if i := strings.LastIndex(h, ":"); i >= 0 {
			name = h[:i]
		}
		if name != "localhost" && name != "127.0.0.1" && name != "[::1]" {
			return nil, fmt.Errorf("oci: %s is not on this machine; only local registries may use plain HTTP", h)
		}
		out = append(out, h)
	}
	return out, nil
}
