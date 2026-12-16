package vault

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func key(b byte) []byte { return bytes.Repeat([]byte{b}, 32) }

func TestRoundTripAndIsolation(t *testing.T) {
	v, _ := New(key(1))
	wrapped := v.NewAppKey("notes")
	k, err := v.AppKey("notes", wrapped)
	if err != nil {
		t.Fatal(err)
	}
	ct := k.Seal("API_KEY", "sk-123")
	if got, err := k.Open("API_KEY", ct); err != nil || got != "sk-123" {
		t.Fatalf("round trip: %q %v", got, err)
	}
	if ct == k.Seal("API_KEY", "sk-123") {
		t.Error("same value encrypted twice gave the same ciphertext (nonce reuse)")
	}
	// Copied to another secret name: rejected.
	if _, err := k.Open("OTHER", ct); err == nil {
		t.Error("ciphertext moved to another name opened")
	}
	// The wrapped key moved to another app: rejected.
	if _, err := v.AppKey("wiki", wrapped); err == nil {
		t.Error("notes' data key unwrapped as wiki's")
	}
	// Another app's key cannot open notes' values.
	k2, _ := v.AppKey("wiki", v.NewAppKey("wiki"))
	if _, err := k2.Open("API_KEY", ct); err == nil {
		t.Error("wiki's key opened notes' secret")
	}
}

func TestTamperingDetected(t *testing.T) {
	v, _ := New(key(1))
	k, _ := v.AppKey("a", v.NewAppKey("a"))
	ct := k.Seal("X", "value")
	raw, _ := base64.StdEncoding.DecodeString(ct)
	raw[len(raw)-1] ^= 1
	if _, err := k.Open("X", base64.StdEncoding.EncodeToString(raw)); err == nil {
		t.Fatal("tampered ciphertext opened")
	}
	for _, bad := range []string{"", "!!!", base64.StdEncoding.EncodeToString([]byte("short"))} {
		if _, err := k.Open("X", bad); err == nil {
			t.Errorf("garbage %q opened", bad)
		}
	}
}

func TestMasterKeyRotation(t *testing.T) {
	old, _ := New(key(1))
	next, _ := New(key(2))
	wrapped := old.NewAppKey("notes")
	k, _ := old.AppKey("notes", wrapped)
	ct := k.Seal("API_KEY", "sk-123")

	rewrapped, err := old.Rewrap("notes", wrapped, next)
	if err != nil {
		t.Fatal(err)
	}
	k2, err := next.AppKey("notes", rewrapped)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := k2.Open("API_KEY", ct); got != "sk-123" {
		t.Fatal("value unreadable after rotating the master key")
	}
	if _, err := old.AppKey("notes", rewrapped); err == nil {
		t.Fatal("old master key still unwraps the rotated key")
	}
}

func TestKeySize(t *testing.T) {
	if _, err := New(key(1)[:16]); err == nil {
		t.Fatal("16-byte master key accepted")
	}
}

func TestValidName(t *testing.T) {
	for _, ok := range []string{"API_KEY", "DATABASE_URL", "_X", "S3_BUCKET"} {
		if err := ValidName(ok); err != nil {
			t.Errorf("%s: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "api_key", "1KEY", "KEY-NAME", "PORT", "PATH", "HAVEN_USER", "LD_PRELOAD", "A B"} {
		if ValidName(bad) == nil {
			t.Errorf("%q accepted", bad)
		}
	}
}
