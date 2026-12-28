package main

import (
	"bytes"
	"crypto/ed25519"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/arnavsx3/luthen/internal/evidence"
)

const (
	testEvidenceUserID    = "11111111-1111-4111-8111-111111111111"
	testEvidenceRequestID = "22222222-2222-4222-8222-222222222222"
	testEvidenceKeyID     = "verifier-dev-1"
)

func testEvidenceKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 11)
	}
	privateKey := ed25519.NewKeyFromSeed(seed)
	return privateKey.Public().(ed25519.PublicKey), privateKey
}

func testManifest(t *testing.T) (*evidence.Manifest, string) {
	t.Helper()
	path := filepath.Join("..", "..", "config", "policy-manifest.json")
	manifest, err := evidence.LoadManifestFile(path)
	if err != nil {
		t.Fatalf("load manifest: %v", err)
	}
	return manifest, path
}

func testSignedEvidence(t *testing.T, manifest *evidence.Manifest, privateKey ed25519.PrivateKey) []byte {
	t.Helper()
	retained := int64(3)
	broken := int64(0)
	outbox := int64(0)
	lag := int64(0)
	payload := evidence.Payload{
		SchemaVersion:      evidence.SchemaVersion,
		RequestID:          testEvidenceRequestID,
		SubjectRef:         evidence.SubjectRef(bytes.Repeat([]byte{0x42}, 32), testEvidenceUserID),
		TombstoneEpoch:     1,
		VerifiedAt:         "2026-12-21T20:00:00.123456789Z",
		VerifierKeyID:      testEvidenceKeyID,
		RegisteredServices: append([]string(nil), manifest.RegisteredServices...),
		PolicyManifestHash: manifest.Hash,
		Services: []evidence.ServiceResult{
			{
				Name:             "orders",
				ResidualPII:      0,
				RetainedRecords:  &retained,
				BrokenReferences: &broken,
				CheckedAt:        "2026-12-21T19:59:59Z",
			},
			{
				Name:        "profile",
				ResidualPII: 0,
				CheckedAt:   "2026-12-21T19:59:59Z",
			},
			{
				Name:          "search",
				ResidualPII:   0,
				OutboxPending: &outbox,
				IndexLagMS:    &lag,
				CheckedAt:     "2026-12-21T19:59:59Z",
			},
		},
		KeyRevocation: evidence.KeyRevocation{
			Revoked:     true,
			RevokedAt:   "2026-12-21T19:59:58Z",
			LedgerIndex: 1,
			LedgerHash:  strings.Repeat("cd", 32),
		},
		Limitations: evidence.DefaultLimitations(),
	}
	payloadBytes, err := evidence.MarshalPayload(payload)
	if err != nil {
		t.Fatalf("MarshalPayload: %v", err)
	}
	_, raw, err := evidence.SignPayload(payloadBytes, testEvidenceKeyID, privateKey)
	if err != nil {
		t.Fatalf("SignPayload: %v", err)
	}
	return raw
}

func writeTrustedKeyFile(t *testing.T, keyID string, publicKey ed25519.PublicKey) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "trusted-key.json")
	if err := evidence.WriteTrustedKeyFile(path, evidence.TrustedKey{KeyID: keyID, PublicKey: publicKey}); err != nil {
		t.Fatalf("WriteTrustedKeyFile: %v", err)
	}
	return path
}

func TestCLIReportFetchesExactEnvelopeBytes(t *testing.T) {
	manifest, _ := testManifest(t)
	_, privateKey := testEvidenceKey(t)
	compact := testSignedEvidence(t, manifest, privateKey)
	raw := append([]byte("\n  "), compact...)
	raw = append(raw, []byte("\n")...)

	requestID := testEvidenceRequestID
	var method, path string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.Method
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(raw)
	}))
	defer server.Close()
	t.Setenv("ORCHESTRATOR_URL", server.URL+"/")

	var stdout, stderr bytes.Buffer
	if err := run([]string{"report", "--request", requestID}, &stdout, &stderr); err != nil {
		t.Fatalf("report: %v", err)
	}
	if method != http.MethodGet || path != "/v1/deletion-requests/"+requestID+"/evidence" {
		t.Fatalf("report request = %s %s", method, path)
	}
	if !bytes.Equal(stdout.Bytes(), raw) {
		t.Fatalf("report stdout = %q, want exact %q", stdout.String(), raw)
	}

	outPath := filepath.Join(t.TempDir(), "report.json")
	stdout.Reset()
	if err := run([]string{"report", "--request", requestID, "--out", outPath}, &stdout, &stderr); err != nil {
		t.Fatalf("report --out: %v", err)
	}
	if stdout.Len() != 0 {
		t.Fatalf("report --out wrote stdout: %q", stdout.String())
	}
	written, err := os.ReadFile(outPath)
	if err != nil {
		t.Fatalf("read report output: %v", err)
	}
	if !bytes.Equal(written, raw) {
		t.Fatalf("report file = %q, want exact %q", written, raw)
	}
}

func TestCLIReportErrors(t *testing.T) {
	requestID := testEvidenceRequestID
	cases := []struct {
		name       string
		status     int
		body       string
		args       []string
		wantSubstr string
	}{
		{
			name:       "not ready",
			status:     http.StatusConflict,
			body:       `{"error":{"code":"evidence_not_ready","message":"not yet"}}`,
			args:       []string{"report", "--request", requestID},
			wantSubstr: "not ready",
		},
		{
			name:       "not found",
			status:     http.StatusNotFound,
			body:       `{"error":{"code":"not_found","message":"missing"}}`,
			args:       []string{"report", "--request", requestID},
			wantSubstr: "not found",
		},
		{
			name:       "unexpected error",
			status:     http.StatusInternalServerError,
			body:       `{"error":{"code":"internal","message":"boom"}}`,
			args:       []string{"report", "--request", requestID},
			wantSubstr: "internal",
		},
		{
			name:       "missing request flag",
			args:       []string{"report"},
			wantSubstr: "--request is required",
		},
		{
			name:       "invalid request uuid",
			args:       []string{"report", "--request", "not-a-uuid"},
			wantSubstr: "UUID",
		},
		{
			name:       "positional argument",
			args:       []string{"report", "--request", requestID, "extra"},
			wantSubstr: "unexpected positional",
		},
		{
			name:       "unwritable output",
			status:     http.StatusOK,
			body:       `{"payload_b64":"a","signature_b64":"b","key_id":"c"}`,
			args:       []string{"report", "--request", requestID, "--out", filepath.Join(t.TempDir(), "missing", "report.json")},
			wantSubstr: "write report",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
				}
			}))
			defer server.Close()
			t.Setenv("ORCHESTRATOR_URL", server.URL)
			var stdout, stderr bytes.Buffer
			err := run(tc.args, &stdout, &stderr)
			if err == nil || !strings.Contains(err.Error(), tc.wantSubstr) {
				t.Fatalf("report error = %v, want substring %q", err, tc.wantSubstr)
			}
			if stdout.Len() != 0 {
				t.Fatalf("report error wrote stdout: %q", stdout.String())
			}
		})
	}
}
