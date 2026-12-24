package oci

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits on what layers may unpack to.
var (
	MaxUnpacked = int64(8 << 30)
	MaxEntries  = 500_000
)

// Image is a pulled image, ready to run.
type Image struct {
	Ref    Ref    // pinned to Digest
	Digest string // the manifest's
	Rootfs string // the unpacked root filesystem
	Config Config
}

// Pull fetches r for linux/arch into store and unpacks it, once per manifest
// digest: later pulls of the same image return the unpacked copy.
func Pull(ctx context.Context, c *Client, r Ref, arch, store string) (Image, error) {
	m, digest, err := c.Resolve(ctx, r, "linux", arch)
	if err != nil {
		return Image{}, err
	}
	img := Image{Ref: r.Pinned(digest), Digest: digest}
	hexd := strings.TrimPrefix(digest, "sha256:")
	img.Rootfs = filepath.Join(store, "rootfs", hexd)
	cfgPath := img.Rootfs + ".json"
	if b, err := os.ReadFile(cfgPath); err == nil { // complete from an earlier pull
		if err := json.Unmarshal(b, &img.Config); err == nil {
			return img, nil
		}
	}
	blobs := filepath.Join(store, "blobs")
	cp, err := c.FetchBlob(ctx, r, m.Config, blobs, MaxConfig)
	if err != nil {
		return Image{}, err
	}
	cb, err := os.ReadFile(cp)
	if err != nil {
		return Image{}, err
	}
	if err := json.Unmarshal(cb, &img.Config); err != nil {
		return Image{}, fmt.Errorf("oci: image config: %w", err)
	}
	if img.Config.OS != "" && img.Config.OS != "linux" {
		return Image{}, fmt.Errorf("%w: %s image", ErrUnsupported, img.Config.OS)
	}
	tmp, err := os.MkdirTemp(filepath.Join(store), ".unpack-*")
	if err != nil {
		if err := os.MkdirAll(store, 0o755); err != nil {
			return Image{}, err
		}
		if tmp, err = os.MkdirTemp(store, ".unpack-*"); err != nil {
			return Image{}, err
		}
	}
	defer os.RemoveAll(tmp)
	os.Chmod(tmp, 0o755)
	u := &unpacker{root: tmp}
	for _, l := range m.Layers {
		lp, err := c.FetchBlob(ctx, r, l, blobs, MaxLayer)
		if err != nil {
			return Image{}, err
		}
		if err := u.layer(lp, l.MediaType); err != nil {
			return Image{}, fmt.Errorf("oci: layer %s: %w", l.Digest[:19], err)
		}
	}
	// Mount points the sandbox needs, whatever the image has.
	for _, d := range []string{"proc", "dev", "tmp", "data", "etc"} {
		p := filepath.Join(tmp, d)
		if fi, err := os.Lstat(p); err != nil || !fi.IsDir() {
			os.RemoveAll(p)
			if err := os.Mkdir(p, 0o755); err != nil {
				return Image{}, err
			}
		}
	}
	if err := os.MkdirAll(filepath.Dir(img.Rootfs), 0o755); err != nil {
		return Image{}, err
	}
	os.RemoveAll(img.Rootfs)
	if err := os.Rename(tmp, img.Rootfs); err != nil {
		return Image{}, err
	}
	return img, os.WriteFile(cfgPath, cb, 0o644) // written last: marks the unpack complete
}

type unpacker struct {
	root    string
	size    int64
	entries int
}

