package identity

import (
	"errors"
	"net/http"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

type tombstoneRequest struct {
	UserID    pgtype.UUID `json:"user_id"`
	RequestID pgtype.UUID `json:"request_id"`
}

type sessionRequest struct {
	UserID pgtype.UUID `json:"user_id"`
}

// Register adds Identity's HTTP endpoints to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/v1/tombstones", s.handleTombstone)
	mux.HandleFunc("GET /internal/v1/tombstones/{user_id}", s.handleGetTombstone)
	mux.HandleFunc("POST /v1/sessions", s.handleCreateSession)
}

func (s *Service) handleTombstone(w http.ResponseWriter, r *http.Request) {
	var req tombstoneRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.UserID.Valid || !req.RequestID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id and request_id are required UUIDs", nil)
		return
	}

	row, err := s.Tombstone(r.Context(), req.UserID, req.RequestID)
	if err != nil {
		switch {
		case errors.Is(err, ErrRequestIDConflict):
			api.WriteError(w, http.StatusConflict, "idempotency_conflict", "request_id belongs to another user", nil)
		default:
			s.logger.Error("tombstone failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, row)
}

func (s *Service) handleGetTombstone(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	row, err := s.GetTombstone(r.Context(), userID)
	if err != nil {
		switch {
		case errors.Is(err, ErrTombstoneNotFound):
			api.WriteError(w, http.StatusNotFound, "not_found", "tombstone not found", nil)
		default:
			s.logger.Error("get tombstone failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, row)
}

func (s *Service) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	var req sessionRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.UserID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id is a required UUID", nil)
		return
	}

	session, err := s.CreateSession(r.Context(), req.UserID)
	if err != nil {
		var missing *fence.MissingFenceRowError
		switch {
		case errors.Is(err, fence.ErrFenced):
			api.WriteError(w, http.StatusConflict, "fenced", "user is fenced", nil)
		case errors.As(err, &missing):
			s.logger.Warn("fence row missing; rejecting session", "error", err)
			api.WriteError(w, http.StatusConflict, "fenced", "fence check failed; failing closed", nil)
		default:
			s.logger.Error("create session failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusCreated, session)
}
