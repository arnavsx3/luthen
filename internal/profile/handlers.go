package profile

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

type putProfileRequest struct {
	Email    string  `json:"email"`
	FullName string  `json:"full_name"`
	Bio      *string `json:"bio"`
}

type fenceRequest struct {
	Epoch     int64       `json:"epoch"`
	RequestID pgtype.UUID `json:"request_id"`
}

type eraseRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type userResponse struct {
	UserID pgtype.UUID `json:"user_id"`
}

type fenceResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseResponse struct {
	DeletedRows int64 `json:"deleted_rows"`
	ResidualPII int64 `json:"residual_pii"`
}

type attestationResponse struct {
	Service     string    `json:"service"`
	ResidualPII int64     `json:"residual_pii"`
	CheckedAt   time.Time `json:"checked_at"`
}

// Register adds Profile's HTTP endpoints to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /v1/profiles/{user_id}", s.handlePutProfile)
	mux.HandleFunc("GET /v1/profiles/{user_id}", s.handleGetProfile)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/fence", s.handleFence)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/erase", s.handleErase)
	mux.HandleFunc("GET /internal/v1/users/{user_id}/attestation", s.handleAttestation)
}

func (s *Service) handlePutProfile(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	var req putProfileRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if strings.TrimSpace(req.Email) == "" || strings.TrimSpace(req.FullName) == "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "email and full_name are required", nil)
		return
	}

	err = s.UpsertProfile(r.Context(), userID, ProfileInput{
		Email:    req.Email,
		FullName: req.FullName,
		Bio:      req.Bio,
	})
	if err != nil {
		s.writeWriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, userResponse{UserID: userID})
}

func (s *Service) handleGetProfile(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	row, err := s.GetProfile(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, ErrProfileNotFound):
			api.WriteError(w, http.StatusNotFound, "not_found", "profile not found", nil)
		default:
			s.logger.Error("get profile failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, row)
}

func (s *Service) handleFence(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	var req fenceRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.RequestID.Valid || req.Epoch <= 0 {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "request_id and positive epoch are required", nil)
		return
	}

	actual, err := s.InstallFence(r.Context(), userID, req.Epoch)
	if err != nil {
		s.logger.Error("install fence failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	api.WriteJSON(w, http.StatusOK, fenceResponse{Fenced: true, Epoch: actual})
}

func (s *Service) handleErase(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	var req eraseRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.RequestID.Valid || req.Epoch <= 0 {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "request_id and positive epoch are required", nil)
		return
	}

	deleted, residual, err := s.Erase(r.Context(), userID, req.Epoch)
	if err != nil {
		switch {
		case errors.Is(err, fence.ErrNotFenced):
			api.WriteError(w, http.StatusConflict, "not_fenced", "user is not fenced", nil)
		case errors.Is(err, fence.ErrEpochMismatch):
			api.WriteError(w, http.StatusConflict, "epoch_mismatch", "fence epoch mismatch", nil)
		default:
			s.logger.Error("erase profile failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, eraseResponse{DeletedRows: deleted, ResidualPII: residual})
}

func (s *Service) handleAttestation(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	residual, err := s.Attestation(r.Context(), userID)
	if err != nil {
		s.logger.Error("profile attestation failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	api.WriteJSON(w, http.StatusOK, attestationResponse{
		Service:     "profile",
		ResidualPII: residual,
		CheckedAt:   time.Now().UTC(),
	})
}

func (s *Service) writeWriteError(w http.ResponseWriter, err error) {
	var missing *fence.MissingFenceRowError
	switch {
	case errors.Is(err, fence.ErrFenced):
		api.WriteError(w, http.StatusConflict, "fenced", "user is fenced", nil)
	case errors.As(err, &missing):
		s.logger.Warn("fence row missing; rejecting write", "error", err)
		api.WriteError(w, http.StatusConflict, "fenced", "fence check failed; failing closed", nil)
	default:
		s.logger.Error("profile write failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
	}
}
