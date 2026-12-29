//go:build correctness

package testutil_test

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/backup"
	"github.com/arnavsx3/luthen/internal/evidence"
	"github.com/arnavsx3/luthen/internal/keys"
	"github.com/arnavsx3/luthen/internal/search"
	"github.com/arnavsx3/luthen/internal/testutil"
)

var (
	correctnessScenariosFlag = flag.Int("correctness.scenarios", 0, "number of randomized correctness scenarios (overrides CORRECTNESS_SCENARIOS)")
	correctnessSeedFlag      = flag.Int64("correctness.seed", 0, "base seed for randomized correctness scenarios (overrides CORRECTNESS_SEED)")
)

func correctnessSettings(t *testing.T) (int, int64) {
	t.Helper()
	scenarios := defaultCorrectnessScenarios
	seed := defaultCorrectnessSeed

	if raw := strings.TrimSpace(os.Getenv("CORRECTNESS_SCENARIOS")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			t.Fatalf("invalid CORRECTNESS_SCENARIOS %q: must be a positive integer", raw)
		}
		scenarios = parsed
	}
	if raw := strings.TrimSpace(os.Getenv("CORRECTNESS_SEED")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			t.Fatalf("invalid CORRECTNESS_SEED %q: must be an integer", raw)
		}
		seed = parsed
	}
	if *correctnessScenariosFlag != 0 {
		if *correctnessScenariosFlag < 0 {
			t.Fatal("correctness.scenarios must be positive")
		}
		scenarios = *correctnessScenariosFlag
	}
	if *correctnessSeedFlag != 0 {
		seed = *correctnessSeedFlag
	}
	return scenarios, seed
}

func TestCorrectnessHarness(t *testing.T) {
	scenarios, seed := correctnessSettings(t)
	t.Logf("correctness harness: seed=%d scenarios=%d (randomized correctness run, not a load test)", seed, scenarios)

	env := newCorrectnessEnv(t)
	for i := 0; i < scenarios; i++ {
		runCorrectnessScenario(t, env, i, seed)
	}
	if err := keys.ValidateLedgerFile(env.ledgerPath); err != nil {
		t.Fatalf("seed=%d final ledger validation: %v", seed, err)
	}
	if err := env.keysSvc.CheckLedger(context.Background()); err != nil {
		t.Fatalf("seed=%d final ledger check: %v", seed, err)
	}
	t.Logf("correctness harness: %d/%d scenarios passed", scenarios, scenarios)
}

type correctnessScenario struct {
	t      *testing.T
	env    *correctnessEnv
	index  int
	seed   int64
	ctx    context.Context
	rng    *rand.Rand
	userID pgtype.UUID
	hooks  *scenarioHooks
	token  string

	pii            []string
	backupPresent  bool
	backupBlobID   string
	expectedOrders map[string]orderFinancial
	keySnap        keySnapshot
}

type profileData struct {
	email    string
	fullName string
	bio      string
}

type customerData struct {
	email    string
	fullName string
	phone    string
}

type orderSpec struct {
	amountCents     int64
	currency        string
	status          string
	shippingName    string
	shippingAddress string
}

type orderFinancial struct {
	amountCents int64
	currency    string
	status      string
}

type docSpec struct {
	id    pgtype.UUID
	title string
	body  string
}

type keySnapshot struct {
	keyID     pgtype.UUID
	wrapped   []byte
	createdAt time.Time
}

type httpOutcome struct {
	res jsonResult
	err error
}

type workOutcome struct {
	didWork bool
	err     error
}

func runCorrectnessScenario(t *testing.T, env *correctnessEnv, index int, seed int64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	userID := testutil.MustUUID(t)
	hooks := newScenarioHooks(userID)
	env.router.register(hooks)
	defer func() {
		cancel()
		hooks.releaseAll()
		env.router.unregister(userID)
	}()

	scenarioRNG := rand.New(rand.NewSource(seed + int64(index)*7919))
	sc := &correctnessScenario{
		t:              t,
		env:            env,
		index:          index,
		seed:           seed,
		ctx:            ctx,
		rng:            scenarioRNG,
		userID:         userID,
		hooks:          hooks,
		token:          strings.ReplaceAll(testutil.MustUUID(t).String(), "-", ""),
		expectedOrders: make(map[string]orderFinancial),
	}
	sc.run()
}

func (s *correctnessScenario) fail(format string, args ...any) {
	s.t.Helper()
	s.t.Fatalf("seed=%d scenario=%d (user %s): %s",
		s.seed, s.index, s.userID.String(), fmt.Sprintf(format, args...))
}

func (s *correctnessScenario) addPII(values ...string) {
	for _, value := range values {
		if value != "" {
			s.pii = append(s.pii, value)
		}
	}
}

func (s *correctnessScenario) do(method, target string, headers map[string]string, body any) jsonResult {
	s.t.Helper()
	res, err := doJSONRequest(s.ctx, s.env.client, method, target, headers, body)
	if err != nil {
		s.fail("%s %s: %v", method, target, err)
	}
	return res
}

func (s *correctnessScenario) expectStatus(res jsonResult, want int, label string) {
	s.t.Helper()
	if res.Status != want {
		s.fail("%s: status %d, want %d; body=%s", label, res.Status, want, res.Body)
	}
}

func (s *correctnessScenario) expectError(res jsonResult, status int, code, label string) {
	s.t.Helper()
	s.expectStatus(res, status, label)
	var payload api.ErrorResponse
	if err := json.Unmarshal(res.Body, &payload); err != nil {
		s.fail("%s: decode error response %q: %v", label, res.Body, err)
	}
	if payload.Error.Code != code {
		s.fail("%s: error code %q, want %q; body=%s", label, payload.Error.Code, code, res.Body)
	}
}

func (s *correctnessScenario) decode(res jsonResult, label string, dst any) {
	s.t.Helper()
	if err := json.Unmarshal(res.Body, dst); err != nil {
		s.fail("%s: decode response %q: %v", label, res.Body, err)
	}
}

func (s *correctnessScenario) startOrchStep() <-chan workOutcome {
	ch := make(chan workOutcome, 1)
	go func() {
		didWork, err := s.env.orch.RunOnce(s.ctx)
		ch <- workOutcome{didWork: didWork, err: err}
	}()
	return ch
}

func (s *correctnessScenario) waitWork(ch <-chan workOutcome, label string) {
	s.t.Helper()
	select {
	case out := <-ch:
		if out.err != nil || !out.didWork {
			s.fail("%s: RunOnce = (%t, %v), want (true, nil)", label, out.didWork, out.err)
		}
	case <-s.ctx.Done():
		s.fail("%s: context ended while waiting: %v", label, s.ctx.Err())
	case <-time.After(10 * time.Second):
		s.fail("%s: timed out waiting for step", label)
	}
}

func (s *correctnessScenario) runOrchStep(label string) {
	s.t.Helper()
	didWork, err := s.env.orch.RunOnce(s.ctx)
	if err != nil || !didWork {
		s.fail("%s: RunOnce = (%t, %v), want (true, nil)", label, didWork, err)
	}
}

func (s *correctnessScenario) waitBarrierReached(barrier *testBarrier, label string) {
	s.t.Helper()
	select {
	case <-barrier.reached:
	case <-s.ctx.Done():
		s.fail("%s: context ended while waiting for barrier: %v", label, s.ctx.Err())
	case <-time.After(10 * time.Second):
		s.fail("%s: timed out waiting for barrier", label)
	}
}

func (s *correctnessScenario) waitHTTP(ch <-chan httpOutcome, label string) jsonResult {
	s.t.Helper()
	select {
	case out := <-ch:
		if out.err != nil {
			s.fail("%s: %v", label, out.err)
		}
		return out.res
	case <-s.ctx.Done():
		s.fail("%s: context ended while waiting for HTTP response: %v", label, s.ctx.Err())
	case <-time.After(10 * time.Second):
		s.fail("%s: timed out waiting for HTTP response", label)
	}
	return jsonResult{}
}

