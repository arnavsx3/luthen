package main

import (
	"bytes"
	"crypto/ed25519"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arnavsx3/luthen/internal/evidence"
)

func TestKeygenGeneratesAndKeepsMatchingKeypair(t *testing.T) {
	dir := t.TempDir()
	privatePath := filepath.Join(dir, "secrets", "verifier-signing-key")
	trustedPath := filepath.Join(dir, "secrets", "trusted-key.json")

	var stdout bytes.Buffer
	if err := run([]string{"--private-key", privatePath, "--trusted-key", trustedPath,
		"--key-id", "verifier-test"}, &stdout); err != nil {
		t.Fatalf("keygen: %v", err)
	}
	info, err := os.Stat(privatePath)
	if err != nil {
		t.Fatalf("stat private key: %v", err)
	}
	if got := info.Mode().Perm(); got != 0o600 {
		t.Fatalf("private key mode = %o, want 600", got)
	}
	trustedInfo, err := os.Stat(trustedPath)
	if err != nil {
		t.Fatalf("stat trusted key: %v", err)
	}
	if got := trustedInfo.Mode().Perm(); got != 0o644 {
		t.Fatalf("trusted key mode = %o, want 644", got)
	}

	privateKey, err := evidence.LoadSigningKey(privatePath)
	if err != nil {
		t.Fatalf("load private key: %v", err)
	}
	trusted, err := evidence.LoadTrustedKey(trustedPath)
	if err != nil {
		t.Fatalf("load trusted key: %v", err)
	}
	publicKey := privateKey.Public().(ed25519.PublicKey)
	if trusted.KeyID != "verifier-test" || !trusted.PublicKey.Equal(publicKey) {
		t.Fatalf("trusted key %+v does not match generated keypair", trusted)
	}

	privateBefore, _ := os.ReadFile(privatePath)
	trustedBefore, _ := os.ReadFile(trustedPath)
	stdout.Reset()
	if err := run([]string{"--private-key", privatePath, "--trusted-key", trustedPath,
		"--key-id", "verifier-test"}, &stdout); err != nil {
		t.Fatalf("second keygen: %v", err)
	}
	if !strings.Contains(stdout.String(), "existing verifier keypair kept") {
		t.Fatalf("second keygen output = %q", stdout.String())
	}
	privateAfter, _ := os.ReadFile(privatePath)
	trustedAfter, _ := os.ReadFile(trustedPath)
	if !bytes.Equal(privateBefore, privateAfter) || !bytes.Equal(trustedBefore, trustedAfter) {
		t.Fatal("second keygen changed existing key files")
	}

	// A missing trusted key is re-derived from the existing private key.
	if err := os.Remove(trustedPath); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	if err := run([]string{"--private-key", privatePath, "--trusted-key", trustedPath,
		"--key-id", "verifier-test"}, &stdout); err != nil {
		t.Fatalf("keygen derive trusted: %v", err)
	}
	rebuilt, err := evidence.LoadTrustedKey(trustedPath)
	if err != nil {
		t.Fatalf("load rebuilt trusted key: %v", err)
	}
	if !rebuilt.PublicKey.Equal(publicKey) || rebuilt.KeyID != "verifier-test" {
		t.Fatalf("rebuilt trusted key = %+v", rebuilt)
	}

	// A mismatched trusted key/key_id fails closed instead of silently drifting.
	if err := run([]string{"--private-key", privatePath, "--trusted-key", trustedPath,
		"--key-id", "different-key-id"}, &stdout); err == nil {
		t.Fatal("keygen with mismatched key-id succeeded")
	}
}

func TestKeygenRejectsInvalidInput(t *testing.T) {
	dir := t.TempDir()
	cases := [][]string{
		{},
		{"--private-key", filepath.Join(dir, "key")},
		{"--trusted-key", filepath.Join(dir, "trusted.json")},
		{"--private-key", filepath.Join(dir, "key"), "--trusted-key", filepath.Join(dir, "trusted.json"), "extra"},
		{"--private-key", filepath.Join(dir, "key"), "--trusted-key", filepath.Join(dir, "trusted.json"), "--key-id", " "},
	}
	for _, args := range cases {
		if err := run(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("run(%v) succeeded, want error", args)
		}
	}
}
