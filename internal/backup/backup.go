package backup

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"errors"
	"fmt"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/blobstore"
)

const keySize = 32

// ErrInvalidDEK means a key is not 32 bytes.
var ErrInvalidDEK = errors.New("DEK must be 32 bytes")

// KeysClient is the subset of the key-service API the backup helper needs.
// Restore always asks the key service to unwrap; there is no local key cache
// or fallback.
type KeysClient interface {
	GetOrCreateDEK(ctx context.Context, userID pgtype.UUID) (keyID pgtype.UUID, dek []byte, err error)
	UnwrapDEK(ctx context.Context, userID, keyID pgtype.UUID) (dek []byte, err error)
}

// CreateResult identifies the encrypted blob and the key that wrapped its DEK.
type CreateResult struct {
	BlobID string      `json:"blob_id"`
	KeyID  pgtype.UUID `json:"key_id"`
}

func newGCM(dek []byte) (cipher.AEAD, error) {
	if len(dek) != keySize {
		return nil, ErrInvalidDEK
	}
	block, err := aes.NewCipher(dek)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// Encrypt seals plaintext with AES-256-GCM using dek and a random nonce. The
// stored blob is nonce || ciphertext.
func Encrypt(dek, plaintext []byte) ([]byte, error) {
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, fmt.Errorf("create backup cipher: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate backup nonce: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, plaintext, nil)
	blob := make([]byte, 0, len(nonce)+len(sealed))
	blob = append(blob, nonce...)
	blob = append(blob, sealed...)
	return blob, nil
}

// Decrypt authenticates and opens a nonce || ciphertext blob.
func Decrypt(dek, blob []byte) ([]byte, error) {
	gcm, err := newGCM(dek)
	if err != nil {
		return nil, fmt.Errorf("create backup cipher: %w", err)
	}
	if len(blob) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("encrypted blob is truncated")
	}
	nonce := blob[:gcm.NonceSize()]
	ciphertext := blob[gcm.NonceSize():]
	plaintext, err := gcm.Open(nil, nonce, ciphertext, nil)
	if err != nil {
		return nil, errors.New("decrypt backup: authentication failed")
	}
	return plaintext, nil
}

// Create obtains a DEK through the key service, encrypts plaintext, and stores
// the encrypted bytes under a fresh opaque UUID blob ID.
func Create(ctx context.Context, keys KeysClient, blobs blobstore.BlobStore, userID pgtype.UUID, plaintext []byte) (CreateResult, error) {
	if keys == nil || blobs == nil {
		return CreateResult{}, errors.New("backup: keys client and blob store are required")
	}
	if !userID.Valid {
		return CreateResult{}, errors.New("backup: user_id must be a UUID")
	}
	keyID, dek, err := keys.GetOrCreateDEK(ctx, userID)
	if err != nil {
		return CreateResult{}, fmt.Errorf("obtain backup key: %w", err)
	}
	defer clear(dek)
	encrypted, err := Encrypt(dek, plaintext)
	if err != nil {
		return CreateResult{}, err
	}
	blobUUID, err := api.NewUUID()
	if err != nil {
		return CreateResult{}, err
	}
	blobID := blobUUID.String()
	if err := blobs.Put(ctx, blobID, encrypted); err != nil {
		return CreateResult{}, fmt.Errorf("store encrypted backup: %w", err)
	}
	return CreateResult{BlobID: blobID, KeyID: keyID}, nil
}

// Restore unwraps the DEK through the key service before reading or decrypting
// the blob. A revoked user fails at unwrap and the blob is never touched.
func Restore(ctx context.Context, keys KeysClient, blobs blobstore.BlobStore, userID, keyID pgtype.UUID, blobID string) ([]byte, error) {
	if keys == nil || blobs == nil {
		return nil, errors.New("backup: keys client and blob store are required")
	}
	if !userID.Valid || !keyID.Valid {
		return nil, errors.New("backup: user_id and key_id must be UUIDs")
	}
	dek, err := keys.UnwrapDEK(ctx, userID, keyID)
	if err != nil {
		return nil, fmt.Errorf("unwrap backup key: %w", err)
	}
	defer clear(dek)
	encrypted, err := blobs.Get(ctx, blobID)
	if err != nil {
		return nil, fmt.Errorf("read encrypted backup: %w", err)
	}
	plaintext, err := Decrypt(dek, encrypted)
	if err != nil {
		return nil, err
	}
	return plaintext, nil
}
