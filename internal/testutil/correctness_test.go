//go:build correctness

package testutil_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/rand"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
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
