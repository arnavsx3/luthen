package main

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestLedgerReadableCheck(t *testing.T) {
	t.Run("directory with no ledger file is ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "revocations.log")
		if err := ledgerReadableCheck(path)(context.Background()); err != nil {
			t.Fatalf("check failed: %v", err)
		}
	})

	t.Run("existing readable ledger file is ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "revocations.log")
		if err := os.WriteFile(path, []byte(""), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := ledgerReadableCheck(path)(context.Background()); err != nil {
			t.Fatalf("check failed: %v", err)
		}
	})

	t.Run("missing ledger directory is not ready", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "missing", "revocations.log")
		if err := ledgerReadableCheck(path)(context.Background()); err == nil {
			t.Fatal("expected error for missing ledger directory")
		}
	})
}
