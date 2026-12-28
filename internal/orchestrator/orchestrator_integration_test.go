//go:build integration

package orchestrator

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/evidence"
	"github.com/arnavsx3/luthen/internal/identity"
	"github.com/arnavsx3/luthen/internal/keys"
	"github.com/arnavsx3/luthen/internal/orders"
	"github.com/arnavsx3/luthen/internal/profile"
	"github.com/arnavsx3/luthen/internal/search"
	"github.com/arnavsx3/luthen/internal/testutil"
	"github.com/arnavsx3/luthen/internal/verifier"
)

var orchestratorTestClockStart = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock() *fakeClock {
	// A far-future clock keeps the Compose orchestrator's wall-clock worker from
	// claiming test rows while these tests drive RunOnce directly.
	return &fakeClock{now: orchestratorTestClockStart}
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

type orchestratorTestEnv struct {
	orchPool         *pgxpool.Pool
	identityPool     *pgxpool.Pool
	profilePool      *pgxpool.Pool
	ordersPool       *pgxpool.Pool
	searchSourcePool *pgxpool.Pool
	searchIndexPool  *pgxpool.Pool
	keysPool         *pgxpool.Pool
	identityServer   *httptest.Server
	profileServer    *httptest.Server
	ordersServer     *httptest.Server
	searchServer     *httptest.Server
	keysServer       *httptest.Server
	verifierServer   *httptest.Server
	searchService    *search.Service
	keysService      *keys.Service
	clock            *fakeClock
	manifest         *evidence.Manifest
	trustedKey       evidence.TrustedKey
	verifierPepper   []byte
	evidenceCapture  *evidenceCapture
}

type evidenceCapture struct {
	mu   sync.Mutex
	last []byte
}

func (c *evidenceCapture) record(body []byte) {
	c.mu.Lock()
	c.last = append([]byte(nil), body...)
	c.mu.Unlock()
}

func (c *evidenceCapture) get() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.last...)
}

func newOrchestratorTestEnv(t *testing.T) *orchestratorTestEnv {
	t.Helper()
	env := &orchestratorTestEnv{
		orchPool:         testutil.OpenPool(t, "ORCHESTRATOR_TEST_DATABASE_URL", "orchestrator"),
		identityPool:     testutil.OpenPool(t, "IDENTITY_TEST_DATABASE_URL", "identity"),
		profilePool:      testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile"),
		ordersPool:       testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders"),
		searchSourcePool: testutil.OpenPool(t, "SEARCH_SOURCE_TEST_DATABASE_URL", "search_source"),
		searchIndexPool:  testutil.OpenPool(t, "SEARCH_INDEX_TEST_DATABASE_URL", "search_index"),
		keysPool:         testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys"),
		clock:            newFakeClock(),
	}
	// Remove rows left by earlier integration runs. Real requests use wall-clock
	// timestamps and are never this far in the future.
	if _, err := env.orchPool.Exec(context.Background(),
		`DELETE FROM deletion_requests WHERE created_at >= $1`, orchestratorTestClockStart); err != nil {
		t.Fatalf("clean prior orchestrator test rows: %v", err)
	}
	if _, err := env.searchSourcePool.Exec(context.Background(), `
		DELETE FROM outbox WHERE created_at >= $1
	`, orchestratorTestClockStart); err != nil {
		t.Fatalf("clean prior future-dated search outbox rows: %v", err)
	}
	if _, err := env.searchSourcePool.Exec(context.Background(), `
		UPDATE outbox SET processed_at = now() WHERE processed_at IS NULL
	`); err != nil {
		t.Fatalf("retire prior pending search outbox rows: %v", err)
	}
	env.identityServer = newIdentityTestServer(t, env.identityPool)
	env.profileServer = newProfileTestServer(t, env.profilePool)
	env.ordersServer = newOrdersTestServer(t, env.ordersPool)
	env.searchService, env.searchServer = newSearchTestServer(t, env.searchSourcePool, env.searchIndexPool)
	env.keysService, env.keysServer = newKeysTestServer(t, env.keysPool)
	manifest, err := evidence.LoadManifestFile(filepath.Join("..", "..", "config", "policy-manifest.json"))
	if err != nil {
		t.Fatalf("load test manifest: %v", err)
	}
	env.manifest = manifest
	env.verifierPepper = bytes.Repeat([]byte{0x5a}, 32)
	env.verifierServer, env.trustedKey, env.evidenceCapture = env.startVerifier(t, env.verifierPepper, nil)
	return env
}

func (e *orchestratorTestEnv) startVerifier(
	t *testing.T,
	pepper []byte,
	configure func(*verifier.Config),
) (*httptest.Server, evidence.TrustedKey, *evidenceCapture) {
	t.Helper()
	publicKey, privateKey, err := evidence.GenerateSigningKey()
	if err != nil {
		t.Fatalf("generate verifier key: %v", err)
	}
	keyID := "verifier-test-1"
	cfg := verifier.Config{
		ProfileURL:   e.profileServer.URL,
		OrdersURL:    e.ordersServer.URL,
		SearchURL:    e.searchServer.URL,
		KeysURL:      e.keysServer.URL,
		Manifest:     e.manifest,
		SigningKey:   privateKey,
		KeyID:        keyID,
		Pepper:       pepper,
		Wait:         2 * time.Second,
		PollInterval: 25 * time.Millisecond,
		CallTimeout:  2 * time.Second,
		HTTPClient:   e.profileServer.Client(),
	}
	if configure != nil {
		configure(&cfg)
	}
	svc, err := verifier.NewService(cfg, testutil.DiscardLogger())
	if err != nil {
		t.Fatalf("new test verifier: %v", err)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "verifier")
	svc.Register(mux)
	capture := &evidenceCapture{}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/internal/v1/evidence" {
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, r)
			body := rec.Body.Bytes()
			for key, values := range rec.Header() {
				for _, value := range values {
					w.Header().Add(key, value)
				}
			}
			w.WriteHeader(rec.Code)
			_, _ = w.Write(body)
			if rec.Code == http.StatusOK {
				capture.record(body)
			}
			return
		}
		mux.ServeHTTP(w, r)
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	trusted := evidence.TrustedKey{KeyID: keyID, PublicKey: publicKey}
	if cfg.KeyID != keyID {
		trusted.KeyID = cfg.KeyID
	}
	return server, trusted, capture
}

