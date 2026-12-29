//go:build correctness

package testutil_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/blobstore"
	"github.com/arnavsx3/luthen/internal/evidence"
	"github.com/arnavsx3/luthen/internal/identity"
	"github.com/arnavsx3/luthen/internal/keys"
	"github.com/arnavsx3/luthen/internal/orchestrator"
	"github.com/arnavsx3/luthen/internal/orders"
	"github.com/arnavsx3/luthen/internal/profile"
	"github.com/arnavsx3/luthen/internal/search"
	"github.com/arnavsx3/luthen/internal/testutil"
	"github.com/arnavsx3/luthen/internal/verifier"
)

const (
	defaultCorrectnessScenarios = 1000
	defaultCorrectnessSeed      = int64(20261221)
	correctnessLeaseDuration    = 30 * time.Second
	correctnessRetryAdvance     = time.Second
)

var (
	errInjectedIndexFailure = errors.New("injected transient failure after index commit")
	errInjectedKeyDelete    = errors.New("injected transient failure after ledger append")
)

// correctnessClockStart keeps all harness rows far in the future so the
// Compose workers running on wall-clock time cannot claim them while the test
// harness drives its in-process workers directly.
var correctnessClockStart = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

type correctnessClock struct {
	mu  sync.Mutex
	now time.Time
}

func newCorrectnessClock() *correctnessClock {
	return &correctnessClock{now: correctnessClockStart}
}

func (c *correctnessClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *correctnessClock) Advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

type correctnessEnv struct {
	identityPool     *pgxpool.Pool
	profilePool      *pgxpool.Pool
	ordersPool       *pgxpool.Pool
	searchSourcePool *pgxpool.Pool
	searchIndexPool  *pgxpool.Pool
	orchPool         *pgxpool.Pool
	keysPool         *pgxpool.Pool

	identitySvc *identity.Service
	profileSvc  *profile.Service
	ordersSvc   *orders.Service
	searchSvc   *search.Service
	keysSvc     *keys.Service

	identityServer *httptest.Server
	profileServer  *httptest.Server
	ordersServer   *httptest.Server
	searchServer   *httptest.Server
	keysServer     *httptest.Server
	verifierServer *httptest.Server
	orchServer     *httptest.Server

	orch       *orchestrator.Orchestrator
	clock      *correctnessClock
	manifest   *evidence.Manifest
	trusted    evidence.TrustedKey
	pepper     []byte
	kek        []byte
	ledger     *keys.Ledger
	ledgerPath string
	blobRoot   string
	blobs      *blobstore.Local
	router     *hookRouter
	client     *http.Client
}

