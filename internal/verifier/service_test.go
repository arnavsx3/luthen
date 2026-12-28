package verifier

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/evidence"
)

const (
	testKeyID    = "verifier-dev-1"
	testLedger   = "cdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
	testPIIEmail = "demo.user@example.test"
	testPIIName  = "Dana Demo"
)

var (
	testUserID      = mustTestUUID("11111111-1111-4111-8111-111111111111")
	testRequestID   = mustTestUUID("22222222-2222-4222-8222-222222222222")
	testCheckTime   = time.Date(2026, 12, 21, 19, 59, 59, 0, time.UTC)
	testRevokedTime = time.Date(2026, 12, 21, 19, 59, 58, 0, time.UTC)
	testStartTime   = time.Date(2026, 12, 21, 20, 0, 0, 0, time.UTC)
)

func mustTestUUID(value string) pgtype.UUID {
	id, err := api.ParseUUID(value)
	if err != nil {
		panic(err)
	}
	return id
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type fakeSleeper struct {
	clock  *fakeClock
	mu     sync.Mutex
	sleeps []time.Duration
}

func (s *fakeSleeper) Sleep(ctx context.Context, d time.Duration) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	s.sleeps = append(s.sleeps, d)
	s.mu.Unlock()
	s.clock.Advance(d)
	return nil
}

func (s *fakeSleeper) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sleeps)
}

type stubReply struct {
	status int
	body   any
	raw    string
}

type stubBackend struct {
	mu     sync.Mutex
	calls  map[string]int
	styles map[string][]stubReply
}

func newStubBackend() *stubBackend {
	return &stubBackend{
		calls:  make(map[string]int),
		styles: make(map[string][]stubReply),
	}
}

func (b *stubBackend) setSequence(service string, replies ...stubReply) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.styles[service] = replies
}

func (b *stubBackend) callCount(service string) int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.calls[service]
}

func (b *stubBackend) handler(service string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		userID := r.PathValue("user_id")
		b.mu.Lock()
		b.calls[service]++
		call := b.calls[service]
		replies := b.styles[service]
		b.mu.Unlock()

		var reply stubReply
		if len(replies) == 0 {
			reply = defaultStubReply(service, userID)
		} else {
			index := call - 1
			if index >= len(replies) {
				index = len(replies) - 1
			}
			reply = replies[index]
		}
		if reply.status == 0 {
			reply.status = http.StatusOK
		}
		if reply.raw != "" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(reply.status)
			_, _ = w.Write([]byte(reply.raw))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		if reply.body != nil {
			_ = json.NewEncoder(w).Encode(reply.body)
		}
	}
}

func defaultStubReply(service, userID string) stubReply {
	switch service {
	case "profile":
		return stubReply{body: map[string]any{
			"service":      "profile",
			"residual_pii": 0,
			"checked_at":   testCheckTime.Format(time.RFC3339Nano),
		}}
	case "orders":
		return stubReply{body: map[string]any{
			"service":           "orders",
			"residual_pii":      0,
			"retained_records":  2,
			"broken_references": 0,
			"checked_at":        testCheckTime.Format(time.RFC3339Nano),
		}}
	case "search":
		return stubReply{body: map[string]any{
			"service":               "search",
			"residual_pii":          0,
			"source_residual_docs":  0,
			"derived_residual_docs": 0,
			"outbox_pending":        0,
			"index_lag_ms":          0,
			"checked_at":            testCheckTime.Format(time.RFC3339Nano),
		}}
	case "keys":
		return stubReply{body: map[string]any{
			"user_id":      userID,
			"revoked":      true,
			"revoked_at":   testRevokedTime.Format(time.RFC3339Nano),
			"ledger_index": 1,
			"ledger_hash":  testLedger,
		}}
	default:
		return stubReply{status: http.StatusNotFound}
	}
}

type verifierHarness struct {
	backend  *stubBackend
	urls     map[string]string
	http     *http.Client
	service  *Service
	manifest *evidence.Manifest
	key      ed25519.PrivateKey
	clock    *fakeClock
	sleeper  *fakeSleeper
}

