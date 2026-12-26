package keys

import (
	"bytes"
	"encoding/base64"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
)

func mustTestUUID(t *testing.T) pgtype.UUID {
	t.Helper()
	id, err := api.NewUUID()
	if err != nil {
		t.Fatalf("new uuid: %v", err)
	}
	return id
}

func testKEK() []byte {
	return bytes.Repeat([]byte{0x42}, KeySize)
}

func TestParseKEK(t *testing.T) {
	valid := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{0x11}, KeySize))
	got, err := ParseKEK("  " + valid + " \n")
	if err != nil {
		t.Fatalf("ParseKEK valid: %v", err)
	}
	if len(got) != KeySize {
		t.Fatalf("KEK length = %d, want %d", len(got), KeySize)
	}

	cases := []string{
		"",
		"not base64!",
		base64.StdEncoding.EncodeToString([]byte("short")),
		base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, KeySize+1)),
	}
	for _, encoded := range cases {
		if _, err := ParseKEK(encoded); !errors.Is(err, ErrInvalidKEK) {
			t.Fatalf("ParseKEK(%q) error = %v, want ErrInvalidKEK", encoded, err)
		}
	}
}

func TestWrapUnwrapRoundTripAndAADBinding(t *testing.T) {
	kek := testKEK()
	dek, err := GenerateDEK()
	if err != nil {
		t.Fatalf("GenerateDEK: %v", err)
	}
	if len(dek) != KeySize {
		t.Fatalf("DEK length = %d, want %d", len(dek), KeySize)
	}
	userID := mustTestUUID(t)
	keyID := mustTestUUID(t)
	otherUser := mustTestUUID(t)
	otherKey := mustTestUUID(t)

	wrapped, err := WrapDEK(kek, dek, userID, keyID)
	if err != nil {
		t.Fatalf("WrapDEK: %v", err)
	}
	if bytes.Contains(wrapped, dek) {
		t.Fatal("wrapped DEK contains plaintext DEK bytes")
	}
	got, err := UnwrapDEK(kek, wrapped, userID, keyID)
	if err != nil {
		t.Fatalf("UnwrapDEK: %v", err)
	}
	if !bytes.Equal(got, dek) {
		t.Fatal("unwrapped DEK differs from original")
	}

	// AAD binds the wrapped DEK to the owning user and key ID.
	if _, err := UnwrapDEK(kek, wrapped, otherUser, keyID); err == nil {
		t.Fatal("unwrap with different user_id succeeded")
	}
	if _, err := UnwrapDEK(kek, wrapped, userID, otherKey); err == nil {
		t.Fatal("unwrap with different key_id succeeded")
	}
	// Wrong KEK and tampered ciphertext/nonce fail authentication.
	if _, err := UnwrapDEK(bytes.Repeat([]byte{0x24}, KeySize), wrapped, userID, keyID); err == nil {
		t.Fatal("unwrap with wrong KEK succeeded")
	}
	for _, offset := range []int{0, len(wrapped) - 1} {
		tampered := append([]byte(nil), wrapped...)
		tampered[offset] ^= 0x01
		if _, err := UnwrapDEK(kek, tampered, userID, keyID); err == nil {
			t.Fatalf("unwrap tampered byte %d succeeded", offset)
		}
	}
	if _, err := UnwrapDEK(kek, wrapped[:10], userID, keyID); err == nil {
		t.Fatal("unwrap truncated wrapped DEK succeeded")
	}
}

func TestWrapUnwrapRejectInvalidInputs(t *testing.T) {
	kek := testKEK()
	dek := bytes.Repeat([]byte{0x01}, KeySize)
	userID := mustTestUUID(t)
	keyID := mustTestUUID(t)

	if _, err := WrapDEK(bytes.Repeat([]byte{1}, KeySize-1), dek, userID, keyID); err == nil {
		t.Fatal("WrapDEK accepted short KEK")
	}
	if _, err := WrapDEK(kek, []byte("short"), userID, keyID); err == nil {
		t.Fatal("WrapDEK accepted short DEK")
	}
	if _, err := WrapDEK(kek, dek, pgtype.UUID{}, keyID); err == nil {
		t.Fatal("WrapDEK accepted invalid user_id")
	}
	if _, err := WrapDEK(kek, dek, userID, pgtype.UUID{}); err == nil {
		t.Fatal("WrapDEK accepted invalid key_id")
	}
	if _, err := UnwrapDEK(bytes.Repeat([]byte{1}, KeySize-1), []byte("x"), userID, keyID); err == nil {
		t.Fatal("UnwrapDEK accepted short KEK")
	}
}