func (s *correctnessScenario) run() {
	rng := s.rng
	env := s.env
	token := s.token

	orderCount := rng.Intn(4)
	docCount := rng.Intn(4)
	backupPresent := rng.Intn(2) == 0
	duplicateRequest := rng.Intn(2) == 0
	leaseCrash := rng.Intn(100) < 10
	holdProfile := rng.Intn(100) < 25
	ordersHoldChoice := rng.Intn(100)
	holdCustomer := ordersHoldChoice < 20
	holdOrder := orderCount > 0 && ordersHoldChoice >= 20 && ordersHoldChoice < 40
	holdDoc := docCount > 0 && rng.Intn(100) < 25
	searchPlanChoice := rng.Intn(100)
	pausedUpsert := docCount > 0 && searchPlanChoice < 20
	delayedUpserts := docCount > 0 && !pausedUpsert && searchPlanChoice >= 20 && searchPlanChoice < 35
	initialDrain := !pausedUpsert && !delayedUpserts
	indexFailChoice := rng.Intn(100)
	indexFailUpsert := initialDrain && docCount > 0 && indexFailChoice < 12
	indexFailEvict := !pausedUpsert && indexFailChoice >= 12 && indexFailChoice < 28
	stalePost := rng.Intn(100) < 15
	keyCrash := rng.Intn(100) < 30
	keyDBRestore := rng.Intn(100) < 5
	retryOrdersErase := rng.Intn(100) < 20
	s.backupPresent = backupPresent

	revocationsBefore, err := env.ledger.Revocations()
	if err != nil {
		s.fail("read ledger before scenario: %v", err)
	}
	expectedLedgerIndex := int64(len(revocationsBefore) + 1)

	// Seed identity, profile, customer, orders, search documents, key, and
	// optional backup. All PII values are tracked so report bytes can be
	// checked for absence at completion.
	tag := token[:8]
	sessionRes := s.do(http.MethodPost, env.identityServer.URL+"/v1/sessions", nil,
		map[string]string{"user_id": s.userID.String()})
	s.expectStatus(sessionRes, http.StatusCreated, "seed session")

	profile := profileData{
		email:    "profile-" + tag + "@example.test",
		fullName: "Profile Person " + tag,
		bio:      "Profile bio " + tag,
	}
	s.addPII(profile.email, profile.fullName, profile.bio)
	profileRes := s.do(http.MethodPut, env.profileServer.URL+"/v1/profiles/"+s.userID.String(), nil,
		map[string]any{"email": profile.email, "full_name": profile.fullName, "bio": profile.bio})
	s.expectStatus(profileRes, http.StatusOK, "seed profile")

	heldProfile := profileData{
		email:    "held-profile-" + tag + "@example.test",
		fullName: "Held Profile " + tag,
		bio:      "Held bio " + tag,
	}
	if holdProfile {
		s.addPII(heldProfile.email, heldProfile.fullName, heldProfile.bio)
	}

	customer := customerData{
		email:    "customer-" + tag + "@example.test",
		fullName: "Customer Person " + tag,
		phone:    "+1-555-" + token[8:16],
	}
	s.addPII(customer.email, customer.fullName, customer.phone)
	customerRes := s.do(http.MethodPut, env.ordersServer.URL+"/v1/customers/"+s.userID.String(), nil,
		map[string]any{"email": customer.email, "full_name": customer.fullName, "phone": customer.phone})
	s.expectStatus(customerRes, http.StatusOK, "seed customer")

	heldCustomer := customerData{
		email:    "held-customer-" + tag + "@example.test",
		fullName: "Held Customer " + tag,
		phone:    "+1-555-" + token[16:24],
	}
	if holdCustomer {
		s.addPII(heldCustomer.email, heldCustomer.fullName, heldCustomer.phone)
	}

	orderSpecs := make([]orderSpec, orderCount)
	for i := range orderSpecs {
		spec := orderSpec{
			amountCents:     int64(100 + rng.Intn(10000)),
			currency:        []string{"USD", "EUR", "GBP"}[rng.Intn(3)],
			status:          []string{"paid", "pending", "shipped", "refunded"}[rng.Intn(4)],
			shippingName:    fmt.Sprintf("Shipping Name %s %d", tag, i),
			shippingAddress: fmt.Sprintf("%d Synthetic Street %s %d", 100+rng.Intn(900), tag, i),
		}
		s.addPII(spec.shippingName, spec.shippingAddress)
		orderSpecs[i] = spec
	}
	normalOrderLimit := orderCount
	if holdOrder {
		normalOrderLimit = orderCount - 1
	}
	for i := 0; i < normalOrderLimit; i++ {
		orderID := s.createOrder(orderSpecs[i])
		s.recordExpectedOrder(orderSpecs[i], orderID)
	}

	docs := make([]docSpec, docCount)
	for i := range docs {
		id := testutil.MustUUID(s.t)
		title := fmt.Sprintf("Search Title %s %d", tag, i)
		body := fmt.Sprintf("Search Body %s %d", tag, i)
		s.addPII(title, body)
		docs[i] = docSpec{id: id, title: title, body: body}
		res := s.do(http.MethodPut,
			env.searchServer.URL+"/v1/users/"+s.userID.String()+"/documents/"+id.String(), nil,
			map[string]string{"title": title, "body": body})
		s.expectStatus(res, http.StatusOK, "seed search document")
	}
	expectedDocs := make(map[string]docSpec, len(docs))
	for _, doc := range docs {
		expectedDocs[doc.id.String()] = doc
	}
	heldDoc := docSpec{}
	if holdDoc {
		base := docs[docCount-1]
		heldDoc = docSpec{
			id:    base.id,
			title: "Held Search Title " + tag,
			body:  "Held Search Body " + tag,
		}
		s.addPII(heldDoc.title, heldDoc.body)
	}

	keySnap := s.seedKey(duplicateRequest)
	s.keySnap = keySnap
	if backupPresent {
		backupClient := backup.NewHTTPClient(env.keysServer.URL, env.client)
		plaintext := "backup plaintext " + tag
		s.addPII(plaintext)
		created, err := backup.Create(s.ctx, backupClient, env.blobs, s.userID, []byte(plaintext))
		if err != nil {
			s.fail("create backup: %v", err)
		}
		if created.KeyID != keySnap.keyID || created.BlobID == "" {
			s.fail("create backup = %+v, want key_id %s and blob id", created, keySnap.keyID.String())
		}
		restored, err := backup.Restore(s.ctx, backupClient, env.blobs, s.userID, keySnap.keyID, created.BlobID)
		if err != nil {
			s.fail("restore backup before revocation: %v", err)
		}
		if string(restored) != plaintext {
			s.fail("restored backup plaintext = %q, want %q", restored, plaintext)
		}
		encrypted, err := env.blobs.Get(s.ctx, created.BlobID)
		if err != nil {
			s.fail("read encrypted backup blob: %v", err)
		}
		if bytes.Contains(encrypted, []byte(plaintext)) {
			s.fail("encrypted backup blob contains plaintext")
		}
		s.backupBlobID = created.BlobID
	}

	if initialDrain && docCount > 0 {
		if indexFailUpsert {
			s.hooks.armIndexFailure("upsert")
		}
		expectedInjected := 0
		if indexFailUpsert {
			expectedInjected = 1
		}
		s.drainSearchOutbox(expectedInjected)
		derived := s.countSearchIndexDocs()
		if derived != int64(docCount) {
			s.fail("after initial outbox drain derived docs = %d, want %d", derived, docCount)
		}
	}

	idempotencyKey := "correctness-" + testutil.MustUUID(s.t).String()
	requestID := s.createDeletionRequest(idempotencyKey)
	if duplicateRequest {
		replay := s.do(http.MethodPost, env.orchServer.URL+"/v1/deletion-requests",
			map[string]string{"Idempotency-Key": idempotencyKey},
			map[string]string{"user_id": s.userID.String()})
		s.expectStatus(replay, http.StatusAccepted, "duplicate deletion request")
		var replayBody struct {
			RequestID pgtype.UUID `json:"request_id"`
			Status    string      `json:"status"`
		}
		s.decode(replay, "duplicate deletion request", &replayBody)
		if replayBody.RequestID != requestID || replayBody.Status != "pending" {
			s.fail("duplicate deletion request = %+v, want %s pending", replayBody, requestID.String())
		}

		conflictUser := testutil.MustUUID(s.t)
		conflict := s.do(http.MethodPost, env.orchServer.URL+"/v1/deletion-requests",
			map[string]string{"Idempotency-Key": idempotencyKey},
			map[string]string{"user_id": conflictUser.String()})
		s.expectError(conflict, http.StatusConflict, "idempotency_conflict", "idempotency key conflict")

		active := s.do(http.MethodPost, env.orchServer.URL+"/v1/deletion-requests",
			map[string]string{"Idempotency-Key": "other-" + testutil.MustUUID(s.t).String()},
			map[string]string{"user_id": s.userID.String()})
		s.expectError(active, http.StatusConflict, "request_in_progress", "active request conflict")
		var activeBody api.ErrorResponse
		s.decode(active, "active request conflict", &activeBody)
		details, ok := activeBody.Error.Details.(map[string]any)
		if !ok || details["request_id"] != requestID.String() {
			s.fail("active request conflict details = %+v, want request_id %s", activeBody.Error.Details, requestID.String())
		}
	}

	var pausedBarrier *testBarrier
	var pausedCh <-chan workOutcome
	if pausedUpsert {
		pausedBarrier = s.hooks.armBeforeUpsert()
		ch := make(chan workOutcome, 1)
		go func() {
			didWork, err := env.searchSvc.ProcessOnce(s.ctx)
			ch <- workOutcome{didWork: didWork, err: err}
		}()
		pausedCh = ch
		s.waitBarrierReached(pausedBarrier, "search upsert before index apply")
	}

	// Step 1: tombstone_identity, optionally with a lease-expiry recovery.
	if leaseCrash {
		leaseBarrier := s.hooks.armLease("tombstone_identity")
		staleCh := s.startOrchStep()
		s.waitBarrierReached(leaseBarrier, "orchestrator after tombstone effect")
		env.clock.Advance(correctnessLeaseDuration + time.Second)
		s.runOrchStep("reclaimed tombstone_identity")
		leaseBarrier.releaseNow()
		s.waitWork(staleCh, "stale tombstone_identity worker")
	} else {
		s.runOrchStep("tombstone_identity")
	}

	// Step 2: fence_profile with an optional held pre-fence write and post-fence attempt.
	if holdProfile {
		barrier := s.hooks.armWrite("profile")
		writeCh := make(chan httpOutcome, 1)
		go func() {
			res, err := doJSONRequest(s.ctx, env.client, http.MethodPut,
				env.profileServer.URL+"/v1/profiles/"+s.userID.String(), nil,
				map[string]any{
					"email":     heldProfile.email,
					"full_name": heldProfile.fullName,
					"bio":       heldProfile.bio,
				})
			writeCh <- httpOutcome{res: res, err: err}
		}()
		s.waitBarrierReached(barrier, "held pre-fence profile write")
		stepCh := s.startOrchStep()
		testutil.WaitForFenceLockWait(s.t, env.profilePool)
		barrier.releaseNow()
		writeRes := s.waitHTTP(writeCh, "held pre-fence profile write")
		s.expectStatus(writeRes, http.StatusOK, "held pre-fence profile write")
		s.waitWork(stepCh, "fence_profile")
		s.hooks.clearWrite()
		profile = heldProfile
	} else {
		s.runOrchStep("fence_profile")
	}
	blockedProfile := s.do(http.MethodPut, env.profileServer.URL+"/v1/profiles/"+s.userID.String(), nil,
		map[string]any{
			"email":     "blocked-profile-" + tag + "@example.test",
			"full_name": "Blocked Profile " + tag,
			"bio":       "blocked bio " + tag,
		})
	s.expectError(blockedProfile, http.StatusConflict, "fenced", "post-fence profile write")
	var storedEmail, storedFullName string
	var storedBio pgtype.Text
	if err := env.profilePool.QueryRow(s.ctx, `
		SELECT email, full_name, bio FROM profiles WHERE user_id = $1
	`, s.userID).Scan(&storedEmail, &storedFullName, &storedBio); err != nil {
		s.fail("read profile after fence step: %v", err)
	}
	if storedEmail != profile.email || storedFullName != profile.fullName ||
		!storedBio.Valid || storedBio.String != profile.bio {
		s.fail("profile after post-fence attempt = (%q, %q, %v), want %+v",
			storedEmail, storedFullName, storedBio, profile)
	}

	// Step 3: fence_orders with an optional held pre-fence write and post-fence attempts.
	if holdCustomer {
		barrier := s.hooks.armWrite("customer")
		writeCh := make(chan httpOutcome, 1)
		go func() {
			res, err := doJSONRequest(s.ctx, env.client, http.MethodPut,
				env.ordersServer.URL+"/v1/customers/"+s.userID.String(), nil,
				map[string]any{
					"email":     heldCustomer.email,
					"full_name": heldCustomer.fullName,
					"phone":     heldCustomer.phone,
				})
			writeCh <- httpOutcome{res: res, err: err}
		}()
		s.waitBarrierReached(barrier, "held pre-fence customer write")
		stepCh := s.startOrchStep()
		testutil.WaitForFenceLockWait(s.t, env.ordersPool)
		barrier.releaseNow()
		writeRes := s.waitHTTP(writeCh, "held pre-fence customer write")
		s.expectStatus(writeRes, http.StatusOK, "held pre-fence customer write")
		s.waitWork(stepCh, "fence_orders")
		s.hooks.clearWrite()
		customer = heldCustomer
	} else if holdOrder {
		spec := orderSpecs[orderCount-1]
		barrier := s.hooks.armWrite("order")
		writeCh := make(chan httpOutcome, 1)
		go func() {
			res, err := doJSONRequest(s.ctx, env.client, http.MethodPost,
				env.ordersServer.URL+"/v1/orders", nil,
				map[string]any{
					"customer_id":      s.userID.String(),
					"amount_cents":     spec.amountCents,
					"currency":         spec.currency,
					"status":           spec.status,
					"shipping_name":    spec.shippingName,
					"shipping_address": spec.shippingAddress,
				})
			writeCh <- httpOutcome{res: res, err: err}
		}()
		s.waitBarrierReached(barrier, "held pre-fence order write")
		stepCh := s.startOrchStep()
		testutil.WaitForFenceLockWait(s.t, env.ordersPool)
		barrier.releaseNow()
		writeRes := s.waitHTTP(writeCh, "held pre-fence order write")
		orderID := s.parseOrderID(writeRes, "held pre-fence order write")
		s.recordExpectedOrder(spec, orderID)
		s.waitWork(stepCh, "fence_orders")
		s.hooks.clearWrite()
	} else {
		s.runOrchStep("fence_orders")
	}
	blockedCustomer := s.do(http.MethodPut, env.ordersServer.URL+"/v1/customers/"+s.userID.String(), nil,
		map[string]any{
			"email":     "blocked-customer-" + tag + "@example.test",
			"full_name": "Blocked Customer " + tag,
			"phone":     "+1-555-0000",
		})
	s.expectError(blockedCustomer, http.StatusConflict, "fenced", "post-fence customer write")
	blockedOrder := s.do(http.MethodPost, env.ordersServer.URL+"/v1/orders", nil,
		map[string]any{
			"customer_id":      s.userID.String(),
			"amount_cents":     99999,
			"currency":         "USD",
			"status":           "blocked",
			"shipping_name":    "Blocked Order " + tag,
			"shipping_address": "Blocked Address " + tag,
		})
	s.expectError(blockedOrder, http.StatusConflict, "fenced", "post-fence order write")

	var customerEmail, customerFullName, customerPhone pgtype.Text
	if err := env.ordersPool.QueryRow(s.ctx, `
		SELECT email, full_name, phone FROM customers WHERE user_id = $1
	`, s.userID).Scan(&customerEmail, &customerFullName, &customerPhone); err != nil {
		s.fail("read customer after fence step: %v", err)
	}
	if !customerEmail.Valid || customerEmail.String != customer.email ||
		!customerFullName.Valid || customerFullName.String != customer.fullName ||
		!customerPhone.Valid || customerPhone.String != customer.phone {
		s.fail("customer after post-fence attempts = (%v, %v, %v), want %+v",
			customerEmail, customerFullName, customerPhone, customer)
	}
	s.verifyFinancialSnapshot("after fence_orders")

	// Step 4: fence_search with an optional held pre-fence write and post-fence attempt.
	if holdDoc {
		barrier := s.hooks.armWrite("doc")
		writeCh := make(chan httpOutcome, 1)
		go func() {
			res, err := doJSONRequest(s.ctx, env.client, http.MethodPut,
				env.searchServer.URL+"/v1/users/"+s.userID.String()+"/documents/"+heldDoc.id.String(), nil,
				map[string]string{"title": heldDoc.title, "body": heldDoc.body})
			writeCh <- httpOutcome{res: res, err: err}
		}()
		s.waitBarrierReached(barrier, "held pre-fence document write")
		stepCh := s.startOrchStep()
		testutil.WaitForFenceLockWait(s.t, env.searchSourcePool)
		barrier.releaseNow()
		writeRes := s.waitHTTP(writeCh, "held pre-fence document write")
		s.expectStatus(writeRes, http.StatusOK, "held pre-fence document write")
		s.waitWork(stepCh, "fence_search")
		s.hooks.clearWrite()
		expectedDocs[heldDoc.id.String()] = heldDoc
	} else {
		s.runOrchStep("fence_search")
	}
	var outboxBefore int64
	if err := env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1
	`, s.userID).Scan(&outboxBefore); err != nil {
		s.fail("count search outbox before post-fence write: %v", err)
	}
	blockedDocID := testutil.MustUUID(s.t)
	if docCount > 0 {
		blockedDocID = docs[0].id
	}
	blockedDoc := s.do(http.MethodPut,
		env.searchServer.URL+"/v1/users/"+s.userID.String()+"/documents/"+blockedDocID.String(), nil,
		map[string]string{"title": "Blocked Search Title " + tag, "body": "Blocked Search Body " + tag})
	s.expectError(blockedDoc, http.StatusConflict, "fenced", "post-fence document write")
	s.verifySourceDocuments(expectedDocs)
	var outboxAfter int64
	if err := env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1
	`, s.userID).Scan(&outboxAfter); err != nil {
		s.fail("count search outbox after post-fence write: %v", err)
	}
	if outboxAfter != outboxBefore {
		s.fail("post-fence document write changed outbox count from %d to %d", outboxBefore, outboxAfter)
	}

	// Step 5: delete_profile. Orders PII remains until anonymize_orders.
	s.runOrchStep("delete_profile")
	var profileRows int64
	if err := env.profilePool.QueryRow(s.ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, s.userID).Scan(&profileRows); err != nil {
		s.fail("count profiles after delete_profile: %v", err)
	}
	if profileRows != 0 {
		s.fail("profiles after delete_profile = %d, want 0", profileRows)
	}
	getProfile := s.do(http.MethodGet, env.profileServer.URL+"/v1/profiles/"+s.userID.String(), nil, nil)
	s.expectError(getProfile, http.StatusNotFound, "not_found", "profile after delete_profile")
	if err := env.ordersPool.QueryRow(s.ctx, `
		SELECT email FROM customers WHERE user_id = $1
	`, s.userID).Scan(&customerEmail); err != nil {
		s.fail("read customer before anonymize_orders: %v", err)
	}
	if !customerEmail.Valid || customerEmail.String != customer.email {
		s.fail("customer PII changed before anonymize_orders: %v, want %q", customerEmail, customer.email)
	}

	// Step 6: anonymize_orders. PII is nulled; financial fields and rows remain.
	s.runOrchStep("anonymize_orders")
	anonymizedAt := s.checkOrdersAnonymized("after anonymize_orders")
	if retryOrdersErase {
		retry := s.do(http.MethodPost,
			env.ordersServer.URL+"/internal/v1/users/"+s.userID.String()+"/erase", nil,
			map[string]any{"request_id": requestID.String(), "epoch": 1})
		s.expectStatus(retry, http.StatusOK, "retry orders erase")
		var retryBody struct {
			Anonymized      bool  `json:"anonymized"`
			RetainedRecords int64 `json:"retained_records"`
		}
		s.decode(retry, "retry orders erase", &retryBody)
		if !retryBody.Anonymized || retryBody.RetainedRecords != int64(orderCount) {
			s.fail("retry orders erase = %+v, want anonymized retained %d", retryBody, orderCount)
		}
		retryAnonymizedAt := s.checkOrdersAnonymized("after retry orders erase")
		if !retryAnonymizedAt.Equal(anonymizedAt) {
			s.fail("retry orders erase changed anonymized_at from %s to %s", anonymizedAt, retryAnonymizedAt)
		}
	}
	s.checkOrdersAttestation(orderCount)

	// Step 7: evict_search and outbox convergence, including delayed, paused,
	// stale, and redelivered worker paths.
	s.runOrchStep("evict_search")
	var sourceDocs int64
	if err := env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, s.userID).Scan(&sourceDocs); err != nil {
		s.fail("count source documents after evict_search: %v", err)
	}
	if sourceDocs != 0 {
		s.fail("source documents after evict_search = %d, want 0", sourceDocs)
	}
	var pendingEvicts int64
	if err := env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM outbox
		WHERE user_id = $1 AND op = 'evict' AND epoch = 1 AND processed_at IS NULL
	`, s.userID).Scan(&pendingEvicts); err != nil {
		s.fail("count pending evict events: %v", err)
	}
	if pendingEvicts != 1 {
		s.fail("pending evict events = %d, want 1", pendingEvicts)
	}
	if pausedUpsert {
		for {
			didWork, err := env.searchSvc.ProcessOnce(s.ctx)
			if err != nil {
				s.fail("process unlocked outbox events while upsert paused: %v", err)
			}
			if !didWork {
				break
			}
		}
		status, epoch := s.readDerivedFence()
		if status != "fenced" || epoch != 1 {
			s.fail("derived fence while upsert paused = (%q, %d), want (fenced, 1)", status, epoch)
		}
		if derived := s.countSearchIndexDocs(); derived != 0 {
			s.fail("derived docs after evict while upsert paused = %d, want 0", derived)
		}
		pausedBarrier.releaseNow()
		s.waitWork(pausedCh, "paused stale upsert worker")
		s.drainSearchOutbox(0)
	} else {
		expectedInjected := 0
		if indexFailEvict {
			s.hooks.armIndexFailure("evict")
			expectedInjected = 1
		}
		s.drainSearchOutbox(expectedInjected)
	}
	expectedFailures := 0
	if indexFailUpsert {
		expectedFailures++
	}
	if indexFailEvict {
		expectedFailures++
	}
	if got := s.hooks.indexFailureCount(); got != expectedFailures {
		s.fail("injected index failures = %d, want %d", got, expectedFailures)
	}
	s.verifySearchConverged("after evict_search")
	s.checkSearchAttestation()

	// Step 8: revoke_keys, including ledger-first crash retry and idempotent revoke.
	if keyCrash {
		s.hooks.armKeyDeleteFailure()
		s.runOrchStep("revoke_keys first attempt")
		if got := s.hooks.keyFailureCount(); got != 1 {
			s.fail("injected key delete failures after first attempt = %d, want 1", got)
		}
		var stepStatus string
		var attempts int
		var lastError pgtype.Text
		if err := env.orchPool.QueryRow(s.ctx, `
			SELECT status, attempts, last_error
			FROM deletion_steps
			WHERE request_id = $1 AND step_name = 'revoke_keys'
		`, requestID).Scan(&stepStatus, &attempts, &lastError); err != nil {
			s.fail("read revoke_keys crash-window status: %v", err)
		}
		if stepStatus != "pending" || attempts != 1 || !lastError.Valid {
			s.fail("revoke_keys crash-window step = (%q, %d, %v), want pending attempt 1 with error",
				stepStatus, attempts, lastError)
		}
		crashWindowRevocation := s.getRevocationStatus()
		if !crashWindowRevocation.Revoked || crashWindowRevocation.LedgerIndex != expectedLedgerIndex ||
			len(crashWindowRevocation.LedgerHash) != 64 || crashWindowRevocation.RevokedAt == nil {
			s.fail("crash-window revocation = %+v, want ledger index %d", crashWindowRevocation, expectedLedgerIndex)
		}
		var liveKeys int64
		if err := env.keysPool.QueryRow(s.ctx, `
			SELECT count(*) FROM user_keys WHERE user_id = $1
		`, s.userID).Scan(&liveKeys); err != nil {
			s.fail("count live keys in crash window: %v", err)
		}
		if liveKeys != 1 {
			s.fail("live keys in crash window = %d, want 1", liveKeys)
		}
		s.assertKeysHTTPRevoked(env.keysServer.URL, "crash-window keys")
		s.assertKeysServiceRevoked(env.keysSvc, keySnap, "crash-window keys")
		env.clock.Advance(correctnessRetryAdvance)
		s.runOrchStep("revoke_keys retry")
		if got := s.hooks.keyFailureCount(); got != 1 {
			s.fail("injected key delete failures after retry = %d, want 1", got)
		}
	} else {
		s.runOrchStep("revoke_keys")
	}
	revocation := s.getRevocationStatus()
	if !revocation.Revoked || revocation.UserID != s.userID ||
		revocation.RevokedAt == nil || revocation.LedgerIndex != expectedLedgerIndex ||
		len(revocation.LedgerHash) != 64 {
		s.fail("revocation status = %+v, want revoked ledger index %d", revocation, expectedLedgerIndex)
	}
	revocationsAfter, err := env.ledger.Revocations()
	if err != nil {
		s.fail("read ledger after revoke_keys: %v", err)
	}
	if len(revocationsAfter) != len(revocationsBefore)+1 {
		s.fail("ledger record count = %d, want %d", len(revocationsAfter), len(revocationsBefore)+1)
	}
	ledgerRecord := revocationsAfter[len(revocationsAfter)-1]
	if ledgerRecord.UserID != s.userID || ledgerRecord.LedgerIndex != expectedLedgerIndex ||
		ledgerRecord.LedgerHash != revocation.LedgerHash {
		s.fail("ledger record = %+v, want user %s index %d hash %s",
			ledgerRecord, s.userID.String(), expectedLedgerIndex, revocation.LedgerHash)
	}
	foundKeyID := false
	for _, keyID := range ledgerRecord.KeyIDs {
		if keyID == keySnap.keyID.String() {
			foundKeyID = true
			break
		}
	}
	if !foundKeyID {
		s.fail("ledger record key_ids = %v, want %s", ledgerRecord.KeyIDs, keySnap.keyID.String())
	}

	duplicateRevoke := s.do(http.MethodPost,
		env.keysServer.URL+"/internal/v1/users/"+s.userID.String()+"/revoke", nil,
		map[string]any{"request_id": testutil.MustUUID(s.t).String(), "epoch": 2})
	s.expectStatus(duplicateRevoke, http.StatusOK, "duplicate key revoke")
	var duplicateRevokeBody revokeResponse
	s.decode(duplicateRevoke, "duplicate key revoke", &duplicateRevokeBody)
	if !duplicateRevokeBody.Revoked || duplicateRevokeBody.LedgerIndex != revocation.LedgerIndex ||
		duplicateRevokeBody.LedgerHash != revocation.LedgerHash ||
		!duplicateRevokeBody.RevokedAt.Equal(revocation.RevokedAt.UTC()) {
		s.fail("duplicate key revoke = %+v, want original revocation %+v", duplicateRevokeBody, revocation)
	}
	foundKeyID = false
	for _, keyID := range duplicateRevokeBody.KeyIDs {
		if keyID == keySnap.keyID.String() {
			foundKeyID = true
			break
		}
	}
	if !foundKeyID {
		s.fail("duplicate key revoke key_ids = %v, want %s", duplicateRevokeBody.KeyIDs, keySnap.keyID.String())
	}
	revocationsAfterDuplicate, err := env.ledger.Revocations()
	if err != nil {
		s.fail("read ledger after duplicate revoke: %v", err)
	}
	if len(revocationsAfterDuplicate) != len(revocationsAfter) {
		s.fail("duplicate revoke appended ledger record: %d -> %d",
			len(revocationsAfter), len(revocationsAfterDuplicate))
	}
	var liveKeys int64
	if err := env.keysPool.QueryRow(s.ctx, `
		SELECT count(*) FROM user_keys WHERE user_id = $1
	`, s.userID).Scan(&liveKeys); err != nil {
		s.fail("count live keys after revoke: %v", err)
	}
	if liveKeys != 0 {
		s.fail("live keys after revoke = %d, want 0", liveKeys)
	}
	s.assertKeysHTTPRevoked(env.keysServer.URL, "revoked keys")
	s.assertKeysServiceRevoked(env.keysSvc, keySnap, "revoked keys")
	s.assertBackupRevoked(backup.NewHTTPClient(env.keysServer.URL, env.client), "revoked backup")

	// Step 9: verify_and_sign, stored evidence, and completion status.
	s.runOrchStep("verify_and_sign")
	status := s.fetchDeletionStatus(requestID)
	wantAttempts := []int{1, 1, 1, 1, 1, 1, 1, 1, 1}
	if leaseCrash {
		wantAttempts[0] = 2
	}
	if keyCrash {
		wantAttempts[7] = 2
	}
	s.verifyCompletedStatus(status, requestID, wantAttempts)

	completedReplay := s.do(http.MethodPost, env.orchServer.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": idempotencyKey},
		map[string]string{"user_id": s.userID.String()})
	s.expectStatus(completedReplay, http.StatusAccepted, "completed deletion request replay")
	var completedReplayBody struct {
		RequestID pgtype.UUID `json:"request_id"`
		Status    string      `json:"status"`
	}
	s.decode(completedReplay, "completed deletion request replay", &completedReplayBody)
	if completedReplayBody.RequestID != requestID || completedReplayBody.Status != "completed" {
		s.fail("completed replay = %+v, want %s completed", completedReplayBody, requestID.String())
	}

	s.verifyEvidence(requestID, int64(orderCount), revocation)
	s.verifyFinalState(requestID)
	if keyDBRestore {
		s.simulateKeyDBRestore(keySnap, revocation)
	}
	if stalePost {
		s.verifyStalePostEvictDelivery()
	}
}

func (s *correctnessScenario) createOrder(spec orderSpec) pgtype.UUID {
	s.t.Helper()
	res := s.do(http.MethodPost, s.env.ordersServer.URL+"/v1/orders", nil,
		map[string]any{
			"customer_id":      s.userID.String(),
			"amount_cents":     spec.amountCents,
			"currency":         spec.currency,
			"status":           spec.status,
			"shipping_name":    spec.shippingName,
			"shipping_address": spec.shippingAddress,
		})
	return s.parseOrderID(res, "seed order")
}

func (s *correctnessScenario) parseOrderID(res jsonResult, label string) pgtype.UUID {
	s.t.Helper()
	s.expectStatus(res, http.StatusCreated, label)
	var body struct {
		OrderID pgtype.UUID `json:"order_id"`
	}
	s.decode(res, label, &body)
	if !body.OrderID.Valid {
		s.fail("%s: response missing order_id: %s", label, res.Body)
	}
	return body.OrderID
}

func (s *correctnessScenario) recordExpectedOrder(spec orderSpec, orderID pgtype.UUID) {
	s.expectedOrders[orderID.String()] = orderFinancial{
		amountCents: spec.amountCents,
		currency:    spec.currency,
		status:      spec.status,
	}
}

func (s *correctnessScenario) verifyFinancialSnapshot(label string) {
	s.t.Helper()
	rows, err := s.env.ordersPool.Query(s.ctx, `
		SELECT id, amount_cents, currency, status
		FROM orders
		WHERE customer_id = $1
		ORDER BY id
	`, s.userID)
	if err != nil {
		s.fail("%s: query orders: %v", label, err)
	}
	defer rows.Close()
	got := make(map[string]orderFinancial)
	var sum int64
	for rows.Next() {
		var id pgtype.UUID
		var amount int64
		var currency, status string
		if err := rows.Scan(&id, &amount, &currency, &status); err != nil {
			s.fail("%s: scan order: %v", label, err)
		}
		got[id.String()] = orderFinancial{
			amountCents: amount,
			currency:    strings.TrimSpace(currency),
			status:      status,
		}
		sum += amount
	}
	if err := rows.Err(); err != nil {
		s.fail("%s: iterate orders: %v", label, err)
	}
	if len(got) != len(s.expectedOrders) {
		s.fail("%s: order count = %d, want %d", label, len(got), len(s.expectedOrders))
	}
	var wantSum int64
	for id, want := range s.expectedOrders {
		gotRow, ok := got[id]
		if !ok {
			s.fail("%s: expected retained order %s is missing", label, id)
		}
		if gotRow.amountCents != want.amountCents || gotRow.currency != want.currency ||
			gotRow.status != want.status {
			s.fail("%s: order %s = %+v, want %+v", label, id, gotRow, want)
		}
		wantSum += want.amountCents
	}
	if sum != wantSum {
		s.fail("%s: financial sum = %d, want %d", label, sum, wantSum)
	}
}

func (s *correctnessScenario) checkOrdersAnonymized(label string) time.Time {
	s.t.Helper()
	rows, err := s.env.ordersPool.Query(s.ctx, `
		SELECT id, amount_cents, currency, status, shipping_name, shipping_address
		FROM orders
		WHERE customer_id = $1
		ORDER BY id
	`, s.userID)
	if err != nil {
		s.fail("%s: query orders: %v", label, err)
	}
	defer rows.Close()
	got := make(map[string]orderFinancial)
	var sum int64
	for rows.Next() {
		var id pgtype.UUID
		var amount int64
		var currency, status string
		var shippingName, shippingAddress pgtype.Text
		if err := rows.Scan(&id, &amount, &currency, &status,
			&shippingName, &shippingAddress); err != nil {
			s.fail("%s: scan order: %v", label, err)
		}
		if shippingName.Valid || shippingAddress.Valid {
			s.fail("%s: order %s still has shipping PII: name=%v address=%v",
				label, id.String(), shippingName, shippingAddress)
		}
		got[id.String()] = orderFinancial{
			amountCents: amount,
			currency:    strings.TrimSpace(currency),
			status:      status,
		}
		sum += amount
	}
	if err := rows.Err(); err != nil {
		s.fail("%s: iterate orders: %v", label, err)
	}
	if len(got) != len(s.expectedOrders) {
		s.fail("%s: retained order count = %d, want %d", label, len(got), len(s.expectedOrders))
	}
	var wantSum int64
	for id, want := range s.expectedOrders {
		gotRow, ok := got[id]
		if !ok {
			s.fail("%s: expected retained order %s is missing", label, id)
		}
		if gotRow.amountCents != want.amountCents || gotRow.currency != want.currency ||
			gotRow.status != want.status {
			s.fail("%s: order %s = %+v, want %+v", label, id, gotRow, want)
		}
		wantSum += want.amountCents
	}
	if sum != wantSum {
		s.fail("%s: financial sum = %d, want %d", label, sum, wantSum)
	}

	var email, fullName, phone pgtype.Text
	var anonymizedAt pgtype.Timestamptz
	if err := s.env.ordersPool.QueryRow(s.ctx, `
		SELECT email, full_name, phone, anonymized_at
		FROM customers
		WHERE user_id = $1
	`, s.userID).Scan(&email, &fullName, &phone, &anonymizedAt); err != nil {
		s.fail("%s: read anonymized customer: %v", label, err)
	}
	if email.Valid || fullName.Valid || phone.Valid {
		s.fail("%s: customer still has PII: email=%v full_name=%v phone=%v", label, email, fullName, phone)
	}
	if !anonymizedAt.Valid {
		s.fail("%s: customer anonymized_at is null", label)
	}
	return anonymizedAt.Time.UTC()
}

func (s *correctnessScenario) checkOrdersAttestation(wantRetained int) {
	s.t.Helper()
	res := s.do(http.MethodGet,
		s.env.ordersServer.URL+"/internal/v1/users/"+s.userID.String()+"/attestation", nil, nil)
	s.expectStatus(res, http.StatusOK, "orders attestation")
	var body struct {
		Service          string    `json:"service"`
		ResidualPII      int64     `json:"residual_pii"`
		RetainedRecords  int64     `json:"retained_records"`
		BrokenReferences int64     `json:"broken_references"`
		CheckedAt        time.Time `json:"checked_at"`
	}
	s.decode(res, "orders attestation", &body)
	if body.Service != "orders" || body.ResidualPII != 0 ||
		body.RetainedRecords != int64(wantRetained) || body.BrokenReferences != 0 ||
		body.CheckedAt.IsZero() {
		s.fail("orders attestation = %+v, want residual 0 retained %d broken 0", body, wantRetained)
	}
}

func (s *correctnessScenario) verifySourceDocuments(expected map[string]docSpec) {
	s.t.Helper()
	rows, err := s.env.searchSourcePool.Query(s.ctx, `
		SELECT doc_id, title, body FROM documents WHERE user_id = $1 ORDER BY doc_id
	`, s.userID)
	if err != nil {
		s.fail("query source documents: %v", err)
	}
	defer rows.Close()
	got := make(map[string]docSpec)
	for rows.Next() {
		var id pgtype.UUID
		var title, body string
		if err := rows.Scan(&id, &title, &body); err != nil {
			s.fail("scan source document: %v", err)
		}
		got[id.String()] = docSpec{id: id, title: title, body: body}
	}
	if err := rows.Err(); err != nil {
		s.fail("iterate source documents: %v", err)
	}
	if len(got) != len(expected) {
		s.fail("source document count = %d, want %d", len(got), len(expected))
	}
	for id, want := range expected {
		gotDoc, ok := got[id]
		if !ok || gotDoc.title != want.title || gotDoc.body != want.body {
			s.fail("source document %s = %+v, want %+v", id, gotDoc, want)
		}
	}
}

func (s *correctnessScenario) seedKey(checkDuplicate bool) keySnapshot {
	s.t.Helper()
	res := s.do(http.MethodPost, s.env.keysServer.URL+"/internal/v1/keys/get-or-create", nil,
		map[string]string{"user_id": s.userID.String()})
	s.expectStatus(res, http.StatusOK, "seed key")
	var created keyResponse
	s.decode(res, "seed key", &created)
	if !created.KeyID.Valid {
		s.fail("seed key response missing key_id: %s", res.Body)
	}
	dek, err := base64.StdEncoding.DecodeString(created.DEKB64)
	if err != nil || len(dek) != 32 {
		s.fail("seed key returned invalid DEK: len=%d err=%v", len(dek), err)
	}
	if checkDuplicate {
		again := s.do(http.MethodPost, s.env.keysServer.URL+"/internal/v1/keys/get-or-create", nil,
			map[string]string{"user_id": s.userID.String()})
		s.expectStatus(again, http.StatusOK, "duplicate get-or-create key")
		var againBody keyResponse
		s.decode(again, "duplicate get-or-create key", &againBody)
		if againBody.KeyID != created.KeyID || againBody.DEKB64 != created.DEKB64 {
			s.fail("duplicate get-or-create key = %+v, want same key as %+v", againBody, created)
		}
	}
	var wrapped []byte
	var createdAt time.Time
	if err := s.env.keysPool.QueryRow(s.ctx, `
		SELECT wrapped_dek, created_at
		FROM user_keys
		WHERE user_id = $1 AND key_id = $2
	`, s.userID, created.KeyID).Scan(&wrapped, &createdAt); err != nil {
		s.fail("read seeded wrapped key: %v", err)
	}
	return keySnapshot{keyID: created.KeyID, wrapped: wrapped, createdAt: createdAt.UTC()}
}

func (s *correctnessScenario) drainSearchOutbox(expectedInjected int) {
	s.t.Helper()
	injected := 0
	for {
		didWork, err := s.env.searchSvc.ProcessOnce(s.ctx)
		if err != nil {
			if errors.Is(err, errInjectedIndexFailure) && didWork {
				injected++
				if injected > expectedInjected {
					s.fail("unexpected injected search failure count %d (want %d)", injected, expectedInjected)
				}
				continue
			}
			s.fail("ProcessOnce: didWork=%t err=%v", didWork, err)
		}
		if !didWork {
			break
		}
	}
	if injected != expectedInjected {
		s.fail("injected search failures observed = %d, want %d", injected, expectedInjected)
	}
}

func (s *correctnessScenario) countSearchIndexDocs() int64 {
	s.t.Helper()
	var count int64
	if err := s.env.searchIndexPool.QueryRow(s.ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, s.userID).Scan(&count); err != nil {
		s.fail("count derived documents: %v", err)
	}
	return count
}

func (s *correctnessScenario) readDerivedFence() (string, int64) {
	s.t.Helper()
	var status string
	var epoch int64
	if err := s.env.searchIndexPool.QueryRow(s.ctx, `
		SELECT status, epoch FROM derived_user_fence WHERE user_id = $1
	`, s.userID).Scan(&status, &epoch); err != nil {
		s.fail("read derived fence: %v", err)
	}
	return status, epoch
}

func (s *correctnessScenario) verifySearchConverged(label string) {
	s.t.Helper()
	var sourceDocs, derivedDocs, pending int64
	if err := s.env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, s.userID).Scan(&sourceDocs); err != nil {
		s.fail("%s: count source documents: %v", label, err)
	}
	if err := s.env.searchIndexPool.QueryRow(s.ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, s.userID).Scan(&derivedDocs); err != nil {
		s.fail("%s: count derived documents: %v", label, err)
	}
	if err := s.env.searchSourcePool.QueryRow(s.ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1 AND processed_at IS NULL
	`, s.userID).Scan(&pending); err != nil {
		s.fail("%s: count pending outbox: %v", label, err)
	}
	if sourceDocs != 0 || derivedDocs != 0 || pending != 0 {
		s.fail("%s: search convergence source=%d derived=%d pending=%d, want all 0",
			label, sourceDocs, derivedDocs, pending)
	}
	status, epoch := s.readDerivedFence()
	if status != "fenced" || epoch != 1 {
		s.fail("%s: derived fence = (%q, %d), want (fenced, 1)", label, status, epoch)
	}
}