func (u *unpacker) layer(file, mediaType string) error {
	f, err := os.Open(file)
	if err != nil {
		return err
	}
	defer f.Close()
	var r io.Reader = f
	if mediaType != MediaOCILayer {
		gz, err := gzip.NewReader(f)
		if err != nil {
			return err
		}
		defer gz.Close()
		r = gz
	}
	tr := tar.NewReader(r)
	made := map[string]bool{} // paths this layer created: an opaque marker keeps them
	var opaque []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if u.entries++; u.entries > MaxEntries {
			return errors.New("too many files")
		}
		name := path.Clean("/" + h.Name)[1:] // relative, with no .. left
		if name == "" || name == "." {
			continue
		}
		dir, base := path.Split(name)
		parent, err := secureJoin(u.root, dir)
		if err != nil {
			return err
		}
		// Whiteouts delete what lower layers put here.
		if base == ".wh..wh..opq" {
			opaque = append(opaque, parent)
			continue
		}
		if victim, ok := strings.CutPrefix(base, ".wh."); ok {
			if err := os.RemoveAll(filepath.Join(parent, victim)); err != nil {
				return err
			}
			continue
		}
		if err := os.MkdirAll(parent, 0o755); err != nil {
			return err
		}
		dst := filepath.Join(parent, base)
		made[dst] = true
		mode := os.FileMode(h.Mode).Perm() | 0o004 // readable by the app's user; no setuid or setgid
		switch h.Typeflag {
		case tar.TypeDir:
			if fi, err := os.Lstat(dst); err == nil && !fi.IsDir() {
				os.RemoveAll(dst)
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			os.Chmod(dst, mode|0o005)
		case tar.TypeReg:
			if u.size += h.Size; u.size > MaxUnpacked {
				return errors.New("unpacks to too much data")
			}
			os.RemoveAll(dst)
			f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, mode)
			if err != nil {
				return err
			}
			_, err = io.Copy(f, io.LimitReader(tr, h.Size))
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			os.Chmod(dst, mode) // umask aside
		case tar.TypeSymlink:
			// Kept as written: inside the sandbox / is this image's root,
			// and here links are only followed through secureJoin.
			os.RemoveAll(dst)
			if err := os.Symlink(h.Linkname, dst); err != nil {
				return err
			}
		case tar.TypeLink:
			target, err := secureJoin(u.root, h.Linkname)
			if err != nil {
				return err
			}
			fi, err := os.Lstat(target)
			if err != nil || !fi.Mode().IsRegular() {
				return fmt.Errorf("hard link %s to a missing or non-regular file", name)
			}
			os.RemoveAll(dst)
			if err := os.Link(target, dst); err != nil {
				return err
			}
		default:
			// Devices, FIFOs and the like: not needed by apps, not created.
			delete(made, dst)
		}
	}
	for _, dir := range opaque {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			p := filepath.Join(dir, e.Name())
			if !made[p] {
				if err := os.RemoveAll(p); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// secureJoin returns root joined with name, following symbolic links as if
// root were "/": a link can never lead outside root. (Writing through a
// link to /etc must write the image's /etc, not the host's.)
func secureJoin(root, name string) (string, error) {
	var cur string // resolved so far, relative to root
	parts := strings.Split(name, "/")
	for hops := 0; len(parts) > 0; {
		part := parts[0]
		parts = parts[1:]
		switch part {
		case "", ".":
			continue
		case "..":
			cur = path.Dir("/" + cur)[1:]
			continue
		}
		next := path.Join(cur, part)
		fi, err := os.Lstat(filepath.Join(root, next))
		if err != nil || fi.Mode()&os.ModeSymlink == 0 {
			cur = next // a file, a folder, or not there yet
			continue
		}
		if hops++; hops > 255 {
			return "", errors.New("too many symbolic links")
		}
		target, err := os.Readlink(filepath.Join(root, next))
		if err != nil {
			return "", err
		}
		if strings.HasPrefix(target, "/") {
			cur = ""
		}
		parts = append(strings.Split(target, "/"), parts...)
	}
	return filepath.Join(root, cur), nil
}

// SecureJoin resolves name inside root as if root were "/": symbolic links
// are followed, but only within root, so a link to /run inside an image
// means the image's own /run. Callers mounting onto the result must still
// check it is what they expect (a folder, not a link).
func SecureJoin(root, name string) (string, error) { return secureJoin(root, name) }
