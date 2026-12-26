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