func (s *correctnessScenario) checkSearchAttestation() {
	s.t.Helper()
	res := s.do(http.MethodGet,
		s.env.searchServer.URL+"/internal/v1/users/"+s.userID.String()+"/attestation", nil, nil)
	s.expectStatus(res, http.StatusOK, "search attestation")
	var body struct {
		Service             string    `json:"service"`
		ResidualPII         int64     `json:"residual_pii"`
		SourceResidualDocs  int64     `json:"source_residual_docs"`
		DerivedResidualDocs int64     `json:"derived_residual_docs"`
		OutboxPending       int64     `json:"outbox_pending"`
		IndexLagMS          int64     `json:"index_lag_ms"`
		CheckedAt           time.Time `json:"checked_at"`
	}
	s.decode(res, "search attestation", &body)
	if body.Service != "search" || body.ResidualPII != 0 ||
		body.SourceResidualDocs != 0 || body.DerivedResidualDocs != 0 ||
		body.OutboxPending != 0 || body.IndexLagMS < 0 || body.CheckedAt.IsZero() {
		s.fail("search attestation = %+v, want all zero with checked_at", body)
	}
}

type keyResponse struct {
	KeyID  pgtype.UUID `json:"key_id"`
	DEKB64 string      `json:"dek_b64"`
}

type revokeResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	RevokedAt   time.Time   `json:"revoked_at"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
	KeyIDs      []string    `json:"key_ids"`
}

type revocationStatusResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	RevokedAt   *time.Time  `json:"revoked_at"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
}

func (s *correctnessScenario) getRevocationStatus() revocationStatusResponse {
	s.t.Helper()
	res := s.do(http.MethodGet,
		s.env.keysServer.URL+"/internal/v1/users/"+s.userID.String()+"/revocation", nil, nil)
	s.expectStatus(res, http.StatusOK, "key revocation status")
	var body revocationStatusResponse
	s.decode(res, "key revocation status", &body)
	return body
}

func (s *correctnessScenario) assertKeysHTTPRevoked(baseURL, label string) {
	s.t.Helper()
	create := s.do(http.MethodPost, baseURL+"/internal/v1/keys/get-or-create", nil,
		map[string]string{"user_id": s.userID.String()})
	s.expectError(create, http.StatusForbidden, "user_revoked", label+" get-or-create")
	unwrap := s.do(http.MethodPost, baseURL+"/internal/v1/keys/unwrap", nil,
		map[string]string{"user_id": s.userID.String(), "key_id": s.keySnap.keyID.String()})
	s.expectError(unwrap, http.StatusForbidden, "user_revoked", label+" unwrap")
}

