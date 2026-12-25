//go:build integration

package search

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	// Match the orchestrator test pattern: a far-future clock keeps the
	// Compose search worker (wall clock) from claiming test outbox rows while
	// the tests drive ProcessOnce directly.
	svc := NewService(source, index, testutil.DiscardLogger(),
		WithClock(func() time.Time { return searchTestClock }))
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

func TestSearchSourceFenceEraseOutboxAndAttestationHTTP(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	svc, server := newSearchTestService(t, sourcePool, indexPool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	doc1 := testutil.MustUUID(t)
	doc2 := testutil.MustUUID(t)
	internalPath := server.URL + "/internal/v1/users/" + userID.String()

	// Erase without a fence fails closed and creates no fence row.
	status, body := mustSearchJSON(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 1, "request_id": requestID.String()})
	assertSearchError(t, status, body, http.StatusConflict, "not_fenced")
	var fenceCount int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM user_fence WHERE user_id = $1
	`, userID).Scan(&fenceCount); err != nil {
		t.Fatalf("count source fence rows: %v", err)
	}
	if fenceCount != 0 {
		t.Fatalf("erase without fence created %d fence rows, want 0", fenceCount)
	}

	v1 := putSearchDocument(t, server.Client(), server.URL, userID, doc1,
		"Synthetic Alpha Note", "First synthetic body")
	if v1 != 1 {
		t.Fatalf("first document version = %d, want 1", v1)
	}
	v2 := putSearchDocument(t, server.Client(), server.URL, userID, doc1,
		"Synthetic Alpha Note", "Updated synthetic body")
	if v2 != 2 {
		t.Fatalf("second document version = %d, want 2", v2)
	}
	if got := putSearchDocument(t, server.Client(), server.URL, userID, doc2,
		"Synthetic Beta Note", "Second synthetic document"); got != 1 {
		t.Fatalf("second doc version = %d, want 1", got)
	}

	var sourceRows, upsertEvents int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM documents WHERE user_id = $1),
			(SELECT count(*) FROM outbox WHERE user_id = $1 AND op = 'upsert' AND epoch = 0)
	`, userID).Scan(&sourceRows, &upsertEvents); err != nil {
		t.Fatalf("read source state: %v", err)
	}
	if sourceRows != 2 || upsertEvents != 3 {
		t.Fatalf("source rows=%d upsert events=%d, want 2 and 3", sourceRows, upsertEvents)
	}

	// Pending upserts exist; attestation shows source docs and pending lag.
	if _, err := sourcePool.Exec(ctx, `
		UPDATE outbox
		SET created_at = $2::timestamptz - interval '2 seconds'
		WHERE user_id = $1 AND processed_at IS NULL
	`, userID, searchTestClock); err != nil {
		t.Fatalf("age pending outbox events: %v", err)
	}
	var pendingBefore int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1 AND processed_at IS NULL
	`, userID).Scan(&pendingBefore); err != nil {
		t.Fatalf("count pending outbox events: %v", err)
	}
	if pendingBefore != 3 {
		t.Fatalf("pending events before worker = %d, want 3", pendingBefore)
	}
	preAtt := searchAttestation(t, server.Client(), server.URL, userID)
	if preAtt.Service != "search" || preAtt.SourceResidualDocs != 2 ||
		preAtt.DerivedResidualDocs != 0 || preAtt.ResidualPII != 2 ||
		preAtt.OutboxPending != 3 || preAtt.IndexLagMS < 1000 || preAtt.CheckedAt == "" {
		t.Fatalf("pre-worker attestation = %+v", preAtt)
	}

	if processed := drainSearchOutbox(t, svc, ctx); processed != 3 {
		t.Fatalf("drained %d upsert events, want 3", processed)
	}
	postUpsertAtt := searchAttestation(t, server.Client(), server.URL, userID)
	if postUpsertAtt.SourceResidualDocs != 2 || postUpsertAtt.DerivedResidualDocs != 2 ||
		postUpsertAtt.ResidualPII != 4 || postUpsertAtt.OutboxPending != 0 ||
		postUpsertAtt.IndexLagMS != 0 {
		t.Fatalf("post-upsert attestation = %+v", postUpsertAtt)
	}

	// The derived index is searchable case-insensitively before eviction.
	results := querySearchDoc(t, server.Client(), server.URL, "ALPHA+note")
	found := false
	for _, result := range results {
		if result["user_id"] != userID.String() {
			continue
		}
		found = true
		if result["doc_id"] != doc1.String() {
			t.Fatalf("search result doc_id = %v, want %s", result["doc_id"], doc1)
		}
		if result["body"] != "Updated synthetic body" {
			t.Fatalf("search result body = %v, want updated body", result["body"])
		}
	}
	if !found {
		t.Fatalf("search results before eviction missing doc %s: %+v", doc1, results)
	}

	// Fence install is idempotent, and post-fence writes are rejected.
	installSearchFence(t, server.Client(), server.URL, userID, requestID, 1)
	installSearchFence(t, server.Client(), server.URL, userID, requestID, 1)
	var outboxBeforeBlocked int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1
	`, userID).Scan(&outboxBeforeBlocked); err != nil {
		t.Fatalf("count outbox before blocked write: %v", err)
	}
	status, body = mustSearchJSON(t, server.Client(), http.MethodPut,
		server.URL+"/v1/users/"+userID.String()+"/documents/"+doc1.String(),
		map[string]any{"title": "Blocked", "body": "Blocked"})
	assertSearchError(t, status, body, http.StatusConflict, "fenced")
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&sourceRows); err != nil {
		t.Fatalf("count source documents after blocked write: %v", err)
	}
	var outboxAfterBlocked int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1
	`, userID).Scan(&outboxAfterBlocked); err != nil {
		t.Fatalf("count outbox after blocked write: %v", err)
	}
	if sourceRows != 2 || outboxAfterBlocked != outboxBeforeBlocked {
		t.Fatalf("post-fence write mutated state: docs=%d outbox before=%d after=%d",
			sourceRows, outboxBeforeBlocked, outboxAfterBlocked)
	}

	// Wrong epoch is rejected without deleting source documents.
	status, body = mustSearchJSON(t, server.Client(), http.MethodPost, internalPath+"/erase",
		map[string]any{"epoch": 2, "request_id": requestID.String()})
	assertSearchError(t, status, body, http.StatusConflict, "epoch_mismatch")
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&sourceRows); err != nil {
		t.Fatalf("count source documents after wrong epoch: %v", err)
	}
	if sourceRows != 2 {
		t.Fatalf("wrong-epoch erase deleted documents: %d remain", sourceRows)
	}

	// First erase deletes source docs and enqueues exactly one evict event.
	erase := eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1)
	if erase.DeletedSourceDocs != 2 {
		t.Fatalf("first erase deleted %d source docs, want 2", erase.DeletedSourceDocs)
	}
	var evictEvents int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1 AND op = 'evict' AND epoch = 1
	`, userID).Scan(&evictEvents); err != nil {
		t.Fatalf("count evict events: %v", err)
	}
	if evictEvents != 1 {
		t.Fatalf("evict events after first erase = %d, want 1", evictEvents)
	}
	if again := eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1); again.DeletedSourceDocs != 0 {
		t.Fatalf("erase retry deleted %d source docs, want 0", again.DeletedSourceDocs)
	}
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1 AND op = 'evict' AND epoch = 1
	`, userID).Scan(&evictEvents); err != nil {
		t.Fatalf("count evict events after retry: %v", err)
	}
	if evictEvents != 1 {
		t.Fatalf("erase retry enqueued extra evict events: %d", evictEvents)
	}

	// Before the worker drains the evict event, derived docs and pending lag remain.
	preEvictAtt := searchAttestation(t, server.Client(), server.URL, userID)
	if preEvictAtt.SourceResidualDocs != 0 || preEvictAtt.DerivedResidualDocs != 2 ||
		preEvictAtt.ResidualPII != 2 || preEvictAtt.OutboxPending != 1 {
		t.Fatalf("pre-evict attestation = %+v", preEvictAtt)
	}
	if processed := drainSearchOutbox(t, svc, ctx); processed != 1 {
		t.Fatalf("drained %d evict events, want 1", processed)
	}
	finalAtt := searchAttestation(t, server.Client(), server.URL, userID)
	if finalAtt.SourceResidualDocs != 0 || finalAtt.DerivedResidualDocs != 0 ||
		finalAtt.ResidualPII != 0 || finalAtt.OutboxPending != 0 || finalAtt.IndexLagMS != 0 {
		t.Fatalf("final attestation = %+v, want all zero", finalAtt)
	}
	for _, result := range querySearchDoc(t, server.Client(), server.URL, "synthetic") {
		if result["user_id"] == userID.String() {
			t.Fatalf("search after eviction still returned evicted document: %+v", result)
		}
	}

	var derivedStatus string
	var derivedEpoch int64
	if err := indexPool.QueryRow(ctx, `
		SELECT status, epoch FROM derived_user_fence WHERE user_id = $1
	`, userID).Scan(&derivedStatus, &derivedEpoch); err != nil {
		t.Fatalf("read derived fence: %v", err)
	}
	if derivedStatus != "fenced" || derivedEpoch != 1 {
		t.Fatalf("derived fence = (%q, %d), want (fenced, 1)", derivedStatus, derivedEpoch)
	}
	var sourceStatus string
	var sourceEpoch int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT status, epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&sourceStatus, &sourceEpoch); err != nil {
		t.Fatalf("read source fence: %v", err)
	}
	if sourceStatus != "fenced" || sourceEpoch != 1 {
		t.Fatalf("source fence = (%q, %d), want (fenced, 1)", sourceStatus, sourceEpoch)
	}
}

func TestSearchOutboxEventsCarryMetadataOnly(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	svc, server := newSearchTestService(t, sourcePool, indexPool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)
	const (
		titleSentinel = "SENTINEL_TITLE_PII_4f9a"
		bodySentinel  = "SENTINEL_BODY_PII_8c2d"
	)
	putSearchDocument(t, server.Client(), server.URL, userID, docID, titleSentinel, bodySentinel)

	rows, err := sourcePool.Query(ctx, `
		SELECT row_to_json(o)::text
		FROM outbox o
		WHERE user_id = $1
	`, userID)
	if err != nil {
		t.Fatalf("read outbox rows: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var rowJSON string
		if err := rows.Scan(&rowJSON); err != nil {
			t.Fatalf("scan outbox row: %v", err)
		}
		count++
		if strings.Contains(rowJSON, titleSentinel) || strings.Contains(rowJSON, bodySentinel) {
			t.Fatalf("outbox row leaked document content: %s", rowJSON)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate outbox rows: %v", err)
	}
	if count != 1 {
		t.Fatalf("outbox rows = %d, want 1", count)
	}

	columnRows, err := sourcePool.Query(ctx, `
		SELECT column_name
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name = 'outbox'
		ORDER BY ordinal_position
	`)
	if err != nil {
		t.Fatalf("read outbox columns: %v", err)
	}
	defer columnRows.Close()
	var columns []string
	for columnRows.Next() {
		var column string
		if err := columnRows.Scan(&column); err != nil {
			t.Fatalf("scan outbox column: %v", err)
		}
		columns = append(columns, column)
	}
	if err := columnRows.Err(); err != nil {
		t.Fatalf("iterate outbox columns: %v", err)
	}
	wantColumns := map[string]bool{
		"id": true, "user_id": true, "doc_id": true, "op": true, "epoch": true,
		"created_at": true, "processed_at": true, "last_error": true,
	}
	if len(columns) != len(wantColumns) {
		t.Fatalf("outbox columns = %v, want exactly %d metadata columns", columns, len(wantColumns))
	}
	for _, column := range columns {
		if !wantColumns[column] {
			t.Fatalf("outbox has unexpected non-metadata column %q", column)
		}
	}

	if processed := drainSearchOutbox(t, svc, ctx); processed != 1 {
		t.Fatalf("drained %d events, want 1", processed)
	}
	var rowJSON string
	if err := sourcePool.QueryRow(ctx, `
		SELECT row_to_json(o)::text FROM outbox o WHERE user_id = $1
	`, userID).Scan(&rowJSON); err != nil {
		t.Fatalf("read processed outbox row: %v", err)
	}
	if strings.Contains(rowJSON, titleSentinel) || strings.Contains(rowJSON, bodySentinel) {
		t.Fatalf("processed outbox row leaked document content: %s", rowJSON)
	}
}

func TestHeldPreFenceSearchWriteBlocksFenceThenGetsErased(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)

	writeHeld := make(chan struct{})
	releaseWrite := make(chan struct{})
	var releaseOnce sync.Once
	release := func() {
		releaseOnce.Do(func() { close(releaseWrite) })
	}
	defer release()

	svc, server := newSearchTestService(t, sourcePool, indexPool, func(svc *Service) {
		svc.hooks.afterDocumentWrite = func(ctx context.Context, id pgtype.UUID) {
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
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	writeDone := make(chan searchHTTPResult, 1)
	go func() {
		status, body, err := doSearchJSON(server.Client(), http.MethodPut,
			server.URL+"/v1/users/"+userID.String()+"/documents/"+docID.String(),
			map[string]any{"title": "Held Note", "body": "Held synthetic body"})
		writeDone <- searchHTTPResult{status: status, body: body, err: err}
	}()

	select {
	case <-writeHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for pre-fence document write to acquire its fence lock")
	}

	fenceDone := make(chan searchHTTPResult, 1)
	go func() {
		status, body, err := doSearchJSON(server.Client(), http.MethodPost,
			server.URL+"/internal/v1/users/"+userID.String()+"/fence",
			map[string]any{"epoch": 1, "request_id": requestID.String()})
		fenceDone <- searchHTTPResult{status: status, body: body, err: err}
	}()

	testutil.WaitForFenceLockWait(t, sourcePool)
	select {
	case res := <-fenceDone:
		t.Fatalf("fence completed while pre-fence document write held lock: status=%d body=%s err=%v",
			res.status, res.body, res.err)
	default:
	}

	release()
	writeRes := <-writeDone
	if writeRes.err != nil || writeRes.status != http.StatusOK {
		t.Fatalf("held pre-fence write = (%d, %s, %v), want 200", writeRes.status, writeRes.body, writeRes.err)
	}
	fenceRes := <-fenceDone
	if fenceRes.err != nil || fenceRes.status != http.StatusOK {
		t.Fatalf("fence install = (%d, %s, %v), want 200", fenceRes.status, fenceRes.body, fenceRes.err)
	}

	// Post-fence write is rejected and leaves the pre-fence document untouched.
	status, body := mustSearchJSON(t, server.Client(), http.MethodPut,
		server.URL+"/v1/users/"+userID.String()+"/documents/"+docID.String(),
		map[string]any{"title": "Blocked", "body": "Blocked"})
	assertSearchError(t, status, body, http.StatusConflict, "fenced")

	erase := eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1)
	if erase.DeletedSourceDocs != 1 {
		t.Fatalf("erase deleted %d source docs, want 1 (held pre-fence write)", erase.DeletedSourceDocs)
	}
	preDrain := searchAttestation(t, server.Client(), server.URL, userID)
	if preDrain.SourceResidualDocs != 0 || preDrain.OutboxPending != 2 {
		t.Fatalf("pre-drain attestation = %+v, want source 0 pending 2", preDrain)
	}
	drainSearchOutbox(t, svc, ctx)
	final := searchAttestation(t, server.Client(), server.URL, userID)
	if final.ResidualPII != 0 || final.SourceResidualDocs != 0 ||
		final.DerivedResidualDocs != 0 || final.OutboxPending != 0 {
		t.Fatalf("final attestation = %+v, want all zero", final)
	}
}

func TestSearchStaleUpsertPausedThenEvictIsDropped(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)

	paused := make(chan struct{})
	release := make(chan struct{})
	var pausedOnce sync.Once
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	svc, server := newSearchTestService(t, sourcePool, indexPool, func(svc *Service) {
		svc.hooks.beforeIndexApply = func(ctx context.Context, event OutboxEvent) {
			if event.UserID != userID || event.Op != "upsert" {
				return
			}
			pausedOnce.Do(func() { close(paused) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	putSearchDocument(t, server.Client(), server.URL, userID, docID,
		"Synthetic Stale Note", "Stale body sentinel")
	installSearchFence(t, server.Client(), server.URL, userID, requestID, 1)

	type result struct {
		didWork bool
		err     error
	}
	workerDone := make(chan result, 1)
	go func() {
		didWork, err := svc.ProcessOnce(context.Background())
		workerDone <- result{didWork: didWork, err: err}
	}()

	select {
	case <-paused:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for worker to pause before index apply")
	}

	// Erase the source while the stalled worker still holds the upsert claim.
	erase := eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1)
	if erase.DeletedSourceDocs != 1 {
		t.Fatalf("erase deleted %d source docs, want 1", erase.DeletedSourceDocs)
	}

	// Another worker evicts the user in the index DB while the upsert is paused.
	if err := svc.ApplyEvict(ctx, userID, 1); err != nil {
		t.Fatalf("ApplyEvict: %v", err)
	}
	var docs int64
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&docs); err != nil {
		t.Fatalf("count derived docs after evict: %v", err)
	}
	if docs != 0 {
		t.Fatalf("derived docs after evict = %d, want 0", docs)
	}

	releaseFn()
	select {
	case res := <-workerDone:
		if res.err != nil || !res.didWork {
			t.Fatalf("paused upsert result = (%t, %v), want (true, nil)", res.didWork, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for paused upsert to resume")
	}

	// The resumed upsert must be dropped by derived_user_fence.
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&docs); err != nil {
		t.Fatalf("count derived docs after resumed upsert: %v", err)
	}
	if docs != 0 {
		t.Fatalf("resumed stale upsert resurrected %d derived docs", docs)
	}

	// The evict event is still pending and drains idempotently.
	if processed := drainSearchOutbox(t, svc, ctx); processed != 1 {
		t.Fatalf("drained %d evict events, want 1", processed)
	}
	final := searchAttestation(t, server.Client(), server.URL, userID)
	if final.ResidualPII != 0 || final.SourceResidualDocs != 0 ||
		final.DerivedResidualDocs != 0 || final.OutboxPending != 0 {
		t.Fatalf("final attestation = %+v, want all zero", final)
	}
}

func TestSearchDelayedStaleUpsertAfterEvictionDoesNotResurrect(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	svc, server := newSearchTestService(t, sourcePool, indexPool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)

	putSearchDocument(t, server.Client(), server.URL, userID, docID,
		"Synthetic Note", "Synthetic body")
	drainSearchOutbox(t, svc, ctx)
	installSearchFence(t, server.Client(), server.URL, userID, requestID, 1)
	eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1)
	drainSearchOutbox(t, svc, ctx)

	// Simulate an old pre-fence source document + upsert event delivered after
	// eviction (the service's write path is fenced; this drives the worker path
	// that must drop stale out-of-order events in the index DB).
	if _, err := sourcePool.Exec(ctx, `
		INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
		VALUES ($1, $2, 'Delayed stale title', 'Delayed stale body', 1, now())
	`, userID, docID); err != nil {
		t.Fatalf("insert stale source document fixture: %v", err)
	}
	if _, err := sourcePool.Exec(ctx, `
		INSERT INTO outbox (user_id, doc_id, op, epoch)
		VALUES ($1, $2, 'upsert', 0)
	`, userID, docID); err != nil {
		t.Fatalf("insert stale outbox event fixture: %v", err)
	}
	if processed := drainSearchOutbox(t, svc, ctx); processed != 1 {
		t.Fatalf("drained %d stale events, want 1", processed)
	}
	var docs int64
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&docs); err != nil {
		t.Fatalf("count derived docs after stale event: %v", err)
	}
	if docs != 0 {
		t.Fatalf("delayed stale upsert resurrected %d derived docs", docs)
	}
	var pending int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox WHERE user_id = $1 AND processed_at IS NULL
	`, userID).Scan(&pending); err != nil {
		t.Fatalf("count pending outbox after stale event: %v", err)
	}
	if pending != 0 {
		t.Fatalf("pending outbox events after stale event = %d, want 0", pending)
	}

	// Calling the index upsert handler directly with an old epoch is also dropped.
	applied, err := svc.ApplyUpsert(ctx, IndexUpsertInput{
		UserID:    userID,
		DocID:     docID,
		Title:     "Direct stale title",
		Body:      "Direct stale body",
		Version:   5,
		UpdatedAt: time.Now().UTC(),
		Epoch:     0,
	})
	if err != nil {
		t.Fatalf("ApplyUpsert stale: %v", err)
	}
	if applied {
		t.Fatal("ApplyUpsert applied stale event after eviction")
	}
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&docs); err != nil {
		t.Fatalf("count derived docs after direct stale upsert: %v", err)
	}
	if docs != 0 {
		t.Fatalf("direct stale upsert wrote %d derived docs", docs)
	}
}

