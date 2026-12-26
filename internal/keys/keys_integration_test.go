//go:build integration

package keys

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/testutil"
)

func integrationNow() time.Time {
	return time.Date(2099, 4, 1, 12, 30, 0, 123456789, time.UTC)
}

func openIntegrationService(t *testing.T, pool *pgxpool.Pool, path string) (*Service, *Ledger) {
	t.Helper()
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("OpenLedger(%s): %v", path, err)
	}
	t.Cleanup(func() {
		if err := ledger.Close(); err != nil {
			t.Errorf("close ledger: %v", err)
		}
	})
	svc, err := NewService(pool, ledger, testKEK(), testutil.DiscardLogger(),
		WithClock(integrationNow))
	if err != nil {
		t.Fatalf("NewService: %v", err)
	}
	return svc, ledger
}

func integrationKeysServer(t *testing.T, pool *pgxpool.Pool, svc *Service) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "keys",
		api.DatabaseCheck("keys", pool, "user_keys"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func keysHTTP(t *testing.T, client *http.Client, method, target string, body any) (int, []byte) {
	t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("encode request body: %v", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequest(method, target, reader)
	if err != nil {
		t.Fatalf("build request: %v", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, target, err)
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	return resp.StatusCode, data
}

func keyErrorCode(t *testing.T, body []byte) string {
	t.Helper()
	var envelope api.ErrorResponse
	if err := json.Unmarshal(body, &envelope); err != nil {
		t.Fatalf("decode error body %q: %v", body, err)
	}
	return envelope.Error.Code
}

func countUserKeys(t *testing.T, pool *pgxpool.Pool, userID pgtype.UUID) int64 {
	t.Helper()
	var count int64
	if err := pool.QueryRow(context.Background(),
		`SELECT count(*) FROM user_keys WHERE user_id = $1`, userID).Scan(&count); err != nil {
		t.Fatalf("count user keys: %v", err)
	}
	return count
}

func ledgerLineCount(t *testing.T, path string) int {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger %s: %v", path, err)
	}
	return bytes.Count(data, []byte("\n"))
}

func requireSentinel(t *testing.T, label string, err, want error) {
	t.Helper()
	if !errors.Is(err, want) {
		t.Fatalf("%s error = %v, want %v", label, err, want)
	}
}

func TestKeysHTTPLifecycleIntegration(t *testing.T) {
	pool := testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys")
	path := filepath.Join(t.TempDir(), "revocations.log")
	svc, _ := openIntegrationService(t, pool, path)
	server := integrationKeysServer(t, pool, svc)
	client := server.Client()
	ctx := context.Background()

	userID := mustTestUUID(t)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_keys WHERE user_id = $1`, userID)
	})

	type keyResponse struct {
		KeyID  pgtype.UUID `json:"key_id"`
		DEKB64 string      `json:"dek_b64"`
	}
	type unwrapResponse struct {
		DEKB64 string `json:"dek_b64"`
	}
	type revokeResponse struct {
		UserID      pgtype.UUID `json:"user_id"`
		Revoked     bool        `json:"revoked"`
		RevokedAt   time.Time   `json:"revoked_at"`
		LedgerIndex int64       `json:"ledger_index"`
		LedgerHash  string      `json:"ledger_hash"`
		KeyIDs      []string    `json:"key_ids"`
	}
	type revocationResponse struct {
		UserID      pgtype.UUID `json:"user_id"`
		Revoked     bool        `json:"revoked"`
		RevokedAt   *time.Time  `json:"revoked_at"`
		LedgerIndex int64       `json:"ledger_index"`
		LedgerHash  string      `json:"ledger_hash"`
	}

	// Active user starts unrevoked.
	status, body := keysHTTP(t, client, http.MethodGet,
		server.URL+"/internal/v1/users/"+userID.String()+"/revocation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET active revocation status = %d, want 200; body=%s", status, body)
	}
	var initialRevocation revocationResponse
	if err := json.Unmarshal(body, &initialRevocation); err != nil {
		t.Fatalf("decode active revocation: %v", err)
	}
	if initialRevocation.UserID != userID || initialRevocation.Revoked ||
		initialRevocation.RevokedAt != nil || initialRevocation.LedgerIndex != 0 ||
		initialRevocation.LedgerHash != "" {
		t.Fatalf("active revocation = %+v", initialRevocation)
	}

	// get-or-create mints a key once and replays the same live key.
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/get-or-create", map[string]any{"user_id": userID.String()})
	if status != http.StatusOK {
		t.Fatalf("get-or-create status = %d, want 200; body=%s", status, body)
	}
	var created keyResponse
	if err := json.Unmarshal(body, &created); err != nil {
		t.Fatalf("decode get-or-create: %v", err)
	}
	if !created.KeyID.Valid {
		t.Fatalf("get-or-create missing key_id: %s", body)
	}
	dek, err := base64.StdEncoding.DecodeString(created.DEKB64)
	if err != nil || len(dek) != KeySize {
		t.Fatalf("created DEK b64 = %q (len=%d, err=%v), want 32 bytes", created.DEKB64, len(dek), err)
	}
	if countUserKeys(t, pool, userID) != 1 {
		t.Fatalf("user_keys rows after create = %d, want 1", countUserKeys(t, pool, userID))
	}
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/get-or-create", map[string]any{"user_id": userID.String()})
	if status != http.StatusOK {
		t.Fatalf("replay get-or-create status = %d, want 200; body=%s", status, body)
	}
	var replayed keyResponse
	if err := json.Unmarshal(body, &replayed); err != nil {
		t.Fatalf("decode replayed get-or-create: %v", err)
	}
	if replayed.KeyID != created.KeyID || replayed.DEKB64 != created.DEKB64 {
		t.Fatalf("replayed get-or-create = (%s, %q), want (%s, %q)",
			replayed.KeyID.String(), replayed.DEKB64, created.KeyID.String(), created.DEKB64)
	}

	// unwrap returns the same DEK; missing key is 404.
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/unwrap", map[string]any{
			"user_id": userID.String(),
			"key_id":  created.KeyID.String(),
		})
	if status != http.StatusOK {
		t.Fatalf("unwrap status = %d, want 200; body=%s", status, body)
	}
	var unwrapped unwrapResponse
	if err := json.Unmarshal(body, &unwrapped); err != nil {
		t.Fatalf("decode unwrap: %v", err)
	}
	if unwrapped.DEKB64 != created.DEKB64 {
		t.Fatalf("unwrap DEK differs from created DEK")
	}
	unknownKey := mustTestUUID(t)
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/unwrap", map[string]any{
			"user_id": userID.String(),
			"key_id":  unknownKey.String(),
		})
	if status != http.StatusNotFound || keyErrorCode(t, body) != "key_not_found" {
		t.Fatalf("unwrap missing key = %d/%s, want 404 key_not_found", status, body)
	}

	// Capture the wrapped row to exercise the library path taking a wrapped
	// DEK directly, then revoke through HTTP.
	var wrapped []byte
	if err := pool.QueryRow(ctx, `
		SELECT wrapped_dek FROM user_keys WHERE user_id = $1 AND key_id = $2
	`, userID, created.KeyID).Scan(&wrapped); err != nil {
		t.Fatalf("read wrapped DEK: %v", err)
	}

	requestID := mustTestUUID(t)
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/users/"+userID.String()+"/revoke",
		map[string]any{"request_id": requestID.String(), "epoch": 1})
	if status != http.StatusOK {
		t.Fatalf("revoke status = %d, want 200; body=%s", status, body)
	}
	var revoked revokeResponse
	if err := json.Unmarshal(body, &revoked); err != nil {
		t.Fatalf("decode revoke: %v", err)
	}
	if revoked.UserID != userID || !revoked.Revoked || revoked.LedgerIndex != 1 ||
		len(revoked.LedgerHash) != 64 || !revoked.RevokedAt.Equal(integrationNow()) ||
		len(revoked.KeyIDs) != 1 || revoked.KeyIDs[0] != created.KeyID.String() {
		t.Fatalf("revoke response = %+v", revoked)
	}
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("live key row survived revocation")
	}

	// Replaying revocation with a different request/epoch returns the original
	// record and does not append another ledger line.
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/users/"+userID.String()+"/revoke",
		map[string]any{"request_id": mustTestUUID(t).String(), "epoch": 7})
	if status != http.StatusOK {
		t.Fatalf("replay revoke status = %d, want 200; body=%s", status, body)
	}
	var replayedRevoke revokeResponse
	if err := json.Unmarshal(body, &replayedRevoke); err != nil {
		t.Fatalf("decode replay revoke: %v", err)
	}
	if replayedRevoke.LedgerIndex != revoked.LedgerIndex ||
		replayedRevoke.LedgerHash != revoked.LedgerHash ||
		!replayedRevoke.RevokedAt.Equal(revoked.RevokedAt) ||
		len(replayedRevoke.KeyIDs) != 1 || replayedRevoke.KeyIDs[0] != created.KeyID.String() {
		t.Fatalf("replayed revoke = %+v, want original %+v", replayedRevoke, revoked)
	}
	if lines := ledgerLineCount(t, path); lines != 1 {
		t.Fatalf("ledger lines after idempotent revoke = %d, want 1", lines)
	}

	// Revoked users are denied on unwrap and get-or-create before DB access.
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/unwrap", map[string]any{
			"user_id": userID.String(),
			"key_id":  created.KeyID.String(),
		})
	if status != http.StatusForbidden || keyErrorCode(t, body) != "user_revoked" {
		t.Fatalf("unwrap revoked = %d/%s, want 403 user_revoked", status, body)
	}
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/get-or-create", map[string]any{"user_id": userID.String()})
	if status != http.StatusForbidden || keyErrorCode(t, body) != "user_revoked" {
		t.Fatalf("get-or-create revoked = %d/%s, want 403 user_revoked", status, body)
	}
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("revoked get-or-create created a key row")
	}

	// Revocation status reports the ledger record.
	status, body = keysHTTP(t, client, http.MethodGet,
		server.URL+"/internal/v1/users/"+userID.String()+"/revocation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET revocation status = %d, want 200; body=%s", status, body)
	}
	var finalRevocation revocationResponse
	if err := json.Unmarshal(body, &finalRevocation); err != nil {
		t.Fatalf("decode revocation: %v", err)
	}
	if finalRevocation.UserID != userID || !finalRevocation.Revoked ||
		finalRevocation.RevokedAt == nil || !finalRevocation.RevokedAt.Equal(revoked.RevokedAt) ||
		finalRevocation.LedgerIndex != revoked.LedgerIndex || finalRevocation.LedgerHash != revoked.LedgerHash {
		t.Fatalf("revocation response = %+v, want record %+v", finalRevocation, revoked)
	}

	// Library path with saved wrapped DEK checks the ledger before decrypting.
	_, err = svc.UnwrapWrapped(ctx, userID, created.KeyID, wrapped)
	requireSentinel(t, "UnwrapWrapped revoked", err, ErrUserRevoked)

	// Invalid HTTP inputs are rejected cleanly.
	status, body = keysHTTP(t, client, http.MethodPost,
		server.URL+"/internal/v1/keys/unwrap", map[string]any{"user_id": "not-a-uuid", "key_id": unknownKey.String()})
	if status != http.StatusBadRequest || keyErrorCode(t, body) != "invalid_request" {
		t.Fatalf("invalid unwrap = %d/%s, want 400 invalid_request", status, body)
	}
	status, body = keysHTTP(t, client, http.MethodGet,
		server.URL+"/internal/v1/users/not-a-uuid/revocation", nil)
	if status != http.StatusBadRequest || keyErrorCode(t, body) != "invalid_request" {
		t.Fatalf("invalid revocation = %d/%s, want 400 invalid_request", status, body)
	}
}

func TestKeysLedgerFirstCrashRecoveryIntegration(t *testing.T) {
	pool := testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys")
	path := filepath.Join(t.TempDir(), "revocations.log")
	svc, ledger := openIntegrationService(t, pool, path)
	ctx := context.Background()

	userID := mustTestUUID(t)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_keys WHERE user_id = $1`, userID)
	})
	material, err := svc.GetOrCreateDEK(ctx, userID)
	if err != nil {
		t.Fatalf("GetOrCreateDEK: %v", err)
	}
	var wrapped []byte
	if err := pool.QueryRow(ctx, `
		SELECT wrapped_dek FROM user_keys WHERE user_id = $1 AND key_id = $2
	`, userID, material.KeyID).Scan(&wrapped); err != nil {
		t.Fatalf("read wrapped DEK: %v", err)
	}
	requestID := mustTestUUID(t)

	// Crash window after the durable ledger append but before DB cleanup: the
	// injected DB failure leaves the row present while the service already
	// fails closed.
	svc.hooks.beforeKeyDelete = func(context.Context, pgtype.UUID) error {
		return errors.New("injected key DB failure after ledger fsync")
	}
	if _, err := svc.Revoke(ctx, userID, requestID, 1); err == nil {
		t.Fatal("Revoke succeeded despite injected DB failure")
	}
	if lines := ledgerLineCount(t, path); lines != 1 {
		t.Fatalf("ledger lines after failed DB cleanup = %d, want 1", lines)
	}
	if countUserKeys(t, pool, userID) != 1 {
		t.Fatal("test setup lost the key row that should expose the crash window")
	}
	revocation, ok, err := svc.Revocation(ctx, userID)
	if err != nil || !ok || revocation.LedgerIndex != 1 {
		t.Fatalf("in-memory revocation after crash window = (%+v, %t, %v)", revocation, ok, err)
	}
	_, err = svc.Unwrap(ctx, userID, material.KeyID)
	requireSentinel(t, "Unwrap in crash window", err, ErrUserRevoked)
	_, err = svc.GetOrCreateDEK(ctx, userID)
	requireSentinel(t, "GetOrCreateDEK in crash window", err, ErrUserRevoked)
	_, err = svc.UnwrapWrapped(ctx, userID, material.KeyID, wrapped)
	requireSentinel(t, "UnwrapWrapped in crash window", err, ErrUserRevoked)

	// Restart: startup reconciliation removes the leftover live row; access
	// remains denied and replaying revocation does not append a new record.
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger for restart: %v", err)
	}
	restarted, _ := openIntegrationService(t, pool, path)
	if err := restarted.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile restarted service: %v", err)
	}
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("startup reconciliation did not delete the revoked user's live row")
	}
	replay, err := restarted.Revoke(ctx, userID, mustTestUUID(t), 5)
	if err != nil {
		t.Fatalf("replay Revoke after restart: %v", err)
	}
	if replay.LedgerIndex != revocation.LedgerIndex || replay.LedgerHash != revocation.LedgerHash ||
		!replay.RevokedAt.Equal(revocation.RevokedAt) {
		t.Fatalf("replayed revocation = %+v, want %+v", replay, revocation)
	}
	if lines := ledgerLineCount(t, path); lines != 1 {
		t.Fatalf("ledger lines after replay = %d, want 1", lines)
	}
	_, err = restarted.Unwrap(ctx, userID, material.KeyID)
	requireSentinel(t, "Unwrap after restart", err, ErrUserRevoked)
	_, err = restarted.GetOrCreateDEK(ctx, userID)
	requireSentinel(t, "GetOrCreateDEK after restart", err, ErrUserRevoked)
	_, err = restarted.UnwrapWrapped(ctx, userID, material.KeyID, wrapped)
	requireSentinel(t, "UnwrapWrapped after restart", err, ErrUserRevoked)
}