func (s *correctnessScenario) assertKeysServiceRevoked(svc *keys.Service, snap keySnapshot, label string) {
	s.t.Helper()
	if _, err := svc.GetOrCreateDEK(s.ctx, s.userID); !errors.Is(err, keys.ErrUserRevoked) {
		s.fail("%s: GetOrCreateDEK error = %v, want ErrUserRevoked", label, err)
	}
	if _, err := svc.Unwrap(s.ctx, s.userID, snap.keyID); !errors.Is(err, keys.ErrUserRevoked) {
		s.fail("%s: Unwrap error = %v, want ErrUserRevoked", label, err)
	}
	if _, err := svc.UnwrapWrapped(s.ctx, s.userID, snap.keyID, snap.wrapped); !errors.Is(err, keys.ErrUserRevoked) {
		s.fail("%s: UnwrapWrapped error = %v, want ErrUserRevoked", label, err)
	}
}

func (s *correctnessScenario) assertBackupRevoked(client *backup.HTTPClient, label string) {
	s.t.Helper()
	if !s.backupPresent {
		return
	}
	if _, err := client.UnwrapDEK(s.ctx, s.userID, s.keySnap.keyID); err == nil {
		s.fail("%s: UnwrapDEK succeeded after revocation", label)
	} else {
		var apiErr *backup.APIError
		if !errors.As(err, &apiErr) || apiErr.Code != "user_revoked" || apiErr.StatusCode != http.StatusForbidden {
			s.fail("%s: UnwrapDEK error = %v, want 403 user_revoked", label, err)
		}
	}
	plaintext, err := backup.Restore(s.ctx, client, s.env.blobs, s.userID, s.keySnap.keyID, s.backupBlobID)
	if err == nil {
		s.fail("%s: backup Restore returned plaintext %q after revocation", label, plaintext)
	}
	var apiErr *backup.APIError
	if !errors.As(err, &apiErr) || apiErr.Code != "user_revoked" {
		s.fail("%s: backup Restore error = %v, want user_revoked", label, err)
	}
}