func TestSearchIndexUpsertVersionGuard(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	svc, _ := newSearchTestService(t, sourcePool, indexPool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)
	now := time.Now().UTC()

	applied, err := svc.ApplyUpsert(ctx, IndexUpsertInput{
		UserID: userID, DocID: docID, Title: "Version Two", Body: "Body two",
		Version: 2, UpdatedAt: now, Epoch: 0,
	})
	if err != nil || !applied {
		t.Fatalf("ApplyUpsert v2 = (%t, %v), want (true, nil)", applied, err)
	}
	applied, err = svc.ApplyUpsert(ctx, IndexUpsertInput{
		UserID: userID, DocID: docID, Title: "Version One", Body: "Body one",
		Version: 1, UpdatedAt: now, Epoch: 0,
	})
	if err != nil || applied {
		t.Fatalf("ApplyUpsert v1 = (%t, %v), want (false, nil)", applied, err)
	}
	var title string
	var version int64
	if err := indexPool.QueryRow(ctx, `
		SELECT title, version FROM documents WHERE user_id = $1 AND doc_id = $2
	`, userID, docID).Scan(&title, &version); err != nil {
		t.Fatalf("read derived document: %v", err)
	}
	if title != "Version Two" || version != 2 {
		t.Fatalf("derived doc = (%q, %d), want (Version Two, 2)", title, version)
	}
	applied, err = svc.ApplyUpsert(ctx, IndexUpsertInput{
		UserID: userID, DocID: docID, Title: "Version Two B", Body: "Body two b",
		Version: 2, UpdatedAt: now.Add(time.Second), Epoch: 0,
	})
	if err != nil || !applied {
		t.Fatalf("ApplyUpsert same version = (%t, %v), want (true, nil)", applied, err)
	}
	if err := indexPool.QueryRow(ctx, `
		SELECT title, version FROM documents WHERE user_id = $1 AND doc_id = $2
	`, userID, docID).Scan(&title, &version); err != nil {
		t.Fatalf("read updated derived document: %v", err)
	}
	if title != "Version Two B" || version != 2 {
		t.Fatalf("derived doc = (%q, %d), want (Version Two B, 2)", title, version)
	}
}

