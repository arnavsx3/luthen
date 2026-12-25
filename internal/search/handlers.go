package search

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

type putDocumentRequest struct {
	Title string `json:"title"`
	Body  string `json:"body"`
}

type documentResponse struct {
	UserID  pgtype.UUID `json:"user_id"`
	DocID   pgtype.UUID `json:"doc_id"`
	Version int64       `json:"version"`
}

type fenceRequest struct {
	Epoch     int64       `json:"epoch"`
	RequestID pgtype.UUID `json:"request_id"`
}

type eraseRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type fenceResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseResponse struct {
	DeletedSourceDocs int64 `json:"deleted_source_docs"`
}

type attestationResponse struct {
	Service             string    `json:"service"`
	ResidualPII         int64     `json:"residual_pii"`
	SourceResidualDocs  int64     `json:"source_residual_docs"`
	DerivedResidualDocs int64     `json:"derived_residual_docs"`
	OutboxPending       int64     `json:"outbox_pending"`
	IndexLagMS          int64     `json:"index_lag_ms"`
	CheckedAt           time.Time `json:"checked_at"`
}

type searchDocumentResponse struct {
	UserID    pgtype.UUID `json:"user_id"`
	DocID     pgtype.UUID `json:"doc_id"`
	Title     string      `json:"title"`
	Body      string      `json:"body"`
	Version   int64       `json:"version"`
	UpdatedAt time.Time   `json:"updated_at"`
}

type searchResponse struct {
	Results []searchDocumentResponse `json:"results"`
}

// Register adds Search's HTTP endpoints to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /v1/users/{user_id}/documents/{doc_id}", s.handlePutDocument)
	mux.HandleFunc("GET /v1/search", s.handleSearch)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/fence", s.handleFence)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/erase", s.handleErase)
	mux.HandleFunc("GET /internal/v1/users/{user_id}/attestation", s.handleAttestation)
}

func (s *Service) handlePutDocument(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	docID, err := api.PathUUID(r, "doc_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "doc_id must be a UUID", nil)
		return
	}
	var req putDocumentRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if strings.TrimSpace(req.Title) == "" || strings.TrimSpace(req.Body) == "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"title and body are required", nil)
		return
	}

	version, err := s.PutDocument(r.Context(), userID, docID, req.Title, req.Body)
	if err != nil {
		s.writeWriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, documentResponse{
		UserID:  userID,
		DocID:   docID,
		Version: version,
	})
}

func (s *Service) handleSearch(w http.ResponseWriter, r *http.Request) {
	results, err := s.Search(r.Context(), r.URL.Query().Get("q"))
	if err != nil {
		s.logger.Error("search failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	response := searchResponse{Results: make([]searchDocumentResponse, 0, len(results))}
	for _, result := range results {
		response.Results = append(response.Results, searchDocumentResponse{
			UserID:    result.UserID,
			DocID:     result.DocID,
			Title:     result.Title,
			Body:      result.Body,
			Version:   result.Version,
			UpdatedAt: result.UpdatedAt,
		})
	}
	api.WriteJSON(w, http.StatusOK, response)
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

	deleted, err := s.Erase(r.Context(), userID, req.Epoch)
	if err != nil {
		switch {
		case errors.Is(err, fence.ErrNotFenced):
			api.WriteError(w, http.StatusConflict, "not_fenced", "user is not fenced", nil)
		case errors.Is(err, fence.ErrEpochMismatch):
			api.WriteError(w, http.StatusConflict, "epoch_mismatch", "fence epoch mismatch", nil)
		default:
			s.logger.Error("erase search failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, eraseResponse{DeletedSourceDocs: deleted})
}

func (s *Service) handleAttestation(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	attestation, err := s.Attestation(r.Context(), userID)
	if err != nil {
		s.logger.Error("search attestation failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	api.WriteJSON(w, http.StatusOK, attestationResponse{
		Service:             "search",
		ResidualPII:         attestation.ResidualPII,
		SourceResidualDocs:  attestation.SourceResidualDocs,
		DerivedResidualDocs: attestation.DerivedResidualDocs,
		OutboxPending:       attestation.OutboxPending,
		IndexLagMS:          attestation.IndexLagMS,
		CheckedAt:           attestation.CheckedAt,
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
		s.logger.Error("search write failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
	}
}