type deletionStatusResponse struct {
	RequestID         pgtype.UUID          `json:"request_id"`
	UserID            pgtype.UUID          `json:"user_id"`
	Status            string               `json:"status"`
	TombstoneEpoch    *int64               `json:"tombstone_epoch"`
	CreatedAt         time.Time            `json:"created_at"`
	UpdatedAt         time.Time            `json:"updated_at"`
	CompletedAt       *time.Time           `json:"completed_at"`
	LastError         *string              `json:"last_error"`
	Steps             []stepStatusResponse `json:"steps"`
	EvidenceAvailable bool                 `json:"evidence_available"`
}

type stepStatusResponse struct {
	Name      string  `json:"name"`
	Position  int     `json:"position"`
	Status    string  `json:"status"`
	Attempts  int     `json:"attempts"`
	LastError *string `json:"last_error"`
}

func (s *correctnessScenario) createDeletionRequest(idempotencyKey string) pgtype.UUID {
	s.t.Helper()
	res := s.do(http.MethodPost, s.env.orchServer.URL+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": idempotencyKey},
		map[string]string{"user_id": s.userID.String()})
	s.expectStatus(res, http.StatusAccepted, "create deletion request")
	var body struct {
		RequestID pgtype.UUID `json:"request_id"`
		Status    string      `json:"status"`
	}
	s.decode(res, "create deletion request", &body)
	if !body.RequestID.Valid || body.Status != "pending" {
		s.fail("create deletion request = %+v, want pending with request_id", body)
	}
	return body.RequestID
}

