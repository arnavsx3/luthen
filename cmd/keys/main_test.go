package main

import (
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arnavsx3/luthen/internal/keys"
)

func TestLoadKEK(t *testing.T) {
	valid := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))

	t.Run("missing", func(t *testing.T) {
		t.Setenv("LUTHEN_KEK_B64", "")
		if _, err := loadKEK(); err == nil {
			t.Fatal("expected error for missing LUTHEN_KEK_B64")
		}
	})
	t.Run("invalid base64", func(t *testing.T) {
		t.Setenv("LUTHEN_KEK_B64", "not-base64!")
		if _, err := loadKEK(); err == nil {
			t.Fatal("expected error for invalid base64")
		}
	})
	t.Run("wrong key size", func(t *testing.T) {
		t.Setenv("LUTHEN_KEK_B64", base64.StdEncoding.EncodeToString([]byte("too-short")))
		if _, err := loadKEK(); err == nil {
			t.Fatal("expected error for wrong KEK size")
		}
	})
	t.Run("valid", func(t *testing.T) {
		t.Setenv("LUTHEN_KEK_B64", valid)
		kek, err := loadKEK()
		if err != nil {
			t.Fatalf("loadKEK: %v", err)
		}
		if len(kek) != keys.KeySize {
			t.Fatalf("KEK size = %d, want %d", len(kek), keys.KeySize)
		}
	})
}

func TestValidateLedgerFileReadiness(t *testing.T) {
	t.Run("directory with no ledger file is ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "revocations.log")
		if err := keys.ValidateLedgerFile(path); err != nil {
			t.Fatalf("validate failed: %v", err)
		}
	})

	t.Run("existing valid ledger file is ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "revocations.log")
		ledger, err := keys.OpenLedger(path)
		if err != nil {
			t.Fatalf("open ledger: %v", err)
		}
		if err := ledger.Close(); err != nil {
			t.Fatalf("close ledger: %v", err)
		}
		if err := keys.ValidateLedgerFile(path); err != nil {
			t.Fatalf("validate failed: %v", err)
		}
	})

	t.Run("torn ledger file is not ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "revocations.log")
		if err := os.WriteFile(path, []byte("partial-line"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := keys.ValidateLedgerFile(path); err == nil {
			t.Fatal("expected error for torn ledger tail")
		}
	})

	t.Run("missing ledger directory is not ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "missing", "revocations.log")
		if err := keys.ValidateLedgerFile(path); err == nil {
			t.Fatal("expected error for missing ledger directory")
		}
	})
}
