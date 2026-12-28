package verifier

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/json"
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
