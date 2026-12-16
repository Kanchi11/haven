package auth

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Secrets are shared by the control plane and the router on one machine.
// The control plane creates them; the router reads them.
type Secrets struct {
	// SessionKey signs browser sessions and one-time codes.
	SessionKey []byte `json:"session_key"`
	// InternalToken authenticates the router to the control plane, for
	// permission checks, the routing table and minting CLI tokens.
	InternalToken string `json:"internal_token"`
	// MasterKey wraps each app's secrets key (envelope encryption, M3).
	MasterKey []byte `json:"master_key,omitempty"`
	// NodeToken authenticates node agents (M5). It lets an agent receive
	// app configuration, secrets included, so it is as sensitive as the
	// master key.
	NodeToken string `json:"node_token,omitempty"`
}

const secretsFile = "secrets.json"

// LoadOrCreateSecrets reads dir/secrets.json, creating it (mode 0600, readable
// by its owner only) with fresh random values if it does not exist.
func LoadOrCreateSecrets(dir string) (*Secrets, error) {
	s, err := LoadSecrets(dir)
	if err == nil && (len(s.MasterKey) == 0 || s.NodeToken == "") {
		// A file from an earlier milestone: add what is missing, atomically.
		if len(s.MasterKey) == 0 {
			s.MasterKey = randomKey()
		}
		if s.NodeToken == "" {
			s.NodeToken = "hvnode_" + RandomString(32)
		}
		raw, _ := json.MarshalIndent(s, "", "  ")
		tmp := filepath.Join(dir, secretsFile+".tmp")
		if err := os.WriteFile(tmp, raw, 0o600); err != nil {
			return nil, err
		}
		return s, os.Rename(tmp, filepath.Join(dir, secretsFile))
	}
	if !errors.Is(err, os.ErrNotExist) {
		return s, err
	}
	s = &Secrets{SessionKey: []byte(RandomString(32)), InternalToken: "hvi_" + RandomString(32), MasterKey: randomKey(),
		NodeToken: "hvnode_" + RandomString(32)}
	raw, _ := json.MarshalIndent(s, "", "  ")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	// O_EXCL: if another process created it first, use theirs.
	f, err := os.OpenFile(filepath.Join(dir, secretsFile), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if errors.Is(err, os.ErrExist) {
		return LoadSecrets(dir)
	}
	if err != nil {
		return nil, err
	}
	if _, err := f.Write(raw); err != nil {
		f.Close()
		return nil, err
	}
	return s, f.Close()
}

func randomKey() []byte {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// LoadSecrets reads dir/secrets.json.
func LoadSecrets(dir string) (*Secrets, error) {
	path := filepath.Join(dir, secretsFile)
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	if st, err := os.Stat(path); err == nil && st.Mode().Perm()&0o077 != 0 {
		return nil, fmt.Errorf("auth: %s is readable by other users; run: chmod 600 %s", path, path)
	}
	var s Secrets
	if err := json.Unmarshal(raw, &s); err != nil || len(s.SessionKey) < 32 || s.InternalToken == "" {
		return nil, fmt.Errorf("auth: %s is damaged", path)
	}
	return &s, nil
}

// WaitForSecrets polls LoadSecrets until the control plane has created the
// file, for a router started at the same moment.
func WaitForSecrets(dir string, timeout time.Duration) (*Secrets, error) {
	deadline := time.Now().Add(timeout)
	for {
		s, err := LoadSecrets(dir)
		if err == nil || !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			return s, err
		}
		time.Sleep(200 * time.Millisecond)
	}
}
