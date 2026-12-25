//go:build integration

package orders

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/testutil"
)

type fenceHTTPResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseHTTPResponse struct {
	Anonymized      bool  `json:"anonymized"`
	RetainedRecords int64 `json:"retained_records"`
}

type attestationHTTPResponse struct {
	Service          string `json:"service"`
	ResidualPII      int64  `json:"residual_pii"`
	RetainedRecords  int64  `json:"retained_records"`
	BrokenReferences int64  `json:"broken_references"`
	CheckedAt        string `json:"checked_at"`
}

type httpResult struct {
	status int
	body   []byte
	err    error
}

func doJSONRequest(client *http.Client, method, url string, body any) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return 0, nil, err
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, url, reader)
	if err != nil {
		return 0, nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}

func mustJSONRequest(t *testing.T, client *http.Client, method, url string, body any) (int, []byte) {
	t.Helper()
	status, data, err := doJSONRequest(client, method, url, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, data
}

func decodeJSONBody(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", data, err)
	}
}

func assertErrorCode(t *testing.T, status int, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", status, wantStatus, body)
	}
	var payload api.ErrorResponse
	decodeJSONBody(t, body, &payload)
	if payload.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q; body=%s", payload.Error.Code, wantCode, body)
	}
}

func newOrdersTestServer(t *testing.T, pool *pgxpool.Pool, configure func(*Service)) *httptest.Server {
	t.Helper()
	svc := NewService(pool, testutil.DiscardLogger())
	if configure != nil {
		configure(svc)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "orders",
		api.DatabaseCheck("orders", pool, "customers"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func createCustomer(t *testing.T, client *http.Client, baseURL string, userID pgtype.UUID, email, fullName, phone string) {
	t.Helper()
	status, body := mustJSONRequest(t, client, http.MethodPut,
		baseURL+"/v1/customers/"+userID.String(), map[string]any{
			"email":     email,
			"full_name": fullName,
			"phone":     phone,
		})
	if status != http.StatusOK {
		t.Fatalf("PUT customer status = %d, want 200; body=%s", status, body)
	}
}

func createOrder(t *testing.T, client *http.Client, baseURL string, body map[string]any) pgtype.UUID {
	t.Helper()
	status, data := mustJSONRequest(t, client, http.MethodPost, baseURL+"/v1/orders", body)
	if status != http.StatusCreated {
		t.Fatalf("POST order status = %d, want 201; body=%s", status, data)
	}
	var resp struct {
		OrderID pgtype.UUID `json:"order_id"`
	}
	decodeJSONBody(t, data, &resp)
	if !resp.OrderID.Valid {
		t.Fatalf("POST order response missing order_id: %s", data)
	}
	return resp.OrderID
}

func attestationFor(t *testing.T, client *http.Client, baseURL string, userID pgtype.UUID) attestationHTTPResponse {
	t.Helper()
	status, body := mustJSONRequest(t, client, http.MethodGet,
		baseURL+"/internal/v1/users/"+userID.String()+"/attestation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET attestation status = %d, want 200; body=%s", status, body)
	}
	var resp attestationHTTPResponse
	decodeJSONBody(t, body, &resp)
	return resp
}

func financialSignature(t *testing.T, pool *pgxpool.Pool, userID pgtype.UUID) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var signature string
	if err := pool.QueryRow(ctx, `
		SELECT coalesce(string_agg(
			id::text || '|' || customer_id::text || '|' || amount_cents::text || '|' ||
			currency::text || '|' || status || '|' || created_at::text,
			',' ORDER BY id
		), '')
		FROM orders
		WHERE customer_id = $1
	`, userID).Scan(&signature); err != nil {
		t.Fatalf("read financial signature: %v", err)
	}
	return signature
}

func TestOrdersFenceAnonymizeRetainAndRetryHTTP(t *testing.T) {
	pool := testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders")
	server := newOrdersTestServer(t, pool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	customerPath := server.URL + "/v1/customers/" + userID.String()
	internalPath := server.URL + "/internal/v1/users/" + userID.String()

	// Erase without a fence fails closed and creates no fence row.
	status, body := mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "not_fenced")
	var fenceCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_fence WHERE user_id = $1`, userID).Scan(&fenceCount); err != nil {
		t.Fatalf("count fence rows: %v", err)
	}
	if fenceCount != 0 {
		t.Fatalf("erase without fence created %d fence rows, want 0", fenceCount)
	}

	// Customer upsert creates, then updates PII columns.
	createCustomer(t, server.Client(), server.URL, userID,
		"initial@example.test", "Initial Customer", "+1-555-0101")
	createCustomer(t, server.Client(), server.URL, userID,
		"synthetic.customer@example.test", "Synthetic Customer", "+1-555-0100")

	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, customerPath, map[string]any{
		"email":     "synthetic.customer@example.test",
		"full_name": "Synthetic Customer",
		"phone":     "+1-555-0100",
	})
	if status != http.StatusOK {
		t.Fatalf("PUT customer status = %d, want 200; body=%s", status, body)
	}
	var customerResp struct {
		UserID pgtype.UUID `json:"user_id"`
	}
	decodeJSONBody(t, body, &customerResp)
	if customerResp.UserID != userID {
		t.Fatalf("PUT customer user_id = %s, want %s", customerResp.UserID, userID)
	}

	// Orders require an existing customer.
	unknownCustomer := testutil.MustUUID(t)
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/orders", map[string]any{
		"customer_id":      unknownCustomer.String(),
		"amount_cents":     100,
		"currency":         "USD",
		"status":           "paid",
		"shipping_name":    "Nobody",
		"shipping_address": "Nowhere",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "customer_not_found")
	var unknownFenceCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_fence WHERE user_id = $1`, unknownCustomer).Scan(&unknownFenceCount); err != nil {
		t.Fatalf("count unknown customer fence rows: %v", err)
	}
	if unknownFenceCount != 0 {
		t.Fatalf("rejected order write left %d fence rows", unknownFenceCount)
	}

	order1 := createOrder(t, server.Client(), server.URL, map[string]any{
		"customer_id":      userID.String(),
		"amount_cents":     2599,
		"currency":         "USD",
		"status":           "paid",
		"shipping_name":    "Synthetic Customer",
		"shipping_address": "1 Synthetic Street, Testville",
	})
	order2 := createOrder(t, server.Client(), server.URL, map[string]any{
		"customer_id":      userID.String(),
		"amount_cents":     4200,
		"currency":         "EUR",
		"status":           "shipped",
		"shipping_name":    "Synthetic Customer",
		"shipping_address": "2 Synthetic Street, Testville",
	})

	var customerCreatedBefore string
	if err := pool.QueryRow(ctx, `
		SELECT created_at::text FROM customers WHERE user_id = $1
	`, userID).Scan(&customerCreatedBefore); err != nil {
		t.Fatalf("read customer created_at: %v", err)
	}
	financialBefore := financialSignature(t, pool, userID)
	if !strings.Contains(financialBefore, order1.String()) || !strings.Contains(financialBefore, order2.String()) {
		t.Fatalf("financial signature missing created orders: %s", financialBefore)
	}

	pre := attestationFor(t, server.Client(), server.URL, userID)
	if pre.Service != "orders" || pre.ResidualPII != 3 || pre.RetainedRecords != 2 ||
		pre.BrokenReferences != 0 || pre.CheckedAt == "" {
		t.Fatalf("pre-anonymize attestation = %+v, want residual 3 retained 2 broken 0", pre)
	}

	// Install the fence; replays are idempotent.
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/fence",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST fence status = %d, want 200; body=%s", status, body)
	}
	var fenceResp fenceHTTPResponse
	decodeJSONBody(t, body, &fenceResp)
	if !fenceResp.Fenced || fenceResp.Epoch != 1 {
		t.Fatalf("POST fence = %+v, want fenced epoch 1", fenceResp)
	}
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/fence",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("replay POST fence status = %d, want 200; body=%s", status, body)
	}

	// Post-fence writes are rejected and mutate nothing.
	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, customerPath, map[string]any{
		"email":     "blocked@example.test",
		"full_name": "Blocked Customer",
		"phone":     "+1-555-0199",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "fenced")
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/orders", map[string]any{
		"customer_id":      userID.String(),
		"amount_cents":     9999,
		"currency":         "USD",
		"status":           "paid",
		"shipping_name":    "Blocked",
		"shipping_address": "Blocked",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "fenced")

	var emailAfterBlocked string
	if err := pool.QueryRow(ctx, `SELECT email FROM customers WHERE user_id = $1`, userID).Scan(&emailAfterBlocked); err != nil {
		t.Fatalf("read customer email after blocked write: %v", err)
	}
	if emailAfterBlocked != "synthetic.customer@example.test" {
		t.Fatalf("post-fence write mutated customer email to %q", emailAfterBlocked)
	}
	if got := financialSignature(t, pool, userID); got != financialBefore {
		t.Fatalf("post-fence writes changed orders: before=%s after=%s", financialBefore, got)
	}

	// Wrong epoch is rejected without anonymizing.
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 2, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "epoch_mismatch")
	if got := financialSignature(t, pool, userID); got != financialBefore {
		t.Fatalf("rejected erase changed orders: before=%s after=%s", financialBefore, got)
	}

	// Erase anonymizes PII and retains rows and financial fields.
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, body)
	}
	var eraseResp eraseHTTPResponse
	decodeJSONBody(t, body, &eraseResp)
	if !eraseResp.Anonymized || eraseResp.RetainedRecords != 2 {
		t.Fatalf("POST erase = %+v, want anonymized with 2 retained", eraseResp)
	}

	var email, fullName, phone, anonymizedAt, customerCreatedAfter *string
	if err := pool.QueryRow(ctx, `
		SELECT email, full_name, phone, anonymized_at::text, created_at::text
		FROM customers
		WHERE user_id = $1
	`, userID).Scan(&email, &fullName, &phone, &anonymizedAt, &customerCreatedAfter); err != nil {
		t.Fatalf("read anonymized customer: %v", err)
	}
	if email != nil || fullName != nil || phone != nil {
		t.Fatalf("customer PII not nulled: email=%v full_name=%v phone=%v", email, fullName, phone)
	}
	if anonymizedAt == nil || *anonymizedAt == "" {
		t.Fatal("customer anonymized_at was not set")
	}
	if customerCreatedAfter == nil || *customerCreatedAfter != customerCreatedBefore {
		t.Fatalf("customer created_at changed: before=%s after=%v", customerCreatedBefore, customerCreatedAfter)
	}

	var orderRows, residualShipping int64
	if err := pool.QueryRow(ctx, `
		SELECT
			count(*),
			count(*) FILTER (WHERE shipping_name IS NOT NULL OR shipping_address IS NOT NULL)
		FROM orders
		WHERE customer_id = $1
	`, userID).Scan(&orderRows, &residualShipping); err != nil {
		t.Fatalf("read anonymized orders: %v", err)
	}
	if orderRows != 2 || residualShipping != 0 {
		t.Fatalf("orders after erase: rows=%d residual_shipping=%d, want 2 and 0", orderRows, residualShipping)
	}
	if got := financialSignature(t, pool, userID); got != financialBefore {
		t.Fatalf("erase changed financial fields: before=%s after=%s", financialBefore, got)
	}

	att := attestationFor(t, server.Client(), server.URL, userID)
	if att.Service != "orders" || att.ResidualPII != 0 || att.RetainedRecords != 2 ||
		att.BrokenReferences != 0 || att.CheckedAt == "" {
		t.Fatalf("post-anonymize attestation = %+v, want residual 0 retained 2 broken 0", att)
	}

	// Retry is a no-op: anonymized_at and financial fields do not change.
	anonymizedAtBeforeRetry := *anonymizedAt
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("retry POST erase status = %d, want 200; body=%s", status, body)
	}
	decodeJSONBody(t, body, &eraseResp)
	if !eraseResp.Anonymized || eraseResp.RetainedRecords != 2 {
		t.Fatalf("retry POST erase = %+v, want anonymized with 2 retained", eraseResp)
	}
	var anonymizedAtAfterRetry string
	if err := pool.QueryRow(ctx, `
		SELECT anonymized_at::text FROM customers WHERE user_id = $1
	`, userID).Scan(&anonymizedAtAfterRetry); err != nil {
		t.Fatalf("read anonymized_at after retry: %v", err)
	}
	if anonymizedAtAfterRetry != anonymizedAtBeforeRetry {
		t.Fatalf("retry rewrote anonymized_at: before=%s after=%s",
			anonymizedAtBeforeRetry, anonymizedAtAfterRetry)
	}
	if got := financialSignature(t, pool, userID); got != financialBefore {
		t.Fatalf("retry changed financial fields: before=%s after=%s", financialBefore, got)
	}
	att = attestationFor(t, server.Client(), server.URL, userID)
	if att.ResidualPII != 0 || att.RetainedRecords != 2 || att.BrokenReferences != 0 {
		t.Fatalf("attestation after retry = %+v", att)
	}

	var fenceStatus string
	var fenceEpoch int64
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&fenceStatus, &fenceEpoch); err != nil {
		t.Fatalf("read remaining fence row: %v", err)
	}
	if fenceStatus != "fenced" || fenceEpoch != 1 {
		t.Fatalf("remaining fence = (%q, %d), want (fenced, 1)", fenceStatus, fenceEpoch)
	}
}

