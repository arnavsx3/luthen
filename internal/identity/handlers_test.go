package identity

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestIdentityHandlersRejectInvalidInput(t *testing.T) {
	mux := http.NewServeMux()
	NewService(nil, nil).Register(mux)

	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "tombstone invalid json",
			method: http.MethodPost,
			path:   "/internal/v1/tombstones",
			body:   `{"user_id":`,
		},
		{
			name:   "tombstone unknown field",
			method: http.MethodPost,
			path:   "/internal/v1/tombstones",
			body:   `{"user_id":"11111111-1111-4111-8111-111111111111","request_id":"22222222-2222-4222-8222-222222222222","extra":true}`,
		},
		{
			name:   "tombstone missing request id",
			method: http.MethodPost,
			path:   "/internal/v1/tombstones",
			body:   `{"user_id":"11111111-1111-4111-8111-111111111111"}`,
		},
		{
			name:   "tombstone invalid uuid",
			method: http.MethodPost,
			path:   "/internal/v1/tombstones",
			body:   `{"user_id":"not-a-uuid","request_id":"22222222-2222-4222-8222-222222222222"}`,
		},
		{
			name:   "get tombstone invalid uuid",
			method: http.MethodGet,
			path:   "/internal/v1/tombstones/not-a-uuid",
		},
		{
			name:   "session invalid json",
			method: http.MethodPost,
			path:   "/v1/sessions",
			body:   `[]`,
		},
		{
			name:   "session missing user id",
			method: http.MethodPost,
			path:   "/v1/sessions",
			body:   `{}`,
		},
		{
			name:   "session unknown field",
			method: http.MethodPost,
			path:   "/v1/sessions",
			body:   `{"user_id":"11111111-1111-4111-8111-111111111111","token":"nope"}`,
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
