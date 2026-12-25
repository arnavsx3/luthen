package orders

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOrdersHandlersRejectInvalidInput(t *testing.T) {
	mux := http.NewServeMux()
	NewService(nil, nil).Register(mux)

	validUser := "11111111-1111-4111-8111-111111111111"
	validRequest := "22222222-2222-4222-8222-222222222222"
	cases := []struct {
		name   string
		method string
		path   string
		body   string
	}{
		{
			name:   "put customer invalid user id",
			method: http.MethodPut,
			path:   "/v1/customers/not-a-uuid",
			body:   `{"email":"a@example.test","full_name":"A","phone":"+1-555-0100"}`,
		},
		{
			name:   "put customer missing email",
			method: http.MethodPut,
			path:   "/v1/customers/" + validUser,
			body:   `{"full_name":"A","phone":"+1-555-0100"}`,
		},
		{
			name:   "put customer missing full name",
			method: http.MethodPut,
			path:   "/v1/customers/" + validUser,
			body:   `{"email":"a@example.test","phone":"+1-555-0100"}`,
		},
		{
			name:   "put customer missing phone",
			method: http.MethodPut,
			path:   "/v1/customers/" + validUser,
			body:   `{"email":"a@example.test","full_name":"A"}`,
		},
		{
			name:   "put customer unknown field",
			method: http.MethodPut,
			path:   "/v1/customers/" + validUser,
			body:   `{"email":"a@example.test","full_name":"A","phone":"+1-555-0100","role":"admin"}`,
		},
		{
			name:   "put customer invalid json",
			method: http.MethodPut,
			path:   "/v1/customers/" + validUser,
			body:   `{`,
		},
		{
			name:   "create order invalid json",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{`,
		},
		{
			name:   "create order missing customer id",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"amount_cents":100,"currency":"USD","status":"paid","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order invalid customer id",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"not-a-uuid","amount_cents":100,"currency":"USD","status":"paid","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order missing amount",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","currency":"USD","status":"paid","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order negative amount",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":-1,"currency":"USD","status":"paid","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order bad currency",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":100,"currency":"US","status":"paid","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order missing status",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":100,"currency":"USD","shipping_name":"A","shipping_address":"B"}`,
		},
		{
			name:   "create order missing shipping name",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":100,"currency":"USD","status":"paid","shipping_address":"B"}`,
		},
		{
			name:   "create order missing shipping address",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":100,"currency":"USD","status":"paid","shipping_name":"A"}`,
		},
		{
			name:   "create order unknown field",
			method: http.MethodPost,
			path:   "/v1/orders",
			body:   `{"customer_id":"` + validUser + `","amount_cents":100,"currency":"USD","status":"paid","shipping_name":"A","shipping_address":"B","extra":true}`,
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

func TestValidCurrency(t *testing.T) {
	for _, value := range []string{"USD", "EUR", "GBP"} {
		if !validCurrency(value) {
			t.Errorf("validCurrency(%q) = false, want true", value)
		}
	}
	for _, value := range []string{"", "US", "USDD", "usd", "U1D", "USD "} {
		if validCurrency(value) {
			t.Errorf("validCurrency(%q) = true, want false", value)
		}
	}
}