func newCorrectnessEnv(t *testing.T) *correctnessEnv {
	t.Helper()
	logger := testutil.DiscardLogger()
	env := &correctnessEnv{
		identityPool:     testutil.OpenPool(t, "IDENTITY_TEST_DATABASE_URL", "identity"),
		profilePool:      testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile"),
		ordersPool:       testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders"),
		searchSourcePool: testutil.OpenPool(t, "SEARCH_SOURCE_TEST_DATABASE_URL", "search_source"),
		searchIndexPool:  testutil.OpenPool(t, "SEARCH_INDEX_TEST_DATABASE_URL", "search_index"),
		orchPool:         testutil.OpenPool(t, "ORCHESTRATOR_TEST_DATABASE_URL", "orchestrator"),
		keysPool:         testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys"),
		clock:            newCorrectnessClock(),
		pepper:           bytes.Repeat([]byte{0x5a}, 32),
		kek:              bytes.Repeat([]byte{0x42}, keys.KeySize),
		router:           newHookRouter(),
		client:           &http.Client{Timeout: 15 * time.Second},
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	// Remove rows left by earlier harness runs. Real Compose rows use
	// wall-clock timestamps and are never this far in the future.
	if _, err := env.orchPool.Exec(ctx,
		`DELETE FROM deletion_requests WHERE created_at >= $1`, correctnessClockStart); err != nil {
		t.Fatalf("clean prior orchestrator correctness rows: %v", err)
	}
	if _, err := env.searchSourcePool.Exec(ctx,
		`DELETE FROM outbox WHERE created_at >= $1`, correctnessClockStart); err != nil {
		t.Fatalf("clean prior search correctness outbox rows: %v", err)
	}
	if _, err := env.searchSourcePool.Exec(ctx,
		`UPDATE outbox SET processed_at = now() WHERE processed_at IS NULL`); err != nil {
		t.Fatalf("retire prior pending search outbox rows: %v", err)
	}

	env.identitySvc = identity.NewService(env.identityPool, logger)
	env.profileSvc = profile.NewService(env.profilePool, logger,
		profile.WithHooks(profile.Hooks{AfterProfileWrite: env.router.afterProfileWrite}))
	env.ordersSvc = orders.NewService(env.ordersPool, logger,
		orders.WithHooks(orders.Hooks{
			AfterCustomerWrite: env.router.afterCustomerWrite,
			AfterOrderWrite:    env.router.afterOrderWrite,
		}))
	env.searchSvc = search.NewService(env.searchSourcePool, env.searchIndexPool, logger,
		search.WithClock(env.clock.Now),
		search.WithHooks(search.Hooks{
			AfterDocumentWrite:  env.router.afterDocumentWrite,
			BeforeIndexApply:    env.router.beforeIndexApply,
			AfterIndexFenceLock: env.router.afterIndexFenceLock,
			AfterIndexApply:     env.router.afterIndexApply,
		}))

	ledgerDir := filepath.Join(t.TempDir(), "ledger")
	if err := os.MkdirAll(ledgerDir, 0o700); err != nil {
		t.Fatalf("create ledger dir: %v", err)
	}
	env.ledgerPath = filepath.Join(ledgerDir, "revocations.log")
	ledger, err := keys.OpenLedger(env.ledgerPath)
	if err != nil {
		t.Fatalf("open correctness ledger: %v", err)
	}
	env.ledger = ledger
	t.Cleanup(func() {
		if err := ledger.Close(); err != nil {
			t.Errorf("close correctness ledger: %v", err)
		}
	})
	env.keysSvc, err = keys.NewService(env.keysPool, ledger, env.kek, logger,
		keys.WithClock(env.clock.Now),
		keys.WithHooks(keys.Hooks{
			BeforeKeyDelete: env.router.beforeKeyDelete,
		}))
	if err != nil {
		t.Fatalf("new correctness keys service: %v", err)
	}
	if err := env.keysSvc.Reconcile(context.Background()); err != nil {
		t.Fatalf("reconcile correctness keys: %v", err)
	}

	env.blobRoot = filepath.Join(t.TempDir(), "blobs")
	if err := os.MkdirAll(env.blobRoot, 0o700); err != nil {
		t.Fatalf("create blob root: %v", err)
	}
	env.blobs, err = blobstore.NewLocal(env.blobRoot)
	if err != nil {
		t.Fatalf("new local blobstore: %v", err)
	}

	env.identityServer = newServer(t, func(mux *http.ServeMux) {
		env.identitySvc.Register(mux)
	}, api.DatabaseCheck("identity", env.identityPool, "tombstones"))
	env.profileServer = newServer(t, func(mux *http.ServeMux) {
		env.profileSvc.Register(mux)
	}, api.DatabaseCheck("profile", env.profilePool, "profiles"))
	env.ordersServer = newServer(t, func(mux *http.ServeMux) {
		env.ordersSvc.Register(mux)
	}, api.DatabaseCheck("orders", env.ordersPool, "customers"))
	env.searchServer = newServer(t, func(mux *http.ServeMux) {
		env.searchSvc.Register(mux)
	}, api.DatabaseCheck("search_source", env.searchSourcePool, "documents"),
		api.DatabaseCheck("search_index", env.searchIndexPool, "documents"))
	env.keysServer = newServer(t, func(mux *http.ServeMux) {
		env.keysSvc.Register(mux)
	}, api.DatabaseCheck("keys", env.keysPool, "user_keys"))

	_, thisFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve correctness test path")
	}
	manifestPath := filepath.Join(filepath.Dir(thisFile), "..", "..", "config", "policy-manifest.json")
	manifest, err := evidence.LoadManifestFile(manifestPath)
	if err != nil {
		t.Fatalf("load correctness manifest: %v", err)
	}
	env.manifest = manifest

	publicKey, privateKey, err := evidence.GenerateSigningKey()
	if err != nil {
		t.Fatalf("generate correctness verifier key: %v", err)
	}
	const verifierKeyID = "verifier-correctness-1"
	verifierSvc, err := verifier.NewService(verifier.Config{
		ProfileURL:   env.profileServer.URL,
		OrdersURL:    env.ordersServer.URL,
		SearchURL:    env.searchServer.URL,
		KeysURL:      env.keysServer.URL,
		Manifest:     env.manifest,
		SigningKey:   privateKey,
		KeyID:        verifierKeyID,
		Pepper:       env.pepper,
		Wait:         2 * time.Second,
		PollInterval: 10 * time.Millisecond,
		CallTimeout:  2 * time.Second,
		HTTPClient:   env.client,
		Clock:        env.clock,
		Sleep: func(ctx context.Context, d time.Duration) error {
			env.clock.Advance(d)
			return ctx.Err()
		},
	}, logger)
	if err != nil {
		t.Fatalf("new correctness verifier: %v", err)
	}
	env.trusted = evidence.TrustedKey{KeyID: verifierKeyID, PublicKey: publicKey}
	env.verifierServer = newServer(t, func(mux *http.ServeMux) {
		verifierSvc.Register(mux)
	})

	orch, err := orchestrator.New(env.orchPool, orchestrator.Config{
		IdentityURL:   env.identityServer.URL,
		ProfileURL:    env.profileServer.URL,
		OrdersURL:     env.ordersServer.URL,
		SearchURL:     env.searchServer.URL,
		KeysURL:       env.keysServer.URL,
		VerifierURL:   env.verifierServer.URL,
		MaxAttempts:   5,
		RetryBase:     10 * time.Millisecond,
		RetryMax:      100 * time.Millisecond,
		LeaseDuration: correctnessLeaseDuration,
		HTTPClient:    env.client,
		Clock:         env.clock,
		Hooks: orchestrator.Hooks{
			AfterStepEffect: env.router.afterStepEffect,
		},
	}, logger)
	if err != nil {
		t.Fatalf("new correctness orchestrator: %v", err)
	}
	env.orch = orch
	env.orchServer = newServer(t, func(mux *http.ServeMux) {
		orch.Register(mux)
	}, api.DatabaseCheck("orchestrator", env.orchPool, "deletion_requests"))
	return env
}

