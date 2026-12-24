package archive

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func tgz(entries ...tar.Header) []byte {
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		h := h
		body := "x"
		if h.Typeflag == tar.TypeReg {
			h.Size = int64(len(body))
		}
		tw.WriteHeader(&h)
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte(body))
		}
	}
	tw.Close()
	gz.Close()
	return buf.Bytes()
}

// FuzzExtract: whatever an upload holds, nothing is written outside the
// destination, and Extract never panics.
func FuzzExtract(f *testing.F) {
	f.Add(tgz(tar.Header{Name: "index.html", Typeflag: tar.TypeReg, Mode: 0o644}))
	f.Add(tgz(tar.Header{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}))
	f.Add(tgz(tar.Header{Name: "a/../../evil", Typeflag: tar.TypeReg, Mode: 0o644}))
	f.Add(tgz(tar.Header{Name: "/etc/evil", Typeflag: tar.TypeReg, Mode: 0o644}))
	f.Add(tgz(tar.Header{Name: "link", Typeflag: tar.TypeSymlink, Linkname: "/"}, tar.Header{Name: "link/evil", Typeflag: tar.TypeReg, Mode: 0o644}))
	f.Add(tgz(tar.Header{Name: "hard", Typeflag: tar.TypeLink, Linkname: "../../etc/passwd"}))
	f.Add(tgz(tar.Header{Name: "dir", Typeflag: tar.TypeDir, Mode: 0o755}, tar.Header{Name: "dir/f", Typeflag: tar.TypeReg, Mode: 0o4755}))
	f.Add([]byte("not gzip"))
	f.Fuzz(func(t *testing.T, data []byte) {
		top := t.TempDir()
		dst := filepath.Join(top, "dst")
		os.Mkdir(dst, 0o755)
		Extract(bytes.NewReader(data), dst, Limits{MaxFiles: 50, MaxBytes: 1 << 20})
		filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if p != top && p != dst && !strings.HasPrefix(p, dst+string(filepath.Separator)) {
				t.Fatalf("wrote outside the destination: %s", p)
			}
			if err == nil && d.Type()&fs.ModeSymlink != 0 {
				t.Fatalf("created a symbolic link: %s", p)
			}
			return nil
		})
	})
}
