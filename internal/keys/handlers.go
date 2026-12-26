package keys

import (
	"encoding/base64"
	"errors"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
)

type getOrCreateRequest struct {
	UserID pgtype.UUID `json:"user_id"`
}

type getOrCreateResponse struct {
	KeyID  pgtype.UUID `json:"key_id"`
	DEKB64 string      `json:"dek_b64"`
}

type unwrapRequest struct {
	UserID pgtype.UUID `json:"user_id"`
	KeyID  pgtype.UUID `json:"key_id"`
}

type unwrapResponse struct {
	DEKB64 string `json:"dek_b64"`
}

type revokeRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type revokeResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	RevokedAt   time.Time   `json:"revoked_at"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
	KeyIDs      []string    `json:"key_ids"`
}

type revocationResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	RevokedAt   *time.Time  `json:"revoked_at"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
}

// Register adds the key service's HTTP endpoints to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/v1/keys/get-or-create", s.handleGetOrCreate)
	mux.HandleFunc("POST /internal/v1/keys/unwrap", s.handleUnwrap)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/revoke", s.handleRevoke)
	mux.HandleFunc("GET /internal/v1/users/{user_id}/revocation", s.handleRevocation)
}

func (s *Service) handleGetOrCreate(w http.ResponseWriter, r *http.Request) {
	var req getOrCreateRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.UserID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	material, err := s.GetOrCreateDEK(r.Context(), req.UserID)
	if err != nil {
		s.writeKeyError(w, err)
		return
	}
	defer clear(material.DEK)
	api.WriteJSON(w, http.StatusOK, getOrCreateResponse{
		KeyID:  material.KeyID,
		DEKB64: base64.StdEncoding.EncodeToString(material.DEK),
	})
}

func (s *Service) handleUnwrap(w http.ResponseWriter, r *http.Request) {
	var req unwrapRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.UserID.Valid || !req.KeyID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id and key_id must be UUIDs", nil)
		return
	}
	dek, err := s.Unwrap(r.Context(), req.UserID, req.KeyID)
	if err != nil {
		s.writeKeyError(w, err)
		return
	}
	defer clear(dek)
	api.WriteJSON(w, http.StatusOK, unwrapResponse{
		DEKB64: base64.StdEncoding.EncodeToString(dek),
	})
}

func (s *Service) handleRevoke(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	var req revokeRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.RequestID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "request_id must be a UUID", nil)
		return
	}
	if req.Epoch <= 0 {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "epoch must be positive", nil)
		return
	}
	revocation, err := s.Revoke(r.Context(), userID, req.RequestID, req.Epoch)
	if err != nil {
		s.writeKeyError(w, err)
		return
	}
	keyIDs := append([]string(nil), revocation.KeyIDs...)
	if keyIDs == nil {
		keyIDs = make([]string, 0)
	}
	api.WriteJSON(w, http.StatusOK, revokeResponse{
		UserID:      revocation.UserID,
		Revoked:     true,
		RevokedAt:   revocation.RevokedAt.UTC(),
		LedgerIndex: revocation.LedgerIndex,
		LedgerHash:  revocation.LedgerHash,
		KeyIDs:      keyIDs,
	})
}

func (s *Service) handleRevocation(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	revocation, revoked, err := s.Revocation(r.Context(), userID)
	if err != nil {
		s.writeKeyError(w, err)
		return
	}
	response := revocationResponse{
		UserID:  userID,
		Revoked: revoked,
	}
	if revoked {
		revokedAt := revocation.RevokedAt.UTC()
		response.RevokedAt = &revokedAt
		response.LedgerIndex = revocation.LedgerIndex
		response.LedgerHash = revocation.LedgerHash
	}
	api.WriteJSON(w, http.StatusOK, response)
}

func (s *Service) writeKeyError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrInvalidUserID),
		errors.Is(err, ErrInvalidKeyID),
		errors.Is(err, ErrInvalidRequestID),
		errors.Is(err, ErrInvalidEpoch):
		api.WriteError(w, http.StatusBadRequest, "invalid_request", err.Error(), nil)
	case errors.Is(err, ErrUserRevoked):
		api.WriteError(w, http.StatusForbidden, "user_revoked", "user keys are revoked", nil)
	case errors.Is(err, ErrKeyNotFound):
		api.WriteError(w, http.StatusNotFound, "key_not_found", "key not found", nil)
	default:
		s.logger.Error("key operation failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
	}
}
