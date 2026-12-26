package blobstore

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testBlobID = "11111111-1111-4111-8111-111111111111"

func TestLocalPutGetRoundTripAndMode(t *testing.T) {
	root := t.TempDir()
	store, err := NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	ctx := context.Background()
	payload := []byte("encrypted blob bytes")
	if err := store.Put(ctx, testBlobID, payload); err != nil {
		t.Fatalf("Put: %v", err)
	}
	got, err := store.Get(ctx, testBlobID)
	if err != nil {
		t.Fatalf("Get: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("Get = %q, want %q", got, payload)
	}
	info, err := os.Stat(filepath.Join(root, testBlobID+".bin"))
	if err != nil {
		t.Fatalf("stat blob: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("blob mode = %o, want 600", info.Mode().Perm())
	}

	// Overwrites use the same atomic path and leave no temp artifacts.
	replacement := []byte("replacement")
	if err := store.Put(ctx, testBlobID, replacement); err != nil {
		t.Fatalf("Put replacement: %v", err)
	}
	got, err = store.Get(ctx, testBlobID)
	if err != nil || !bytes.Equal(got, replacement) {
		t.Fatalf("Get replacement = (%q, %v)", got, err)
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read root: %v", err)
	}
	if len(entries) != 1 || entries[0].Name() != testBlobID+".bin" {
		t.Fatalf("root entries = %v, want only final blob", entries)
	}
}

func TestLocalRejectsTraversalAndInvalidIDs(t *testing.T) {
	parent := t.TempDir()
	root := filepath.Join(parent, "blobs")
	store, err := NewLocal(root)
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	ctx := context.Background()
	invalid := []string{
		"",
		"../escape",
		"11111111-1111-4111-8111-111111111111/../../escape",
		"11111111-1111-4111-8111-111111111111.bin",
		"11111111-1111-4111-8111-11111111111G",
		"11111111-1111-4111-8111-11111111111",
		"1111111111114111811111111111111111",
		" 11111111-1111-4111-8111-111111111111",
	}
	for _, id := range invalid {
		if err := store.Put(ctx, id, []byte("x")); !errors.Is(err, ErrInvalidBlobID) {
			t.Fatalf("Put(%q) error = %v, want ErrInvalidBlobID", id, err)
		}
		if _, err := store.Get(ctx, id); !errors.Is(err, ErrInvalidBlobID) {
			t.Fatalf("Get(%q) error = %v, want ErrInvalidBlobID", id, err)
		}
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatalf("read root: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("invalid IDs created files: %v", entries)
	}
	if _, err := os.Stat(filepath.Join(parent, "escape")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("path traversal artifact check: %v", err)
	}
}

func TestLocalMissingBlobAndContextErrors(t *testing.T) {
	store, err := NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	missingID := "22222222-2222-4222-8222-222222222222"
	if _, err := store.Get(context.Background(), missingID); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("Get missing = %v, want ErrBlobNotFound", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := store.Put(ctx, testBlobID, []byte("x")); !errors.Is(err, context.Canceled) {
		t.Fatalf("Put canceled = %v, want context.Canceled", err)
	}
	if _, err := store.Get(ctx, testBlobID); !errors.Is(err, context.Canceled) {
		t.Fatalf("Get canceled = %v, want context.Canceled", err)
	}
}

func TestNewLocalRejectsInvalidRoot(t *testing.T) {
	if _, err := NewLocal(""); err == nil {
		t.Fatal("NewLocal accepted empty root")
	}
	rootFile := filepath.Join(t.TempDir(), "not-a-dir")
	if err := os.WriteFile(rootFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := NewLocal(rootFile); err == nil || !strings.Contains(err.Error(), "not a directory") {
		t.Fatalf("NewLocal(file) error = %v, want not a directory", err)
	}
}
