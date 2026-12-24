// Package scan checks an upload before it is built: for credentials left
// in the code, and for pinned dependencies with known vulnerabilities
// (from OSV, the open vulnerability database Google runs with the
// ecosystems' advisory feeds). Findings go in the deploy log; they warn,
// they do not block, as on most hosting platforms: the person deploying
// decides.
package scan

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Finding is one thing worth telling the deployer.
type Finding struct {
	Kind   string // "secret" or "vulnerability"
	Where  string // file:line, or package@version
	What   string
	Detail string // advisory ids, or the redacted value
}

func (f Finding) String() string {
	if f.Detail != "" {
		return fmt.Sprintf("%s: %s (%s)", f.Where, f.What, f.Detail)
	}
	return f.Where + ": " + f.What
}

var secretRules = []struct {
	name string
	re   *regexp.Regexp
}{
	{"private key", regexp.MustCompile(`-----BEGIN (?:RSA |EC |DSA |OPENSSH |ENCRYPTED )?PRIVATE KEY-----`)},
	{"AWS access key", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`)},
	{"GitHub token", regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{36,}|github_pat_[A-Za-z0-9_]{50,})\b`)},
	{"GitLab token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}\b`)},
	{"Anthropic API key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`)},
	{"OpenAI API key", regexp.MustCompile(`\bsk-(?:proj-|svcacct-)?[A-Za-z0-9_-]{32,}`)},
	{"Stripe live key", regexp.MustCompile(`\b[sr]k_live_[A-Za-z0-9]{20,}\b`)},
	{"Slack token", regexp.MustCompile(`\bxox[abprs]-[A-Za-z0-9-]{10,}\b`)},
	{"Google API key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}\b`)},
}

// MaxFile: larger files are not read (bundles, data); MaxFindings caps the report.
const (
	MaxFile     = 1 << 20
	MaxFindings = 50
)

// Secrets looks for credentials in the text files under dir.
func Secrets(dir string) []Finding {
	var out []Finding
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil || len(out) >= MaxFindings {
			return nil
		}
		if d.IsDir() {
			switch d.Name() {
			case "node_modules", ".git", ".venv", "venv", "__pycache__":
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > MaxFile {
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil || bytes.IndexByte(data, 0) >= 0 { // binary
			return nil
		}
		rel, _ := filepath.Rel(dir, p)
		sc := bufio.NewScanner(bytes.NewReader(data))
		sc.Buffer(make([]byte, 64<<10), MaxFile)
		for n := 1; sc.Scan(); n++ {
			line := sc.Text()
			for _, r := range secretRules {
				if m := r.re.FindString(line); m != "" {
					out = append(out, Finding{Kind: "secret", Where: fmt.Sprintf("%s:%d", rel, n), What: r.name + " in the code", Detail: redact(m)})
					break
				}
			}
		}
		return nil
	})
	return out
}

func redact(s string) string {
	if len(s) <= 8 {
		return "…"
	}
	return s[:6] + "…"
}

// Package is a dependency pinned to an exact version.
type Package struct {
	Ecosystem, Name, Version string
}

var pin = regexp.MustCompile(`^\s*([A-Za-z0-9][A-Za-z0-9._-]*)(?:\[[^\]]*\])?\s*==\s*([A-Za-z0-9.+!_-]+)\s*(?:;.*)?$`)

// Pinned lists exact versions from requirements.txt and package-lock.json.
// Ranges are skipped: only what is pinned can be looked up.
func Pinned(dir string) []Package {
	var out []Package
	if f, err := os.Open(filepath.Join(dir, "requirements.txt")); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			line, _, _ := strings.Cut(sc.Text(), " #")
			if m := pin.FindStringSubmatch(line); m != nil {
				out = append(out, Package{"PyPI", strings.ToLower(m[1]), m[2]})
			}
		}
		f.Close()
	}
	if b, err := os.ReadFile(filepath.Join(dir, "package-lock.json")); err == nil && len(b) < 32<<20 {
		var lock struct {
			Packages map[string]struct {
				Version string `json:"version"`
			} `json:"packages"`
		}
		if json.Unmarshal(b, &lock) == nil {
			for path, p := range lock.Packages {
				i := strings.LastIndex(path, "node_modules/")
				if i < 0 || p.Version == "" {
					continue
				}
				out = append(out, Package{"npm", path[i+len("node_modules/"):], p.Version})
			}
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Ecosystem != out[j].Ecosystem {
			return out[i].Ecosystem < out[j].Ecosystem
		}
		return out[i].Name < out[j].Name
	})
	return dedupe(out)
}

func dedupe(ps []Package) []Package {
	out := ps[:0]
	for i, p := range ps {
		if i == 0 || p != ps[i-1] {
			out = append(out, p)
		}
	}
	return out
}

// OSV is the client for api.osv.dev's batch query.
type OSV struct {
	URL  string // default https://api.osv.dev/v1/querybatch
	HTTP *http.Client
}

// Vulnerable looks up the packages and returns one finding per package
// with known advisories.
func (o *OSV) Vulnerable(ctx context.Context, pkgs []Package) ([]Finding, error) {
	if len(pkgs) == 0 {
		return nil, nil
	}
	if len(pkgs) > 1000 {
		pkgs = pkgs[:1000]
	}
	url, client := o.URL, o.HTTP
	if url == "" {
		url = "https://api.osv.dev/v1/querybatch"
	}
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	type query struct {
		Package struct {
			Name      string `json:"name"`
			Ecosystem string `json:"ecosystem"`
		} `json:"package"`
		Version string `json:"version"`
	}
	qs := make([]query, len(pkgs))
	for i, p := range pkgs {
		qs[i].Package.Name, qs[i].Package.Ecosystem, qs[i].Version = p.Name, p.Ecosystem, p.Version
	}
	body, _ := json.Marshal(map[string]any{"queries": qs})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("OSV answered %s", resp.Status)
	}
	var res struct {
		Results []struct {
			Vulns []struct {
				ID string `json:"id"`
			} `json:"vulns"`
		} `json:"results"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(nil, resp.Body, 8<<20)).Decode(&res); err != nil {
		return nil, err
	}
	var out []Finding
	for i, r := range res.Results {
		if i >= len(pkgs) || len(r.Vulns) == 0 {
			continue
		}
		ids := make([]string, 0, len(r.Vulns))
		for _, v := range r.Vulns {
			ids = append(ids, v.ID)
		}
		sort.Strings(ids)
		more := ""
		if len(ids) > 5 {
			more = fmt.Sprintf(" and %d more", len(ids)-5)
			ids = ids[:5]
		}
		p := pkgs[i]
		out = append(out, Finding{Kind: "vulnerability", Where: fmt.Sprintf("%s %s@%s", p.Ecosystem, p.Name, p.Version),
			What: fmt.Sprintf("%d known vulnerabilities", len(r.Vulns)), Detail: strings.Join(ids, ", ") + more})
	}
	return out, nil
}