func newServer(t *testing.T, register func(*http.ServeMux), checks ...api.ReadyCheck) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "correctness", checks...)
	register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

type hookRouter struct {
	mu     sync.Mutex
	byUser map[pgtype.UUID]*scenarioHooks
}

func newHookRouter() *hookRouter {
	return &hookRouter{byUser: make(map[pgtype.UUID]*scenarioHooks)}
}

func (r *hookRouter) register(h *scenarioHooks) {
	r.mu.Lock()
	r.byUser[h.userID] = h
	r.mu.Unlock()
}

func (r *hookRouter) unregister(userID pgtype.UUID) {
	r.mu.Lock()
	delete(r.byUser, userID)
	r.mu.Unlock()
}

func (r *hookRouter) lookup(userID pgtype.UUID) *scenarioHooks {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.byUser[userID]
}

func (r *hookRouter) afterProfileWrite(ctx context.Context, userID pgtype.UUID) {
	if h := r.lookup(userID); h != nil {
		h.onWrite(ctx, "profile")
	}
}

func (r *hookRouter) afterCustomerWrite(ctx context.Context, userID pgtype.UUID) {
	if h := r.lookup(userID); h != nil {
		h.onWrite(ctx, "customer")
	}
}

func (r *hookRouter) afterOrderWrite(ctx context.Context, userID pgtype.UUID) {
	if h := r.lookup(userID); h != nil {
		h.onWrite(ctx, "order")
	}
}

func (r *hookRouter) afterDocumentWrite(ctx context.Context, userID pgtype.UUID) {
	if h := r.lookup(userID); h != nil {
		h.onWrite(ctx, "doc")
	}
}

func (r *hookRouter) beforeIndexApply(ctx context.Context, event search.OutboxEvent) {
	if h := r.lookup(event.UserID); h != nil {
		h.onBeforeIndexApply(ctx, event)
	}
}

func (r *hookRouter) afterIndexFenceLock(ctx context.Context, userID pgtype.UUID) {
	if h := r.lookup(userID); h != nil {
		h.onAfterIndexFenceLock(ctx)
	}
}

func (r *hookRouter) afterIndexApply(_ context.Context, event search.OutboxEvent) error {
	if h := r.lookup(event.UserID); h != nil {
		return h.onAfterIndexApply(event)
	}
	return nil
}

func (r *hookRouter) beforeKeyDelete(_ context.Context, userID pgtype.UUID) error {
	if h := r.lookup(userID); h != nil {
		return h.onBeforeKeyDelete()
	}
	return nil
}

func (r *hookRouter) afterStepEffect(ctx context.Context, req orchestrator.Request, stepName string) {
	if h := r.lookup(req.UserID); h != nil {
		h.onAfterStepEffect(ctx, stepName)
	}
}

type testBarrier struct {
	reached     chan struct{}
	release     chan struct{}
	reachedOnce sync.Once
	releaseOnce sync.Once
}

func newTestBarrier() *testBarrier {
	return &testBarrier{
		reached: make(chan struct{}),
		release: make(chan struct{}),
	}
}

func (b *testBarrier) hit(ctx context.Context) {
	b.reachedOnce.Do(func() { close(b.reached) })
	select {
	case <-b.release:
	case <-ctx.Done():
	}
}

func (b *testBarrier) releaseNow() {
	if b == nil {
		return
	}
	b.releaseOnce.Do(func() { close(b.release) })
}

