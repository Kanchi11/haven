package oci

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestParseRef(t *testing.T) {
	d := "sha256:" + strings.Repeat("a", 64)
	cases := map[string]string{
		"nginx":                           "registry-1.docker.io/library/nginx:latest",
		"nginx:1.27-alpine":               "registry-1.docker.io/library/nginx:1.27-alpine",
		"docker.io/org/app:v1":            "registry-1.docker.io/org/app:v1",
		"ghcr.io/org/team/app:2":          "ghcr.io/org/team/app:2",
		"localhost:5000/app":              "localhost:5000/app:latest",
		"ghcr.io/org/app@" + d:            "ghcr.io/org/app@" + d,
		"ghcr.io/org/app:v1@" + d:         "ghcr.io/org/app:v1@" + d,
		"public.ecr.aws/docker/library/x": "public.ecr.aws/docker/library/x:latest",
	}
	for in, want := range cases {
		r, err := ParseRef(in)
		if err != nil || r.String() != want {
			t.Errorf("ParseRef(%q) = %q, %v; want %q", in, r.String(), err, want)
		}
	}
	for _, bad := range []string{"", "UPPER/case", "app@sha256:short", "a b", "app:" + strings.Repeat("x", 200), "ghcr.io/../x"} {
		if _, err := ParseRef(bad); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
}

type entry struct {
	name, body, link string
	typ              byte
	mode             int64
}

func layer(t *testing.T, es ...entry) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range es {
		h := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: e.mode, Linkname: e.link, Size: int64(len(e.body))}
		if h.Typeflag == 0 {
			h.Typeflag = tar.TypeReg
		}
		if h.Mode == 0 {
			h.Mode = 0o644
		}
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(e.body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func digestOf(b []byte) string {
	s := sha256.Sum256(b)
	return "sha256:" + hex.EncodeToString(s[:])
}

// registry is a minimal OCI distribution server: anonymous bearer tokens,
// an index with two platforms, a manifest, and blobs.
type registry struct {
	blobs     map[string][]byte
	manifests map[string][]byte // tag or digest -> body
	types     map[string]string
	tamper    string // a digest whose blob is served altered
	blobGets  atomic.Int64
}

func newRegistry(t *testing.T, layers ...[]byte) (*registry, *httptest.Server, string) {
	t.Helper()
	r := &registry{blobs: map[string][]byte{}, manifests: map[string][]byte{}, types: map[string]string{}}
	cfg, _ := json.Marshal(map[string]any{"architecture": "arm64", "os": "linux",
		"config": map[string]any{"Entrypoint": []string{"/app/run"}, "Cmd": []string{"--port", "8080"}, "Env": []string{"A=1"}, "WorkingDir": "/app"}})
	r.blobs[digestOf(cfg)] = cfg
	var ls []map[string]any
	for _, l := range layers {
		r.blobs[digestOf(l)] = l
		ls = append(ls, map[string]any{"mediaType": MediaOCILayerGzip, "digest": digestOf(l), "size": len(l)})
	}
	man, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": MediaOCIManifest,
		"config": map[string]any{"mediaType": "application/vnd.oci.image.config.v1+json", "digest": digestOf(cfg), "size": len(cfg)},
		"layers": ls})
	md := digestOf(man)
	r.manifests[md], r.types[md] = man, MediaOCIManifest
	idx, _ := json.Marshal(map[string]any{"schemaVersion": 2, "mediaType": MediaOCIIndex, "manifests": []any{
		map[string]any{"mediaType": MediaOCIManifest, "digest": md, "size": len(man), "platform": map[string]string{"os": "linux", "architecture": "arm64"}},
		map[string]any{"mediaType": MediaOCIManifest, "digest": md, "size": len(man), "platform": map[string]string{"os": "linux", "architecture": "amd64"}},
	}})
	r.manifests["v1"], r.types["v1"] = idx, MediaOCIIndex
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path == "/token" {
			json.NewEncoder(w).Encode(map[string]string{"token": "anon-" + q.URL.Query().Get("scope")})
			return
		}
		if q.Header.Get("Authorization") != "Bearer anon-repository:test/app:pull" {
			w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="test",scope="repository:test/app:pull"`, srv.URL))
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		rest, ok := strings.CutPrefix(q.URL.Path, "/v2/test/app/")
		if !ok {
			http.NotFound(w, q)
			return
		}
		kind, ref, _ := strings.Cut(rest, "/")
		switch kind {
		case "manifests":
			b, ok := r.manifests[ref]
			if !ok {
				http.NotFound(w, q)
				return
			}
			w.Header().Set("Content-Type", r.types[ref])
			w.Write(b)
		case "blobs":
			b, ok := r.blobs[ref]
			if !ok {
				http.NotFound(w, q)
				return
			}
			r.blobGets.Add(1)
			if ref == r.tamper {
				b = append([]byte{}, b...)
				b[len(b)-1] ^= 0xff // same size, different bytes
			}
			w.Write(b)
		}
	}))
	t.Cleanup(srv.Close)
	return r, srv, md
}

func ref(t *testing.T, srv *httptest.Server, s string) Ref {
	r, err := ParseRef(strings.TrimPrefix(srv.URL, "http://") + "/test/app" + s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPullAndUnpack(t *testing.T) {
	host := t.TempDir() // stands in for the host's /etc
	l1 := layer(t,
		entry{name: "app/", typ: tar.TypeDir, mode: 0o755},
		entry{name: "app/run", body: "#!/bin/sh\n", mode: 0o700},
		entry{name: "usr/bin/su", body: "setuid", mode: 0o4755},
		entry{name: "etc/", typ: tar.TypeDir},
		entry{name: "evil", typ: tar.TypeSymlink, link: host}, // points outside...
		entry{name: "gone", body: "lower"},
		entry{name: "keep/old", body: "lower"},
		entry{name: "../../escape", body: "x"},
		entry{name: "dev/sda", typ: tar.TypeBlock},
	)
	l2 := layer(t,
		entry{name: ".wh.gone"},
		entry{name: "keep/new", body: "upper"},
		entry{name: "keep/.wh..wh..opq"},
		entry{name: "evil/pwned", body: "x"}, // ...so writing through it must stay inside
		entry{name: "app/hard", typ: tar.TypeLink, link: "app/run"},
	)
	reg, srv, md := newRegistry(t, l1, l2)
	store := t.TempDir()
	c := &Client{PlainHTTP: true}
	img, err := Pull(context.Background(), c, ref(t, srv, ":v1"), "arm64", store)
	if err != nil {
		t.Fatal(err)
	}
	if img.Digest != md || img.Ref.Digest != md {
		t.Errorf("digest %s, pinned %s; want %s", img.Digest, img.Ref, md)
	}
	if got := strings.Join(img.Config.Argv(), " "); got != "/app/run --port 8080" {
		t.Errorf("argv %q", got)
	}
	root := img.Rootfs
	exists := func(p string) bool { _, err := os.Lstat(filepath.Join(root, p)); return err == nil }
	if b, _ := os.ReadFile(filepath.Join(root, "app/run")); string(b) != "#!/bin/sh\n" {
		t.Error("app/run missing")
	}
	if fi, _ := os.Stat(filepath.Join(root, "app/run")); fi == nil || fi.Mode().Perm()&0o004 == 0 {
		t.Error("files must be readable by the app's own user")
	}
	if fi, _ := os.Stat(filepath.Join(root, "usr/bin/su")); fi == nil || fi.Mode()&os.ModeSetuid != 0 {
		t.Error("setuid bit kept")
	}
	if exists("gone") {
		t.Error("whiteout ignored")
	}
	if exists("keep/old") || !exists("keep/new") {
		t.Error("opaque folder handled wrong: lower files must go, this layer's stay")
	}
	if _, err := os.Stat(filepath.Join(host, "pwned")); err == nil {
		t.Fatal("a layer wrote outside the image through a symbolic link")
	}
	if !exists("escape") || exists("../escape") {
		t.Error("../ paths must stay inside")
	}
	if exists("dev/sda") {
		t.Error("device node created")
	}
	for _, d := range []string{"proc", "dev", "tmp", "data"} {
		if fi, err := os.Stat(filepath.Join(root, d)); err != nil || !fi.IsDir() {
			t.Errorf("mount point %s missing", d)
		}
	}

	// The same image again: nothing is downloaded.
	before := reg.blobGets.Load()
	if _, err := Pull(context.Background(), c, ref(t, srv, ":v1"), "amd64", store); err != nil {
		t.Fatal(err)
	}
	if reg.blobGets.Load() != before {
		t.Error("an unchanged image was downloaded again")
	}
}

func TestPullRefusesBadContent(t *testing.T) {
	l1 := layer(t, entry{name: "x", body: "y"})
	reg, srv, md := newRegistry(t, l1)
	c := &Client{PlainHTTP: true}

	reg.tamper = digestOf(l1) // a registry (or a network) altering a layer
	store := t.TempDir()
	if _, err := Pull(context.Background(), c, ref(t, srv, ":v1"), "arm64", store); err == nil || !strings.Contains(err.Error(), "does not match its digest") {
		t.Fatalf("tampered layer: %v", err)
	}
	if entries, _ := os.ReadDir(filepath.Join(store, "rootfs")); len(entries) != 0 {
		t.Error("a partial image was left behind")
	}
	reg.tamper = ""

	if _, err := Pull(context.Background(), c, ref(t, srv, ":v1"), "riscv64", t.TempDir()); !errors.Is(err, ErrUnsupported) {
		t.Errorf("missing platform: %v", err)
	}
	wrong := "sha256:" + strings.Repeat("0", 64)
	reg.manifests[wrong], reg.types[wrong] = reg.manifests[md], MediaOCIManifest // served under the wrong name
	if _, err := Pull(context.Background(), c, ref(t, srv, "@"+wrong), "arm64", t.TempDir()); err == nil {
		t.Error("accepted a manifest that does not match its digest")
	}
	if _, err := Pull(context.Background(), c, ref(t, srv, ":nope"), "arm64", t.TempDir()); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Errorf("missing tag: %v", err)
	}
}
