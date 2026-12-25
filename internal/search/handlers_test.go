package search

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestSearchHandlersRejectInvalidInput(t *testing.T) {
	mux := http.NewServeMux()
	NewService(nil, nil, nil).Register(mux)

	validUser := "11111111-1111-4111-8111-111111111111"
	validDoc := "33333333-3333-4333-8333-333333333331"
	validRequest := "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "put document invalid user id",
			method: http.MethodPut,
			path:   "/v1/users/not-a-uuid/documents/" + validDoc,
			body:   `{"title":"Note","body":"Body"}`,
		},
		{
			name:   "put document invalid doc id",
			method: http.MethodPut,
			path:   "/v1/users/" + validUser + "/documents/not-a-uuid",
			body:   `{"title":"Note","body":"Body"}`,
		},
		{
			name:   "put document missing title",
			method: http.MethodPut,
			path:   "/v1/users/" + validUser + "/documents/" + validDoc,
			body:   `{"body":"Body"}`,
		},
		{
			name:   "put document missing body",
			method: http.MethodPut,
			path:   "/v1/users/" + validUser + "/documents/" + validDoc,
			body:   `{"title":"Note"}`,
		},
		{
			name:   "put document unknown field",
			method: http.MethodPut,
			path:   "/v1/users/" + validUser + "/documents/" + validDoc,
			body:   `{"title":"Note","body":"Body","extra":true}`,
		},
		{
			name:   "put document invalid json",
			method: http.MethodPut,
			path:   "/v1/users/" + validUser + "/documents/" + validDoc,
			body:   `{`,
		},
		{
			name:   "fence invalid user id",
			method: http.MethodPost,
			path:   "/internal/v1/users/not-a-uuid/fence",
			body:   `{"epoch":1,"request_id":"` + validRequest + `"}`,
		},
		{
			name:   "fence zero epoch",
			method: http.MethodPost,
			path:   "/internal/v1/users/" + validUser + "/fence",
			body:   `{"epoch":0,"request_id":"` + validRequest + `"}`,
		},
		{
			name:   "fence missing request id",
			method: http.MethodPost,
			path:   "/internal/v1/users/" + validUser + "/fence",
			body:   `{"epoch":1}`,
		},
		{
			name:   "erase invalid user id",
			method: http.MethodPost,
			path:   "/internal/v1/users/not-a-uuid/erase",
			body:   `{"epoch":1,"request_id":"` + validRequest + `"}`,
		},
		{
			name:   "erase missing request id",
			method: http.MethodPost,
			path:   "/internal/v1/users/" + validUser + "/erase",
			body:   `{"epoch":1}`,
		},
		{
			name:   "erase zero epoch",
			method: http.MethodPost,
			path:   "/internal/v1/users/" + validUser + "/erase",
			body:   `{"epoch":0,"request_id":"` + validRequest + `"}`,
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
