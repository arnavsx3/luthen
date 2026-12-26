package backup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/blobstore"
)

func testUUID(t *testing.T) pgtype.UUID {
	t.Helper()
	id, err := api.NewUUID()
	if err != nil {
		t.Fatalf("new uuid: %v", err)
	}
	return id
}

func TestEncryptDecryptRoundTripAndTamper(t *testing.T) {
	dek := bytes.Repeat([]byte{0x5a}, keySize)
	plaintext := []byte("synthetic export payload")
	blob, err := Encrypt(dek, plaintext)
	if err != nil {
		t.Fatalf("Encrypt: %v", err)
	}
	if bytes.Contains(blob, plaintext) {
		t.Fatal("encrypted blob contains plaintext")
	}
	got, err := Decrypt(dek, blob)
	if err != nil || !bytes.Equal(got, plaintext) {
		t.Fatalf("Decrypt = (%q, %v), want payload", got, err)
	}

	// Empty plaintext still round trips.
	emptyBlob, err := Encrypt(dek, nil)
	if err != nil {
		t.Fatalf("Encrypt empty: %v", err)
	}
	empty, err := Decrypt(dek, emptyBlob)
	if err != nil || len(empty) != 0 {
		t.Fatalf("Decrypt empty = (%q, %v)", empty, err)
	}

	if _, err := Decrypt(bytes.Repeat([]byte{0x11}, keySize), blob); err == nil {
		t.Fatal("Decrypt with wrong DEK succeeded")
	}
	for _, offset := range []int{0, len(blob) - 1} {
		tampered := append([]byte(nil), blob...)
		tampered[offset] ^= 0x01
		if _, err := Decrypt(dek, tampered); err == nil {
			t.Fatalf("Decrypt tampered byte %d succeeded", offset)
		}
	}
	if _, err := Decrypt(dek, blob[:10]); err == nil {
		t.Fatal("Decrypt truncated blob succeeded")
	}
	if _, err := Encrypt([]byte("short"), plaintext); !errors.Is(err, ErrInvalidDEK) {
		t.Fatalf("Encrypt short DEK = %v, want ErrInvalidDEK", err)
	}
	if _, err := Decrypt([]byte("short"), blob); !errors.Is(err, ErrInvalidDEK) {
		t.Fatalf("Decrypt short DEK = %v, want ErrInvalidDEK", err)
	}
}

type fakeKeys struct {
	keyID       pgtype.UUID
	dek         []byte
	getErr      error
	unwrapErr   error
	unwrapCalls int
}

func (f *fakeKeys) GetOrCreateDEK(ctx context.Context, userID pgtype.UUID) (pgtype.UUID, []byte, error) {
	if f.getErr != nil {
		return pgtype.UUID{}, nil, f.getErr
	}
	return f.keyID, append([]byte(nil), f.dek...), nil
}

func (f *fakeKeys) UnwrapDEK(ctx context.Context, userID, keyID pgtype.UUID) ([]byte, error) {
	f.unwrapCalls++
	if f.unwrapErr != nil {
		return nil, f.unwrapErr
	}
	return append([]byte(nil), f.dek...), nil
}

type trackingBlobs struct {
	inner    blobstore.BlobStore
	getCalls int
	lastPut  []byte
}

func (s *trackingBlobs) Put(ctx context.Context, id string, data []byte) error {
	s.lastPut = append([]byte(nil), data...)
	return s.inner.Put(ctx, id, data)
}

func (s *trackingBlobs) Get(ctx context.Context, id string) ([]byte, error) {
	s.getCalls++
	return s.inner.Get(ctx, id)
}