func newIdentityTestServer(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "identity",
		api.DatabaseCheck("identity", pool, "tombstones"),
	)
	identity.NewService(pool, testutil.DiscardLogger()).Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func newProfileTestServer(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "profile",
		api.DatabaseCheck("profile", pool, "profiles"),
	)
	profile.NewService(pool, testutil.DiscardLogger()).Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func newOrdersTestServer(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "orders",
		api.DatabaseCheck("orders", pool, "customers"),
	)
	orders.NewService(pool, testutil.DiscardLogger()).Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func newSearchTestServer(t *testing.T, sourcePool, indexPool *pgxpool.Pool) (*search.Service, *httptest.Server) {
	t.Helper()
	svc := search.NewService(sourcePool, indexPool, testutil.DiscardLogger(),
		search.WithClock(func() time.Time { return orchestratorTestClockStart }))
	mux := api.NewMux(testutil.DiscardLogger(), "search",
		api.DatabaseCheck("search_source", sourcePool, "documents"),
		api.DatabaseCheck("search_index", indexPool, "documents"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return svc, server
}

func newKeysTestServer(t *testing.T, pool *pgxpool.Pool) (*keys.Service, *httptest.Server) {
	t.Helper()
	ledger, err := keys.OpenLedger(filepath.Join(t.TempDir(), "revocations.log"))
	if err != nil {
		t.Fatalf("open test ledger: %v", err)
	}
	t.Cleanup(func() {
		if err := ledger.Close(); err != nil {
			t.Errorf("close test ledger: %v", err)
		}
	})
	svc, err := keys.NewService(pool, ledger, bytes.Repeat([]byte{0x42}, keys.KeySize), testutil.DiscardLogger())
	if err != nil {
		t.Fatalf("new keys service: %v", err)
	}
	if err := svc.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile test keys: %v", err)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "keys",
		api.DatabaseCheck("keys", pool, "user_keys"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return svc, server
}

func (e *orchestratorTestEnv) newOrchestrator(t *testing.T, configure func(*Config)) (*Orchestrator, *httptest.Server) {
	t.Helper()
	cfg := Config{
		IdentityURL: e.identityServer.URL,
		ProfileURL:  e.profileServer.URL,
		OrdersURL:   e.ordersServer.URL,
		SearchURL:   e.searchServer.URL,
		KeysURL:     e.keysServer.URL,
		VerifierURL: e.verifierServer.URL,
		Clock:       e.clock,
	}
	if configure != nil {
		configure(&cfg)
	}
	orch, err := New(e.orchPool, cfg, testutil.DiscardLogger())
	if err != nil {
		t.Fatalf("new orchestrator: %v", err)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "orchestrator",
		api.DatabaseCheck("orchestrator", e.orchPool, "deletion_requests"),
	)
	orch.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return orch, server
}

type apiResult struct {
	Status int
	Body   []byte
}

func doJSONRequest(ctx context.Context, client *http.Client, method, target string, headers map[string]string, body any) (apiResult, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return apiResult{}, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return apiResult{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return apiResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return apiResult{}, err
	}
	return apiResult{Status: resp.StatusCode, Body: data}, nil
}

func mustDoTestJSON(t *testing.T, client *http.Client, ctx context.Context, method, target string, headers map[string]string, body any) apiResult {
	t.Helper()
	result, err := doJSONRequest(ctx, client, method, target, headers, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	return result
}

func decodeErrorPayload(t *testing.T, body []byte) (code string, details map[string]any) {
	t.Helper()
	var payload api.ErrorResponse
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("decode error response %q: %v", body, err)
	}
	if mapped, ok := payload.Error.Details.(map[string]any); ok {
		details = mapped
	}
	return payload.Error.Code, details
}

type testStatusResponse struct {
	RequestID         string             `json:"request_id"`
	UserID            string             `json:"user_id"`
	Status            string             `json:"status"`
	TombstoneEpoch    *int64             `json:"tombstone_epoch"`
	CreatedAt         time.Time          `json:"created_at"`
	UpdatedAt         time.Time          `json:"updated_at"`
	CompletedAt       *time.Time         `json:"completed_at"`
	LastError         *string            `json:"last_error"`
	Steps             []testStepResponse `json:"steps"`
	EvidenceAvailable bool               `json:"evidence_available"`
}

type testStepResponse struct {
	Name      string  `json:"name"`
	Position  int     `json:"position"`
	Status    string  `json:"status"`
	Attempts  int     `json:"attempts"`
	LastError *string `json:"last_error"`
}

func getTestStatus(t *testing.T, client *http.Client, ctx context.Context, baseURL, requestID string) testStatusResponse {
	t.Helper()
	result := mustDoTestJSON(t, client, ctx, http.MethodGet, baseURL+"/v1/deletion-requests/"+requestID, nil, nil)
	if result.Status != http.StatusOK {
		t.Fatalf("GET status = %d, want 200; body=%s", result.Status, result.Body)
	}
	var view testStatusResponse
	if err := json.Unmarshal(result.Body, &view); err != nil {
		t.Fatalf("decode status: %v", err)
	}
	return view
}

func seedProfile(t *testing.T, env *orchestratorTestEnv, userID pgtype.UUID) {
	t.Helper()
	result := mustDoTestJSON(t, env.profileServer.Client(), context.Background(), http.MethodPut,
		env.profileServer.URL+"/v1/profiles/"+userID.String(), nil, map[string]any{
			"email":     "synthetic.user@example.test",
			"full_name": "Synthetic User",
			"bio":       "synthetic test fixture",
		})
	if result.Status != http.StatusOK {
		t.Fatalf("seed profile status = %d, want 200; body=%s", result.Status, result.Body)
	}
}

func seedOrders(t *testing.T, env *orchestratorTestEnv, userID pgtype.UUID) {
	t.Helper()
	result := mustDoTestJSON(t, env.ordersServer.Client(), context.Background(), http.MethodPut,
		env.ordersServer.URL+"/v1/customers/"+userID.String(), nil, map[string]any{
			"email":     "synthetic.user@example.test",
			"full_name": "Synthetic User",
			"phone":     "+1-555-0100",
		})
	if result.Status != http.StatusOK {
		t.Fatalf("seed orders customer status = %d, want 200; body=%s", result.Status, result.Body)
	}
	result = mustDoTestJSON(t, env.ordersServer.Client(), context.Background(), http.MethodPost,
		env.ordersServer.URL+"/v1/orders", nil, map[string]any{
			"customer_id":      userID.String(),
			"amount_cents":     2599,
			"currency":         "USD",
			"status":           "paid",
			"shipping_name":    "Synthetic User",
			"shipping_address": "1 Synthetic Street, Testville",
		})
	if result.Status != http.StatusCreated {
		t.Fatalf("seed orders order status = %d, want 201; body=%s", result.Status, result.Body)
	}
}

func seedSession(t *testing.T, env *orchestratorTestEnv, userID pgtype.UUID) {
	t.Helper()
	result := mustDoTestJSON(t, env.identityServer.Client(), context.Background(), http.MethodPost,
		env.identityServer.URL+"/v1/sessions", nil, map[string]string{"user_id": userID.String()})
	if result.Status != http.StatusCreated {
		t.Fatalf("seed session status = %d, want 201; body=%s", result.Status, result.Body)
	}
}

func seedSearch(t *testing.T, env *orchestratorTestEnv, userID pgtype.UUID) (pgtype.UUID, pgtype.UUID) {
	t.Helper()
	doc1 := testutil.MustUUID(t)
	doc2 := testutil.MustUUID(t)
	docs := []struct {
		id    pgtype.UUID
		title string
		body  string
	}{
		{doc1, "Synthetic search note one", "Synthetic search body one"},
		{doc2, "Synthetic search note two", "Synthetic search body two"},
	}
	for _, doc := range docs {
		result := mustDoTestJSON(t, env.searchServer.Client(), context.Background(), http.MethodPut,
			env.searchServer.URL+"/v1/users/"+userID.String()+"/documents/"+doc.id.String(), nil,
			map[string]string{"title": doc.title, "body": doc.body})
		if result.Status != http.StatusOK {
			t.Fatalf("seed search document status = %d, want 200; body=%s", result.Status, result.Body)
		}
	}
	drainSearchOutbox(t, env, context.Background())
	return doc1, doc2
}

func drainSearchOutbox(t *testing.T, env *orchestratorTestEnv, ctx context.Context) int {
	t.Helper()
	processed := 0
	for {
		didWork, err := env.searchService.ProcessOnce(ctx)
		if err != nil {
			t.Fatalf("drain search outbox: %v", err)
		}
		if !didWork {
			return processed
		}
		processed++
	}
}

func seedKey(t *testing.T, env *orchestratorTestEnv, userID pgtype.UUID) string {
	t.Helper()
	result := mustDoTestJSON(t, env.keysServer.Client(), context.Background(), http.MethodPost,
		env.keysServer.URL+"/internal/v1/keys/get-or-create", nil,
		map[string]string{"user_id": userID.String()})
	if result.Status != http.StatusOK {
		t.Fatalf("seed key status = %d, want 200; body=%s", result.Status, result.Body)
	}
	var created struct {
		KeyID string `json:"key_id"`
	}
	if err := json.Unmarshal(result.Body, &created); err != nil {
		t.Fatalf("decode created key: %v", err)
	}
	if created.KeyID == "" {
		t.Fatalf("seed key response missing key_id: %s", result.Body)
	}
	return created.KeyID
}

func createTestRequest(t *testing.T, client *http.Client, ctx context.Context, baseURL, key string, userID pgtype.UUID) createResponse {
	t.Helper()
	result := mustDoTestJSON(t, client, ctx, http.MethodPost, baseURL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": key},
		map[string]string{"user_id": userID.String()})
	if result.Status != http.StatusAccepted {
		t.Fatalf("create request status = %d, want 202; body=%s", result.Status, result.Body)
	}
	var created createResponse
	if err := json.Unmarshal(result.Body, &created); err != nil {
		t.Fatalf("decode create response: %v", err)
	}
	if !created.RequestID.Valid {
		t.Fatalf("create response missing request_id: %s", result.Body)
	}
	return created
}

func TestOrchestratorRequestLifecycleAndIdempotency(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	orch, server := env.newOrchestrator(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	otherUser := testutil.MustUUID(t)
	key := "lifecycle-" + testutil.MustUUID(t).String()
	seedProfile(t, env, userID)
	seedSession(t, env, userID)
	seedOrders(t, env, userID)
	searchDoc1, _ := seedSearch(t, env, userID)
	keyID := seedKey(t, env, userID)

	created := createTestRequest(t, server.Client(), ctx, server.URL, key, userID)

	// Duplicate key, same user returns the same request ID.
	duplicate := mustDoTestJSON(t, server.Client(), ctx, http.MethodPost, server.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": key},
		map[string]string{"user_id": userID.String()})
	if duplicate.Status != http.StatusAccepted {
		t.Fatalf("duplicate create status = %d, want 202; body=%s", duplicate.Status, duplicate.Body)
	}
	var duplicateResp createResponse
	if err := json.Unmarshal(duplicate.Body, &duplicateResp); err != nil {
		t.Fatalf("decode duplicate response: %v", err)
	}
	if duplicateResp.RequestID != created.RequestID || duplicateResp.Status != RequestPending {
		t.Fatalf("duplicate response = %+v, want request %s pending", duplicateResp, created.RequestID.String())
	}

	// Same key with another user is a conflict.
	conflict := mustDoTestJSON(t, server.Client(), ctx, http.MethodPost, server.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": key},
		map[string]string{"user_id": otherUser.String()})
	if conflict.Status != http.StatusConflict {
		t.Fatalf("key conflict status = %d, want 409; body=%s", conflict.Status, conflict.Body)
	}
	if code, _ := decodeErrorPayload(t, conflict.Body); code != "idempotency_conflict" {
		t.Fatalf("key conflict code = %q, want idempotency_conflict", code)
	}

	// A different key while the user has an active request is blocked.
	activeConflict := mustDoTestJSON(t, server.Client(), ctx, http.MethodPost, server.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": "other-" + testutil.MustUUID(t).String()},
		map[string]string{"user_id": userID.String()})
	if activeConflict.Status != http.StatusConflict {
		t.Fatalf("active conflict status = %d, want 409; body=%s", activeConflict.Status, activeConflict.Body)
	}
	code, details := decodeErrorPayload(t, activeConflict.Body)
	if code != "request_in_progress" {
		t.Fatalf("active conflict code = %q, want request_in_progress", code)
	}
	if details["request_id"] != created.RequestID.String() {
		t.Fatalf("active conflict details = %+v, want request_id %s", details, created.RequestID.String())
	}

	status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestPending || status.TombstoneEpoch != nil || status.CompletedAt != nil ||
		status.LastError != nil || status.EvidenceAvailable {
		t.Fatalf("initial status = %+v", status)
	}
	if len(status.Steps) != 9 {
		t.Fatalf("initial steps = %+v, want 9 steps", status.Steps)
	}
	wantSteps := []struct {
		name     string
		position int
	}{
		{"tombstone_identity", 1},
		{"fence_profile", 2},
		{"fence_orders", 3},
		{"fence_search", 4},
		{"delete_profile", 5},
		{"anonymize_orders", 6},
		{"evict_search", 7},
		{"revoke_keys", 8},
		{"verify_and_sign", 9},
	}
	for i, want := range wantSteps {
		step := status.Steps[i]
		if step.Name != want.name || step.Position != want.position || step.Status != StepPending || step.Attempts != 0 {
			t.Fatalf("step %d = %+v, want %+v pending", i, step, want)
		}
	}

	evidenceResp := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/"+created.RequestID.String()+"/evidence", nil, nil)
	if evidenceResp.Status != http.StatusConflict {
		t.Fatalf("early evidence status = %d, want 409; body=%s", evidenceResp.Status, evidenceResp.Body)
	}
	if code, _ := decodeErrorPayload(t, evidenceResp.Body); code != "evidence_not_ready" {
		t.Fatalf("early evidence code = %q, want evidence_not_ready", code)
	}

	unknown := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/"+testutil.MustUUID(t).String(), nil, nil)
	if unknown.Status != http.StatusNotFound {
		t.Fatalf("unknown request status = %d, want 404; body=%s", unknown.Status, unknown.Body)
	}
	if code, _ := decodeErrorPayload(t, unknown.Body); code != "not_found" {
		t.Fatalf("unknown request code = %q, want not_found", code)
	}

	// Step 1: Identity tombstone and session revocation.
	didWork, err := orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 1 = (%t, %v), want (true, nil)", didWork, err)
	}
	var tombstoneEpoch int64
	if err := env.identityPool.QueryRow(ctx, `
		SELECT epoch FROM tombstones WHERE user_id = $1
	`, userID).Scan(&tombstoneEpoch); err != nil {
		t.Fatalf("read identity tombstone: %v", err)
	}
	if tombstoneEpoch != 1 {
		t.Fatalf("tombstone epoch = %d, want 1", tombstoneEpoch)
	}
	var activeSessions int64
	if err := env.identityPool.QueryRow(ctx, `
		SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL
	`, userID).Scan(&activeSessions); err != nil {
		t.Fatalf("count active sessions: %v", err)
	}
	if activeSessions != 0 {
		t.Fatalf("active sessions after tombstone step = %d, want 0", activeSessions)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.TombstoneEpoch == nil || *status.TombstoneEpoch != 1 ||
		status.Steps[0].Status != StepDone {
		t.Fatalf("status after step 1 = %+v", status)
	}
	for i := 1; i < len(status.Steps); i++ {
		if status.Steps[i].Status != StepPending {
			t.Fatalf("step %d after step 1 = %+v, want pending", i, status.Steps[i])
		}
	}

	// Step 2: Profile fence; post-fence writes are rejected.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 2 = (%t, %v), want (true, nil)", didWork, err)
	}
	var fenceStatus string
	var fenceEpoch int64
	if err := env.profilePool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&fenceStatus, &fenceEpoch); err != nil {
		t.Fatalf("read profile fence: %v", err)
	}
	if fenceStatus != "fenced" || fenceEpoch != 1 {
		t.Fatalf("profile fence = (%q, %d), want (fenced, 1)", fenceStatus, fenceEpoch)
	}
	profileRead := mustDoTestJSON(t, env.profileServer.Client(), ctx, http.MethodGet,
		env.profileServer.URL+"/v1/profiles/"+userID.String(), nil, nil)
	if profileRead.Status != http.StatusOK {
		t.Fatalf("profile before erase status = %d, want 200; body=%s", profileRead.Status, profileRead.Body)
	}
	postFenceUse := mustDoTestJSON(t, env.profileServer.Client(), ctx, http.MethodPut,
		env.profileServer.URL+"/v1/profiles/"+userID.String(), nil, map[string]any{
			"email":     "blocked@example.test",
			"full_name": "Blocked",
		})
	if postFenceUse.Status != http.StatusConflict {
		t.Fatalf("post-fence profile write status = %d, want 409; body=%s", postFenceUse.Status, postFenceUse.Body)
	}

	// Step 3: Orders fence; post-fence writes are rejected and data is still present.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 3 = (%t, %v), want (true, nil)", didWork, err)
	}
	var ordersFenceStatus string
	var ordersFenceEpoch int64
	if err := env.ordersPool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&ordersFenceStatus, &ordersFenceEpoch); err != nil {
		t.Fatalf("read orders fence: %v", err)
	}
	if ordersFenceStatus != "fenced" || ordersFenceEpoch != 1 {
		t.Fatalf("orders fence = (%q, %d), want (fenced, 1)", ordersFenceStatus, ordersFenceEpoch)
	}
	postFenceCustomer := mustDoTestJSON(t, env.ordersServer.Client(), ctx, http.MethodPut,
		env.ordersServer.URL+"/v1/customers/"+userID.String(), nil, map[string]any{
			"email":     "blocked@example.test",
			"full_name": "Blocked",
			"phone":     "+1-555-0199",
		})
	if postFenceCustomer.Status != http.StatusConflict {
		t.Fatalf("post-fence customer write status = %d, want 409; body=%s", postFenceCustomer.Status, postFenceCustomer.Body)
	}
	postFenceOrder := mustDoTestJSON(t, env.ordersServer.Client(), ctx, http.MethodPost,
		env.ordersServer.URL+"/v1/orders", nil, map[string]any{
			"customer_id":      userID.String(),
			"amount_cents":     9999,
			"currency":         "USD",
			"status":           "paid",
			"shipping_name":    "Blocked",
			"shipping_address": "Blocked",
		})
	if postFenceOrder.Status != http.StatusConflict {
		t.Fatalf("post-fence order write status = %d, want 409; body=%s", postFenceOrder.Status, postFenceOrder.Body)
	}
	var customerEmail string
	if err := env.ordersPool.QueryRow(ctx, `
		SELECT email FROM customers WHERE user_id = $1
	`, userID).Scan(&customerEmail); err != nil {
		t.Fatalf("read customer after post-fence writes: %v", err)
	}
	if customerEmail != "synthetic.user@example.test" {
		t.Fatalf("post-fence writes mutated customer email to %q", customerEmail)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.Steps[2].Status != StepDone ||
		status.Steps[3].Status != StepPending || status.Steps[4].Status != StepPending ||
		status.Steps[5].Status != StepPending || status.Steps[6].Status != StepPending {
		t.Fatalf("status after orders fence = %+v", status)
	}

	// Step 4: Search fence; post-fence document writes are rejected and source
	// and derived documents remain until evict_search.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 4 = (%t, %v), want (true, nil)", didWork, err)
	}
	var searchFenceStatus string
	var searchFenceEpoch int64
	if err := env.searchSourcePool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&searchFenceStatus, &searchFenceEpoch); err != nil {
		t.Fatalf("read search fence: %v", err)
	}
	if searchFenceStatus != "fenced" || searchFenceEpoch != 1 {
		t.Fatalf("search fence = (%q, %d), want (fenced, 1)", searchFenceStatus, searchFenceEpoch)
	}
	postFenceDoc := mustDoTestJSON(t, env.searchServer.Client(), ctx, http.MethodPut,
		env.searchServer.URL+"/v1/users/"+userID.String()+"/documents/"+searchDoc1.String(), nil,
		map[string]string{"title": "Blocked", "body": "Blocked"})
	if postFenceDoc.Status != http.StatusConflict {
		t.Fatalf("post-fence search write status = %d, want 409; body=%s", postFenceDoc.Status, postFenceDoc.Body)
	}
	var searchSourceDocs, searchDerivedDocs int64
	if err := env.searchSourcePool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&searchSourceDocs); err != nil {
		t.Fatalf("count source documents after fence: %v", err)
	}
	if err := env.searchIndexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&searchDerivedDocs); err != nil {
		t.Fatalf("count derived documents after fence: %v", err)
	}
	if searchSourceDocs != 2 || searchDerivedDocs != 2 {
		t.Fatalf("after search fence: source=%d derived=%d, want 2 and 2", searchSourceDocs, searchDerivedDocs)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.Steps[3].Status != StepDone ||
		status.Steps[4].Status != StepPending || status.Steps[5].Status != StepPending ||
		status.Steps[6].Status != StepPending {
		t.Fatalf("status after search fence = %+v", status)
	}

	// Step 5: Profile hard delete; orders/search erase must wait for later positions.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 5 = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.Steps[4].Status != StepDone ||
		status.Steps[5].Status != StepPending || status.Steps[6].Status != StepPending {
		t.Fatalf("status after profile delete = %+v", status)
	}
	var preAnonymizeEmail string
	if err := env.ordersPool.QueryRow(ctx, `
		SELECT email FROM customers WHERE user_id = $1
	`, userID).Scan(&preAnonymizeEmail); err != nil {
		t.Fatalf("read customer before anonymize: %v", err)
	}
	if preAnonymizeEmail != "synthetic.user@example.test" {
		t.Fatalf("customer PII changed before anonymize_orders step: %q", preAnonymizeEmail)
	}

	// Step 6: Orders anonymize; Search evict is still pending.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 6 = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.Steps[5].Status != StepDone ||
		status.Steps[6].Status != StepPending {
		t.Fatalf("status after orders anonymize = %+v", status)
	}
	var retainedOrders, residualOrderPII int64
	if err := env.ordersPool.QueryRow(ctx, `
		SELECT count(*), count(*) FILTER (WHERE shipping_name IS NOT NULL OR shipping_address IS NOT NULL)
		FROM orders WHERE customer_id = $1
	`, userID).Scan(&retainedOrders, &residualOrderPII); err != nil {
		t.Fatalf("read orders after anonymize: %v", err)
	}
	if retainedOrders != 1 || residualOrderPII != 0 {
		t.Fatalf("orders after anonymize: retained=%d residual_shipping=%d, want 1 and 0", retainedOrders, residualOrderPII)
	}
	var anonymizedEmail, anonymizedAt *string
	if err := env.ordersPool.QueryRow(ctx, `
		SELECT email, anonymized_at::text FROM customers WHERE user_id = $1
	`, userID).Scan(&anonymizedEmail, &anonymizedAt); err != nil {
		t.Fatalf("read anonymized customer: %v", err)
	}
	if anonymizedEmail != nil || anonymizedAt == nil {
		t.Fatalf("customer after anonymize: email=%v anonymized_at=%v", anonymizedEmail, anonymizedAt)
	}
	ordersAttestation := mustDoTestJSON(t, env.ordersServer.Client(), ctx, http.MethodGet,
		env.ordersServer.URL+"/internal/v1/users/"+userID.String()+"/attestation", nil, nil)
	if ordersAttestation.Status != http.StatusOK {
		t.Fatalf("orders attestation status = %d, want 200; body=%s", ordersAttestation.Status, ordersAttestation.Body)
	}
	var ordersAttestationBody struct {
		ResidualPII      int64 `json:"residual_pii"`
		RetainedRecords  int64 `json:"retained_records"`
		BrokenReferences int64 `json:"broken_references"`
	}
	if err := json.Unmarshal(ordersAttestation.Body, &ordersAttestationBody); err != nil {
		t.Fatalf("decode orders attestation: %v", err)
	}
	if ordersAttestationBody.ResidualPII != 0 || ordersAttestationBody.RetainedRecords != 1 ||
		ordersAttestationBody.BrokenReferences != 0 {
		t.Fatalf("orders attestation = %+v, want residual 0 retained 1 broken 0", ordersAttestationBody)
	}

	// Step 7: Search evict deletes source documents and enqueues one evict
	// event; revoke_keys remains pending and the worker converges the index.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 7 = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.CompletedAt != nil || status.LastError != nil ||
		status.Steps[6].Status != StepDone || status.Steps[7].Status != StepPending {
		t.Fatalf("status after step 7 = %+v", status)
	}
	if err := env.searchSourcePool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&searchSourceDocs); err != nil {
		t.Fatalf("count source documents after evict: %v", err)
	}
	if searchSourceDocs != 0 {
		t.Fatalf("source documents after evict_search = %d, want 0", searchSourceDocs)
	}
	var pendingEvicts int64
	if err := env.searchSourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox
		WHERE user_id = $1 AND op = 'evict' AND epoch = 1 AND processed_at IS NULL
	`, userID).Scan(&pendingEvicts); err != nil {
		t.Fatalf("count pending evict events: %v", err)
	}
	if pendingEvicts != 1 {
		t.Fatalf("pending evict events = %d, want 1", pendingEvicts)
	}
	if processed := drainSearchOutbox(t, env, ctx); processed != 1 {
		t.Fatalf("drained %d search events, want 1 evict", processed)
	}
	if err := env.searchIndexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&searchDerivedDocs); err != nil {
		t.Fatalf("count derived documents after worker: %v", err)
	}
	if searchDerivedDocs != 0 {
		t.Fatalf("derived documents after evict worker = %d, want 0", searchDerivedDocs)
	}
	var derivedFenceStatus string
	var derivedFenceEpoch int64
	if err := env.searchIndexPool.QueryRow(ctx, `
		SELECT status, epoch FROM derived_user_fence WHERE user_id = $1
	`, userID).Scan(&derivedFenceStatus, &derivedFenceEpoch); err != nil {
		t.Fatalf("read derived fence after evict: %v", err)
	}
	if derivedFenceStatus != "fenced" || derivedFenceEpoch != 1 {
		t.Fatalf("derived fence after evict = (%q, %d), want (fenced, 1)", derivedFenceStatus, derivedFenceEpoch)
	}
	searchAttestation := mustDoTestJSON(t, env.searchServer.Client(), ctx, http.MethodGet,
		env.searchServer.URL+"/internal/v1/users/"+userID.String()+"/attestation", nil, nil)
	if searchAttestation.Status != http.StatusOK {
		t.Fatalf("search attestation status = %d, want 200; body=%s", searchAttestation.Status, searchAttestation.Body)
	}
	var searchAttestationBody struct {
		Service             string `json:"service"`
		ResidualPII         int64  `json:"residual_pii"`
		SourceResidualDocs  int64  `json:"source_residual_docs"`
		DerivedResidualDocs int64  `json:"derived_residual_docs"`
		OutboxPending       int64  `json:"outbox_pending"`
		IndexLagMS          int64  `json:"index_lag_ms"`
		CheckedAt           string `json:"checked_at"`
	}
	if err := json.Unmarshal(searchAttestation.Body, &searchAttestationBody); err != nil {
		t.Fatalf("decode search attestation: %v", err)
	}
	if searchAttestationBody.Service != "search" ||
		searchAttestationBody.ResidualPII != 0 ||
		searchAttestationBody.SourceResidualDocs != 0 ||
		searchAttestationBody.DerivedResidualDocs != 0 ||
		searchAttestationBody.OutboxPending != 0 ||
		searchAttestationBody.IndexLagMS != 0 ||
		searchAttestationBody.CheckedAt == "" {
		t.Fatalf("search attestation = %+v, want all zero with checked_at", searchAttestationBody)
	}

	// The live key still works until step 8 revokes it.
	beforeRevoke := mustDoTestJSON(t, env.keysServer.Client(), ctx, http.MethodPost,
		env.keysServer.URL+"/internal/v1/keys/unwrap", nil,
		map[string]string{"user_id": userID.String(), "key_id": keyID})
	if beforeRevoke.Status != http.StatusOK {
		t.Fatalf("unwrap before revoke status = %d, want 200; body=%s", beforeRevoke.Status, beforeRevoke.Body)
	}

	// Step 8: Keys revocation records the ledger entry and deletes live rows.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 8 = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.CompletedAt != nil || status.LastError != nil ||
		status.EvidenceAvailable || status.Steps[7].Status != StepDone ||
		status.Steps[8].Status != StepPending || status.TombstoneEpoch == nil || *status.TombstoneEpoch != 1 {
		t.Fatalf("status after step 8 = %+v", status)
	}
	afterRevoke := mustDoTestJSON(t, env.keysServer.Client(), ctx, http.MethodPost,
		env.keysServer.URL+"/internal/v1/keys/unwrap", nil,
		map[string]string{"user_id": userID.String(), "key_id": keyID})
	if afterRevoke.Status != http.StatusForbidden {
		t.Fatalf("unwrap after revoke status = %d, want 403; body=%s", afterRevoke.Status, afterRevoke.Body)
	}
	if code, _ := decodeErrorPayload(t, afterRevoke.Body); code != "user_revoked" {
		t.Fatalf("unwrap after revoke code = %q, want user_revoked", code)
	}
	revocation := mustDoTestJSON(t, env.keysServer.Client(), ctx, http.MethodGet,
		env.keysServer.URL+"/internal/v1/users/"+userID.String()+"/revocation", nil, nil)
	if revocation.Status != http.StatusOK {
		t.Fatalf("revocation status = %d, want 200; body=%s", revocation.Status, revocation.Body)
	}
	var revocationBody struct {
		Revoked     bool   `json:"revoked"`
		LedgerIndex int64  `json:"ledger_index"`
		LedgerHash  string `json:"ledger_hash"`
	}
	if err := json.Unmarshal(revocation.Body, &revocationBody); err != nil {
		t.Fatalf("decode revocation: %v", err)
	}
	if !revocationBody.Revoked || revocationBody.LedgerIndex != 1 || len(revocationBody.LedgerHash) != 64 {
		t.Fatalf("revocation = %+v, want revoked with ledger record", revocationBody)
	}
	var liveKeys int64
	if err := env.keysPool.QueryRow(ctx, `
		SELECT count(*) FROM user_keys WHERE user_id = $1
	`, userID).Scan(&liveKeys); err != nil {
		t.Fatalf("count live keys after revoke: %v", err)
	}
	if liveKeys != 0 {
		t.Fatalf("live keys after revoke = %d, want 0", liveKeys)
	}

	// Step 9: Verify attestations, sign exact payload bytes, store the raw
	// envelope atomically, and complete the request.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 9 = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestCompleted || status.CompletedAt == nil || status.LastError != nil ||
		!status.EvidenceAvailable || status.TombstoneEpoch == nil || *status.TombstoneEpoch != 1 {
		t.Fatalf("completed status = %+v", status)
	}
	for i, step := range status.Steps {
		if step.Status != StepDone || step.Attempts != 1 || step.LastError != nil {
			t.Fatalf("completed step %d = %+v", i, step)
		}
	}
	evidenceResp = mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/"+created.RequestID.String()+"/evidence", nil, nil)
	if evidenceResp.Status != http.StatusOK {
		t.Fatalf("evidence status = %d, want 200; body=%s", evidenceResp.Status, evidenceResp.Body)
	}
	captured := env.evidenceCapture.get()
	if len(captured) == 0 {
		t.Fatal("verifier did not return evidence")
	}
	if !bytes.Equal(evidenceResp.Body, captured) {
		t.Fatalf("stored evidence = %q, want exact verifier bytes %q", evidenceResp.Body, captured)
	}
	envelope, payload, err := evidence.VerifyEnvelope(evidenceResp.Body, env.trustedKey, env.manifest)
	if err != nil {
		t.Fatalf("VerifyEnvelope: %v", err)
	}
	if envelope.KeyID != env.trustedKey.KeyID ||
		payload.RequestID != created.RequestID.String() ||
		payload.SubjectRef != evidence.SubjectRef(env.verifierPepper, userID.String()) ||
		payload.TombstoneEpoch != 1 ||
		payload.PolicyManifestHash != env.manifest.Hash ||
		payload.KeyRevocation.LedgerIndex != 1 {
		t.Fatalf("evidence payload = %+v", payload)
	}
	for _, forbidden := range []string{
		userID.String(),
		"synthetic.user@example.test",
		"Synthetic User",
		"1 Synthetic Street, Testville",
		"+1-555-0100",
	} {
		if bytes.Contains(evidenceResp.Body, []byte(forbidden)) {
			t.Fatalf("evidence contains forbidden value %q", forbidden)
		}
	}

	profileRead = mustDoTestJSON(t, env.profileServer.Client(), ctx, http.MethodGet,
		env.profileServer.URL+"/v1/profiles/"+userID.String(), nil, nil)
	if profileRead.Status != http.StatusNotFound {
		t.Fatalf("profile after erase status = %d, want 404; body=%s", profileRead.Status, profileRead.Body)
	}
	attestation := mustDoTestJSON(t, env.profileServer.Client(), ctx, http.MethodGet,
		env.profileServer.URL+"/internal/v1/users/"+userID.String()+"/attestation", nil, nil)
	if attestation.Status != http.StatusOK {
		t.Fatalf("attestation status = %d, want 200; body=%s", attestation.Status, attestation.Body)
	}
	var attestationBody struct {
		ResidualPII int64 `json:"residual_pii"`
	}
	if err := json.Unmarshal(attestation.Body, &attestationBody); err != nil {
		t.Fatalf("decode attestation: %v", err)
	}
	if attestationBody.ResidualPII != 0 {
		t.Fatalf("profile residual_pii = %d, want 0", attestationBody.ResidualPII)
	}

	// No further work is runnable for a completed request.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || didWork {
		t.Fatalf("RunOnce after completion = (%t, %v), want (false, nil)", didWork, err)
	}

	// Replaying the completed key returns the same request ID and status.
	replay := mustDoTestJSON(t, server.Client(), ctx, http.MethodPost, server.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": key},
		map[string]string{"user_id": userID.String()})
	if replay.Status != http.StatusAccepted {
		t.Fatalf("completed replay status = %d, want 202; body=%s", replay.Status, replay.Body)
	}
	var replayResp createResponse
	if err := json.Unmarshal(replay.Body, &replayResp); err != nil {
		t.Fatalf("decode replay: %v", err)
	}
	if replayResp.RequestID != created.RequestID || replayResp.Status != RequestCompleted {
		t.Fatalf("completed replay = %+v, want same ID completed", replayResp)
	}

	// After completion, a new key may start a new request.
	newReq := createTestRequest(t, server.Client(), ctx, server.URL,
		"after-complete-"+testutil.MustUUID(t).String(), userID)
	if newReq.RequestID == created.RequestID || newReq.Status != RequestPending {
		t.Fatalf("new request after completion = %+v", newReq)
	}
}

func runDeletionSteps(t *testing.T, orch *Orchestrator, ctx context.Context, count int) {
	t.Helper()
	for i := 1; i <= count; i++ {
		didWork, err := orch.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("RunOnce step %d = (%t, %v), want (true, nil)", i, didWork, err)
		}
	}
}

func TestOrchestratorVerifyAndSignFailsClosedAndRetries(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	cases := []struct {
		name     string
		wait     time.Duration
		ordersFn func(t *testing.T) string
	}{
		{
			name: "missing service",
			wait: 150 * time.Millisecond,
			ordersFn: func(t *testing.T) string {
				closed := httptest.NewServer(http.NewServeMux())
				url := closed.URL
				closed.Close()
				return url
			},
		},
		{
			name: "failing attestation",
			wait: 100 * time.Millisecond,
			ordersFn: func(t *testing.T) string {
				server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodGet ||
						!strings.HasSuffix(r.URL.Path, "/attestation") {
						http.NotFound(w, r)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = io.WriteString(w, `{"service":"orders","residual_pii":1,"retained_records":1,"broken_references":0,"checked_at":"2026-12-21T20:00:00Z"}`)
				}))
				t.Cleanup(server.Close)
				return server.URL
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			failingVerifier, _, _ := env.startVerifier(t, env.verifierPepper, func(cfg *verifier.Config) {
				cfg.OrdersURL = tc.ordersFn(t)
				cfg.Wait = tc.wait
				cfg.PollInterval = 25 * time.Millisecond
				cfg.CallTimeout = 100 * time.Millisecond
			})
			orch, server := env.newOrchestrator(t, func(cfg *Config) {
				cfg.VerifierURL = failingVerifier.URL
			})
			userID := testutil.MustUUID(t)
			created := createTestRequest(t, server.Client(), ctx, server.URL,
				"verify-fail-"+testutil.MustUUID(t).String(), userID)
			runDeletionSteps(t, orch, ctx, 8)
			drainSearchOutbox(t, env, ctx)

			start := time.Now()
			didWork, err := orch.RunOnce(ctx)
			elapsed := time.Since(start)
			if err != nil || !didWork {
				t.Fatalf("RunOnce step 9 = (%t, %v), want (true, nil)", didWork, err)
			}
			if elapsed < tc.wait {
				t.Fatalf("verification failed after %s, want bounded wait of at least %s", elapsed, tc.wait)
			}
			if elapsed > 5*time.Second {
				t.Fatalf("verification took %s, want bounded wait near %s", elapsed, tc.wait)
			}

			status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
			if status.Status != RequestRunning || status.CompletedAt != nil ||
				status.EvidenceAvailable {
				t.Fatalf("status after failed verification = %+v", status)
			}
			step := status.Steps[8]
			if step.Status != StepPending || step.Attempts != 1 || step.LastError == nil {
				t.Fatalf("step 9 after failed verification = %+v", step)
			}
			if !strings.Contains(*step.LastError, "verification_failed") ||
				strings.Contains(*step.LastError, "SECRET") {
				t.Fatalf("step 9 last_error = %q", *step.LastError)
			}
			if status.LastError == nil || !strings.Contains(*status.LastError, "verification_failed") {
				t.Fatalf("request last_error = %v", status.LastError)
			}

			var evidenceCount int64
			if err := env.orchPool.QueryRow(ctx, `
				SELECT count(*) FROM evidence_reports WHERE request_id = $1
			`, created.RequestID).Scan(&evidenceCount); err != nil {
				t.Fatalf("count evidence after failed verification: %v", err)
			}
			if evidenceCount != 0 {
				t.Fatalf("evidence rows after failed verification = %d, want 0", evidenceCount)
			}
			evidenceResp := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
				server.URL+"/v1/deletion-requests/"+created.RequestID.String()+"/evidence", nil, nil)
			if evidenceResp.Status != http.StatusConflict {
				t.Fatalf("evidence after failed verification status = %d, want 409; body=%s",
					evidenceResp.Status, evidenceResp.Body)
			}
			if code, _ := decodeErrorPayload(t, evidenceResp.Body); code != "evidence_not_ready" {
				t.Fatalf("evidence after failed verification code = %q, want evidence_not_ready", code)
			}
		})
	}
}

func TestOrchestratorVerifyAndSignPreservesFirstEvidence(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	orch, server := env.newOrchestrator(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	created := createTestRequest(t, server.Client(), ctx, server.URL,
		"preserve-evidence-"+testutil.MustUUID(t).String(), userID)
	runDeletionSteps(t, orch, ctx, 8)
	drainSearchOutbox(t, env, ctx)

	original := []byte("{\n  \"payload_b64\" : \"first\",\n  \"signature_b64\" : \"first\",\n  \"key_id\" : \"first\"\n}\n")
	if _, err := env.orchPool.Exec(ctx, `
		INSERT INTO evidence_reports (request_id, envelope) VALUES ($1, $2)
	`, created.RequestID, original); err != nil {
		t.Fatalf("insert original evidence: %v", err)
	}

	didWork, err := orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("RunOnce step 9 = (%t, %v), want (true, nil)", didWork, err)
	}
	status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestCompleted || !status.EvidenceAvailable ||
		status.Steps[8].Status != StepDone {
		t.Fatalf("status after conflict completion = %+v", status)
	}
	evidenceResp := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/"+created.RequestID.String()+"/evidence", nil, nil)
	if evidenceResp.Status != http.StatusOK {
		t.Fatalf("evidence status = %d, want 200; body=%s", evidenceResp.Status, evidenceResp.Body)
	}
	if !bytes.Equal(evidenceResp.Body, original) {
		t.Fatalf("evidence body = %q, want preserved first envelope %q", evidenceResp.Body, original)
	}
	var evidenceCount int64
	if err := env.orchPool.QueryRow(ctx, `
		SELECT count(*) FROM evidence_reports WHERE request_id = $1
	`, created.RequestID).Scan(&evidenceCount); err != nil {
		t.Fatalf("count evidence rows: %v", err)
	}
	if evidenceCount != 1 {
		t.Fatalf("evidence rows = %d, want 1", evidenceCount)
	}
}

func TestOrchestratorRejectsInvalidRequests(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	_, server := env.newOrchestrator(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t).String()

	cases := []struct {
		name    string
		headers map[string]string
		body    string
	}{
		{name: "missing idempotency key", body: `{"user_id":"` + userID + `"}`},
		{name: "blank idempotency key", headers: map[string]string{"Idempotency-Key": "   "}, body: `{"user_id":"` + userID + `"}`},
		{name: "too long idempotency key", headers: map[string]string{"Idempotency-Key": strings.Repeat("k", 129)}, body: `{"user_id":"` + userID + `"}`},
		{name: "invalid json", headers: map[string]string{"Idempotency-Key": "k"}, body: `{`},
		{name: "unknown field", headers: map[string]string{"Idempotency-Key": "k"}, body: `{"user_id":"` + userID + `","extra":true}`},
		{name: "missing user", headers: map[string]string{"Idempotency-Key": "k"}, body: `{}`},
		{name: "invalid user uuid", headers: map[string]string{"Idempotency-Key": "k"}, body: `{"user_id":"not-a-uuid"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequestWithContext(ctx, http.MethodPost, server.URL+"/v1/deletion-requests", strings.NewReader(tc.body))
			if err != nil {
				t.Fatal(err)
			}
			req.Header.Set("Content-Type", "application/json")
			for k, v := range tc.headers {
				req.Header.Set(k, v)
			}
			resp, err := server.Client().Do(req)
			if err != nil {
				t.Fatalf("POST invalid request: %v", err)
			}
			defer resp.Body.Close()
			body, _ := io.ReadAll(resp.Body)
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status = %d, want 400; body=%s", resp.StatusCode, body)
			}
			if code, _ := decodeErrorPayload(t, body); code != "invalid_request" {
				t.Fatalf("error code = %q, want invalid_request", code)
			}
		})
	}

	invalidID := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/not-a-uuid", nil, nil)
	if invalidID.Status != http.StatusBadRequest {
		t.Fatalf("invalid request id status = %d, want 400; body=%s", invalidID.Status, invalidID.Body)
	}
	unknownEvidence := mustDoTestJSON(t, server.Client(), ctx, http.MethodGet,
		server.URL+"/v1/deletion-requests/"+testutil.MustUUID(t).String()+"/evidence", nil, nil)
	if unknownEvidence.Status != http.StatusNotFound {
		t.Fatalf("unknown evidence status = %d, want 404; body=%s", unknownEvidence.Status, unknownEvidence.Body)
	}
}
