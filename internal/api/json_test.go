package api

import (
	"net/http/httptest"
	"strings"
	"testing"
)

func TestDecodeJSONAcceptsOneObject(t *testing.T) {
	var dst struct {
		Name string `json:"name"`
	}
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"name":"luthen"}`))
	rec := httptest.NewRecorder()

	if err := DecodeJSON(rec, req, &dst); err != nil {
		t.Fatalf("DecodeJSON returned error: %v", err)
	}
	if dst.Name != "luthen" {
		t.Fatalf("name = %q, want luthen", dst.Name)
	}
}

func TestDecodeJSONRejectsInvalidInput(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{name: "empty", body: ""},
		{name: "malformed", body: `{"name":`},
		{name: "unknown field", body: `{"name":"luthen","extra":true}`},
		{name: "trailing object", body: `{"name":"luthen"}{"name":"again"}`},
		{name: "trailing token", body: `{"name":"luthen"} junk`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var dst struct {
				Name string `json:"name"`
			}
			req := httptest.NewRequest("POST", "/", strings.NewReader(tc.body))
			rec := httptest.NewRecorder()
			if err := DecodeJSON(rec, req, &dst); err == nil {
				t.Fatal("DecodeJSON returned nil error, want rejection")
			}
		})
	}
}