func TestSearchWorkerRedeliveryAfterIndexCommitIsIdempotent(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	svc, server := newSearchTestService(t, sourcePool, indexPool, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t)
	requestID := testutil.MustUUID(t)
	doc1 := testutil.MustUUID(t)
	doc2 := testutil.MustUUID(t)
	putSearchDocument(t, server.Client(), server.URL, userID, doc1,
		"Synthetic Note One", "Body one")
	putSearchDocument(t, server.Client(), server.URL, userID, doc2,
		"Synthetic Note Two", "Body two")

	// Fail once after the index transaction commits and before the source
	// outbox row is marked processed: the event is re-delivered.
	failOnce := true
	svc.hooks.afterIndexApply = func(ctx context.Context, event OutboxEvent) error {
		if event.UserID == userID && failOnce {
			failOnce = false
			return errors.New("injected failure after index commit")
		}
		return nil
	}
	didWork, err := svc.ProcessOnce(ctx)
	if err == nil || !didWork {
		t.Fatalf("first ProcessOnce = (%t, %v), want (true, error)", didWork, err)
	}
	var pending, processed int64
	var lastError *string
	if err := sourcePool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE processed_at IS NULL),
			count(*) FILTER (WHERE processed_at IS NOT NULL),
			max(last_error)
		FROM outbox
		WHERE user_id = $1
	`, userID).Scan(&pending, &processed, &lastError); err != nil {
		t.Fatalf("read outbox after injected failure: %v", err)
	}
	if pending != 2 || processed != 0 || lastError == nil || *lastError == "" {
		t.Fatalf("outbox after injected failure: pending=%d processed=%d last_error=%v", pending, processed, lastError)
	}
	var derived int64
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&derived); err != nil {
		t.Fatalf("count derived docs after index commit: %v", err)
	}
	if derived != 1 {
		t.Fatalf("derived docs after commit-before-mark failure = %d, want 1", derived)
	}

	svc.hooks.afterIndexApply = nil
	if processedCount := drainSearchOutbox(t, svc, ctx); processedCount != 2 {
		t.Fatalf("redelivery drained %d events, want 2", processedCount)
	}
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&derived); err != nil {
		t.Fatalf("count derived docs after redelivery: %v", err)
	}
	if derived != 2 {
		t.Fatalf("derived docs after redelivery = %d, want 2", derived)
	}
	if err := sourcePool.QueryRow(ctx, `
		SELECT
			count(*) FILTER (WHERE processed_at IS NULL),
			count(*) FILTER (WHERE processed_at IS NOT NULL)
		FROM outbox WHERE user_id = $1
	`, userID).Scan(&pending, &processed); err != nil {
		t.Fatalf("read outbox after redelivery: %v", err)
	}
	if pending != 0 || processed != 2 {
		t.Fatalf("outbox after redelivery: pending=%d processed=%d, want 0 and 2", pending, processed)
	}

	// Evict redelivery: index commit succeeds, source marking fails, retry is harmless.
	installSearchFence(t, server.Client(), server.URL, userID, requestID, 1)
	eraseSearchUser(t, server.Client(), server.URL, userID, requestID, 1)
	failOnce = true
	svc.hooks.afterIndexApply = func(ctx context.Context, event OutboxEvent) error {
		if event.UserID == userID && event.Op == "evict" && failOnce {
			failOnce = false
			return errors.New("injected evict failure after index commit")
		}
		return nil
	}
	didWork, err = svc.ProcessOnce(ctx)
	if err == nil || !didWork {
		t.Fatalf("evict ProcessOnce = (%t, %v), want (true, error)", didWork, err)
	}
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&derived); err != nil {
		t.Fatalf("count derived docs after evict commit: %v", err)
	}
	if derived != 0 {
		t.Fatalf("derived docs after evict index commit = %d, want 0", derived)
	}
	var eventPending int64
	if err := sourcePool.QueryRow(ctx, `
		SELECT count(*) FROM outbox
		WHERE user_id = $1 AND op = 'evict' AND processed_at IS NULL
	`, userID).Scan(&eventPending); err != nil {
		t.Fatalf("count pending evict after injected failure: %v", err)
	}
	if eventPending != 1 {
		t.Fatalf("pending evict events after injected failure = %d, want 1", eventPending)
	}

	svc.hooks.afterIndexApply = nil
	if processedCount := drainSearchOutbox(t, svc, ctx); processedCount != 1 {
		t.Fatalf("evict redelivery drained %d events, want 1", processedCount)
	}
	final := searchAttestation(t, server.Client(), server.URL, userID)
	if final.ResidualPII != 0 || final.SourceResidualDocs != 0 ||
		final.DerivedResidualDocs != 0 || final.OutboxPending != 0 {
		t.Fatalf("final attestation = %+v, want all zero", final)
	}
	var derivedStatus string
	var derivedEpoch int64
	if err := indexPool.QueryRow(ctx, `
		SELECT status, epoch FROM derived_user_fence WHERE user_id = $1
	`, userID).Scan(&derivedStatus, &derivedEpoch); err != nil {
		t.Fatalf("read derived fence after redelivery: %v", err)
	}
	if derivedStatus != "fenced" || derivedEpoch != 1 {
		t.Fatalf("derived fence after redelivery = (%q, %d), want (fenced, 1)", derivedStatus, derivedEpoch)
	}
}

func TestSearchDerivedFenceLockSerializesUpsertAndEvict(t *testing.T) {
	sourcePool, indexPool := openSearchTestPools(t)
	userID := testutil.MustUUID(t)
	docID := testutil.MustUUID(t)

	lockHeld := make(chan struct{})
	release := make(chan struct{})
	var heldOnce sync.Once
	var releaseOnce sync.Once
	releaseFn := func() { releaseOnce.Do(func() { close(release) }) }
	defer releaseFn()

	svc, _ := newSearchTestService(t, sourcePool, indexPool, func(svc *Service) {
		svc.hooks.afterIndexFenceLock = func(ctx context.Context, id pgtype.UUID) {
			if id != userID {
				return
			}
			heldOnce.Do(func() { close(lockHeld) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	type result struct {
		applied bool
		err     error
	}
	upsertDone := make(chan result, 1)
	go func() {
		applied, err := svc.ApplyUpsert(context.Background(), IndexUpsertInput{
			UserID:    userID,
			DocID:     docID,
			Title:     "Synthetic Lock Note",
			Body:      "Synthetic lock body",
			Version:   1,
			UpdatedAt: time.Now().UTC(),
			Epoch:     0,
		})
		upsertDone <- result{applied: applied, err: err}
	}()

	select {
	case <-lockHeld:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for upsert to hold derived fence FOR SHARE")
	}

	evictDone := make(chan error, 1)
	go func() {
		evictDone <- svc.ApplyEvict(context.Background(), userID, 1)
	}()
	testutil.WaitForFenceLockWait(t, indexPool)
	select {
	case err := <-evictDone:
		t.Fatalf("evict completed while upsert held derived fence lock: %v", err)
	default:
	}

	releaseFn()
	select {
	case res := <-upsertDone:
		if res.err != nil || !res.applied {
			t.Fatalf("paused upsert = (%t, %v), want (true, nil)", res.applied, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for paused upsert to finish")
	}
	select {
	case err := <-evictDone:
		if err != nil {
			t.Fatalf("ApplyEvict: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for eviction after upsert released lock")
	}

	// The upsert committed before eviction, then eviction deleted its document.
	var docs int64
	if err := indexPool.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&docs); err != nil {
		t.Fatalf("count derived docs after serialized evict: %v", err)
	}
	if docs != 0 {
		t.Fatalf("derived docs after serialized evict = %d, want 0", docs)
	}
	var status string
	var epoch int64
	if err := indexPool.QueryRow(ctx, `
		SELECT status, epoch FROM derived_user_fence WHERE user_id = $1
	`, userID).Scan(&status, &epoch); err != nil {
		t.Fatalf("read derived fence: %v", err)
	}
	if status != "fenced" || epoch != 1 {
		t.Fatalf("derived fence = (%q, %d), want (fenced, 1)", status, epoch)
	}
}