func TestKeysKeyDBRestoreStillDeniesIntegration(t *testing.T) {
	pool := testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys")
	path := filepath.Join(t.TempDir(), "revocations.log")
	svc, ledger := openIntegrationService(t, pool, path)
	ctx := context.Background()

	userID := mustTestUUID(t)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_keys WHERE user_id = $1`, userID)
	})
	material, err := svc.GetOrCreateDEK(ctx, userID)
	if err != nil {
		t.Fatalf("GetOrCreateDEK: %v", err)
	}
	var wrapped []byte
	var createdAt time.Time
	if err := pool.QueryRow(ctx, `
		SELECT wrapped_dek, created_at FROM user_keys WHERE user_id = $1 AND key_id = $2
	`, userID, material.KeyID).Scan(&wrapped, &createdAt); err != nil {
		t.Fatalf("snapshot wrapped DEK row: %v", err)
	}
	revocation, err := svc.Revoke(ctx, userID, mustTestUUID(t), 1)
	if err != nil {
		t.Fatalf("Revoke: %v", err)
	}
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("live key row survived Revoke")
	}

	// Simulate restoring a key-DB dump taken while the user was active: the
	// wrapped row returns, while the separate ledger volume is untouched.
	if _, err := pool.Exec(ctx, `
		INSERT INTO user_keys (user_id, key_id, wrapped_dek, created_at)
		VALUES ($1, $2, $3, $4)
	`, userID, material.KeyID, wrapped, createdAt); err != nil {
		t.Fatalf("restore snapshot key row: %v", err)
	}
	if countUserKeys(t, pool, userID) != 1 {
		t.Fatal("restored key row is missing")
	}

	// Before restart, every operation consults the ledger first and denies.
	_, err = svc.Unwrap(ctx, userID, material.KeyID)
	requireSentinel(t, "Unwrap with restored row", err, ErrUserRevoked)
	_, err = svc.GetOrCreateDEK(ctx, userID)
	requireSentinel(t, "GetOrCreateDEK with restored row", err, ErrUserRevoked)
	_, err = svc.UnwrapWrapped(ctx, userID, material.KeyID, wrapped)
	requireSentinel(t, "UnwrapWrapped with restored row", err, ErrUserRevoked)
	_, err = svc.Unwrap(ctx, userID, material.KeyID)
	requireSentinel(t, "Unwrap with restored row", err, ErrUserRevoked)
	if countUserKeys(t, pool, userID) != 1 {
		t.Fatal("denied operation mutated the restored key row")
	}

	// Restart the key service against the restored DB and intact ledger.
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger for restart: %v", err)
	}
	restarted, _ := openIntegrationService(t, pool, path)
	if err := restarted.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile after key-DB restore: %v", err)
	}
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("reconciliation after key-DB restore did not delete the resurrected row")
	}
	_, err = restarted.Unwrap(ctx, userID, material.KeyID)
	requireSentinel(t, "Unwrap after restore+restart", err, ErrUserRevoked)
	_, err = restarted.GetOrCreateDEK(ctx, userID)
	requireSentinel(t, "GetOrCreateDEK after restore+restart", err, ErrUserRevoked)
	_, err = restarted.UnwrapWrapped(ctx, userID, material.KeyID, wrapped)
	requireSentinel(t, "UnwrapWrapped after restore+restart", err, ErrUserRevoked)

	// GET revocation still reports the durable ledger record.
	server := integrationKeysServer(t, pool, restarted)
	status, body := keysHTTP(t, server.Client(), http.MethodGet,
		server.URL+"/internal/v1/users/"+userID.String()+"/revocation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET revocation after restore status = %d, want 200; body=%s", status, body)
	}
	var view struct {
		UserID      pgtype.UUID `json:"user_id"`
		Revoked     bool        `json:"revoked"`
		LedgerIndex int64       `json:"ledger_index"`
		LedgerHash  string      `json:"ledger_hash"`
	}
	if err := json.Unmarshal(body, &view); err != nil {
		t.Fatalf("decode revocation after restore: %v", err)
	}
	if view.UserID != userID || !view.Revoked ||
		view.LedgerIndex != revocation.LedgerIndex || view.LedgerHash != revocation.LedgerHash {
		t.Fatalf("revocation after restore = %+v, want index %d hash %s",
			view, revocation.LedgerIndex, revocation.LedgerHash)
	}
}

func TestKeysTornTailRecoveryAndEarlierCorruptionIntegration(t *testing.T) {
	pool := testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys")
	path := filepath.Join(t.TempDir(), "revocations.log")
	ctx := context.Background()

	userA := mustTestUUID(t)
	userB := mustTestUUID(t)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_keys WHERE user_id IN ($1, $2)`, userA, userB)
	})
	svc, ledger := openIntegrationService(t, pool, path)
	materialA, err := svc.GetOrCreateDEK(ctx, userA)
	if err != nil {
		t.Fatalf("GetOrCreateDEK A: %v", err)
	}
	revA, err := svc.Revoke(ctx, userA, mustTestUUID(t), 1)
	if err != nil {
		t.Fatalf("Revoke A: %v", err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}

	// Simulate a torn append at EOF: startup verifies the chain, truncates the
	// invalid fragment, and fsyncs the repaired file.
	torn := append(append([]byte(nil), original...), []byte(`{"index":2,"prev_hash":"`)...)
	if err := os.WriteFile(path, torn, 0o600); err != nil {
		t.Fatalf("write torn ledger: %v", err)
	}
	if err := ValidateLedgerFile(path); err == nil {
		t.Fatal("ValidateLedgerFile accepted torn EOF before recovery")
	}
	recoveredSvc, recoveredLedger := openIntegrationService(t, pool, path)
	repaired, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read repaired ledger: %v", err)
	}
	if !bytes.Equal(repaired, original) {
		t.Fatalf("recovered ledger bytes = %q, want %q", repaired, original)
	}
	if err := recoveredSvc.Reconcile(ctx); err != nil {
		t.Fatalf("reconcile recovered service: %v", err)
	}
	gotA, ok, err := recoveredSvc.Revocation(ctx, userA)
	if err != nil || !ok || gotA.LedgerHash != revA.LedgerHash || gotA.LedgerIndex != 1 {
		t.Fatalf("recovered revocation A = (%+v, %t, %v), want %+v", gotA, ok, err, revA)
	}
	_, err = recoveredSvc.Unwrap(ctx, userA, materialA.KeyID)
	requireSentinel(t, "Unwrap A after torn-tail recovery", err, ErrUserRevoked)

	// A new revocation chains onto index 1 after recovery.
	materialB, err := recoveredSvc.GetOrCreateDEK(ctx, userB)
	if err != nil {
		t.Fatalf("GetOrCreateDEK B: %v", err)
	}
	if _, err := recoveredSvc.Unwrap(ctx, userB, materialB.KeyID); err != nil {
		t.Fatalf("Unwrap B before revoke: %v", err)
	}
	revB, err := recoveredSvc.Revoke(ctx, userB, mustTestUUID(t), 1)
	if err != nil {
		t.Fatalf("Revoke B: %v", err)
	}
	if revB.LedgerIndex != 2 {
		t.Fatalf("Revoke B ledger index = %d, want 2", revB.LedgerIndex)
	}
	if err := recoveredLedger.Close(); err != nil {
		t.Fatalf("close recovered ledger: %v", err)
	}

	// Corruption in an earlier record must fail startup and must not mutate or
	// truncate the file.
	validTwo, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read two-record ledger: %v", err)
	}
	corrupt := append([]byte(nil), validTwo...)
	corrupt[70] ^= 0x01
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatalf("write mid-file corruption: %v", err)
	}
	if _, err := OpenLedger(path); err == nil {
		t.Fatal("OpenLedger accepted corruption before the final record")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read corrupt ledger: %v", err)
	}
	if !bytes.Equal(after, corrupt) {
		t.Fatal("failed startup mutated a mid-file corrupt ledger")
	}
}

