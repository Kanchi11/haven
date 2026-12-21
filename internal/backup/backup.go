// Package backup copies a control plane's data folder into one archive and
// restores it, checking every file against a manifest of SHA-256 sums.
//
// The folder holds state.json (written by atomic rename, so any copy of it is
// a consistent snapshot), secrets.json with the keys that decrypt app secrets
// and sign sessions, the audit log and app logs (append-only, checksummed
// records; a record being written during the copy is cut off and dropped on
// open), content-addressed build artifacts, and the apps' data folders.
// App data folders are copied as files: a database an app is writing at that
// moment may need its own recovery. Per-app databases with their own backups
// come with M5.4.
package backup

import (
	"archive/tar"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

const manifestName = "MANIFEST.json"

type Entry struct {
	Path   string `json:"path"`
	Size   int64  `json:"size"`
	SHA256 string `json:"sha256"`
	Mode   uint32 `json:"mode"`
}

type Manifest struct {
	Created time.Time `json:"created"`
	Files   []Entry   `json:"files"`
}

// skip names files that are mid-write or rebuilt on start.
func skip(rel string) bool {
	base := path.Base(rel)
	return strings.HasPrefix(base, ".pack-") || strings.HasSuffix(base, ".tmp") || strings.HasSuffix(base, ".lock")
}

// Create writes dataDir into w as a gzipped tar with a manifest at the end.
func Create(dataDir string, w io.Writer) (*Manifest, error) {
	var rels []string
	err := filepath.WalkDir(dataDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.Type().IsRegular() {
			return nil // directories are implied; links and devices are not copied
		}
		rel, _ := filepath.Rel(dataDir, p)
		rel = filepath.ToSlash(rel)
		if !skip(rel) {
			rels = append(rels, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	sort.Strings(rels)

	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)
	m := &Manifest{Created: time.Now().UTC()}
	for _, rel := range rels {
		// Read each file whole, then write it: a file that grows during the
		// copy (a log) is captured at one length, matching its checksum.
		b, err := os.ReadFile(filepath.Join(dataDir, filepath.FromSlash(rel)))
		if errors.Is(err, fs.ErrNotExist) {
			continue // removed since the walk
		}
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256(b)
		e := Entry{Path: rel, Size: int64(len(b)), SHA256: hex.EncodeToString(sum[:]), Mode: 0o600}
		if err := tw.WriteHeader(&tar.Header{Name: rel, Mode: int64(e.Mode), Size: e.Size, ModTime: m.Created, Typeflag: tar.TypeReg}); err != nil {
			return nil, err
		}
		if _, err := tw.Write(b); err != nil {
			return nil, err
		}
		m.Files = append(m.Files, e)
	}
	mb, _ := json.MarshalIndent(m, "", " ")
	if err := tw.WriteHeader(&tar.Header{Name: manifestName, Mode: 0o600, Size: int64(len(mb)), ModTime: m.Created, Typeflag: tar.TypeReg}); err != nil {
		return nil, err
	}
	if _, err := tw.Write(mb); err != nil {
		return nil, err
	}
	if err := tw.Close(); err != nil {
		return nil, err
	}
	return m, gz.Close()
}

// Restore unpacks an archive from Create into dataDir, which must not exist
// or be empty. Files go to a temporary folder first and are checked against
// the manifest; only a complete, verified copy is moved into place.
func Restore(r io.Reader, dataDir string) (*Manifest, error) {
	if entries, err := os.ReadDir(dataDir); err == nil && len(entries) > 0 {
		return nil, fmt.Errorf("backup: %s is not empty; restore into a new folder", dataDir)
	}
	parent := filepath.Dir(filepath.Clean(dataDir))
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return nil, err
	}
	tmp, err := os.MkdirTemp(parent, ".restore-*")
	if err != nil {
		return nil, err
	}
	defer os.RemoveAll(tmp)

	gz, err := gzip.NewReader(r)
	if err != nil {
		return nil, fmt.Errorf("backup: not a backup archive: %w", err)
	}
	tr := tar.NewReader(gz)
	got := map[string]Entry{}
	var m *Manifest
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return nil, fmt.Errorf("backup: archive is damaged: %w", err)
		}
		if h.Typeflag != tar.TypeReg {
			return nil, fmt.Errorf("backup: %q is not a regular file", h.Name)
		}
		name := path.Clean(h.Name)
		if name != h.Name || path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") {
			return nil, fmt.Errorf("backup: unsafe path %q", h.Name)
		}
		if name == manifestName {
			m = &Manifest{}
			if err := json.NewDecoder(tr).Decode(m); err != nil {
				return nil, fmt.Errorf("backup: bad manifest: %w", err)
			}
			continue
		}
		dst := filepath.Join(tmp, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
			return nil, err
		}
		f, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			return nil, err
		}
		hsh := sha256.New()
		n, err := io.Copy(io.MultiWriter(f, hsh), tr)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
		got[name] = Entry{Path: name, Size: n, SHA256: hex.EncodeToString(hsh.Sum(nil))}
	}
	if m == nil {
		return nil, errors.New("backup: no manifest: the archive is incomplete")
	}
	if len(got) != len(m.Files) {
		return nil, fmt.Errorf("backup: manifest lists %d files, archive holds %d", len(m.Files), len(got))
	}
	for _, e := range m.Files {
		g, ok := got[e.Path]
		if !ok || g.Size != e.Size || g.SHA256 != e.SHA256 {
			return nil, fmt.Errorf("backup: %s does not match the manifest", e.Path)
		}
	}
	os.Remove(dataDir) // empty or missing
	if err := os.Rename(tmp, dataDir); err != nil {
		return nil, err
	}
	return m, os.Chmod(dataDir, 0o700)
}
