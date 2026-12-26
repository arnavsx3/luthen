package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestCLIBackupCreateAndRestore(t *testing.T) {
	dek := bytes.Repeat([]byte{0x19}, 32)
	keyID := "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"
	userID := "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb"
	var (
		mu      sync.Mutex
		revoked bool
	)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		isRevoked := revoked
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/v1/keys/get-or-create":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key_id":  keyID,
				"dek_b64": base64.StdEncoding.EncodeToString(dek),
			})
		case "/internal/v1/keys/unwrap":
			if isRevoked {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte(`{"error":{"code":"user_revoked","message":"user keys are revoked"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dek_b64": base64.StdEncoding.EncodeToString(dek),
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	root := filepath.Join(t.TempDir(), "blobs")
	t.Setenv("KEYS_URL", server.URL)
	t.Setenv("BLOB_ROOT", root)
	input := filepath.Join(t.TempDir(), "export.json")
	plaintext := []byte(`{"synthetic":"backup payload"}`)
	if err := os.WriteFile(input, plaintext, 0o600); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	if err := run([]string{"backup", "create", "--user", userID, "--in", input}, &stdout, &stderr); err != nil {
		t.Fatalf("backup create: %v", err)
	}
	var created struct {
		BlobID string `json:"blob_id"`
		KeyID  string `json:"key_id"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &created); err != nil {
		t.Fatalf("decode create output %q: %v", stdout.String(), err)
	}
	if created.KeyID != keyID || created.BlobID == "" {
		t.Fatalf("create output = %+v", created)
	}
	if strings.Contains(created.BlobID, userID) {
		t.Fatal("blob_id contains user_id")
	}
	blobBytes, err := os.ReadFile(filepath.Join(root, created.BlobID+".bin"))
	if err != nil {
		t.Fatalf("read stored blob: %v", err)
	}
	if bytes.Contains(blobBytes, plaintext) {
		t.Fatal("stored blob contains plaintext")
	}

	// Restore to a file.
	outFile := filepath.Join(t.TempDir(), "restored.json")
	stdout.Reset()
	if err := run([]string{"backup", "restore", "--user", userID,
		"--blob-id", created.BlobID, "--key-id", keyID, "--out", outFile}, &stdout, &stderr); err != nil {
		t.Fatalf("backup restore: %v", err)
	}
	restored, err := os.ReadFile(outFile)
	if err != nil {
		t.Fatalf("read restored file: %v", err)
	}
	if !bytes.Equal(restored, plaintext) {
		t.Fatalf("restored = %q, want %q", restored, plaintext)
	}
	if stdout.Len() != 0 {
		t.Fatalf("restore with --out wrote stdout: %q", stdout.String())
	}

	// Restore to stdout when --out is omitted.
	stdout.Reset()
	if err := run([]string{"backup", "restore", "--user", userID,
		"--blob-id", created.BlobID, "--key-id", keyID}, &stdout, &stderr); err != nil {
		t.Fatalf("backup restore stdout: %v", err)
	}
	if !bytes.Equal(stdout.Bytes(), plaintext) {
		t.Fatalf("restored stdout = %q, want %q", stdout.String(), plaintext)
	}

	// Revoked users fail at unwrap and never produce plaintext.
	mu.Lock()
	revoked = true
	mu.Unlock()
	revokedOut := filepath.Join(t.TempDir(), "revoked.out")
	stdout.Reset()
	err = run([]string{"backup", "restore", "--user", userID,
		"--blob-id", created.BlobID, "--key-id", keyID, "--out", revokedOut}, &stdout, &stderr)
	if err == nil || !strings.Contains(err.Error(), "user_revoked") {
		t.Fatalf("revoked restore error = %v, want user_revoked", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("revoked restore wrote stdout: %q", stdout.String())
	}
	if _, statErr := os.Stat(revokedOut); !os.IsNotExist(statErr) {
		t.Fatalf("revoked restore created output file: %v", statErr)
	}
}

func TestCLIBackupRejectsInvalidInput(t *testing.T) {
	cases := [][]string{
		{"backup"},
		{"backup", "unknown"},
		{"backup", "create", "--user", "not-a-uuid", "--in", "x"},
		{"backup", "create", "--user", "11111111-1111-4111-8111-111111111111"},
		{"backup", "restore", "--user", "11111111-1111-4111-8111-111111111111"},
		{"backup", "restore", "--user", "11111111-1111-4111-8111-111111111111",
			"--blob-id", "../escape", "--key-id", "22222222-2222-4222-8222-222222222222"},
	}
	for _, args := range cases {
		var stdout, stderr bytes.Buffer
		if err := run(args, &stdout, &stderr); err == nil {
			t.Fatalf("run(%v) succeeded, want error", args)
		}
	}
}
