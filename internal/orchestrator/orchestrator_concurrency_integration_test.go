//go:build integration

package orchestrator

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/arnavsx3/luthen/internal/testutil"
)

func TestOrchestratorConcurrentIdempotencyAndActiveConflict(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	_, server := env.newOrchestrator(t, nil)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	userID := testutil.MustUUID(t).String()
	key := "concurrent-" + testutil.MustUUID(t).String()
	const firstWorkers = 6
	start := make(chan struct{})
	results := make(chan struct {
		status int
		body   []byte
		err    error
	}, firstWorkers)
	for i := 0; i < firstWorkers; i++ {
		go func() {
			<-start
			res, err := doJSONRequest(ctx, server.Client(), http.MethodPost, server.URL+"/v1/deletion-requests",
				map[string]string{"Idempotency-Key": key}, map[string]string{"user_id": userID})
			results <- struct {
				status int
				body   []byte
				err    error
			}{res.Status, res.Body, err}
		}()
	}
	close(start)
	var requestID string
	for i := 0; i < firstWorkers; i++ {
		res := <-results
		if res.err != nil {
			t.Fatalf("concurrent duplicate request: %v", res.err)
		}
		if res.status != http.StatusAccepted {
			t.Fatalf("concurrent duplicate status = %d, want 202; body=%s", res.status, res.body)
		}
		var created createResponse
		if err := json.Unmarshal(res.body, &created); err != nil {
			t.Fatalf("decode concurrent response: %v", err)
		}
		if requestID == "" {
			requestID = created.RequestID.String()
		} else if created.RequestID.String() != requestID {
			t.Fatalf("concurrent duplicate request IDs differ: %s vs %s", created.RequestID.String(), requestID)
		}
	}

	// Different keys for the same user race the partial unique active index.
	user2 := testutil.MustUUID(t).String()
	const secondWorkers = 5
	keys := make([]string, secondWorkers)
	for i := range keys {
		keys[i] = "active-" + testutil.MustUUID(t).String()
	}
	start2 := make(chan struct{})
	results2 := make(chan struct {
		status int
		body   []byte
		err    error
	}, secondWorkers)
	for i := 0; i < secondWorkers; i++ {
		key := keys[i]
		go func() {
			<-start2
			res, err := doJSONRequest(ctx, server.Client(), http.MethodPost, server.URL+"/v1/deletion-requests",
				map[string]string{"Idempotency-Key": key}, map[string]string{"user_id": user2})
			results2 <- struct {
				status int
				body   []byte
				err    error
			}{res.Status, res.Body, err}
		}()
	}
	close(start2)
	createdCount := 0
	conflictCount := 0
	var activeRequestID string
	for i := 0; i < secondWorkers; i++ {
		res := <-results2
		if res.err != nil {
			t.Fatalf("concurrent active request: %v", res.err)
		}
		switch res.status {
		case http.StatusAccepted:
			createdCount++
			var created createResponse
			if err := json.Unmarshal(res.body, &created); err != nil {
				t.Fatalf("decode created response: %v", err)
			}
			activeRequestID = created.RequestID.String()
		case http.StatusConflict:
			conflictCount++
			code, details := decodeErrorPayload(t, res.body)
			if code != "request_in_progress" {
				t.Fatalf("conflict code = %q, want request_in_progress", code)
			}
			if details["request_id"] == "" {
				t.Fatalf("conflict missing active request_id: %+v", details)
			}
		default:
			t.Fatalf("unexpected active-race status = %d; body=%s", res.status, res.body)
		}
	}
	if createdCount != 1 || conflictCount != secondWorkers-1 {
		t.Fatalf("active race results: created=%d conflicts=%d, want 1 and %d",
			createdCount, conflictCount, secondWorkers-1)
	}
	if activeRequestID == "" {
		t.Fatal("active race did not return a created request ID")
	}
}