func newVerifierHarness(t *testing.T, wait, poll time.Duration) *verifierHarness {
	t.Helper()
	backend := newStubBackend()
	urls := make(map[string]string, 4)
	var client *http.Client
	for _, service := range []string{"profile", "orders", "search", "keys"} {
		svcName := service
		mux := http.NewServeMux()
		if svcName == "keys" {
			mux.HandleFunc("GET /internal/v1/users/{user_id}/revocation", backend.handler(svcName))
		} else {
			mux.HandleFunc("GET /internal/v1/users/{user_id}/attestation", backend.handler(svcName))
		}
		server := httptest.NewServer(mux)
		t.Cleanup(server.Close)
		urls[svcName] = server.URL
		if client == nil {
			client = server.Client()
		}
	}

	manifest, err := evidence.LoadManifestFile(filepath.Join("..", "..", "config", "policy-manifest.json"))
	if err != nil {
		t.Fatalf("load policy manifest: %v", err)
	}
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(0x10 + i)
	}
	privateKey := ed25519.NewKeyFromSeed(seed)
	pepper := bytes.Repeat([]byte{0x42}, 32)
	clock := &fakeClock{now: testStartTime}
	sleeper := &fakeSleeper{clock: clock}

	svc, err := NewService(Config{
		ProfileURL:   urls["profile"],
		OrdersURL:    urls["orders"],
		SearchURL:    urls["search"],
		KeysURL:      urls["keys"],
		Manifest:     manifest,
		SigningKey:   privateKey,
		KeyID:        testKeyID,
		Pepper:       pepper,
		Wait:         wait,
		PollInterval: poll,
		CallTimeout:  2 * time.Second,
		HTTPClient:   client,
		Clock:        clock,
		Sleep:        sleeper.Sleep,
	}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return &verifierHarness{
		backend:  backend,
		urls:     urls,
		http:     client,
		service:  svc,
		manifest: manifest,
		key:      privateKey,
		clock:    clock,
		sleeper:  sleeper,
	}
}