func TestKeysMutexSerializationIntegration(t *testing.T) {
	pool := testutil.OpenPool(t, "KEYS_TEST_DATABASE_URL", "keys")
	path := filepath.Join(t.TempDir(), "revocations.log")
	svc, _ := openIntegrationService(t, pool, path)
	ctx := context.Background()

	userID := mustTestUUID(t)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM user_keys WHERE user_id = $1`, userID)
	})

	paused := make(chan struct{})
	release := make(chan struct{})
	svc.hooks.beforeLedgerAppend = func(context.Context, pgtype.UUID) {
		close(paused)
		<-release
	}
	type revokeResult struct {
		revocation Revocation
		err        error
	}
	revokeDone := make(chan revokeResult, 1)
	requestID := mustTestUUID(t)
	go func() {
		revocation, err := svc.Revoke(ctx, userID, requestID, 1)
		revokeDone <- revokeResult{revocation: revocation, err: err}
	}()

	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for revoke to pause under the key mutex")
	}
	// Revoke holds the single key mutex before the ledger append.
	if svc.mu.TryLock() {
		svc.mu.Unlock()
		t.Fatal("revoke did not hold the key mutex before appending to the ledger")
	}

	// A concurrent get-or-create cannot linearize before the in-flight revoke.
	getStarted := make(chan struct{})
	getDone := make(chan error, 1)
	go func() {
		close(getStarted)
		_, err := svc.GetOrCreateDEK(ctx, userID)
		getDone <- err
	}()
	<-getStarted
	close(release)

	result := <-revokeDone
	if result.err != nil {
		t.Fatalf("Revoke: %v", result.err)
	}
	if result.revocation.LedgerIndex != 1 {
		t.Fatalf("revoke ledger index = %d, want 1", result.revocation.LedgerIndex)
	}
	requireSentinel(t, "concurrent GetOrCreateDEK", <-getDone, ErrUserRevoked)
	if countUserKeys(t, pool, userID) != 0 {
		t.Fatal("concurrent get-or-create minted a live key for a revoked user")
	}
	if lines := ledgerLineCount(t, path); lines != 1 {
		t.Fatalf("ledger lines after serialized revoke = %d, want 1", lines)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	if strings.Count(string(data), "\n") != 1 {
		t.Fatalf("unexpected ledger content: %q", data)
	}
}