func TestCreateAndRestore(t *testing.T) {
	local, err := blobstore.NewLocal(t.TempDir())
	if err != nil {
		t.Fatalf("NewLocal: %v", err)
	}
	blobs := &trackingBlobs{inner: local}
	keys := &fakeKeys{keyID: testUUID(t), dek: bytes.Repeat([]byte{0x33}, keySize)}
	userID := testUUID(t)
	plaintext := []byte(`{"synthetic":"export"}`)

	created, err := Create(context.Background(), keys, blobs, userID, plaintext)
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if created.KeyID != keys.keyID {
		t.Fatalf("created key_id = %s, want %s", created.KeyID.String(), keys.keyID.String())
	}
	if err := blobstore.ValidateID(created.BlobID); err != nil {
		t.Fatalf("created blob_id %q is not a UUID: %v", created.BlobID, err)
	}
	if bytes.Contains(blobs.lastPut, plaintext) {
		t.Fatal("stored blob contains plaintext")
	}
	if bytes.Contains([]byte(created.BlobID), []byte(userID.String())) {
		t.Fatal("blob name contains user_id")
	}
	if _, err := local.Get(context.Background(), created.BlobID); err != nil {
		t.Fatalf("stored blob missing: %v", err)
	}

	blobs.getCalls = 0
	restored, err := Restore(context.Background(), keys, blobs, userID, created.KeyID, created.BlobID)
	if err != nil {
		t.Fatalf("Restore: %v", err)
	}
	if !bytes.Equal(restored, plaintext) {
		t.Fatalf("restored = %q, want %q", restored, plaintext)
	}
	if blobs.getCalls != 1 || keys.unwrapCalls != 1 {
		t.Fatalf("restore calls: get=%d unwrap=%d, want 1 and 1", blobs.getCalls, keys.unwrapCalls)
	}

	// Revoked/key-service refusal happens before the blob is even read.
	keys.unwrapErr = errors.New("user_revoked: user keys are revoked")
	blobs.getCalls = 0
	if _, err := Restore(context.Background(), keys, blobs, userID, created.KeyID, created.BlobID); err == nil ||
		!strings.Contains(err.Error(), "user_revoked") {
		t.Fatalf("revoked Restore error = %v, want user_revoked", err)
	}
	if blobs.getCalls != 0 {
		t.Fatalf("revoked Restore read the blob %d times, want 0", blobs.getCalls)
	}
}

func TestHTTPKeysClient(t *testing.T) {
	userID := testUUID(t)
	keyID := testUUID(t)
	dek := bytes.Repeat([]byte{0x77}, keySize)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("method = %s, want POST", r.Method)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/internal/v1/keys/get-or-create":
			var req struct {
				UserID pgtype.UUID `json:"user_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID != userID {
				t.Errorf("unexpected get-or-create request: %+v err=%v", req, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"key_id":  keyID,
				"dek_b64": base64.StdEncoding.EncodeToString(dek),
			})
		case "/internal/v1/keys/unwrap":
			var req struct {
				UserID pgtype.UUID `json:"user_id"`
				KeyID  pgtype.UUID `json:"key_id"`
			}
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.UserID != userID || req.KeyID != keyID {
				t.Errorf("unexpected unwrap request: %+v err=%v", req, err)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"dek_b64": base64.StdEncoding.EncodeToString(dek),
			})
		}
	}))
	defer server.Close()

	client := NewHTTPClient(server.URL, server.Client())
	ctx := context.Background()
	gotKeyID, gotDEK, err := client.GetOrCreateDEK(ctx, userID)
	if err != nil {
		t.Fatalf("GetOrCreateDEK: %v", err)
	}
	if gotKeyID != keyID || !bytes.Equal(gotDEK, dek) {
		t.Fatalf("GetOrCreateDEK = (%s, %x)", gotKeyID.String(), gotDEK)
	}
	gotDEK, err = client.UnwrapDEK(ctx, userID, keyID)
	if err != nil || !bytes.Equal(gotDEK, dek) {
		t.Fatalf("UnwrapDEK = (%x, %v)", gotDEK, err)
	}

	// Error responses surface stable code without attempting to decode a DEK.
	revokedServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = io.WriteString(w, `{"error":{"code":"user_revoked","message":"user keys are revoked"}}`)
	}))
	defer revokedServer.Close()
	_, err = NewHTTPClient(revokedServer.URL, revokedServer.Client()).UnwrapDEK(ctx, userID, keyID)
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.StatusCode != http.StatusForbidden ||
		apiErr.Code != "user_revoked" || !strings.Contains(err.Error(), "user_revoked") {
		t.Fatalf("revoked error = %#v", err)
	}

	badServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"dek_b64": "not-base64"})
	}))
	defer badServer.Close()
	if _, _, err := NewHTTPClient(badServer.URL, badServer.Client()).GetOrCreateDEK(ctx, userID); err == nil {
		t.Fatal("GetOrCreateDEK accepted invalid dek_b64")
	}
	if _, err := NewHTTPClient("", server.Client()).UnwrapDEK(ctx, userID, keyID); err == nil {
		t.Fatal("empty base URL did not fail")
	}
}
