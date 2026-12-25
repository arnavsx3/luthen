package profile

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestProfileHandlersRejectInvalidInput(t *testing.T) {
	mux := http.NewServeMux()
	NewService(nil, nil).Register(mux)

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "put invalid user id",
			method: http.MethodPut,
			path:   "/v1/profiles/not-a-uuid",
			body:   `{"email":"a@example.test","full_name":"A"}`,
		},
		{
			name:   "put missing email",
			method: http.MethodPut,
			path:   "/v1/profiles/11111111-1111-4111-8111-111111111111",
			body:   `{"full_name":"A"}`,
		},
		{
			name:   "put unknown field",
			method: http.MethodPut,
			path:   "/v1/profiles/11111111-1111-4111-8111-111111111111",
			body:   `{"email":"a@example.test","full_name":"A","role":"admin"}`,
		},
		{
			name:   "get invalid user id",
			method: http.MethodGet,
			path:   "/v1/profiles/not-a-uuid",
		},
		{
			name:   "fence zero epoch",
			method: http.MethodPost,
			path:   "/internal/v1/users/11111111-1111-4111-8111-111111111111/fence",
			body:   `{"epoch":0,"request_id":"22222222-2222-4222-8222-222222222222"}`,
		},
		{
			name:   "fence missing request id",
			method: http.MethodPost,
			path:   "/internal/v1/users/11111111-1111-4111-8111-111111111111/fence",
			body:   `{"epoch":1}`,
		},
		{
			name:   "erase missing request id",
			method: http.MethodPost,
			path:   "/internal/v1/users/11111111-1111-4111-8111-111111111111/erase",
			body:   `{"epoch":1}`,
		},
		{
			name:   "erase zero epoch",
			method: http.MethodPost,
			path:   "/internal/v1/users/11111111-1111-4111-8111-111111111111/erase",
			body:   `{"epoch":0,"request_id":"22222222-2222-4222-8222-222222222222"}`,
		},
		{
			name:   "attestation invalid user id",
			method: http.MethodGet,
			path:   "/internal/v1/users/not-a-uuid/attestation",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, req)

			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, http.StatusBadRequest, rec.Body.String())
			}
			var payload struct {
				Error struct {
					Code string `json:"code"`
				} `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode error response: %v", err)
			}
			if payload.Error.Code != "invalid_request" {
				t.Fatalf("error code = %q, want invalid_request", payload.Error.Code)
			}
		})
	}
}
