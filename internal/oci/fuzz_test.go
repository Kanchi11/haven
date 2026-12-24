package oci

import (
	"archive/tar"
	"bytes"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func layerTar(entries ...tar.Header) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	for _, h := range entries {
		h := h
		if h.Typeflag == tar.TypeReg {
			h.Size = 1
		}
		tw.WriteHeader(&h)
		if h.Typeflag == tar.TypeReg {
			tw.Write([]byte("x"))
		}
	}
	tw.Close()
	return buf.Bytes()
}

// FuzzLayer: whatever a layer holds (links, whiteouts, odd paths), nothing
// lands outside the image's root, and unpacking never panics.
func FuzzLayer(f *testing.F) {
	reg := func(name string) tar.Header { return tar.Header{Name: name, Typeflag: tar.TypeReg, Mode: 0o644} }
	f.Add(layerTar(reg("etc/hostname")))
	f.Add(layerTar(tar.Header{Name: "etc", Typeflag: tar.TypeSymlink, Linkname: "/"}, reg("etc/evil")))
	f.Add(layerTar(tar.Header{Name: "up", Typeflag: tar.TypeSymlink, Linkname: "../../.."}, reg("up/evil")))
	f.Add(layerTar(reg("../evil"), reg("/abs/evil")))
	f.Add(layerTar(tar.Header{Name: "hl", Typeflag: tar.TypeLink, Linkname: "../../outside"}))
	f.Add(layerTar(reg("a/.wh..wh..opq"), reg("a/.wh.b"), reg(".wh...")))
	f.Add(layerTar(tar.Header{Name: "dev/sda", Typeflag: tar.TypeBlock}, tar.Header{Name: "suid", Typeflag: tar.TypeReg, Mode: 0o4755}))
	f.Fuzz(func(t *testing.T, data []byte) {
		top := t.TempDir()
		root := filepath.Join(top, "root")
		os.Mkdir(root, 0o755)
		layer := filepath.Join(t.TempDir(), "layer.tar")
		os.WriteFile(layer, data, 0o644)
		u := &unpacker{root: root}
		done := make(chan struct{})
		go func() { u.layer(layer, MediaOCILayer); close(done) }()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Fatalf("unpacking hangs on this layer (%d bytes)", len(data))
		}
		filepath.WalkDir(top, func(p string, d fs.DirEntry, err error) error {
			if p != top && p != root && !strings.HasPrefix(p, root+string(filepath.Separator)) {
				t.Fatalf("wrote outside the image: %s", p)
			}
			if err == nil && d.Type().IsRegular() {
				if info, _ := d.Info(); info != nil && info.Mode()&(fs.ModeSetuid|fs.ModeSetgid) != 0 {
					t.Fatalf("kept a setuid bit: %s", p)
				}
			}
			return nil
		})
	})
}

// FuzzSecureJoin: a path resolved inside root stays inside root, whatever
// links the root holds.
func FuzzSecureJoin(f *testing.F) {
	for _, s := range []string{"a/b", "../../etc", "/etc/passwd", "link/x", "loop/x", "up/up/x", "", ".", "a/./../.."} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, name string) {
		root := t.TempDir()
		os.MkdirAll(filepath.Join(root, "a"), 0o755)
		os.Symlink("/", filepath.Join(root, "link"))
		os.Symlink("../..", filepath.Join(root, "up"))
		os.Symlink("loop", filepath.Join(root, "loop"))
		p, err := SecureJoin(root, name)
		if err == nil && p != root && !strings.HasPrefix(p, root+string(filepath.Separator)) {
			t.Fatalf("%q resolved outside the root: %s", name, p)
		}
	})
}
