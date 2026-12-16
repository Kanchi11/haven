package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func write(t *testing.T, path, body string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), mode); err != nil {
		t.Fatal(err)
	}
}

func TestPackExtractRoundTrip(t *testing.T) {
	src := t.TempDir()
	write(t, filepath.Join(src, "app.py"), "print(1)", 0o644)
	write(t, filepath.Join(src, "bin", "run.sh"), "#!/bin/sh", 0o755)
	write(t, filepath.Join(src, "static", "css", "a.css"), "body{}", 0o644)
	write(t, filepath.Join(src, ".env"), "SECRET=1", 0o600)
	write(t, filepath.Join(src, "node_modules", "x", "index.js"), "", 0o644)
	write(t, filepath.Join(src, ".venv", "bin", "python"), "", 0o755)
	write(t, filepath.Join(src, "__pycache__", "app.cpython-312.pyc"), "", 0o644)
	if err := os.Symlink("/etc/passwd", filepath.Join(src, "link")); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	res, err := Pack(src, &buf, DefaultLimits)
	if err != nil {
		t.Fatal(err)
	}
	if res.Files != 3 {
		t.Errorf("packed %d files, want 3", res.Files)
	}
	if strings.Join(res.Skipped, ",") != ".env,link (symlink)" {
		t.Errorf("skipped = %v", res.Skipped)
	}

	dst := t.TempDir()
	if err := Extract(&buf, dst, DefaultLimits); err != nil {
		t.Fatal(err)
	}
	for _, f := range []string{"app.py", "bin/run.sh", "static/css/a.css"} {
		if _, err := os.Stat(filepath.Join(dst, f)); err != nil {
			t.Errorf("missing %s", f)
		}
	}
	for _, f := range []string{".env", "node_modules", ".venv", "__pycache__", "link"} {
		if _, err := os.Lstat(filepath.Join(dst, f)); err == nil {
			t.Errorf("%s should not be uploaded", f)
		}
	}
	if st, _ := os.Stat(filepath.Join(dst, "bin/run.sh")); st.Mode().Perm() != 0o755 {
		t.Errorf("run.sh mode = %v, want 0755", st.Mode().Perm())
	}
}

type entry struct {
	name     string
	typ      byte
	body     string
	linkname string
}

func tarball(t *testing.T, entries ...entry) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, e := range entries {
		hdr := &tar.Header{Name: e.name, Typeflag: e.typ, Mode: 0o644, Size: int64(len(e.body)), Linkname: e.linkname}
		if e.typ != tar.TypeReg {
			hdr.Size = 0
		}
		if err := tw.WriteHeader(hdr); err != nil {
			t.Fatal(err)
		}
		if e.typ == tar.TypeReg {
			if _, err := tw.Write([]byte(e.body)); err != nil {
				t.Fatal(err)
			}
		}
	}
	tw.Close()
	gz.Close()
	return &buf
}

func TestExtractRefusesAttacks(t *testing.T) {
	cases := map[string]entry{
		"parent dir":        {name: "../evil.sh", typ: tar.TypeReg, body: "x"},
		"nested climb":      {name: "a/../../evil.sh", typ: tar.TypeReg, body: "x"},
		"absolute path":     {name: "/tmp/evil.sh", typ: tar.TypeReg, body: "x"},
		"backslash path":    {name: `..\evil.sh`, typ: tar.TypeReg, body: "x"},
		"symlink":           {name: "link", typ: tar.TypeSymlink, linkname: "/etc/passwd"},
		"hard link":         {name: "hard", typ: tar.TypeLink, linkname: "/etc/passwd"},
		"device file":       {name: "dev", typ: tar.TypeChar},
		"empty name":        {name: "", typ: tar.TypeReg, body: "x"},
		"just parent":       {name: "..", typ: tar.TypeDir},
		"fifo (named pipe)": {name: "pipe", typ: tar.TypeFifo},
	}
	for name, e := range cases {
		t.Run(name, func(t *testing.T) {
			outer := t.TempDir()
			dst := filepath.Join(outer, "dst")
			os.Mkdir(dst, 0o755)
			err := Extract(tarball(t, e), dst, DefaultLimits)
			if !errors.Is(err, ErrUnsafe) {
				t.Fatalf("err = %v, want ErrUnsafe", err)
			}
			if _, err := os.Stat(filepath.Join(outer, "evil.sh")); err == nil {
				t.Fatal("wrote outside the destination")
			}
		})
	}
}

func TestExtractLimits(t *testing.T) {
	big := strings.Repeat("a", 2000)
	err := Extract(tarball(t, entry{name: "a", typ: tar.TypeReg, body: big}), t.TempDir(), Limits{MaxBytes: 1000, MaxFiles: 10})
	if err == nil || !strings.Contains(err.Error(), "more than") {
		t.Fatalf("size limit: err = %v", err)
	}
	many := []entry{}
	for _, n := range []string{"a", "b", "c"} {
		many = append(many, entry{name: n, typ: tar.TypeReg, body: "x"})
	}
	err = Extract(tarball(t, many...), t.TempDir(), Limits{MaxBytes: 1000, MaxFiles: 2})
	if err == nil || !strings.Contains(err.Error(), "more than 2 files") {
		t.Fatalf("file limit: err = %v", err)
	}
}

func TestExtractRefusesDuplicateEntry(t *testing.T) {
	tb := tarball(t, entry{name: "a", typ: tar.TypeReg, body: "1"}, entry{name: "a", typ: tar.TypeReg, body: "2"})
	if err := Extract(tb, t.TempDir(), DefaultLimits); err == nil {
		t.Fatal("duplicate entry accepted")
	}
}

func TestExtractNotGzip(t *testing.T) {
	if err := Extract(strings.NewReader("hello"), t.TempDir(), DefaultLimits); err == nil {
		t.Fatal("accepted non-gzip input")
	}
}