func (s *correctnessScenario) fetchDeletionStatus(requestID pgtype.UUID) deletionStatusResponse {
	s.t.Helper()
	res := s.do(http.MethodGet,
		s.env.orchServer.URL+"/v1/deletion-requests/"+requestID.String(), nil, nil)
	s.expectStatus(res, http.StatusOK, "fetch deletion status")
	var body deletionStatusResponse
	s.decode(res, "fetch deletion status", &body)
	return body
}

var expectedStepOrder = []string{
	"tombstone_identity",
	"fence_profile",
	"fence_orders",
	"fence_search",
	"delete_profile",
	"anonymize_orders",
	"evict_search",
	"revoke_keys",
	"verify_and_sign",
}

func (s *correctnessScenario) verifyCompletedStatus(status deletionStatusResponse, requestID pgtype.UUID, wantAttempts []int) {
	s.t.Helper()
	if status.RequestID != requestID || status.UserID != s.userID {
		s.fail("completed status identity = (%s, %s), want (%s, %s)",
			status.RequestID.String(), status.UserID.String(), requestID.String(), s.userID.String())
	}
	if status.Status != "completed" {
		s.fail("completed status = %q, want completed", status.Status)
	}
	if status.TombstoneEpoch == nil || *status.TombstoneEpoch != 1 {
		s.fail("completed status tombstone_epoch = %v, want 1", status.TombstoneEpoch)
	}
	if status.CreatedAt.IsZero() || status.UpdatedAt.IsZero() || status.CompletedAt == nil || status.CompletedAt.IsZero() {
		s.fail("completed status timestamps incomplete: created=%s updated=%s completed=%v",
			status.CreatedAt, status.UpdatedAt, status.CompletedAt)
	}
	if status.LastError != nil {
		s.fail("completed status last_error = %q, want null", *status.LastError)
	}
	if !status.EvidenceAvailable {
		s.fail("completed status evidence_available = false, want true")
	}
	if len(status.Steps) != len(expectedStepOrder) {
		s.fail("completed status has %d steps, want %d", len(status.Steps), len(expectedStepOrder))
	}
	for i, step := range status.Steps {
		if step.Name != expectedStepOrder[i] || step.Position != i+1 {
			s.fail("step %d = (%q, %d), want (%q, %d)",
				i, step.Name, step.Position, expectedStepOrder[i], i+1)
		}
		if step.Status != "done" {
			s.fail("step %s status = %q, want done", step.Name, step.Status)
		}
		if step.Attempts != wantAttempts[i] {
			s.fail("step %s attempts = %d, want %d", step.Name, step.Attempts, wantAttempts[i])
		}
		if step.LastError != nil {
			s.fail("step %s last_error = %q, want null", step.Name, *step.LastError)
		}
	}
}

func (s *correctnessScenario) verifyEvidence(requestID pgtype.UUID, wantRetained int64, revocation revocationStatusResponse) {
	s.t.Helper()
	res := s.do(http.MethodGet,
		s.env.orchServer.URL+"/v1/deletion-requests/"+requestID.String()+"/evidence", nil, nil)
	s.expectStatus(res, http.StatusOK, "fetch evidence report")
	raw := res.Body
	if len(raw) == 0 {
		s.fail("evidence report is empty")
	}
	envelope, payload, err := evidence.VerifyEnvelope(raw, s.env.trusted, s.env.manifest)
	if err != nil {
		s.fail("VerifyEnvelope: %v; raw=%s", err, raw)
	}
	_, payloadBytes, signature, err := evidence.DecodeEnvelope(raw)
	if err != nil {
		s.fail("DecodeEnvelope: %v", err)
	}
	if payload.SchemaVersion != evidence.SchemaVersion ||
		payload.RequestID != requestID.String() ||
		payload.SubjectRef != evidence.SubjectRef(s.env.pepper, s.userID.String()) ||
		payload.TombstoneEpoch != 1 ||
		payload.VerifierKeyID != s.env.trusted.KeyID ||
		payload.PolicyManifestHash != s.env.manifest.Hash {
		s.fail("evidence payload identity/epoch/subject/manifest mismatch: %+v", payload)
	}
	if _, err := time.Parse(time.RFC3339Nano, payload.VerifiedAt); err != nil {
		s.fail("evidence verified_at %q: %v", payload.VerifiedAt, err)
	}
	if !slices.Equal(payload.RegisteredServices, s.env.manifest.RegisteredServices) {
		s.fail("evidence registered_services = %v, want %v", payload.RegisteredServices, s.env.manifest.RegisteredServices)
	}
	if !slices.Equal(payload.Limitations, evidence.DefaultLimitations()) {
		s.fail("evidence limitations = %v, want %v", payload.Limitations, evidence.DefaultLimitations())
	}
	if len(payload.Services) != 3 {
		s.fail("evidence services = %+v, want 3 entries", payload.Services)
	}
	for _, svc := range payload.Services {
		if svc.ResidualPII != 0 {
			s.fail("evidence service %s residual_pii = %d, want 0", svc.Name, svc.ResidualPII)
		}
		if _, err := time.Parse(time.RFC3339Nano, svc.CheckedAt); err != nil {
			s.fail("evidence service %s checked_at %q: %v", svc.Name, svc.CheckedAt, err)
		}
		switch svc.Name {
		case "profile":
			if svc.RetainedRecords != nil || svc.BrokenReferences != nil ||
				svc.OutboxPending != nil || svc.IndexLagMS != nil {
				s.fail("evidence profile has unexpected optional fields: %+v", svc)
			}
		case "orders":
			if svc.RetainedRecords == nil || *svc.RetainedRecords != wantRetained {
				s.fail("evidence orders retained_records = %v, want %d", svc.RetainedRecords, wantRetained)
			}
			if svc.BrokenReferences == nil || *svc.BrokenReferences != 0 {
				s.fail("evidence orders broken_references = %v, want 0", svc.BrokenReferences)
			}
			if svc.OutboxPending != nil || svc.IndexLagMS != nil {
				s.fail("evidence orders has search-only fields: %+v", svc)
			}
		case "search":
			if svc.OutboxPending == nil || *svc.OutboxPending != 0 {
				s.fail("evidence search outbox_pending = %v, want 0", svc.OutboxPending)
			}
			if svc.IndexLagMS == nil || *svc.IndexLagMS < 0 {
				s.fail("evidence search index_lag_ms = %v, want >= 0", svc.IndexLagMS)
			}
			if svc.RetainedRecords != nil || svc.BrokenReferences != nil {
				s.fail("evidence search has orders-only fields: %+v", svc)
			}
		default:
			s.fail("evidence has unexpected service %q", svc.Name)
		}
	}
	if !payload.KeyRevocation.Revoked ||
		payload.KeyRevocation.LedgerIndex != revocation.LedgerIndex ||
		payload.KeyRevocation.LedgerHash != revocation.LedgerHash ||
		revocation.RevokedAt == nil ||
		payload.KeyRevocation.RevokedAt != evidence.FormatTime(*revocation.RevokedAt) {
		s.fail("evidence key_revocation = %+v, want %+v", payload.KeyRevocation, revocation)
	}
	if envelope.KeyID != s.env.trusted.KeyID || len(signature) == 0 {
		s.fail("evidence envelope key_id/signature invalid: %+v", envelope)
	}

	// Raw report bytes and decoded payload bytes must not leak the raw user ID
	// or any seeded PII value.
	lowerRaw := bytes.ToLower(raw)
	lowerPayload := bytes.ToLower(payloadBytes)
	userIDLower := strings.ToLower(s.userID.String())
	if bytes.Contains(lowerRaw, []byte(userIDLower)) || bytes.Contains(lowerPayload, []byte(userIDLower)) {
		s.fail("evidence report contains raw user ID %s", s.userID.String())
	}
	for _, value := range s.pii {
		if value == "" {
			continue
		}
		if bytes.Contains(raw, []byte(value)) || bytes.Contains(payloadBytes, []byte(value)) {
			s.fail("evidence report contains seeded PII %q", value)
		}
	}

	// Tampered payload, signature, and key_id must all fail offline verification.
	for _, tamper := range []struct {
		name  string
		apply func(*evidence.Envelope)
	}{
		{"payload", func(e *evidence.Envelope) {
			b := []byte(e.PayloadB64)
			flipBase64Byte(b)
			e.PayloadB64 = string(b)
		}},
		{"signature", func(e *evidence.Envelope) {
			b := []byte(e.SignatureB64)
			flipBase64Byte(b)
			e.SignatureB64 = string(b)
		}},
		{"key_id", func(e *evidence.Envelope) { e.KeyID = "verifier-tampered" }},
	} {
		tampered := envelope
		tamper.apply(&tampered)
		encoded, err := json.Marshal(tampered)
		if err != nil {
			s.fail("encode tampered %s envelope: %v", tamper.name, err)
		}
		if _, _, err := evidence.VerifyEnvelope(encoded, s.env.trusted, s.env.manifest); err == nil {
			s.fail("VerifyEnvelope accepted tampered %s envelope", tamper.name)
		}
	}
}

