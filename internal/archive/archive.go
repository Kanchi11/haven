// Package archive packs an app folder into a gzipped tar for upload, and
// unpacks one on the server.
//
// Unpacking is a trust boundary: the archive comes from a client, so Extract
// refuses anything that could write outside the destination ("zip slip":
// absolute paths, "..", links) and caps total size and file count
// (decompression bombs).
package archive

import (
	"archive/tar"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Limits bounds what Extract will write.
type Limits struct {
	MaxBytes int64 // total uncompressed bytes of all files
	MaxFiles int
}

// DefaultLimits suit small apps: 500 MB and 50,000 files.
var DefaultLimits = Limits{MaxBytes: 500 << 20, MaxFiles: 50_000}

// skipDirs are never uploaded: build output and local tooling that the server
// recreates (or that would leak a developer's machine state).
var skipDirs = map[string]bool{
	".git": true, ".hg": true, ".svn": true,
	"node_modules": true, ".venv": true, "venv": true, "env": true,
	"__pycache__": true, ".mypy_cache": true, ".pytest_cache": true, ".next": true,
}

// skipFiles are left out; .env files usually hold secrets (M3 adds a proper
// secrets store).
var skipFiles = map[string]bool{".DS_Store": true, ".env": true}

// PackResult reports what Pack did.
type PackResult struct {
	Files   int
	Bytes   int64
	Skipped []string // notable files left out, e.g. ".env"
}

// Pack writes the folder dir as a gzipped tar to w. Paths inside are relative
// and use "/". Symlinks and special files are skipped.
func Pack(dir string, w io.Writer, lim Limits) (PackResult, error) {
	var res PackResult
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil || rel == "." {
			return err
		}
		name := filepath.ToSlash(rel)
		switch {
		case d.IsDir() && skipDirs[d.Name()]:
			return filepath.SkipDir
		case !d.IsDir() && (skipFiles[d.Name()] || strings.HasSuffix(d.Name(), ".pyc")):
			if d.Name() == ".env" {
				res.Skipped = append(res.Skipped, name)
			}
			return nil
		case d.Type()&fs.ModeSymlink != 0:
			res.Skipped = append(res.Skipped, name+" (symlink)")
			return nil
		case !d.IsDir() && !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		hdr := &tar.Header{Name: name, ModTime: info.ModTime(), Format: tar.FormatPAX}
		if d.IsDir() {
			hdr.Typeflag, hdr.Name, hdr.Mode = tar.TypeDir, name+"/", 0o755
			return tw.WriteHeader(hdr)
		}
		res.Files++
		res.Bytes += info.Size()
		if res.Files > lim.MaxFiles || res.Bytes > lim.MaxBytes {
			return fmt.Errorf("archive: folder is too big (limit %d files, %d MB)", lim.MaxFiles, lim.MaxBytes>>20)
		}
		hdr.Typeflag, hdr.Size, hdr.Mode = tar.TypeReg, info.Size(), 0o644
		if info.Mode()&0o111 != 0 {
			hdr.Mode = 0o755
		}
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, err := os.Open(p)
		if err != nil {
			return err
		}
		defer f.Close()
		_, err = io.CopyN(tw, f, info.Size())
		return err
	})
	if err != nil {
		return res, err
	}
	if err := tw.Close(); err != nil {
		return res, err
	}
	return res, gz.Close()
}

// ErrUnsafe marks an archive entry that would escape the destination folder.
var ErrUnsafe = errors.New("archive: unsafe entry")

// Extract unpacks a gzipped tar from r into dst, which must exist and should
// be empty. Only regular files and folders are created; modes are reduced to
// 0644 or 0755.
func Extract(r io.Reader, dst string, lim Limits) error {
	gz, err := gzip.NewReader(r)
	if err != nil {
		return fmt.Errorf("archive: not a gzip stream: %w", err)
	}
	defer gz.Close()
	tr := tar.NewReader(gz)
	var files int
	var total int64
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("archive: %w", err)
		}
		target, err := safeJoin(dst, hdr.Name)
		if err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			files++
			if files > lim.MaxFiles {
				return fmt.Errorf("archive: more than %d files", lim.MaxFiles)
			}
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			mode := os.FileMode(0o644)
			if hdr.Mode&0o111 != 0 {
				mode = 0o755
			}
			// O_EXCL: never write through something already there (e.g. a
			// duplicate entry). Size is counted from the bytes actually read,
			// not the header, which an attacker controls.
			f, err := os.OpenFile(target, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
			if err != nil {
				return fmt.Errorf("archive: %s: %w", hdr.Name, err)
			}
			n, err := io.Copy(f, io.LimitReader(tr, lim.MaxBytes-total+1))
			total += n
			if cerr := f.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if total > lim.MaxBytes {
				return fmt.Errorf("archive: unpacks to more than %d MB", lim.MaxBytes>>20)
			}
		case tar.TypeXGlobalHeader:
			// PAX metadata, no file.
		default:
			return fmt.Errorf("%w: %s is not a regular file or folder (type %q)", ErrUnsafe, hdr.Name, hdr.Typeflag)
		}
	}
}

// safeJoin returns dst/name, refusing names that are absolute or climb out.
func safeJoin(dst, name string) (string, error) {
	if name == "" || strings.HasPrefix(name, "/") || strings.Contains(name, `\`) || filepath.IsAbs(name) {
		return "", fmt.Errorf("%w: %q", ErrUnsafe, name)
	}
	clean := path.Clean(name)
	if clean == ".." || strings.HasPrefix(clean, "../") {
		return "", fmt.Errorf("%w: %q", ErrUnsafe, name)
	}
	return filepath.Join(dst, filepath.FromSlash(clean)), nil
}
