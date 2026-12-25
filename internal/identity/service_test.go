package identity

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"testing"
)

func TestNewSessionTokenStoresHashOnly(t *testing.T) {
	token, err := newSessionToken()
	if err != nil {
		t.Fatalf("newSessionToken returned error: %v", err)
	}
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		t.Fatalf("decode token: %v", err)
	}
	if len(raw) != 32 {
		t.Fatalf("token entropy = %d bytes, want 32", len(raw))
	}

	want := sha256.Sum256([]byte(token))
	got := hashToken(token)
	if !bytes.Equal(got, want[:]) {
		t.Fatalf("hashToken = %x, want %x", got, want)
	}
	if bytes.Contains(got, []byte(token)) || bytes.Equal(got, []byte(token)) {
		t.Fatal("token hash must not contain the plaintext token")
	}

	other, err := newSessionToken()
	if err != nil {
		t.Fatalf("second newSessionToken returned error: %v", err)
	}
	if other == token {
		t.Fatal("two generated session tokens were identical")
	}
}