func TestOrdersEraseWithoutFenceFailsClosedHTTP(t *testing.T) {
	pool := testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders")
	server := newOrdersTestServer(t, pool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requestID := testutil.MustUUID(t)

	// Existing customer row with no fence table entry at all.
	noFenceUser := testutil.MustUUID(t)
	if _, err := pool.Exec(ctx, `
		INSERT INTO customers (user_id, email, full_name, phone)
		VALUES ($1, 'no-fence@example.test', 'No Fence', '+1-555-0111')
	`, noFenceUser); err != nil {
		t.Fatalf("insert unfenced customer: %v", err)
	}
	status, body := mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+noFenceUser.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "not_fenced")
	var fenceCount int64
	if err := pool.QueryRow(ctx, `SELECT count(*) FROM user_fence WHERE user_id = $1`, noFenceUser).Scan(&fenceCount); err != nil {
		t.Fatalf("count fence rows: %v", err)
	}
	if fenceCount != 0 {
		t.Fatalf("erase without fence created %d fence rows, want 0", fenceCount)
	}
	var email string
	if err := pool.QueryRow(ctx, `SELECT email FROM customers WHERE user_id = $1`, noFenceUser).Scan(&email); err != nil {
		t.Fatalf("read unfenced customer: %v", err)
	}
	if email != "no-fence@example.test" {
		t.Fatalf("rejected erase changed customer email to %q", email)
	}

	// Active fence (created by a normal write) is still not eraseable.
	activeUser := testutil.MustUUID(t)
	createCustomer(t, server.Client(), server.URL, activeUser,
		"active@example.test", "Active Customer", "+1-555-0122")
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+activeUser.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "not_fenced")
	if err := pool.QueryRow(ctx, `SELECT email FROM customers WHERE user_id = $1`, activeUser).Scan(&email); err != nil {
		t.Fatalf("read active customer: %v", err)
	}
	if email != "active@example.test" {
		t.Fatalf("rejected erase changed active customer email to %q", email)
	}
	var activeStatus string
	var activeEpoch int64
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, activeUser).Scan(&activeStatus, &activeEpoch); err != nil {
		t.Fatalf("read active fence: %v", err)
	}
	if activeStatus != "active" || activeEpoch != 0 {
		t.Fatalf("fence after rejected erase = (%q, %d), want (active, 0)", activeStatus, activeEpoch)
	}
}

