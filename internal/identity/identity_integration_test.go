//go:build integration

package identity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/testutil"
)

type tombstoneHTTPResponse struct {
	UserID       string    `json:"user_id"`
	Epoch        int64     `json:"epoch"`
	RequestID    string    `json:"request_id"`
	TombstonedAt time.Time `json:"tombstoned_at"`
}

type sessionHTTPResponse struct {
	SessionID string `json:"session_id"`
	Token     string `json:"token"`
}

func doIdentityJSON(client *http.Client, method, url string, body any) (int, []byte, error) {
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

func mustIdentityJSON(t *testing.T, client *http.Client, method, url string, body any) (int, []byte) {
	t.Helper()
	status, data, err := doIdentityJSON(client, method, url, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, data
}

func decodeIdentityJSON(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", data, err)
	}
}

func assertIdentityError(t *testing.T, status int, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", status, wantStatus, body)
	}
	var payload api.ErrorResponse
	decodeIdentityJSON(t, body, &payload)
	if payload.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q; body=%s", payload.Error.Code, wantCode, body)
	}
}

func newIdentityHTTPServer(t *testing.T, pool *pgxpool.Pool) *httptest.Server {
	t.Helper()
	mux := api.NewMux(testutil.DiscardLogger(), "identity",
		api.DatabaseCheck("identity", pool, "tombstones"),
	)
	NewService(pool, testutil.DiscardLogger()).Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestTombstoneSessionsAndFenceHTTP(t *testing.T) {
	pool := testutil.OpenPool(t, "IDENTITY_TEST_DATABASE_URL", "identity")
	server := newIdentityHTTPServer(t, pool)
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	status, body := mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/sessions", map[string]any{
		"user_id": userID.String(),
	})
	if status != http.StatusCreated {
		t.Fatalf("POST session status = %d, want 201; body=%s", status, body)
	}
	var session sessionHTTPResponse
	decodeIdentityJSON(t, body, &session)
	if session.SessionID == "" || session.Token == "" {
		t.Fatalf("POST session = %+v, want session_id and token", session)
	}
	sessionUUID, err := api.ParseUUID(session.SessionID)
	if err != nil {
		t.Fatalf("parse session id: %v", err)
	}
	var storedHash []byte
	if err := pool.QueryRow(ctx, `
		SELECT token_hash FROM sessions WHERE id = $1
	`, sessionUUID).Scan(&storedHash); err != nil {
		t.Fatalf("read stored token hash: %v", err)
	}
	wantHash := sha256.Sum256([]byte(session.Token))
	if !bytes.Equal(storedHash, wantHash[:]) {
		t.Fatalf("stored token_hash = %x, want sha256(token) = %x", storedHash, wantHash)
	}
	if bytes.Equal(storedHash, []byte(session.Token)) {
		t.Fatal("session token was stored in plaintext")
	}

	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userID.String(),
		"request_id": requestID.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("POST tombstone status = %d, want 200; body=%s", status, body)
	}
	var tombstone tombstoneHTTPResponse
	decodeIdentityJSON(t, body, &tombstone)
	if tombstone.UserID != userID.String() || tombstone.Epoch != 1 ||
		tombstone.RequestID != requestID.String() || tombstone.TombstonedAt.IsZero() {
		t.Fatalf("POST tombstone = %+v", tombstone)
	}

	var fenceStatus string
	var fenceEpoch int64
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&fenceStatus, &fenceEpoch); err != nil {
		t.Fatalf("read identity fence: %v", err)
	}
	if fenceStatus != "fenced" || fenceEpoch != 1 {
		t.Fatalf("identity fence = (%q, %d), want (fenced, 1)", fenceStatus, fenceEpoch)
	}
	var activeSessions int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL
	`, userID).Scan(&activeSessions); err != nil {
		t.Fatalf("count active sessions: %v", err)
	}
	if activeSessions != 0 {
		t.Fatalf("active sessions after tombstone = %d, want 0", activeSessions)
	}

	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/sessions", map[string]any{
		"user_id": userID.String(),
	})
	assertIdentityError(t, status, body, http.StatusConflict, "fenced")

	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userID.String(),
		"request_id": testutil.MustUUID(t).String(),
	})
	if status != http.StatusOK {
		t.Fatalf("replay POST tombstone status = %d, want 200; body=%s", status, body)
	}
	var replay tombstoneHTTPResponse
	decodeIdentityJSON(t, body, &replay)
	if replay.RequestID != tombstone.RequestID || replay.Epoch != tombstone.Epoch ||
		!replay.TombstonedAt.Equal(tombstone.TombstonedAt) {
		t.Fatalf("replay tombstone = %+v, want existing %+v", replay, tombstone)
	}

	status, body = mustIdentityJSON(t, server.Client(), http.MethodGet,
		server.URL+"/internal/v1/tombstones/"+userID.String(), nil)
	if status != http.StatusOK {
		t.Fatalf("GET tombstone status = %d, want 200; body=%s", status, body)
	}
	var fetched tombstoneHTTPResponse
	decodeIdentityJSON(t, body, &fetched)
	if fetched.RequestID != tombstone.RequestID || fetched.Epoch != tombstone.Epoch ||
		!fetched.TombstonedAt.Equal(tombstone.TombstonedAt) {
		t.Fatalf("GET tombstone = %+v, want %+v", fetched, tombstone)
	}

	status, body = mustIdentityJSON(t, server.Client(), http.MethodGet,
		server.URL+"/internal/v1/tombstones/"+testutil.MustUUID(t).String(), nil)
	assertIdentityError(t, status, body, http.StatusNotFound, "not_found")
}

func TestTombstoneRequestIDConflictRollsBackFence(t *testing.T) {
	pool := testutil.OpenPool(t, "IDENTITY_TEST_DATABASE_URL", "identity")
	server := newIdentityHTTPServer(t, pool)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	requestID := testutil.MustUUID(t)
	userA := testutil.MustUUID(t)
	userB := testutil.MustUUID(t)

	status, body := mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userA.String(),
		"request_id": requestID.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("tombstone user A status = %d, want 200; body=%s", status, body)
	}

	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userB.String(),
		"request_id": requestID.String(),
	})
	assertIdentityError(t, status, body, http.StatusConflict, "idempotency_conflict")

	var fenceCount int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM user_fence WHERE user_id = $1
	`, userB).Scan(&fenceCount); err != nil {
		t.Fatalf("count user B fence rows: %v", err)
	}
	if fenceCount != 0 {
		t.Fatalf("failed tombstone left %d fence rows for user B, want 0", fenceCount)
	}
	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/v1/sessions", map[string]any{
		"user_id": userB.String(),
	})
	if status != http.StatusCreated {
		t.Fatalf("POST session for user B status = %d, want 201; body=%s", status, body)
	}

	otherRequest := testutil.MustUUID(t)
	userC := testutil.MustUUID(t)
	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userC.String(),
		"request_id": otherRequest.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("tombstone user C status = %d, want 200; body=%s", status, body)
	}
	// User A is already tombstoned, but reusing user C's request_id is still a conflict.
	status, body = mustIdentityJSON(t, server.Client(), http.MethodPost, server.URL+"/internal/v1/tombstones", map[string]any{
		"user_id":    userA.String(),
		"request_id": otherRequest.String(),
	})
	assertIdentityError(t, status, body, http.StatusConflict, "idempotency_conflict")
}
