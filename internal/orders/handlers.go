package orders

import (
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

type putCustomerRequest struct {
	Email    string `json:"email"`
	FullName string `json:"full_name"`
	Phone    string `json:"phone"`
}

type createOrderRequest struct {
	CustomerID      pgtype.UUID `json:"customer_id"`
	AmountCents     *int64      `json:"amount_cents"`
	Currency        string      `json:"currency"`
	Status          string      `json:"status"`
	ShippingName    string      `json:"shipping_name"`
	ShippingAddress string      `json:"shipping_address"`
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

type orderResponse struct {
	OrderID pgtype.UUID `json:"order_id"`
}

type fenceResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseResponse struct {
	Anonymized      bool  `json:"anonymized"`
	RetainedRecords int64 `json:"retained_records"`
}

type attestationResponse struct {
	Service          string    `json:"service"`
	ResidualPII      int64     `json:"residual_pii"`
	RetainedRecords  int64     `json:"retained_records"`
	BrokenReferences int64     `json:"broken_references"`
	CheckedAt        time.Time `json:"checked_at"`
}

// Register adds Orders' HTTP endpoints to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("PUT /v1/customers/{user_id}", s.handlePutCustomer)
	mux.HandleFunc("POST /v1/orders", s.handleCreateOrder)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/fence", s.handleFence)
	mux.HandleFunc("POST /internal/v1/users/{user_id}/erase", s.handleErase)
	mux.HandleFunc("GET /internal/v1/users/{user_id}/attestation", s.handleAttestation)
}

func (s *Service) handlePutCustomer(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	var req putCustomerRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if strings.TrimSpace(req.Email) == "" || strings.TrimSpace(req.FullName) == "" ||
		strings.TrimSpace(req.Phone) == "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"email, full_name, and phone are required", nil)
		return
	}

	err = s.UpsertCustomer(r.Context(), userID, CustomerInput{
		Email:    req.Email,
		FullName: req.FullName,
		Phone:    req.Phone,
	})
	if err != nil {
		s.writeWriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusOK, userResponse{UserID: userID})
}

func (s *Service) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	var req createOrderRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.CustomerID.Valid {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "customer_id is a required UUID", nil)
		return
	}
	if req.AmountCents == nil || *req.AmountCents < 0 {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"amount_cents must be a non-negative integer", nil)
		return
	}
	if !validCurrency(req.Currency) {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"currency must be a three-letter ISO code", nil)
		return
	}
	if strings.TrimSpace(req.Status) == "" ||
		strings.TrimSpace(req.ShippingName) == "" ||
		strings.TrimSpace(req.ShippingAddress) == "" {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"status, shipping_name, and shipping_address are required", nil)
		return
	}

	orderID, err := s.CreateOrder(r.Context(), OrderInput{
		CustomerID:      req.CustomerID,
		AmountCents:     *req.AmountCents,
		Currency:        req.Currency,
		Status:          req.Status,
		ShippingName:    req.ShippingName,
		ShippingAddress: req.ShippingAddress,
	})
	if err != nil {
		if errors.Is(err, ErrCustomerNotFound) {
			api.WriteError(w, http.StatusConflict, "customer_not_found", "customer not found", nil)
			return
		}
		s.writeWriteError(w, err)
		return
	}
	api.WriteJSON(w, http.StatusCreated, orderResponse{OrderID: orderID})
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

	result, err := s.Anonymize(r.Context(), userID, req.Epoch)
	if err != nil {
		switch {
		case errors.Is(err, fence.ErrNotFenced):
			api.WriteError(w, http.StatusConflict, "not_fenced", "user is not fenced", nil)
		case errors.Is(err, fence.ErrEpochMismatch):
			api.WriteError(w, http.StatusConflict, "epoch_mismatch", "fence epoch mismatch", nil)
		default:
			s.logger.Error("anonymize orders failed", "error", err)
			api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		}
		return
	}
	api.WriteJSON(w, http.StatusOK, eraseResponse{
		Anonymized:      result.Anonymized,
		RetainedRecords: result.RetainedRecords,
	})
}

func (s *Service) handleAttestation(w http.ResponseWriter, r *http.Request) {
	userID, err := api.PathUUID(r, "user_id")
	if err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "user_id must be a UUID", nil)
		return
	}
	attestation, err := s.Attestation(r.Context(), userID)
	if err != nil {
		s.logger.Error("orders attestation failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	api.WriteJSON(w, http.StatusOK, attestationResponse{
		Service:          "orders",
		ResidualPII:      attestation.ResidualPII,
		RetainedRecords:  attestation.RetainedRecords,
		BrokenReferences: attestation.BrokenReferences,
		CheckedAt:        attestation.CheckedAt,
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
		s.logger.Error("orders write failed", "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
	}
}

func validCurrency(value string) bool {
	if len(value) != 3 {
		return false
	}
	for i := 0; i < len(value); i++ {
		if value[i] < 'A' || value[i] > 'Z' {
			return false
		}
	}
	return true
}
