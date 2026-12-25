//go:build integration

package search

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/testutil"
)

type searchHTTPResult struct {
	status int
	body   []byte
	err    error
}

type searchFenceResponse struct {
	Fenced bool  `json:"fenced"`
	Epoch  int64 `json:"epoch"`
}

type searchEraseResponse struct {
	DeletedSourceDocs int64 `json:"deleted_source_docs"`
}

type searchAttestationResponse struct {
	Service             string `json:"service"`
	ResidualPII         int64  `json:"residual_pii"`
	SourceResidualDocs  int64  `json:"source_residual_docs"`
	DerivedResidualDocs int64  `json:"derived_residual_docs"`
	OutboxPending       int64  `json:"outbox_pending"`
	IndexLagMS          int64  `json:"index_lag_ms"`
	CheckedAt           string `json:"checked_at"`
}

var searchTestClock = time.Date(2099, 1, 1, 0, 0, 0, 0, time.UTC)

func openSearchTestPools(t *testing.T) (*pgxpool.Pool, *pgxpool.Pool) {
	t.Helper()
	source := testutil.OpenPool(t, "SEARCH_SOURCE_TEST_DATABASE_URL", "search_source")
	index := testutil.OpenPool(t, "SEARCH_INDEX_TEST_DATABASE_URL", "search_index")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	// Clean rows left by earlier runs and retire wall-clock seed events. Test
	// events use the far-future clock so the Compose worker cannot claim them.
	if _, err := source.Exec(ctx, `
		DELETE FROM outbox WHERE created_at >= $1
	`, searchTestClock); err != nil {
		t.Fatalf("clean prior future-dated outbox rows: %v", err)
	}
	if _, err := source.Exec(ctx, `
		UPDATE outbox SET processed_at = now() WHERE processed_at IS NULL
	`); err != nil {
		t.Fatalf("retire prior pending outbox rows: %v", err)
	}
	return source, index
}

func newSearchTestService(
	t *testing.T,
	source, index *pgxpool.Pool,
	configure func(*Service),
) (*Service, *httptest.Server) {
	t.Helper()
	svc := NewService(source, index, testutil.DiscardLogger())
	// Match the orchestrator test pattern: a far-future clock keeps the
	// Compose search worker (wall clock) from claiming test outbox rows while
	// the tests drive ProcessOnce directly.
	svc.now = func() time.Time { return searchTestClock }
	if configure != nil {
		configure(svc)
	}
	mux := api.NewMux(testutil.DiscardLogger(), "search",
		api.DatabaseCheck("search_source", source, "documents"),
		api.DatabaseCheck("search_index", index, "documents"),
	)
	svc.Register(mux)
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return svc, server
}

func doSearchJSON(client *http.Client, method, url string, body any) (int, []byte, error) {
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

func mustSearchJSON(t *testing.T, client *http.Client, method, url string, body any) (int, []byte) {
	t.Helper()
	status, data, err := doSearchJSON(client, method, url, body)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	return status, data
}

func decodeSearchBody(t *testing.T, data []byte, dst any) {
	t.Helper()
	if err := json.Unmarshal(data, dst); err != nil {
		t.Fatalf("decode JSON %q: %v", data, err)
	}
}

func assertSearchError(t *testing.T, status int, body []byte, wantStatus int, wantCode string) {
	t.Helper()
	if status != wantStatus {
		t.Fatalf("status = %d, want %d; body=%s", status, wantStatus, body)
	}
	var payload api.ErrorResponse
	decodeSearchBody(t, body, &payload)
	if payload.Error.Code != wantCode {
		t.Fatalf("error code = %q, want %q; body=%s", payload.Error.Code, wantCode, body)
	}
}

func putSearchDocument(t *testing.T, client *http.Client, baseURL string, userID, docID pgtype.UUID, title, body string) int64 {
	t.Helper()
	status, data := mustSearchJSON(t, client, http.MethodPut,
		baseURL+"/v1/users/"+userID.String()+"/documents/"+docID.String(),
		map[string]any{"title": title, "body": body})
	if status != http.StatusOK {
		t.Fatalf("PUT document status = %d, want 200; body=%s", status, data)
	}
	var resp struct {
		UserID  pgtype.UUID `json:"user_id"`
		DocID   pgtype.UUID `json:"doc_id"`
		Version int64       `json:"version"`
	}
	decodeSearchBody(t, data, &resp)
	if resp.UserID != userID || resp.DocID != docID {
		t.Fatalf("PUT document response = %+v, want user %s doc %s", resp, userID, docID)
	}
	return resp.Version
}

func installSearchFence(t *testing.T, client *http.Client, baseURL string, userID, requestID pgtype.UUID, epoch int64) {
	t.Helper()
	status, data := mustSearchJSON(t, client, http.MethodPost,
		baseURL+"/internal/v1/users/"+userID.String()+"/fence",
		map[string]any{"epoch": epoch, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST fence status = %d, want 200; body=%s", status, data)
	}
	var resp searchFenceResponse
	decodeSearchBody(t, data, &resp)
	if !resp.Fenced || resp.Epoch != epoch {
		t.Fatalf("POST fence = %+v, want fenced epoch %d", resp, epoch)
	}
}

func eraseSearchUser(t *testing.T, client *http.Client, baseURL string, userID, requestID pgtype.UUID, epoch int64) searchEraseResponse {
	t.Helper()
	status, data := mustSearchJSON(t, client, http.MethodPost,
		baseURL+"/internal/v1/users/"+userID.String()+"/erase",
		map[string]any{"epoch": epoch, "request_id": requestID.String()})
	if status != http.StatusOK {
		t.Fatalf("POST erase status = %d, want 200; body=%s", status, data)
	}
	var resp searchEraseResponse
	decodeSearchBody(t, data, &resp)
	return resp
}

func searchAttestation(t *testing.T, client *http.Client, baseURL string, userID pgtype.UUID) searchAttestationResponse {
	t.Helper()
	status, data := mustSearchJSON(t, client, http.MethodGet,
		baseURL+"/internal/v1/users/"+userID.String()+"/attestation", nil)
	if status != http.StatusOK {
		t.Fatalf("GET attestation status = %d, want 200; body=%s", status, data)
	}
	var resp searchAttestationResponse
	decodeSearchBody(t, data, &resp)
	return resp
}

func drainSearchOutbox(t *testing.T, svc *Service, ctx context.Context) int {
	t.Helper()
	processed := 0
	for {
		didWork, err := svc.ProcessOnce(ctx)
		if err != nil {
			t.Fatalf("ProcessOnce: %v", err)
		}
		if !didWork {
			return processed
		}
		processed++
	}
}

func querySearchDoc(t *testing.T, client *http.Client, baseURL, q string) []map[string]any {
	t.Helper()
	status, data := mustSearchJSON(t, client, http.MethodGet,
		baseURL+"/v1/search?q="+q, nil)
	if status != http.StatusOK {
		t.Fatalf("GET search status = %d, want 200; body=%s", status, data)
	}
	var resp struct {
		Results []map[string]any `json:"results"`
	}
	decodeSearchBody(t, data, &resp)
	return resp.Results
}
