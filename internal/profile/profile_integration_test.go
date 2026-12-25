//go:build integration

package profile

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/testutil"
)

type profileResponse struct {
	UserID    string  `json:"user_id"`
	Email     string  `json:"email"`
	FullName  string  `json:"full_name"`
	Bio       *string `json:"bio"`
	CreatedAt string  `json:"created_at"`
	UpdatedAt string  `json:"updated_at"`
}

type fenceHTTPResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type eraseHTTPResponse struct {
	DeletedRows int64 `json:"deleted_rows"`
	ResidualPII int64 `json:"residual_pii"`
}

type attestationHTTPResponse struct {
	Service     string `json:"service"`
	ResidualPII int64  `json:"residual_pii"`
	CheckedAt   string `json:"checked_at"`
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

func newProfileHTTPServer(t *testing.T, pool *pgxpool.Pool, configure func(*Service)) *httptest.Server {
	t.Helper()
	svc := NewService(pool, testutil.DiscardLogger())
	if configure != nil {
		configure(svc)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "profile",
		api.DatabaseCheck("profile", pool, "profiles"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}

func TestProfileFenceEraseAttestationHTTP(t *testing.T) {
	pool := testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile")
	server := newProfileHTTPServer(t, pool, nil)
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	userPath := server.URL + "/v1/profiles/" + userID.String()
	internalPath := server.URL + "/internal/v1/users/" + userID.String()

	status, body := mustJSONRequest(t, server.Client(), http.MethodGet, userPath, nil)
	assertErrorCode(t, status, body, http.StatusNotFound, "not_found")

	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, userPath, map[string]any{
		"email":     "tester@example.test",
		"full_name": "Test Person",
		"bio":       "synthetic bio",
	})
	if status != http.StatusOK {
		t.Fatalf("PUT profile status = %d, want 200; body=%s", status, body)
	}
	var putResp struct {
		UserID string `json:"user_id"`
	}
	decodeJSONBody(t, body, &putResp)
	if putResp.UserID != userID.String() {
		t.Fatalf("PUT profile user_id = %q, want %q", putResp.UserID, userID.String())
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, userPath, nil)
	if status != http.StatusOK {
		t.Fatalf("GET profile status = %d, want 200; body=%s", status, body)
	}
	var got profileResponse
	decodeJSONBody(t, body, &got)
	if got.Email != "tester@example.test" || got.FullName != "Test Person" || got.Bio == nil || *got.Bio != "synthetic bio" {
		t.Fatalf("GET profile = %+v", got)
	}
	if got.CreatedAt == "" || got.UpdatedAt == "" {
		t.Fatalf("GET profile timestamps missing: %+v", got)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, userPath, map[string]any{
		"email":     "updated@example.test",
		"full_name": "Updated Person",
	})
	if status != http.StatusOK {
		t.Fatalf("PUT profile update status = %d, want 200; body=%s", status, body)
	}
	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, userPath, nil)
	if status != http.StatusOK {
		t.Fatalf("GET updated profile status = %d, want 200; body=%s", status, body)
	}
	decodeJSONBody(t, body, &got)
	if got.Email != "updated@example.test" || got.FullName != "Updated Person" || got.Bio != nil {
		t.Fatalf("GET updated profile = %+v", got)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/fence", map[string]any{
		"epoch":      1,
		"request_id": requestID.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("POST fence status = %d, want 200; body=%s", status, body)
	}
	var fenceResp fenceHTTPResponse
	decodeJSONBody(t, body, &fenceResp)
	if !fenceResp.Fenced || fenceResp.Epoch != 1 {
		t.Fatalf("POST fence = %+v, want fenced epoch 1", fenceResp)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, userPath, map[string]any{
		"email":     "blocked@example.test",
		"full_name": "Blocked Person",
	})
	assertErrorCode(t, status, body, http.StatusConflict, "fenced")
	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, userPath, nil)
	if status != http.StatusOK {
		t.Fatalf("GET after post-fence write status = %d, want 200; body=%s", status, body)
	}
	decodeJSONBody(t, body, &got)
	if got.Email != "updated@example.test" {
		t.Fatalf("post-fence write mutated profile: %+v", got)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase", map[string]any{
		"epoch":      2,
		"request_id": requestID.String(),
	})
	assertErrorCode(t, status, body, http.StatusConflict, "epoch_mismatch")

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase", map[string]any{
		"epoch":      1,
		"request_id": requestID.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, body)
	}
	var eraseResp eraseHTTPResponse
	decodeJSONBody(t, body, &eraseResp)
	if eraseResp.DeletedRows != 1 || eraseResp.ResidualPII != 0 {
		t.Fatalf("POST erase = %+v, want deleted_rows=1 residual_pii=0", eraseResp)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, userPath, nil)
	assertErrorCode(t, status, body, http.StatusNotFound, "not_found")

	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, internalPath+"/attestation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET attestation status = %d, want 200; body=%s", status, body)
	}
	var attResp attestationHTTPResponse
	decodeJSONBody(t, body, &attResp)
	if attResp.Service != "profile" || attResp.ResidualPII != 0 || attResp.CheckedAt == "" {
		t.Fatalf("GET attestation = %+v", attResp)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost, internalPath+"/erase", map[string]any{
		"epoch":      1,
		"request_id": requestID.String(),
	})
	if status != http.StatusOK {
		t.Fatalf("retry POST erase status = %d, want 200; body=%s", status, body)
	}
	decodeJSONBody(t, body, &eraseResp)
	if eraseResp.DeletedRows != 0 || eraseResp.ResidualPII != 0 {
		t.Fatalf("retry POST erase = %+v, want deleted_rows=0 residual_pii=0", eraseResp)
	}

	var fenceStatus string
	var fenceEpoch int64
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&fenceStatus, &fenceEpoch); err != nil {
		t.Fatalf("read remaining fence row: %v", err)
	}
	if fenceStatus != "fenced" || fenceEpoch != 1 {
		t.Fatalf("remaining fence = (%q, %d), want (fenced, 1)", fenceStatus, fenceEpoch)
	}
}

