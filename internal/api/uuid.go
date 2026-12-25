package api

import (
	"crypto/rand"
	"errors"
	"fmt"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"
)

// ParseUUID parses a canonical UUID string into a valid pgtype.UUID.
func ParseUUID(value string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(value); err != nil {
		return pgtype.UUID{}, err
	}
	if !id.Valid {
		return pgtype.UUID{}, errors.New("UUID is required")
	}
	return id, nil
}

// PathUUID parses a named path parameter as a UUID.
func PathUUID(r *http.Request, name string) (pgtype.UUID, error) {
	value := r.PathValue(name)
	if value == "" {
		return pgtype.UUID{}, errors.New("UUID path parameter is required")
	}
	return ParseUUID(value)
}

// NewUUID generates a random version 4 UUID.
func NewUUID() (pgtype.UUID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return pgtype.UUID{}, fmt.Errorf("generate uuid: %w", err)
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return pgtype.UUID{Bytes: b, Valid: true}, nil
}