func flipBase64Byte(data []byte) {
	if len(data) == 0 {
		return
	}
	// Change a non-padding character but keep the length so decoding still
	// succeeds; verification must then fail on bytes, not parse errors.
	for i := range data {
		if data[i] == '=' {
			continue
		}
		if data[i] == 'A' {
			data[i] = 'B'
		} else {
			data[i] = 'A'
		}
		return
	}
}

func (s *correctnessScenario) verifyFinalState(requestID pgtype.UUID) {
	s.t.Helper()
	var fenceStatus string
	var fenceEpoch int64
	if err := s.env.identityPool.QueryRow(s.ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, s.userID).Scan(&fenceStatus, &fenceEpoch); err != nil {
		s.fail("read identity fence: %v", err)
	}
	if fenceStatus != "fenced" || fenceEpoch != 1 {
		s.fail("identity fence = (%q, %d), want (fenced, 1)", fenceStatus, fenceEpoch)
	}
	var tombstoneRequest pgtype.UUID
	var tombstoneEpoch int64
	if err := s.env.identityPool.QueryRow(s.ctx, `
		SELECT request_id, epoch FROM tombstones WHERE user_id = $1
	`, s.userID).Scan(&tombstoneRequest, &tombstoneEpoch); err != nil {
		s.fail("read identity tombstone: %v", err)
	}
	if tombstoneRequest != requestID || tombstoneEpoch != 1 {
		s.fail("identity tombstone = (%s, %d), want (%s, 1)",
			tombstoneRequest.String(), tombstoneEpoch, requestID.String())
	}
	var activeSessions int64
	if err := s.env.identityPool.QueryRow(s.ctx, `
		SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL
	`, s.userID).Scan(&activeSessions); err != nil {
		s.fail("count active identity sessions: %v", err)
	}
	if activeSessions != 0 {
		s.fail("active identity sessions after tombstone = %d, want 0", activeSessions)
	}

	var profileRows int64
	if err := s.env.profilePool.QueryRow(s.ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, s.userID).Scan(&profileRows); err != nil {
		s.fail("count final profiles: %v", err)
	}
	if profileRows != 0 {
		s.fail("final profiles = %d, want 0", profileRows)
	}
	var profileFenceStatus string
	var profileFenceEpoch int64
	if err := s.env.profilePool.QueryRow(s.ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, s.userID).Scan(&profileFenceStatus, &profileFenceEpoch); err != nil {
		s.fail("read profile fence: %v", err)
	}
	if profileFenceStatus != "fenced" || profileFenceEpoch != 1 {
		s.fail("profile fence = (%q, %d), want (fenced, 1)", profileFenceStatus, profileFenceEpoch)
	}

	s.checkOrdersAnonymized("final state")
	s.checkOrdersAttestation(len(s.expectedOrders))
	s.verifySearchConverged("final state")
	s.checkSearchAttestation()

	var liveKeys int64
	if err := s.env.keysPool.QueryRow(s.ctx, `
		SELECT count(*) FROM user_keys WHERE user_id = $1
	`, s.userID).Scan(&liveKeys); err != nil {
		s.fail("count final live keys: %v", err)
	}
	if liveKeys != 0 {
		s.fail("final live keys = %d, want 0", liveKeys)
	}
	s.assertKeysHTTPRevoked(s.env.keysServer.URL, "final keys")
	s.assertKeysServiceRevoked(s.env.keysSvc, s.keySnap, "final keys")
	s.assertBackupRevoked(backup.NewHTTPClient(s.env.keysServer.URL, s.env.client), "final backup")
}

func (s *correctnessScenario) simulateKeyDBRestore(snap keySnapshot, revocation revocationStatusResponse) {
	s.t.Helper()
	if _, err := s.env.keysPool.Exec(s.ctx, `
		INSERT INTO user_keys (user_id, key_id, wrapped_dek, created_at)
		VALUES ($1, $2, $3, $4)
	`, s.userID, snap.keyID, snap.wrapped, snap.createdAt); err != nil {
		s.fail("simulate key DB restore: insert resurrected key: %v", err)
	}
	var liveKeys int64
	if err := s.env.keysPool.QueryRow(s.ctx, `
		SELECT count(*) FROM user_keys WHERE user_id = $1
	`, s.userID).Scan(&liveKeys); err != nil {
		s.fail("count resurrected keys: %v", err)
	}
	if liveKeys != 1 {
		s.fail("resurrected live keys = %d, want 1", liveKeys)
	}

	// The ledger is the durable source of truth: even with a restored key row,
	// the running service must deny every key operation.
	s.assertKeysHTTPRevoked(s.env.keysServer.URL, "restored key DB")
	s.assertKeysServiceRevoked(s.env.keysSvc, snap, "restored key DB")
	s.assertBackupRevoked(backup.NewHTTPClient(s.env.keysServer.URL, s.env.client), "restored key DB backup")
	status := s.getRevocationStatus()
	if !status.Revoked || status.LedgerIndex != revocation.LedgerIndex || status.LedgerHash != revocation.LedgerHash {
		s.fail("revocation status after key DB restore = %+v, want %+v", status, revocation)
	}

	// Restart recovery: a fresh service over the same ledger reconciles the
	// resurrected live row away without touching the append-only ledger.
	freshLedger, err := keys.OpenLedger(s.env.ledgerPath)
	if err != nil {
		s.fail("open ledger for restore reconciliation: %v", err)
	}
	freshSvc, err := keys.NewService(s.env.keysPool, freshLedger, s.env.kek, testutil.DiscardLogger(),
		keys.WithClock(s.env.clock.Now))
	if err != nil {
		_ = freshLedger.Close()
		s.fail("new keys service for restore reconciliation: %v", err)
	}
	if err := freshSvc.Reconcile(s.ctx); err != nil {
		_ = freshLedger.Close()
		s.fail("reconcile restored key DB: %v", err)
	}
	if err := freshLedger.Close(); err != nil {
		s.fail("close reconciliation ledger: %v", err)
	}
	if err := keys.ValidateLedgerFile(s.env.ledgerPath); err != nil {
		s.fail("ledger validation after reconciliation: %v", err)
	}
	if err := s.env.keysPool.QueryRow(s.ctx, `
		SELECT count(*) FROM user_keys WHERE user_id = $1
	`, s.userID).Scan(&liveKeys); err != nil {
		s.fail("count keys after reconciliation: %v", err)
	}
	if liveKeys != 0 {
		s.fail("live keys after restore reconciliation = %d, want 0", liveKeys)
	}
	s.assertKeysServiceRevoked(s.env.keysSvc, snap, "reconciled restored key DB")
	s.assertKeysHTTPRevoked(s.env.keysServer.URL, "reconciled restored key DB")
	s.assertBackupRevoked(backup.NewHTTPClient(s.env.keysServer.URL, s.env.client), "reconciled restored key DB backup")
}

func (s *correctnessScenario) verifyStalePostEvictDelivery() {
	s.t.Helper()
	staleDocID := testutil.MustUUID(s.t)
	title := "Stale Post Evict Title " + s.token[:8]
	body := "Stale Post Evict Body " + s.token[:8]
	applied, err := s.env.searchSvc.ApplyUpsert(s.ctx, search.IndexUpsertInput{
		UserID:    s.userID,
		DocID:     staleDocID,
		Title:     title,
		Body:      body,
		Version:   1,
		UpdatedAt: s.env.clock.Now(),
		Epoch:     0,
	})
	if err != nil {
		s.fail("ApplyUpsert stale post-evict event: %v", err)
	}
	if applied {
		s.fail("ApplyUpsert stale post-evict event applied=true, want dropped")
	}
	if derived := s.countSearchIndexDocs(); derived != 0 {
		s.fail("derived docs after stale post-evict upsert = %d, want 0", derived)
	}
	status, epoch := s.readDerivedFence()
	if status != "fenced" || epoch != 1 {
		s.fail("derived fence after stale post-evict upsert = (%q, %d), want (fenced, 1)", status, epoch)
	}
}
