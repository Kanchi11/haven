// Package oci pulls container images from registries that speak the OCI
// distribution protocol (Docker Hub, GHCR, ECR, Quay, ...) and unpacks them
// into a root filesystem, written out from the specifications rather than
// taken from a library, so each step is visible:
//
//  1. a reference (nginx:1.27, ghcr.io/org/app@sha256:...) names a
//     manifest in a repository;
//  2. a manifest lists the image's config and its layers, each named by the
//     SHA-256 of its content; an index lists one manifest per platform;
//  3. every byte downloaded is checked against the digest it was asked for,
//     so a registry or a network in between cannot substitute anything;
//  4. layers are tar archives applied in order, with "whiteout" entries
//     deleting files from the layers below.
//
// Pulling is anonymous (public images); registries hand out a short bearer
// token for that on request.
package oci

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
)

// Media types this package understands.
const (
	MediaOCIIndex      = "application/vnd.oci.image.index.v1+json"
	MediaOCIManifest   = "application/vnd.oci.image.manifest.v1+json"
	MediaDockerList    = "application/vnd.docker.distribution.manifest.list.v2+json"
	MediaDockerV2      = "application/vnd.docker.distribution.manifest.v2+json"
	MediaOCILayerGzip  = "application/vnd.oci.image.layer.v1.tar+gzip"
	MediaOCILayer      = "application/vnd.oci.image.layer.v1.tar"
	MediaDockerLayer   = "application/vnd.docker.image.rootfs.diff.tar.gzip"
	MediaOCILayerZstd  = "application/vnd.oci.image.layer.v1.tar+zstd"
	defaultRegistry    = "registry-1.docker.io"
	defaultRegistryAka = "docker.io"
)

// Ref is a parsed image reference.
type Ref struct {
	Registry string // host[:port]
	Repo     string // library/nginx, org/app
	Tag      string
	Digest   string // sha256:<hex>; set when pinned
}

var (
	digestRE = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
	repoRE   = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	tagRE    = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,127}$`)
)

// ParseRef parses a reference the way docker does: no registry means Docker
// Hub, a single name means library/NAME, and no tag means latest.
func ParseRef(s string) (Ref, error) {
	var r Ref
	if s == "" || len(s) > 512 || strings.ContainsAny(s, " \t\n") {
		return r, fmt.Errorf("oci: bad image reference %q", s)
	}
	rest := s
	if i := strings.Index(rest, "@"); i >= 0 {
		r.Digest, rest = rest[i+1:], rest[:i]
		if !digestRE.MatchString(r.Digest) {
			return r, fmt.Errorf("oci: bad digest in %q", s)
		}
	}
	// The first part is a registry if it looks like a host.
	if i := strings.Index(rest, "/"); i >= 0 {
		first := rest[:i]
		if strings.ContainsAny(first, ".:") || first == "localhost" {
			r.Registry, rest = first, rest[i+1:]
		}
	}
	if j := strings.LastIndex(rest, ":"); j >= 0 {
		r.Tag, rest = rest[j+1:], rest[:j]
		if !tagRE.MatchString(r.Tag) {
			return r, fmt.Errorf("oci: bad tag in %q", s)
		}
	}
	if r.Registry == "" || r.Registry == defaultRegistryAka {
		r.Registry = defaultRegistry
		if !strings.Contains(rest, "/") {
			rest = "library/" + rest
		}
	}
	if !repoRE.MatchString(rest) {
		return r, fmt.Errorf("oci: bad repository name in %q", s)
	}
	r.Repo = rest
	if r.Tag == "" && r.Digest == "" {
		r.Tag = "latest"
	}
	return r, nil
}

// reference is what goes in a manifest URL: the digest when pinned.
func (r Ref) reference() string {
	if r.Digest != "" {
		return r.Digest
	}
	return r.Tag
}

// String is the full reference.
func (r Ref) String() string {
	s := r.Registry + "/" + r.Repo
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// Pinned is r fixed to one manifest digest.
func (r Ref) Pinned(digest string) Ref {
	r.Digest = digest
	return r
}

// Descriptor points at content by digest.
type Descriptor struct {
	MediaType string `json:"mediaType"`
	Digest    string `json:"digest"`
	Size      int64  `json:"size"`
	Platform  *struct {
		OS           string `json:"os"`
		Architecture string `json:"architecture"`
		Variant      string `json:"variant,omitempty"`
	} `json:"platform,omitempty"`
}

// Manifest is an image manifest, or an index of them.
type Manifest struct {
	SchemaVersion int          `json:"schemaVersion"`
	MediaType     string       `json:"mediaType,omitempty"`
	Config        Descriptor   `json:"config"`
	Layers        []Descriptor `json:"layers"`
	Manifests     []Descriptor `json:"manifests"` // an index
}

// Config is the part of an image's configuration Haven uses.
type Config struct {
	Architecture string `json:"architecture"`
	OS           string `json:"os"`
	Config       struct {
		Entrypoint   []string            `json:"Entrypoint"`
		Cmd          []string            `json:"Cmd"`
		Env          []string            `json:"Env"`
		WorkingDir   string              `json:"WorkingDir"`
		ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		User         string              `json:"User"`
	} `json:"config"`
}

// Argv is what the image runs: its entrypoint followed by its command.
func (c Config) Argv() []string {
	return append(append([]string{}, c.Config.Entrypoint...), c.Config.Cmd...)
}

// ErrUnsupported marks images this package cannot run.
var ErrUnsupported = errors.New("oci: unsupported image")