func waitForResult(t *testing.T, ch <-chan httpResult, what string) httpResult {
	t.Helper()
	select {
	case res := <-ch:
		if res.err != nil {
			t.Fatalf("%s request failed: %v", what, res.err)
		}
		return res
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		return httpResult{}
	}
}

func TestHeldPreFenceCustomerWriteBlocksFenceThenGetsAnonymized(t *testing.T) {
	pool := testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders")
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	writeHeld := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseWrite) })
	}
	defer release()

	server := newOrdersTestServer(t, pool, func(svc *Service) {
		svc.hooks.afterCustomerWrite = func(ctx context.Context, id pgtype.UUID) {
			if id != userID {
				return
			}
			close(writeHeld)
			select {
			case <-releaseWrite:
			case <-ctx.Done():
			}
		}
	})

	customerPath := server.URL + "/v1/customers/" + userID.String()
	writeDone := make(chan httpResult, 1)
	go func() {
		status, body, err := doJSONRequest(server.Client(), http.MethodPut, customerPath, map[string]any{
			"email":     "held@example.test",
			"full_name": "Held Writer",
			"phone":     "+1-555-0133",
		})
		writeDone <- httpResult{status: status, body: body, err: err}
	}()

	select {
	case <-writeHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-fence customer write to acquire its fence lock")
	}

	fenceDone := make(chan httpResult, 1)
	go func() {
		status, body, err := doJSONRequest(server.Client(), http.MethodPost,
			server.URL+"/internal/v1/users/"+userID.String()+"/fence",
			map[string]any{"epoch": 1, "request_id": requestID.String()})
		fenceDone <- httpResult{status: status, body: body, err: err}
	}()

	testutil.WaitForFenceLockWait(t, pool)
	select {
	case res := <-fenceDone:
		t.Fatalf("fence request completed while pre-fence write held lock: status=%d body=%s err=%v",
			res.status, res.body, res.err)
	default:
	}

	release()
	writeRes := waitForResult(t, writeDone, "pre-fence customer write")
	if writeRes.status != http.StatusOK {
		t.Fatalf("pre-fence write status = %d, want 200; body=%s", writeRes.status, writeRes.body)
	}
	fenceRes := waitForResult(t, fenceDone, "fence install")
	if fenceRes.status != http.StatusOK {
		t.Fatalf("fence status = %d, want 200; body=%s", fenceRes.status, fenceRes.body)
	}

	status, body := mustJSONRequest(t, server.Client(), http.MethodPut, customerPath, map[string]any{
		"email":     "blocked@example.test",
		"full_name": "Blocked",
		"phone":     "+1-555-0199",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "fenced")

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+userID.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, body)
	}
	var eraseResp eraseHTTPResponse
	decodeJSONBody(t, body, &eraseResp)
	if !eraseResp.Anonymized || eraseResp.RetainedRecords != 0 {
		t.Fatalf("POST erase = %+v, want anonymized with 0 retained", eraseResp)
	}

	var email *string
	var anonymizedAt *string
	if err := pool.QueryRow(context.Background(), `
		SELECT email, anonymized_at::text FROM customers WHERE user_id = $1
	`, userID).Scan(&email, &anonymizedAt); err != nil {
		t.Fatalf("read anonymized customer: %v", err)
	}
	if email != nil || anonymizedAt == nil {
		t.Fatalf("held pre-fence write not anonymized: email=%v anonymized_at=%v", email, anonymizedAt)
	}
	att := attestationFor(t, server.Client(), server.URL, userID)
	if att.ResidualPII != 0 || att.RetainedRecords != 0 || att.BrokenReferences != 0 {
		t.Fatalf("attestation after erase = %+v", att)
	}
}

