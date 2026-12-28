package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/evidence"
)

const (
	maxServiceResponseBytes = 1 << 20
	maxErrorMessageRunes    = 200
)

type identityClient struct {
	http    *http.Client
	baseURL string
	store   *Store
	clock   Clock
}

type profileClient struct {
	http    *http.Client
	baseURL string
}

type ordersClient struct {
	http    *http.Client
	baseURL string
}

type searchClient struct {
	http    *http.Client
	baseURL string
}

type keysClient struct {
	http    *http.Client
	baseURL string
}

type verifierClient struct {
	http    *http.Client
	baseURL string
}

type tombstoneRequest struct {
	UserID    pgtype.UUID `json:"user_id"`
	RequestID pgtype.UUID `json:"request_id"`
}

type tombstoneResponse struct {
	UserID pgtype.UUID `json:"user_id"`
	Epoch  int64       `json:"epoch"`
}

type fenceProfileRequest struct {
	Epoch     int64       `json:"epoch"`
	RequestID pgtype.UUID `json:"request_id"`
}

type fenceProfileResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseProfileRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type eraseProfileResponse struct {
	DeletedRows int64 `json:"deleted_rows"`
	ResidualPII int64 `json:"residual_pii"`
}

type fenceOrdersRequest struct {
	Epoch     int64       `json:"epoch"`
	RequestID pgtype.UUID `json:"request_id"`
}

type fenceOrdersResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseOrdersRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type eraseOrdersResponse struct {
	Anonymized      bool  `json:"anonymized"`
	RetainedRecords int64 `json:"retained_records"`
}

type fenceSearchRequest struct {
	Epoch     int64       `json:"epoch"`
	RequestID pgtype.UUID `json:"request_id"`
}

type fenceSearchResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseSearchRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type eraseSearchResponse struct {
	DeletedSourceDocs int64 `json:"deleted_source_docs"`
}

type revokeKeysRequest struct {
	RequestID pgtype.UUID `json:"request_id"`
	Epoch     int64       `json:"epoch"`
}

type revokeKeysResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
}

type verifierEvidenceRequest struct {
	RequestID      pgtype.UUID `json:"request_id"`
	UserID         pgtype.UUID `json:"user_id"`
	TombstoneEpoch int64       `json:"tombstone_epoch"`
}

func (c *identityClient) Tombstone(ctx context.Context, req Request) error {
	var response tombstoneResponse
	if err := callService(ctx, c.http, "identity", http.MethodPost,
		c.baseURL+"/internal/v1/tombstones", tombstoneRequest{
			UserID:    req.UserID,
			RequestID: req.RequestID,
		}, &response); err != nil {
		return err
	}
	if response.UserID != req.UserID || response.Epoch <= 0 {
		return &StepError{Retryable: false, Message: "identity: invalid tombstone response"}
	}
	if err := c.store.SetTombstoneEpoch(ctx, req.RequestID, response.Epoch, c.clock.Now().UTC()); err != nil {
		if errors.Is(err, ErrTombstoneEpochConflict) {
			return &StepError{Retryable: false, Message: "identity: tombstone epoch conflict"}
		}
		return &StepError{Retryable: true, Message: "identity: store tombstone epoch failed"}
	}
	return nil
}

func (c *profileClient) Fence(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response fenceProfileResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/fence"
	if err := callService(ctx, c.http, "profile", http.MethodPost,
		c.baseURL+path, fenceProfileRequest{
			Epoch:     epoch,
			RequestID: req.RequestID,
		}, &response); err != nil {
		return err
	}
	if !response.Fenced || response.Epoch != epoch {
		return &StepError{Retryable: false, Message: "profile: unexpected fence response"}
	}
	return nil
}

func (c *profileClient) Erase(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response eraseProfileResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/erase"
	if err := callService(ctx, c.http, "profile", http.MethodPost,
		c.baseURL+path, eraseProfileRequest{
			RequestID: req.RequestID,
			Epoch:     epoch,
		}, &response); err != nil {
		return err
	}
	if response.ResidualPII != 0 {
		return &StepError{
			Retryable: false,
			Message:   fmt.Sprintf("profile: erase left %d residual rows", response.ResidualPII),
		}
	}
	return nil
}

func (c *ordersClient) Fence(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response fenceOrdersResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/fence"
	if err := callService(ctx, c.http, "orders", http.MethodPost,
		c.baseURL+path, fenceOrdersRequest{
			Epoch:     epoch,
			RequestID: req.RequestID,
		}, &response); err != nil {
		return err
	}
	if !response.Fenced || response.Epoch != epoch {
		return &StepError{Retryable: false, Message: "orders: unexpected fence response"}
	}
	return nil
}

func (c *ordersClient) Anonymize(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response eraseOrdersResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/erase"
	if err := callService(ctx, c.http, "orders", http.MethodPost,
		c.baseURL+path, eraseOrdersRequest{
			RequestID: req.RequestID,
			Epoch:     epoch,
		}, &response); err != nil {
		return err
	}
	if !response.Anonymized {
		return &StepError{Retryable: false, Message: "orders: unexpected erase response"}
	}
	return nil
}

func (c *searchClient) Fence(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response fenceSearchResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/fence"
	if err := callService(ctx, c.http, "search", http.MethodPost,
		c.baseURL+path, fenceSearchRequest{
			Epoch:     epoch,
			RequestID: req.RequestID,
		}, &response); err != nil {
		return err
	}
	if !response.Fenced || response.Epoch != epoch {
		return &StepError{Retryable: false, Message: "search: unexpected fence response"}
	}
	return nil
}