func (h *verifierHarness) doRequest(t *testing.T, body string) *httptest.ResponseRecorder {
	t.Helper()
	mux := api.NewMux(nil, "verifier")
	h.service.Register(mux)
	req := httptest.NewRequest(http.MethodPost, "/internal/v1/evidence", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func validEvidenceRequestBody() string {
	return `{"request_id":"` + testRequestID.String() + `","user_id":"` + testUserID.String() + `","tombstone_epoch":1}`
}

func TestVerifierProducesVerifiableExactByteEnvelope(t *testing.T) {
	h := newVerifierHarness(t, time.Second, 100*time.Millisecond)
	rec := h.doRequest(t, validEvidenceRequestBody())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/json" {
		t.Fatalf("Content-Type = %q", ct)
	}
	body := rec.Body.Bytes()
	if len(body) == 0 || body[len(body)-1] != '}' {
		t.Fatalf("envelope body is not compact JSON: %q", body)
	}
	if bytes.ContainsAny(body, "\n\r") {
		t.Fatalf("envelope body contains newline: %q", body)
	}

	trusted := evidence.TrustedKey{KeyID: testKeyID, PublicKey: h.key.Public().(ed25519.PublicKey)}
	envelope, payload, err := evidence.VerifyEnvelope(body, trusted, h.manifest)
	if err != nil {
		t.Fatalf("VerifyEnvelope: %v", err)
	}
	if envelope.KeyID != testKeyID {
		t.Fatalf("envelope key_id = %q", envelope.KeyID)
	}
	if payload.SchemaVersion != 1 ||
		payload.RequestID != testRequestID.String() ||
		payload.SubjectRef != evidence.SubjectRef(bytes.Repeat([]byte{0x42}, 32), testUserID.String()) ||
		payload.TombstoneEpoch != 1 ||
		payload.VerifierKeyID != testKeyID ||
		payload.PolicyManifestHash != h.manifest.Hash {
		t.Fatalf("unexpected payload header: %+v", payload)
	}
	if payload.VerifiedAt != evidence.FormatTime(testStartTime) {
		t.Fatalf("verified_at = %q, want %q", payload.VerifiedAt, evidence.FormatTime(testStartTime))
	}
	if !reflect.DeepEqual(payload.RegisteredServices, []string{"orders", "profile", "search"}) {
		t.Fatalf("registered_services = %v", payload.RegisteredServices)
	}
	if len(payload.Services) != 3 {
		t.Fatalf("services = %+v", payload.Services)
	}
	if payload.Services[0].Name != "orders" || payload.Services[1].Name != "profile" || payload.Services[2].Name != "search" {
		t.Fatalf("services out of manifest order: %+v", payload.Services)
	}
	if payload.Services[0].ResidualPII != 0 || payload.Services[0].RetainedRecords == nil ||
		*payload.Services[0].RetainedRecords != 2 || payload.Services[0].BrokenReferences == nil ||
		*payload.Services[0].BrokenReferences != 0 {
		t.Fatalf("orders result = %+v", payload.Services[0])
	}
	if payload.Services[2].OutboxPending == nil || *payload.Services[2].OutboxPending != 0 ||
		payload.Services[2].IndexLagMS == nil || *payload.Services[2].IndexLagMS != 0 {
		t.Fatalf("search result = %+v", payload.Services[2])
	}
	if !payload.KeyRevocation.Revoked || payload.KeyRevocation.LedgerIndex != 1 ||
		payload.KeyRevocation.LedgerHash != testLedger ||
		payload.KeyRevocation.RevokedAt != evidence.FormatTime(testRevokedTime) {
		t.Fatalf("key_revocation = %+v", payload.KeyRevocation)
	}
	if !reflect.DeepEqual(payload.Limitations, evidence.DefaultLimitations()) {
		t.Fatalf("limitations = %v", payload.Limitations)
	}

	// The verifier writes the exact signed envelope bytes, not a re-encoded map.
	reencoded, err := json.Marshal(envelope)
	if err != nil {
		t.Fatalf("marshal envelope: %v", err)
	}
	if !bytes.Equal(reencoded, body) {
		t.Fatalf("response body differs from exact envelope serialization:\n got %s\nwant %s", body, reencoded)
	}

	// The raw envelope and decoded payload must not contain seeded PII or the
	// raw user UUID.
	_, payloadBytes, _, err := evidence.DecodeEnvelope(body)
	if err != nil {
		t.Fatalf("DecodeEnvelope: %v", err)
	}
	for _, forbidden := range []string{testUserID.String(), testPIIEmail, testPIIName} {
		if bytes.Contains(body, []byte(forbidden)) {
			t.Fatalf("envelope contains forbidden value %q", forbidden)
		}
		if bytes.Contains(payloadBytes, []byte(forbidden)) {
			t.Fatalf("payload contains forbidden value %q: %s", forbidden, payloadBytes)
		}
	}
	if h.sleeper.count() != 0 {
		t.Fatalf("valid first attempt slept %d times", h.sleeper.count())
	}
}

func TestVerifierPollsUntilConverged(t *testing.T) {
	h := newVerifierHarness(t, time.Second, 100*time.Millisecond)
	h.backend.setSequence("profile",
		stubReply{body: map[string]any{"service": "profile", "residual_pii": 1, "checked_at": testCheckTime.Format(time.RFC3339Nano)}},
		defaultStubReply("profile", testUserID.String()),
	)
	h.backend.setSequence("orders",
		stubReply{body: map[string]any{
			"service": "orders", "residual_pii": 1, "retained_records": 2,
			"broken_references": 1, "checked_at": testCheckTime.Format(time.RFC3339Nano),
		}},
		defaultStubReply("orders", testUserID.String()),
	)
	h.backend.setSequence("search",
		stubReply{body: map[string]any{
			"service": "search", "residual_pii": 1, "source_residual_docs": 0,
			"derived_residual_docs": 1, "outbox_pending": 1, "index_lag_ms": 50,
			"checked_at": testCheckTime.Format(time.RFC3339Nano),
		}},
		defaultStubReply("search", testUserID.String()),
	)
	h.backend.setSequence("keys",
		stubReply{body: map[string]any{
			"user_id": testUserID.String(), "revoked": false, "revoked_at": nil,
			"ledger_index": 0, "ledger_hash": "",
		}},
		defaultStubReply("keys", testUserID.String()),
	)

	rec := h.doRequest(t, validEvidenceRequestBody())
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, body = %s", rec.Code, rec.Body.String())
	}
	trusted := evidence.TrustedKey{KeyID: testKeyID, PublicKey: h.key.Public().(ed25519.PublicKey)}
	_, payload, err := evidence.VerifyEnvelope(rec.Body.Bytes(), trusted, h.manifest)
	if err != nil {
		t.Fatalf("VerifyEnvelope: %v", err)
	}
	if h.backend.callCount("profile") != 2 || h.backend.callCount("orders") != 2 ||
		h.backend.callCount("search") != 2 || h.backend.callCount("keys") != 2 {
		t.Fatalf("calls = profile:%d orders:%d search:%d keys:%d, want 2 each",
			h.backend.callCount("profile"), h.backend.callCount("orders"),
			h.backend.callCount("search"), h.backend.callCount("keys"))
	}
	if h.sleeper.count() != 1 {
		t.Fatalf("sleeps = %d, want 1", h.sleeper.count())
	}
	if got := payload.VerifiedAt; got != evidence.FormatTime(testStartTime.Add(100*time.Millisecond)) {
		t.Fatalf("verified_at = %q, want start+100ms", got)
	}
	if payload.Services[2].OutboxPending == nil || *payload.Services[2].OutboxPending != 0 ||
		payload.Services[2].IndexLagMS == nil || *payload.Services[2].IndexLagMS != 0 {
		t.Fatalf("converged search result = %+v", payload.Services[2])
	}
}