func TestProfileEraseWithoutFenceFailsClosedHTTP(t *testing.T) {
	pool := testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile")
	server := newProfileHTTPServer(t, pool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	requestID := testutil.MustUUID(t)

	noRowUser := testutil.MustUUID(t)
	status, body := mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+noRowUser.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "not_fenced")

	var fenceCount int64
	if err := pool.QueryRow(ctx, `
		SELECT count(*) FROM user_fence WHERE user_id = $1
	`, noRowUser).Scan(&fenceCount); err != nil {
		t.Fatalf("count fence rows: %v", err)
	}
	if fenceCount != 0 {
		t.Fatalf("erase without fence created %d fence rows, want 0", fenceCount)
	}

	activeUser := testutil.MustUUID(t)
	profilePath := server.URL + "/v1/profiles/" + activeUser.String()
	status, body = mustJSONRequest(t, server.Client(), http.MethodPut, profilePath, map[string]any{
		"email":     "active@example.test",
		"full_name": "Active Person",
	})
	if status != http.StatusOK {
		t.Fatalf("PUT active profile status = %d, want 200; body=%s", status, body)
	}
	status, body = mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+activeUser.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertErrorCode(t, status, body, http.StatusConflict, "not_fenced")
	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, profilePath, nil)
	if status != http.StatusOK {
		t.Fatalf("GET after rejected erase status = %d, want 200; body=%s", status, body)
	}
	var activeFence string
	var activeEpoch int64
	if err := pool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, activeUser).Scan(&activeFence, &activeEpoch); err != nil {
		t.Fatalf("read active fence: %v", err)
	}
	if activeFence != "active" || activeEpoch != 0 {
		t.Fatalf("fence after rejected erase = (%q, %d), want (active, 0)", activeFence, activeEpoch)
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

func TestHeldPreFenceWriteCommitsThenEraseDeletesIt(t *testing.T) {
	pool := testutil.OpenPool(t, "PROFILE_TEST_DATABASE_URL", "profile")
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	writeHeld := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseWrite) })
	}
	defer release()

	server := newProfileHTTPServer(t, pool, func(svc *Service) {
		svc.hooks.afterProfileWrite = func(ctx context.Context, id pgtype.UUID) {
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

	profilePath := server.URL + "/v1/profiles/" + userID.String()
	writeDone := make(chan httpResult, 1)
	go func() {
		status, body, err := doJSONRequest(server.Client(), http.MethodPut, profilePath, map[string]any{
			"email":     "held@example.test",
			"full_name": "Held Writer",
		})
		writeDone <- httpResult{status: status, body: body, err: err}
	}()

	select {
	case <-writeHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-fence write to acquire its fence lock")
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
	writeRes := waitForResult(t, writeDone, "pre-fence profile write")
	if writeRes.status != http.StatusOK {
		t.Fatalf("pre-fence write status = %d, want 200; body=%s", writeRes.status, writeRes.body)
	}
	fenceRes := waitForResult(t, fenceDone, "fence install")
	if fenceRes.status != http.StatusOK {
		t.Fatalf("fence status = %d, want 200; body=%s", fenceRes.status, fenceRes.body)
	}

	status, body := mustJSONRequest(t, server.Client(), http.MethodGet, profilePath, nil)
	if status != http.StatusOK {
		t.Fatalf("GET after fence status = %d, want 200; body=%s", status, body)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodPost,
		server.URL+"/internal/v1/users/"+userID.String()+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, body)
	}
	var eraseResp eraseHTTPResponse
	decodeJSONBody(t, body, &eraseResp)
	if eraseResp.DeletedRows != 1 || eraseResp.ResidualPII != 0 {
		t.Fatalf("POST erase = %+v, want deleted_rows=1 residual_pii=0", eraseResp)
	}

	status, body = mustJSONRequest(t, server.Client(), http.MethodGet, profilePath, nil)
	assertErrorCode(t, status, body, http.StatusNotFound, "not_found")

	status, body = mustJSONRequest(t, server.Client(), http.MethodGet,
		server.URL+"/internal/v1/users/"+userID.String()+"/attestation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET attestation status = %d, want 200; body=%s", status, body)
	}
	var attResp attestationHTTPResponse
	decodeJSONBody(t, body, &attResp)
	if attResp.ResidualPII != 0 {
		t.Fatalf("attestation residual_pii = %d, want 0", attResp.ResidualPII)
	}
}