func TestHeldPreFenceOrderWriteBlocksFenceThenGetsAnonymized(t *testing.T) {
	pool := testutil.OpenPool(t, "ORDERS_TEST_DATABASE_URL", "orders")
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)

	writeHeld := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseWrite) })
	}
	defer release()

	server := newOrdersTestServer(t, pool, func(svc *Service) {
		svc.hooks.afterOrderWrite = func(ctx context.Context, customerID pgtype.UUID) {
			if customerID != userID {
				return
			}
			close(writeHeld)
			select {
			case <-releaseWrite:
			case <-ctx.Done():
			}
		}
	})
	createCustomer(t, server.Client(), server.URL, userID,
		"synthetic.customer@example.test", "Synthetic Customer", "+1-555-0100")

	orderDone := make(chan httpResult, 1)
	go func() {
		status, body, err := doJSONRequest(server.Client(), http.MethodPost, server.URL+"/v1/orders", map[string]any{
			"customer_id":      userID.String(),
			"amount_cents":     2599,
			"currency":         "USD",
			"status":           "paid",
			"shipping_name":    "Synthetic Customer",
			"shipping_address": "1 Synthetic Street, Testville",
		})
		orderDone <- httpResult{status: status, body: body, err: err}
	}()

	select {
	case <-writeHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-fence order write to acquire its fence lock")
	}

	fenceDone := make(chan httpResult, 1)
	go func() {
		status, body, err := doJSONRequest(server.Client(), http.MethodPost,
			server.URL+"/internal/v1/users/"+userID.String()+"/fence",
			map[string]any{"epoch": 1, "request_id": requestID.String()})
		fenceDone <- httpResult{status: status, body: body, err: err}
	}()

	testutil.WaitForFenceLockWait(t, pool)
	select {
	case res := <-fenceDone:
		t.Fatalf("fence request completed while pre-fence order write held lock: status=%d body=%s err=%v",
			res.status, res.body, res.err)
	default:
	}

	release()
	orderRes := waitForResult(t, orderDone, "pre-fence order write")
	if orderRes.status != http.StatusCreated {
		t.Fatalf("pre-fence order status = %d, want 201; body=%s", orderRes.status, orderRes.body)
	}
	fenceRes := waitForResult(t, fenceDone, "fence install")
	if fenceRes.status != http.StatusOK {
		t.Fatalf("fence status = %d, want 200; body=%s", fenceRes.status, fenceRes.body)
	}

	status, body := mustJSONRequest(t, server.Client(), http.MethodPost, server.URL+"/v1/orders", map[string]any{
		"customer_id":      userID.String(),
		"amount_cents":     9999,
		"currency":         "USD",
		"status":           "paid",
		"shipping_name":    "Blocked",
		"shipping_address": "Blocked",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "fenced")

	before := financialSignature(t, pool, userID)
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+userID.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, body)
	}
	var eraseResp eraseHTTPResponse
	decodeJSONBody(t, body, &eraseResp)
	if !eraseResp.Anonymized || eraseResp.RetainedRecords != 1 {
		t.Fatalf("POST erase = %+v, want anonymized with 1 retained", eraseResp)
	}

	var rows, residual int64
	if err := pool.QueryRow(context.Background(), `
		SELECT count(*), count(*) FILTER (WHERE shipping_name IS NOT NULL OR shipping_address IS NOT NULL)
		FROM orders WHERE customer_id = $1
	`, userID).Scan(&rows, &residual); err != nil {
		t.Fatalf("read retained orders: %v", err)
	}
	if rows != 1 || residual != 0 {
		t.Fatalf("retained orders rows=%d residual_shipping=%d, want 1 and 0", rows, residual)
	}
	if got := financialSignature(t, pool, userID); got != before {
		t.Fatalf("anonymize changed order financial fields: before=%s after=%s", before, got)
	}
	att := attestationFor(t, server.Client(), server.URL, userID)
	if att.ResidualPII != 0 || att.RetainedRecords != 1 || att.BrokenReferences != 0 {
		t.Fatalf("attestation after erase = %+v", att)
	}
}