func (c *searchClient) Evict(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response eraseSearchResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/erase"
	if err := callService(ctx, c.http, "search", http.MethodPost,
		c.baseURL+path, eraseSearchRequest{
			RequestID: req.RequestID,
			Epoch:     epoch,
		}, &response); err != nil {
		return err
	}
	if response.DeletedSourceDocs < 0 {
		return &StepError{Retryable: false, Message: "search: unexpected erase response"}
	}
	return nil
}

func (c *keysClient) Revoke(ctx context.Context, req Request) error {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return err
	}
	var response revokeKeysResponse
	path := "/internal/v1/users/" + req.UserID.String() + "/revoke"
	if err := callService(ctx, c.http, "keys", http.MethodPost,
		c.baseURL+path, revokeKeysRequest{
			RequestID: req.RequestID,
			Epoch:     epoch,
		}, &response); err != nil {
		return err
	}
	if !response.Revoked || response.UserID != req.UserID ||
		response.LedgerIndex <= 0 || len(response.LedgerHash) != 64 {
		return &StepError{Retryable: false, Message: "keys: unexpected revoke response"}
	}
	return nil
}

// Verify asks the verifier to check all registered services and sign the
// completion evidence. It returns the exact raw envelope bytes from the
// verifier response after structural validation.
func (c *verifierClient) Verify(ctx context.Context, req Request) ([]byte, error) {
	epoch, err := requestTombstoneEpoch(req)
	if err != nil {
		return nil, err
	}
	data, err := callServiceBytes(ctx, c.http, "verifier", http.MethodPost,
		c.baseURL+"/internal/v1/evidence", verifierEvidenceRequest{
			RequestID:      req.RequestID,
			UserID:         req.UserID,
			TombstoneEpoch: epoch,
		})
	if err != nil {
		return nil, err
	}
	if _, err := evidence.ValidateEnvelope(data); err != nil {
		return nil, &StepError{Retryable: false, Message: "verifier: invalid evidence response"}
	}
	return data, nil
}

func requestTombstoneEpoch(req Request) (int64, error) {
	if req.TombstoneEpoch == nil || *req.TombstoneEpoch <= 0 {
		return 0, &StepError{Retryable: false, Message: "missing tombstone epoch"}
	}
	return *req.TombstoneEpoch, nil
}

type serviceErrorEnvelope struct {
	Error struct {
		Code string `json:"code"`
	} `json:"error"`
}

// callService performs one service JSON call and classifies failures as
// retryable or terminal. Stored messages contain only a stable code/status and
// never raw response bodies.
func callService(ctx context.Context, client *http.Client, service, method, rawURL string, body, dst any) error {
	data, err := callServiceBytes(ctx, client, service, method, rawURL, body)
	if err != nil {
		return err
	}
	if dst != nil {
		if err := json.Unmarshal(data, dst); err != nil {
			return &StepError{Retryable: false, Message: service + ": invalid response"}
		}
	}
	return nil
}

// callServiceBytes performs one service call and returns the exact response
// bytes while sharing callService's error classification.
func callServiceBytes(ctx context.Context, client *http.Client, service, method, rawURL string, body any) ([]byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return nil, &StepError{Retryable: false, Message: service + ": encode request"}
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, rawURL, reader)
	if err != nil {
		return nil, &StepError{Retryable: false, Message: service + ": build request"}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	resp, err := client.Do(req)
	if err != nil {
		cause := err.Error()
		var urlErr *url.Error
		if errors.As(err, &urlErr) && urlErr.Err != nil {
			cause = urlErr.Err.Error()
		}
		return nil, &StepError{
			Retryable: true,
			Message:   sanitizeErrorMessage(service + ": " + cause),
		}
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxServiceResponseBytes+1))
	if err != nil {
		return nil, &StepError{Retryable: true, Message: service + ": read response failed"}
	}
	if len(data) > maxServiceResponseBytes {
		return nil, &StepError{Retryable: false, Message: service + ": response too large"}
	}

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		code := ""
		var envelope serviceErrorEnvelope
		if json.Unmarshal(data, &envelope) == nil {
			code = sanitizeErrorCode(envelope.Error.Code)
		}
		retryable := resp.StatusCode == http.StatusRequestTimeout ||
			resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500
		if resp.StatusCode == http.StatusConflict && code == "verification_failed" {
			retryable = true
		}
		detail := fmt.Sprintf("http %d", resp.StatusCode)
		if code != "" {
			detail = code + " (" + detail + ")"
		}
		return nil, &StepError{
			Retryable: retryable,
			Message:   sanitizeErrorMessage(service + ": " + detail),
		}
	}
	return data, nil
}

func sanitizeErrorCode(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 64 {
		value = value[:64]
	}
	var b strings.Builder
	for _, r := range value {
		switch {
		case r >= 'a' && r <= 'z',
			r >= 'A' && r <= 'Z',
			r >= '0' && r <= '9',
			r == '_', r == '-', r == '.':
			b.WriteRune(r)
		}
	}
	return b.String()
}

func sanitizeErrorMessage(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > maxErrorMessageRunes {
		value = string(runes[:maxErrorMessageRunes])
	}
	return value
}
