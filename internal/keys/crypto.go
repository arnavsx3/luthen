package keys

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	// KeySize is the size of a DEK or KEK in bytes.
	KeySize = 32
)

// ErrInvalidKEK means the configured KEK is not base64-encoded 32 bytes.
var ErrInvalidKEK = errors.New("KEK must be base64-encoded 32 bytes")

// ParseKEK decodes the KEK from its environment variable representation.
func ParseKEK(encoded string) ([]byte, error) {
	decoded, err := base64.StdEncoding.DecodeString(strings.TrimSpace(encoded))
	if err != nil || len(decoded) != KeySize {
		return nil, ErrInvalidKEK
	}
	return decoded, nil
}

// GenerateDEK returns a random 32-byte data encryption key.
func GenerateDEK() ([]byte, error) {
	dek := make([]byte, KeySize)
	if _, err := rand.Read(dek); err != nil {
		return nil, fmt.Errorf("generate DEK: %w", err)
	}
	return dek, nil
}

func dekAAD(userID, keyID pgtype.UUID) []byte {
	return []byte(userID.String() + ":" + keyID.String())
}

func newGCM(key []byte) (cipher.AEAD, error) {
	if len(key) != KeySize {
		return nil, fmt.Errorf("key must be %d bytes", KeySize)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

// WrapDEK encrypts a DEK with the KEK using AES-256-GCM. The AAD binds the
// wrapped key to the owning user and key ID. The result is nonce || ciphertext.
func WrapDEK(kek, dek []byte, userID, keyID pgtype.UUID) ([]byte, error) {
	if !userID.Valid || !keyID.Valid {
		return nil, errors.New("user_id and key_id are required to wrap a DEK")
	}
	if len(dek) != KeySize {
		return nil, fmt.Errorf("DEK must be %d bytes", KeySize)
	}
	gcm, err := newGCM(kek)
	if err != nil {
		return nil, fmt.Errorf("create KEK cipher: %w", err)
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("generate wrap nonce: %w", err)
	}
	sealed := gcm.Seal(nil, nonce, dek, dekAAD(userID, keyID))
	wrapped := make([]byte, 0, len(nonce)+len(sealed))
	wrapped = append(wrapped, nonce...)
	wrapped = append(wrapped, sealed...)
	return wrapped, nil
}

// UnwrapDEK authenticates and decrypts a wrapped DEK using the KEK and the
// user/key binding AAD.
func UnwrapDEK(kek, wrapped []byte, userID, keyID pgtype.UUID) ([]byte, error) {
	if !userID.Valid || !keyID.Valid {
		return nil, errors.New("user_id and key_id are required to unwrap a DEK")
	}
	gcm, err := newGCM(kek)
	if err != nil {
		return nil, fmt.Errorf("create KEK cipher: %w", err)
	}
	if len(wrapped) < gcm.NonceSize()+gcm.Overhead() {
		return nil, errors.New("wrapped DEK is truncated")
	}
	nonce := wrapped[:gcm.NonceSize()]
	ciphertext := wrapped[gcm.NonceSize():]
	dek, err := gcm.Open(nil, nonce, ciphertext, dekAAD(userID, keyID))
	if err != nil {
		return nil, errors.New("unwrap DEK: authentication failed")
	}
	if len(dek) != KeySize {
		return nil, fmt.Errorf("unwrapped DEK has invalid length %d", len(dek))
	}
	return dek, nil
}
