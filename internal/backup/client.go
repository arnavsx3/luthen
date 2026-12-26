package backup

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
)

const maxKeysResponseBytes = 1 << 20

// APIError is a sanitized key-service error response.
type APIError struct {
	StatusCode int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.Code == "" {
		return fmt.Sprintf("key service returned HTTP %d", e.StatusCode)
	}
	if e.Message != "" {
		return e.Code + ": " + e.Message
	}
	return e.Code
}

// HTTPClient implements KeysClient over the key service HTTP API.
type HTTPClient struct {
	baseURL string
	http    *http.Client
}

// NewHTTPClient returns a keys HTTP client against baseURL.
func NewHTTPClient(baseURL string, client *http.Client) *HTTPClient {
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second}
	}
	return &HTTPClient{
		baseURL: strings.TrimRight(strings.TrimSpace(baseURL), "/"),
		http:    client,
	}
}

type keyResponse struct {
	KeyID  pgtype.UUID `json:"key_id"`
	DEKB64 string      `json:"dek_b64"`
}

type unwrapResponse struct {
	DEKB64 string `json:"dek_b64"`
}

// GetOrCreateDEK calls POST /internal/v1/keys/get-or-create.
func (c *HTTPClient) GetOrCreateDEK(ctx context.Context, userID pgtype.UUID) (pgtype.UUID, []byte, error) {
	var response keyResponse
	if err := c.post(ctx, "/internal/v1/keys/get-or-create",
		map[string]any{"user_id": userID}, &response); err != nil {
		return pgtype.UUID{}, nil, err
	}
	if !response.KeyID.Valid {
		return pgtype.UUID{}, nil, errors.New("key service: missing key_id")
	}
	dek, err := decodeDEK(response.DEKB64)
	if err != nil {
		return pgtype.UUID{}, nil, err
	}
	return response.KeyID, dek, nil
}

// UnwrapDEK calls POST /internal/v1/keys/unwrap. Errors such as user_revoked
// are returned before any local decryption is attempted.
func (c *HTTPClient) UnwrapDEK(ctx context.Context, userID, keyID pgtype.UUID) ([]byte, error) {
	var response unwrapResponse
	if err := c.post(ctx, "/internal/v1/keys/unwrap", map[string]any{
		"user_id": userID,
		"key_id":  keyID,
	}, &response); err != nil {
		return nil, err
	}
	return decodeDEK(response.DEKB64)
}

func decodeDEK(encoded string) ([]byte, error) {
	dek, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(dek) != keySize {
		return nil, errors.New("key service: invalid dek_b64")
	}
	return dek, nil
}

func (c *HTTPClient) post(ctx context.Context, path string, body, dst any) error {
	if c.baseURL == "" {
		return errors.New("keys URL is required")
	}
	encoded, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("encode key request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.baseURL+path, bytes.NewReader(encoded))
	if err != nil {
		return fmt.Errorf("build key request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return fmt.Errorf("call key service: %w", err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxKeysResponseBytes+1))
	if err != nil {
		return errors.New("read key service response failed")
	}
	if len(data) > maxKeysResponseBytes {
		return errors.New("key service response too large")
	}
	if resp.StatusCode != http.StatusOK {
		apiErr := &APIError{StatusCode: resp.StatusCode}
		var envelope api.ErrorResponse
		if json.Unmarshal(data, &envelope) == nil {
			apiErr.Code = envelope.Error.Code
			apiErr.Message = envelope.Error.Message
		}
		return apiErr
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return errors.New("key service returned invalid JSON")
	}
	return nil
}
