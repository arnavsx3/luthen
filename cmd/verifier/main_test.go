package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/arnavsx3/luthen/internal/evidence"
)

func TestManifestReadyCheck(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "policy-manifest.json")
	content := []byte(`{"schema_version":1}`)
	if err := os.WriteFile(path, content, 0o644); err != nil {
		t.Fatal(err)
	}
	hash := evidence.ManifestHash(content)

	ready := manifestReadyCheck(path, hash)
	if err := ready.Check(context.Background()); err != nil {
		t.Fatalf("ready check failed for unchanged manifest: %v", err)
	}
	if ready.Check == nil || ready.Name != "manifest" {
		t.Fatalf("unexpected ready check: %+v", ready)
	}

	wrongHash := "sha256:" + strings.Repeat("0", 64)
	if err := manifestReadyCheck(path, wrongHash).Check(context.Background()); err == nil {
		t.Fatal("ready check accepted wrong hash")
	}
	if err := os.WriteFile(path, append(content, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := manifestReadyCheck(path, hash).Check(context.Background()); err == nil {
		t.Fatal("ready check accepted changed manifest bytes")
	}
	if err := manifestReadyCheck(filepath.Join(dir, "missing.json"), hash).Check(context.Background()); err == nil {
		t.Fatal("ready check accepted missing manifest")
	}
}

func TestParsePositiveDuration(t *testing.T) {
	t.Setenv("VERIFY_WAIT", "")
	if got, err := parsePositiveDuration("VERIFY_WAIT", 5*time.Second); err != nil || got != 5*time.Second {
		t.Fatalf("default = %s, err = %v", got, err)
	}
	t.Setenv("VERIFY_WAIT", "250ms")
	if got, err := parsePositiveDuration("VERIFY_WAIT", 5*time.Second); err != nil || got != 250*time.Millisecond {
		t.Fatalf("parsed = %s, err = %v", got, err)
	}
	for _, invalid := range []string{"0s", "-1s", "soon"} {
		t.Setenv("VERIFY_WAIT", invalid)
		if _, err := parsePositiveDuration("VERIFY_WAIT", 5*time.Second); err == nil {
			t.Errorf("accepted invalid VERIFY_WAIT %q", invalid)
		}
	}
}
