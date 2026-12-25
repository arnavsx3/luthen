package api

import (
	"net/http/httptest"
	"testing"
)

func TestParseUUIDAndNewUUID(t *testing.T) {
	id, err := NewUUID()
	if err != nil {
		t.Fatalf("NewUUID returned error: %v", err)
	}
	if !id.Valid {
		t.Fatal("NewUUID returned invalid UUID")
	}
	if id.Bytes[6]&0xf0 != 0x40 {
		t.Fatalf("UUID version bits = %x, want 4", id.Bytes[6]&0xf0)
	}
	if id.Bytes[8]&0xc0 != 0x80 {
		t.Fatalf("UUID variant bits = %x, want RFC 4122", id.Bytes[8]&0xc0)
	}

	parsed, err := ParseUUID(id.String())
	if err != nil {
		t.Fatalf("ParseUUID returned error: %v", err)
	}
	if parsed != id {
		t.Fatalf("parsed UUID = %v, want %v", parsed, id)
	}

	other, err := NewUUID()
	if err != nil {
		t.Fatalf("second NewUUID returned error: %v", err)
	}
	if other == id {
		t.Fatal("two generated UUIDs were identical")
	}
}

func TestParseUUIDRejectsBadValues(t *testing.T) {
	for _, value := range []string{"", "not-a-uuid", "11111111-1111-1111-1111-11111111111"} {
		if _, err := ParseUUID(value); err == nil {
			t.Fatalf("ParseUUID(%q) returned nil error, want rejection", value)
		}
	}
}

func TestPathUUID(t *testing.T) {
	req := httptest.NewRequest("GET", "/v1/things/11111111-1111-4111-8111-111111111111", nil)
	req.SetPathValue("id", "11111111-1111-4111-8111-111111111111")
	id, err := PathUUID(req, "id")
	if err != nil {
		t.Fatalf("PathUUID returned error: %v", err)
	}
	if !id.Valid {
		t.Fatal("PathUUID returned invalid UUID")
	}
}