func TestVerifierBoundedWaitFailsWithoutSignature(t *testing.T) {
	h := newVerifierHarness(t, 500*time.Millisecond, 100*time.Millisecond)
	h.backend.setSequence("profile",
		stubReply{body: map[string]any{"service": "profile", "residual_pii": 1, "checked_at": testCheckTime.Format(time.RFC3339Nano)}})
	h.backend.setSequence("orders",
		stubReply{body: map[string]any{
			"service": "orders", "residual_pii": 1, "retained_records": 2,
			"broken_references": 1, "checked_at": testCheckTime.Format(time.RFC3339Nano),
		}})
	h.backend.setSequence("search",
		stubReply{body: map[string]any{
			"service": "search", "residual_pii": 1, "source_residual_docs": 1,
			"derived_residual_docs": 0, "outbox_pending": 1, "index_lag_ms": 50,
			"checked_at": testCheckTime.Format(time.RFC3339Nano),
		}})
	h.backend.setSequence("keys",
		stubReply{body: map[string]any{
			"user_id": testUserID.String(), "revoked": false, "revoked_at": nil,
			"ledger_index": 0, "ledger_hash": "",
		}})

	rec := h.doRequest(t, validEvidenceRequestBody())
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
	}
	var apiErr api.ErrorResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err != nil {
		t.Fatalf("decode error body: %v", err)
	}
	if apiErr.Error.Code != "verification_failed" {
		t.Fatalf("error code = %q, want verification_failed", apiErr.Error.Code)
	}
	encodedDetails, _ := json.Marshal(apiErr.Error.Details)
	var details verificationFailedDetails
	if err := json.Unmarshal(encodedDetails, &details); err != nil {
		t.Fatalf("decode details: %v", err)
	}
	wantChecks := []string{
		"keys_not_revoked",
		"orders_broken_references",
		"orders_residual_pii",
		"profile_residual_pii",
		"search_outbox_pending",
		"search_residual_pii",
		"search_source_residual",
	}
	if !reflect.DeepEqual(details.FailedChecks, wantChecks) {
		t.Fatalf("failed_checks = %v, want %v", details.FailedChecks, wantChecks)
	}
	for _, forbidden := range []string{"payload_b64", "signature_b64", testUserID.String(), testPIIEmail, testPIIName} {
		if bytes.Contains(rec.Body.Bytes(), []byte(forbidden)) {
			t.Fatalf("failed verification response contains %q: %s", forbidden, rec.Body.String())
		}
	}

	// Bounded: attempts at t=0,100,200,300,400,500ms and sleeps of 100ms x5.
	if h.sleeper.count() != 5 {
		t.Fatalf("sleeps = %d, want 5", h.sleeper.count())
	}
	wantElapsed := 500 * time.Millisecond
	if got := h.clock.Now().Sub(testStartTime); got != wantElapsed {
		t.Fatalf("elapsed = %s, want %s", got, wantElapsed)
	}
	for _, service := range []string{"profile", "orders", "search", "keys"} {
		if got := h.backend.callCount(service); got != 6 {
			t.Fatalf("%s calls = %d, want 6", service, got)
		}
	}
}

