package backup

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, dir, rel, body string) {
	t.Helper()
	p := filepath.Join(dir, rel)
	os.MkdirAll(filepath.Dir(p), 0o700)
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestRoundTrip(t *testing.T) {
	src := t.TempDir()
	write(t, src, "state.json", `{"apps":{}}`)
	write(t, src, "secrets.json", "keys")
	write(t, src, "logs/notes/0001.seg", "records")
	write(t, src, "artifacts/abc.tar.gz", "bytes")
	write(t, src, "artifacts/.pack-123", "half written") // skipped
	var buf bytes.Buffer
	m, err := Create(src, &buf)
	if err != nil {
		t.Fatal(err)
	}
	if len(m.Files) != 4 {
		t.Fatalf("files: %+v", m.Files)
	}
	dst := filepath.Join(t.TempDir(), "restored")
	if _, err := Restore(bytes.NewReader(buf.Bytes()), dst); err != nil {
		t.Fatal(err)
	}
	for _, rel := range []string{"state.json", "secrets.json", "logs/notes/0001.seg", "artifacts/abc.tar.gz"} {
		a, _ := os.ReadFile(filepath.Join(src, rel))
		b, err := os.ReadFile(filepath.Join(dst, rel))
		if err != nil || !bytes.Equal(a, b) {
			t.Errorf("%s differs", rel)
		}
	}
	if _, err := os.Stat(filepath.Join(dst, "artifacts/.pack-123")); err == nil {
		t.Error("a half-written file was backed up")
	}
	if fi, _ := os.Stat(dst); fi.Mode().Perm() != 0o700 {
		t.Errorf("restored folder mode %v", fi.Mode().Perm())
	}
	// Restoring over existing data is refused.
	if _, err := Restore(bytes.NewReader(buf.Bytes()), dst); err == nil || !strings.Contains(err.Error(), "not empty") {
		t.Errorf("restore over data: %v", err)
	}
}

func archive(t *testing.T, files map[string]string, order []string) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range order {
		body := files[name]
		tw.WriteHeader(&tar.Header{Name: name, Mode: 0o600, Size: int64(len(body)), Typeflag: tar.TypeReg})
		tw.Write([]byte(body))
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

func TestDamagedArchivesAreRefused(t *testing.T) {
	src := t.TempDir()
	write(t, src, "state.json", "state")
	var good bytes.Buffer
	if _, err := Create(src, &good); err != nil {
		t.Fatal(err)
	}
	cases := map[string][]byte{
		"truncated":   good.Bytes()[:good.Len()/2],
		"no manifest": archive(t, map[string]string{"state.json": "state"}, []string{"state.json"}),
		"tampered": archive(t, map[string]string{"state.json": "STATE", manifestName: `{"files":[{"path":"state.json","size":5,"sha256":"0000"}]}`},
			[]string{"state.json", manifestName}),
		"escape": archive(t, map[string]string{"../evil": "x", manifestName: `{"files":[]}`}, []string{"../evil", manifestName}),
	}
	for name, b := range cases {
		dst := filepath.Join(t.TempDir(), "d")
		if _, err := Restore(bytes.NewReader(b), dst); err == nil {
			t.Errorf("%s: restored", name)
		}
		if entries, _ := os.ReadDir(dst); len(entries) > 0 {
			t.Errorf("%s: left files in the target", name)
		}
	}
}