type scenarioHooks struct {
	userID pgtype.UUID
	mu     sync.Mutex

	writeTarget  string
	writeBarrier *testBarrier

	beforeUpsertArmed   bool
	beforeUpsertBarrier *testBarrier
	afterLockArmed      bool
	afterLockBarrier    *testBarrier

	indexFailOnce bool
	indexFailOp   string
	indexFailures int

	keyDeleteFailOnce bool
	keyDeleteFailures int

	leaseStep    string
	leaseArmed   bool
	leaseBarrier *testBarrier

	allBarriers []*testBarrier
}

func newScenarioHooks(userID pgtype.UUID) *scenarioHooks {
	return &scenarioHooks{userID: userID}
}

func (h *scenarioHooks) newBarrierLocked() *testBarrier {
	b := newTestBarrier()
	h.allBarriers = append(h.allBarriers, b)
	return b
}

func (h *scenarioHooks) armWrite(target string) *testBarrier {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.newBarrierLocked()
	h.writeTarget = target
	h.writeBarrier = b
	return b
}

func (h *scenarioHooks) clearWrite() {
	h.mu.Lock()
	h.writeTarget = ""
	h.writeBarrier = nil
	h.mu.Unlock()
}

func (h *scenarioHooks) armBeforeUpsert() *testBarrier {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.newBarrierLocked()
	h.beforeUpsertArmed = true
	h.beforeUpsertBarrier = b
	return b
}

func (h *scenarioHooks) armAfterLock() *testBarrier {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.newBarrierLocked()
	h.afterLockArmed = true
	h.afterLockBarrier = b
	return b
}

func (h *scenarioHooks) armIndexFailure(op string) {
	h.mu.Lock()
	h.indexFailOnce = true
	h.indexFailOp = op
	h.mu.Unlock()
}

func (h *scenarioHooks) armKeyDeleteFailure() {
	h.mu.Lock()
	h.keyDeleteFailOnce = true
	h.mu.Unlock()
}

func (h *scenarioHooks) armLease(step string) *testBarrier {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.newBarrierLocked()
	h.leaseStep = step
	h.leaseArmed = true
	h.leaseBarrier = b
	return b
}

func (h *scenarioHooks) indexFailureCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.indexFailures
}

func (h *scenarioHooks) keyFailureCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.keyDeleteFailures
}

func (h *scenarioHooks) releaseAll() {
	h.mu.Lock()
	barriers := append([]*testBarrier(nil), h.allBarriers...)
	h.mu.Unlock()
	for _, b := range barriers {
		b.releaseNow()
	}
}

func (h *scenarioHooks) onWrite(ctx context.Context, target string) {
	h.mu.Lock()
	if h.writeTarget != target || h.writeBarrier == nil {
		h.mu.Unlock()
		return
	}
	b := h.writeBarrier
	h.mu.Unlock()
	b.hit(ctx)
}

func (h *scenarioHooks) onBeforeIndexApply(ctx context.Context, event search.OutboxEvent) {
	if event.Op != "upsert" {
		return
	}
	h.mu.Lock()
	if !h.beforeUpsertArmed || h.beforeUpsertBarrier == nil {
		h.mu.Unlock()
		return
	}
	h.beforeUpsertArmed = false
	b := h.beforeUpsertBarrier
	h.beforeUpsertBarrier = nil
	h.mu.Unlock()
	b.hit(ctx)
}

func (h *scenarioHooks) onAfterIndexFenceLock(ctx context.Context) {
	h.mu.Lock()
	if !h.afterLockArmed || h.afterLockBarrier == nil {
		h.mu.Unlock()
		return
	}
	h.afterLockArmed = false
	b := h.afterLockBarrier
	h.afterLockBarrier = nil
	h.mu.Unlock()
	b.hit(ctx)
}

func (h *scenarioHooks) onAfterIndexApply(event search.OutboxEvent) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.indexFailOnce {
		return nil
	}
	if h.indexFailOp != "" && event.Op != h.indexFailOp {
		return nil
	}
	h.indexFailOnce = false
	h.indexFailures++
	return errInjectedIndexFailure
}

func (h *scenarioHooks) onBeforeKeyDelete() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.keyDeleteFailOnce {
		return nil
	}
	h.keyDeleteFailOnce = false
	h.keyDeleteFailures++
	return errInjectedKeyDelete
}

func (h *scenarioHooks) onAfterStepEffect(ctx context.Context, step string) {
	h.mu.Lock()
	if !h.leaseArmed || h.leaseStep != step || h.leaseBarrier == nil {
		h.mu.Unlock()
		return
	}
	h.leaseArmed = false
	b := h.leaseBarrier
	h.leaseBarrier = nil
	h.mu.Unlock()
	b.hit(ctx)
}

type jsonResult struct {
	Status int
	Body   []byte
}

func doJSONRequest(ctx context.Context, client *http.Client, method, target string, headers map[string]string, body any) (jsonResult, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return jsonResult{}, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return jsonResult{}, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return jsonResult{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return jsonResult{}, err
	}
	return jsonResult{Status: resp.StatusCode, Body: data}, nil
}
