package orchestrator

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
)

const maxIdempotencyKeyLen = 128

type createRequest struct {
	UserID pgtype.UUID `json:"user_id"`
}

type createResponse struct {
	RequestID pgtype.UUID `json:"request_id"`
	Status    string      `json:"status"`
}

type stepStatusResponse struct {
	Name      string  `json:"name"`
	Position  int     `json:"position"`
	Status    string  `json:"status"`
	Attempts  int     `json:"attempts"`
	LastError *string `json:"last_error"`
}

type requestStatusResponse struct {
	RequestID         pgtype.UUID          `json:"request_id"`
	UserID            pgtype.UUID          `json:"user_id"`
	Status            string               `json:"status"`
	TombstoneEpoch    *int64               `json:"tombstone_epoch"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
	CompletedAt       *time.Time           `json:"completed_at"`
	LastError         *string              `json:"last_error"`
	Steps             []stepStatusResponse `json:"steps"`
	EvidenceAvailable bool                 `json:"evidence_available"`
}

// Register adds the orchestrator HTTP endpoints to mux.
func (o *Orchestrator) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/deletion-requests", o.handleCreateRequest)
	mux.HandleFunc("GET /v1/deletion-requests/{request_id}", o.handleGetRequest)
	mux.HandleFunc("GET /v1/deletion-requests/{request_id}/evidence", o.handleGetEvidence)
}

// RunOnce is the test and worker entry point for executing one runnable step.
func (o *Orchestrator) RunOnce(ctx context.Context) (bool, error) {
	return o.worker.RunOnce(ctx)
}

// RunWorker runs the worker loop until ctx is canceled.
func (o *Orchestrator) RunWorker(ctx context.Context) error {
	return o.worker.Run(ctx)
}

func (o *Orchestrator) handleCreateRequest(w http.ResponseWriter, r *http.Request) {
	key := r.Header.Get("Idempotency-Key")
	if strings.TrimSpace(key) == "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key header is required", nil)
		return
	}
	if len(key) > maxIdempotencyKeyLen {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "Idempotency-Key header is too long", nil)
		return
	}
	var req createRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.UserID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id is a required UUID", nil)
		return
	}

	result, err := o.store.CreateRequest(r.Context(), key, req.UserID, o.worker.plan, o.worker.clock.Now().UTC())
	if err != nil {
		var inProgress *RequestInProgressError
		switch {
		case errors.Is(err, ErrIdempotencyConflict):
			api.WriteError(w, http.StatusConflict, "idempotency_conflict", "idempotency key belongs to another user", nil)
		case errors.As(err, &inProgress):
			api.WriteError(w, http.StatusConflict, "request_in_progress", "user already has an active deletion request",
				map[string]string{"request_id": inProgress.RequestID.String()})
		default:
			o.logger.Error("create deletion request failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusAccepted, createResponse{
		RequestID: result.RequestID,
		Status:    result.Status,
	})
}

func (o *Orchestrator) handleGetRequest(w http.ResponseWriter, r *http.Request) {
	requestID, err := api.PathUUID(r, "request_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "request_id must be a UUID", nil)
		return
	}
	view, err := o.store.GetRequest(r.Context(), requestID)
	if err != nil {
		switch {
		case errors.Is(err, ErrRequestNotFound):
			api.WriteError(w, http.StatusNotFound, "not_found", "deletion request not found", nil)
		default:
			o.logger.Error("get deletion request failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	steps := make([]stepStatusResponse, 0, len(view.Steps))
	for _, step := range view.Steps {
		steps = append(steps, stepStatusResponse{
			Name:      step.Name,
			Position:  step.Position,
			Status:    step.Status,
			Attempts:  step.Attempts,
			LastError: step.LastError,
		})
	}
	api.WriteJSON(w, http.StatusOK, requestStatusResponse{
		RequestID:         view.RequestID,
		UserID:            view.UserID,
		Status:            view.Status,
		TombstoneEpoch:    view.TombstoneEpoch,
		CreatedAt:         view.CreatedAt,
		UpdatedAt:         view.UpdatedAt,
		CompletedAt:       view.CompletedAt,
		LastError:         view.LastError,
		Steps:             steps,
		EvidenceAvailable: view.EvidenceAvailable,
	})
}

func (o *Orchestrator) handleGetEvidence(w http.ResponseWriter, r *http.Request) {
	requestID, err := api.PathUUID(r, "request_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "request_id must be a UUID", nil)
		return
	}
	envelope, err := o.store.GetEvidence(r.Context(), requestID)
	if err != nil {
		switch {
		case errors.Is(err, ErrRequestNotFound):
			api.WriteError(w, http.StatusNotFound, "not_found", "deletion request not found", nil)
		case errors.Is(err, ErrEvidenceNotReady):
			api.WriteError(w, http.StatusConflict, "evidence_not_ready", "evidence is not available yet", nil)
		default:
			o.logger.Error("get evidence failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(envelope); err != nil {
		o.logger.Warn("write evidence response failed", "error", err)
	}
}