func TestVerifierFailsClosedForEachCheck(t *testing.T) {
	cases := []struct {
		name      string
		service   string
		reply     stubReply
		wantCheck string
	}{
		{
			name:    "orders residual pii",
			service: "orders",
			reply: stubReply{body: map[string]any{
				"service": "orders", "residual_pii": 1, "retained_records": 2,
				"broken_references": 0, "checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "orders_residual_pii",
		},
		{
			name:    "orders broken references",
			service: "orders",
			reply: stubReply{body: map[string]any{
				"service": "orders", "residual_pii": 0, "retained_records": 2,
				"broken_references": 2, "checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "orders_broken_references",
		},
		{
			name:    "orders invalid response",
			service: "orders",
			reply: stubReply{body: map[string]any{
				"service": "profile", "residual_pii": 0, "retained_records": 2,
				"broken_references": 0, "checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "orders_invalid_response",
		},
		{
			name:    "profile residual pii",
			service: "profile",
			reply: stubReply{body: map[string]any{
				"service": "profile", "residual_pii": 3, "checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "profile_residual_pii",
		},
		{
			name:    "profile zero checked_at",
			service: "profile",
			reply: stubReply{body: map[string]any{
				"service": "profile", "residual_pii": 0, "checked_at": "0001-01-01T00:00:00Z",
			}},
			wantCheck: "profile_invalid_response",
		},
		{
			name:    "search residual pii",
			service: "search",
			reply: stubReply{body: map[string]any{
				"service": "search", "residual_pii": 1, "source_residual_docs": 1,
				"derived_residual_docs": 0, "outbox_pending": 0, "index_lag_ms": 0,
				"checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "search_residual_pii",
		},
		{
			name:    "search derived residual",
			service: "search",
			reply: stubReply{body: map[string]any{
				"service": "search", "residual_pii": 1, "source_residual_docs": 0,
				"derived_residual_docs": 1, "outbox_pending": 0, "index_lag_ms": 0,
				"checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "search_derived_residual",
		},
		{
			name:    "search outbox pending",
			service: "search",
			reply: stubReply{body: map[string]any{
				"service": "search", "residual_pii": 0, "source_residual_docs": 0,
				"derived_residual_docs": 0, "outbox_pending": 1, "index_lag_ms": 10,
				"checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "search_outbox_pending",
		},
		{
			name:    "search inconsistent residual",
			service: "search",
			reply: stubReply{body: map[string]any{
				"service": "search", "residual_pii": 0, "source_residual_docs": 1,
				"derived_residual_docs": 1, "outbox_pending": 0, "index_lag_ms": 0,
				"checked_at": testCheckTime.Format(time.RFC3339Nano),
			}},
			wantCheck: "search_invalid_response",
		},
		{
			name:      "service returns 500",
			service:   "profile",
			reply:     stubReply{status: http.StatusInternalServerError, body: map[string]any{"error": map[string]any{"code": "internal"}}},
			wantCheck: "profile_unavailable",
		},
		{
			name:      "service returns malformed json",
			service:   "orders",
			reply:     stubReply{raw: `{"service":`},
			wantCheck: "orders_unavailable",
		},
		{
			name:    "keys not revoked",
			service: "keys",
			reply: stubReply{body: map[string]any{
				"user_id": testUserID.String(), "revoked": false, "revoked_at": nil,
				"ledger_index": 0, "ledger_hash": "",
			}},
			wantCheck: "keys_not_revoked",
		},
		{
			name:    "keys wrong user",
			service: "keys",
			reply: stubReply{body: map[string]any{
				"user_id": "33333333-3333-4333-8333-333333333333", "revoked": true,
				"revoked_at":   testRevokedTime.Format(time.RFC3339Nano),
				"ledger_index": 1, "ledger_hash": testLedger,
			}},
			wantCheck: "keys_invalid_record",
		},
		{
			name:    "keys missing revoked_at",
			service: "keys",
			reply: stubReply{body: map[string]any{
				"user_id": testUserID.String(), "revoked": true, "revoked_at": nil,
				"ledger_index": 1, "ledger_hash": testLedger,
			}},
			wantCheck: "keys_invalid_record",
		},
		{
			name:    "keys bad ledger hash",
			service: "keys",
			reply: stubReply{body: map[string]any{
				"user_id": testUserID.String(), "revoked": true,
				"revoked_at":   testRevokedTime.Format(time.RFC3339Nano),
				"ledger_index": 1, "ledger_hash": "short",
			}},
			wantCheck: "keys_invalid_record",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h := newVerifierHarness(t, 100*time.Millisecond, 50*time.Millisecond)
			h.backend.setSequence(tc.service, tc.reply)
			rec := h.doRequest(t, validEvidenceRequestBody())
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
			}
			var apiErr api.ErrorResponse
			if err := json.Unmarshal(rec.Body.Bytes(), &apiErr); err != nil {
				t.Fatalf("decode error: %v", err)
			}
			if apiErr.Error.Code != "verification_failed" {
				t.Fatalf("error code = %q", apiErr.Error.Code)
			}
			encodedDetails, _ := json.Marshal(apiErr.Error.Details)
			var details verificationFailedDetails
			if err := json.Unmarshal(encodedDetails, &details); err != nil {
				t.Fatalf("decode details: %v", err)
			}
			found := false
			for _, check := range details.FailedChecks {
				if check == tc.wantCheck {
					found = true
				}
			}
			if !found {
				t.Fatalf("failed_checks = %v, want %q", details.FailedChecks, tc.wantCheck)
			}
			if bytes.Contains(rec.Body.Bytes(), []byte("signature_b64")) ||
				bytes.Contains(rec.Body.Bytes(), []byte("payload_b64")) {
				t.Fatalf("failed verification returned evidence: %s", rec.Body.String())
			}
		})
	}
}

func TestVerifierFailsClosedWhenRegisteredServiceIsUnreachable(t *testing.T) {
	h := newVerifierHarness(t, 100*time.Millisecond, 50*time.Millisecond)
	// Point only Profile at a closed listener; every other dependency still
	// returns clean data, so missing registered service is the sole failure.
	closed := httptest.NewServer(http.NewServeMux())
	closedURL := closed.URL
	closed.Close()

	svc, err := NewService(Config{
		ProfileURL:   closedURL,
		OrdersURL:    h.urls["orders"],
		SearchURL:    h.urls["search"],
		KeysURL:      h.urls["keys"],
		Manifest:     h.manifest,
		SigningKey:   h.key,
		KeyID:        testKeyID,
		Pepper:       bytes.Repeat([]byte{0x42}, 32),
		Wait:         100 * time.Millisecond,
		PollInterval: 50 * time.Millisecond,
		CallTimeout:  time.Second,
		HTTPClient:   h.http,
		Clock:        h.clock,
		Sleep:        h.sleeper.Sleep,
	}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	h.service = svc
	rec := h.doRequest(t, validEvidenceRequestBody())
	if rec.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409; body = %s", rec.Code, rec.Body.String())
	}
	if !strings.Contains(rec.Body.String(), `"failed_checks":["profile_unavailable"]`) {
		t.Fatalf("body = %s", rec.Body.String())
	}
	if h.sleeper.count() != 2 {
		t.Fatalf("sleeps = %d, want 2", h.sleeper.count())
	}
}

func TestVerifierRejectsInvalidRequests(t *testing.T) {
	h := newVerifierHarness(t, time.Second, 100*time.Millisecond)
	cases := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{"request_id":`},
		{name: "unknown field", body: `{"request_id":"` + testRequestID.String() + `","user_id":"` + testUserID.String() + `","tombstone_epoch":1,"services":["profile"]}`},
		{name: "missing request", body: `{"user_id":"` + testUserID.String() + `","tombstone_epoch":1}`},
		{name: "missing user", body: `{"request_id":"` + testRequestID.String() + `","tombstone_epoch":1}`},
		{name: "zero epoch", body: `{"request_id":"` + testRequestID.String() + `","user_id":"` + testUserID.String() + `","tombstone_epoch":0}`},
		{name: "invalid uuid", body: `{"request_id":"not-a-uuid","user_id":"` + testUserID.String() + `","tombstone_epoch":1}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := h.doRequest(t, tc.body)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body = %s", rec.Code, rec.Body.String())
			}
			if !strings.Contains(rec.Body.String(), `"invalid_request"`) {
				t.Fatalf("body = %s", rec.Body.String())
			}
			if h.backend.callCount("profile") != 0 {
				t.Fatal("invalid request queried dependencies")
			}
		})
	}
}

func TestNewServiceValidatesConfig(t *testing.T) {
	h := newVerifierHarness(t, time.Second, 100*time.Millisecond)
	base := Config{
		ProfileURL: h.urls["profile"],
		OrdersURL:  h.urls["orders"],
		SearchURL:  h.urls["search"],
		KeysURL:    h.urls["keys"],
		Manifest:   h.manifest,
		SigningKey: h.key,
		KeyID:      testKeyID,
		Pepper:     bytes.Repeat([]byte{0x42}, 32),
		Wait:       time.Second,
	}
	cases := []struct {
		name   string
		mutate func(*Config)
	}{
		{name: "missing profile url", mutate: func(c *Config) { c.ProfileURL = "" }},
		{name: "missing orders url", mutate: func(c *Config) { c.OrdersURL = "" }},
		{name: "missing search url", mutate: func(c *Config) { c.SearchURL = "" }},
		{name: "missing keys url", mutate: func(c *Config) { c.KeysURL = "" }},
		{name: "missing manifest", mutate: func(c *Config) { c.Manifest = nil }},
		{name: "manifest without hash", mutate: func(c *Config) { copy := *h.manifest; copy.Hash = ""; c.Manifest = &copy }},
		{name: "invalid signing key", mutate: func(c *Config) { c.SigningKey = []byte("short") }},
		{name: "missing key id", mutate: func(c *Config) { c.KeyID = "" }},
		{name: "short pepper", mutate: func(c *Config) { c.Pepper = []byte("short") }},
		{name: "negative wait", mutate: func(c *Config) { c.Wait = -time.Second }},
		{name: "negative poll", mutate: func(c *Config) { c.PollInterval = -time.Second }},
		{name: "negative call timeout", mutate: func(c *Config) { c.CallTimeout = -time.Second }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			if _, err := NewService(cfg, nil); err == nil {
				t.Fatalf("NewService accepted %s", tc.name)
			}
		})
	}

	// Defaults fill zero tuning values.
	cfg := base
	cfg.Wait = 0
	cfg.PollInterval = 0
	cfg.CallTimeout = 0
	svc, err := NewService(cfg, nil)
	if err != nil {
		t.Fatalf("NewService(defaults): %v", err)
	}
	if svc.wait != defaultWait || svc.pollInterval != defaultPollInterval || svc.callTimeout != defaultCallTimeout {
		t.Fatalf("defaults = wait:%s poll:%s call:%s", svc.wait, svc.pollInterval, svc.callTimeout)
	}
}

func TestVerifierHonorsContextCancellation(t *testing.T) {
	h := newVerifierHarness(t, time.Second, 100*time.Millisecond)
	h.backend.setSequence("profile",
		stubReply{body: map[string]any{"service": "profile", "residual_pii": 1, "checked_at": testCheckTime.Format(time.RFC3339Nano)}})
	// First sleep returns a canceled error to ensure the loop propagates it.
	canceled := errors.New("canceled")
	svc, err := NewService(Config{
		ProfileURL:   h.urls["profile"],
		OrdersURL:    h.urls["orders"],
		SearchURL:    h.urls["search"],
		KeysURL:      h.urls["keys"],
		Manifest:     h.manifest,
		SigningKey:   h.key,
		KeyID:        testKeyID,
		Pepper:       bytes.Repeat([]byte{0x42}, 32),
		Wait:         time.Second,
		PollInterval: 100 * time.Millisecond,
		CallTimeout:  time.Second,
		HTTPClient:   h.http,
		Clock:        h.clock,
		Sleep: func(context.Context, time.Duration) error {
			return canceled
		},
	}, nil)
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	_, failed, err := svc.verifyAndSign(context.Background(), evidenceRequest{
		RequestID: testRequestID, UserID: testUserID, TombstoneEpoch: 1,
	})
	if !errors.Is(err, canceled) || failed != nil {
		t.Fatalf("verifyAndSign err=%v failed=%v, want canceled error with no checks", err, failed)
	}
}
