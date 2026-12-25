//go:build integration

package orchestrator

import (
	"context"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arnavsx3/luthen/internal/testutil"
)

type injectedTransport struct {
	base      http.RoundTripper
	mu        sync.Mutex
	remaining int
	suffix    string
	status    int
	body      string
}

func (f *injectedTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasSuffix(req.URL.Path, f.suffix) {
		f.mu.Lock()
		if f.remaining > 0 {
			f.remaining--
			status := f.status
			body := f.body
			f.mu.Unlock()
			return &http.Response{
				StatusCode: status,
				Status:     http.StatusText(status),
				Header:     make(http.Header),
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}
		f.mu.Unlock()
	}
	return f.base.RoundTrip(req)
}

func TestOrchestratorRetryBackoffWithControlledClock(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	transport := &injectedTransport{
		base:      http.DefaultTransport,
		remaining: 2,
		suffix:    "/internal/v1/tombstones",
		status:    http.StatusServiceUnavailable,
		body:      `{"error":{"code":"unavailable","message":"SECRET_PII_SHOULD_NOT_LEAK"}}`,
	}
	base := 200 * time.Millisecond
	orch, server := env.newOrchestrator(t, func(cfg *Config) {
		cfg.RetryBase = base
		cfg.RetryMax = time.Second
		cfg.HTTPClient = &http.Client{Transport: transport}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)
	seedProfile(t, env, userID)
	created := createTestRequest(t, server.Client(), ctx, server.URL,
		"retry-"+testutil.MustUUID(t).String(), userID)
	start := env.clock.Now()

	didWork, err := orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("first attempt = (%t, %v), want (true, nil)", didWork, err)
	}
	status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestRunning || status.Steps[0].Status != StepPending ||
		status.Steps[0].Attempts != 1 || status.Steps[0].LastError == nil {
		t.Fatalf("status after retryable failure = %+v", status)
	}
	if status.Steps[1].Status != StepPending || status.Steps[1].Attempts != 0 ||
		status.Steps[2].Status != StepPending || status.Steps[2].Attempts != 0 {
		t.Fatalf("later steps ran before step 1 completed: %+v", status.Steps)
	}
	if !strings.Contains(*status.Steps[0].LastError, "identity: unavailable") ||
		strings.Contains(*status.Steps[0].LastError, "SECRET") {
		t.Fatalf("stored step error = %q", *status.Steps[0].LastError)
	}
	if status.LastError == nil || strings.Contains(*status.LastError, "SECRET") {
		t.Fatalf("stored request error = %v", status.LastError)
	}
	var nextAttempt time.Time
	if err := env.orchPool.QueryRow(ctx, `
		SELECT next_attempt_at FROM deletion_steps
		WHERE request_id = $1 AND step_name = 'tombstone_identity'
	`, created.RequestID).Scan(&nextAttempt); err != nil {
		t.Fatalf("read next attempt: %v", err)
	}
	if !nextAttempt.Equal(start.Add(base)) {
		t.Fatalf("next_attempt_at = %s, want %s", nextAttempt.UTC(), start.Add(base))
	}

	// Not due yet: RunOnce does no work even at the same controlled time.
	didWork, err = orch.RunOnce(ctx)
	if err != nil || didWork {
		t.Fatalf("RunOnce before due = (%t, %v), want (false, nil)", didWork, err)
	}

	env.clock.Advance(base - time.Nanosecond)
	didWork, err = orch.RunOnce(ctx)
	if err != nil || didWork {
		t.Fatalf("RunOnce before due boundary = (%t, %v), want (false, nil)", didWork, err)
	}
	env.clock.Advance(time.Nanosecond)
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("second attempt = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Steps[0].Status != StepPending || status.Steps[0].Attempts != 2 {
		t.Fatalf("status after second failure = %+v", status.Steps[0])
	}
	if err := env.orchPool.QueryRow(ctx, `
		SELECT next_attempt_at FROM deletion_steps
		WHERE request_id = $1 AND step_name = 'tombstone_identity'
	`, created.RequestID).Scan(&nextAttempt); err != nil {
		t.Fatalf("read second next attempt: %v", err)
	}
	if !nextAttempt.Equal(start.Add(base + 2*base)) {
		t.Fatalf("second next_attempt_at = %s, want %s", nextAttempt.UTC(), start.Add(3*base))
	}

	env.clock.Advance(2 * base)
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("third attempt = (%t, %v), want (true, nil)", didWork, err)
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Steps[0].Status != StepDone || status.Steps[0].Attempts != 3 ||
		status.Steps[0].LastError != nil || status.TombstoneEpoch == nil || *status.TombstoneEpoch != 1 {
		t.Fatalf("status after retry success = %+v", status)
	}
	for i := 0; i < 2; i++ {
		didWork, err = orch.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("remaining step %d = (%t, %v), want (true, nil)", i, didWork, err)
		}
	}
	status = getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestCompleted {
		t.Fatalf("final status = %+v, want completed", status)
	}
}

func TestOrchestratorNonRetryableFailureFailsRequestImmediately(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	transport := &injectedTransport{
		base:      http.DefaultTransport,
		remaining: 1,
		suffix:    "/fence",
		status:    http.StatusConflict,
		body:      `{"error":{"code":"not_fenced","message":"SECRET_PII_SHOULD_NOT_LEAK"}}`,
	}
	orch, server := env.newOrchestrator(t, func(cfg *Config) {
		cfg.HTTPClient = &http.Client{Transport: transport}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)
	seedProfile(t, env, userID)
	created := createTestRequest(t, server.Client(), ctx, server.URL,
		"nonretry-"+testutil.MustUUID(t).String(), userID)

	didWork, err := orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("tombstone step = (%t, %v), want (true, nil)", didWork, err)
	}
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("fence step = (%t, %v), want (true, nil)", didWork, err)
	}
	status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestFailed || status.CompletedAt != nil || status.LastError == nil {
		t.Fatalf("failed status = %+v", status)
	}
	if !strings.Contains(*status.LastError, "profile: not_fenced") || strings.Contains(*status.LastError, "SECRET") {
		t.Fatalf("request last_error = %q", *status.LastError)
	}
	if status.Steps[1].Status != StepFailed || status.Steps[1].Attempts != 1 ||
		status.Steps[1].LastError == nil || !strings.Contains(*status.Steps[1].LastError, "not_fenced") {
		t.Fatalf("failed step = %+v", status.Steps[1])
	}
	if status.Steps[2].Status != StepPending {
		t.Fatalf("later step = %+v, want pending", status.Steps[2])
	}
	didWork, err = orch.RunOnce(ctx)
	if err != nil || didWork {
		t.Fatalf("RunOnce after terminal failure = (%t, %v), want (false, nil)", didWork, err)
	}

	var profileCount int64
	if err := env.profilePool.QueryRow(ctx, `SELECT count(*) FROM profiles WHERE user_id = $1`, userID).Scan(&profileCount); err != nil {
		t.Fatalf("count profile rows: %v", err)
	}
	if profileCount != 1 {
		t.Fatalf("profile rows after failed fence step = %d, want 1", profileCount)
	}
}

func TestOrchestratorMaxAttemptsTerminalFailure(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	transport := &injectedTransport{
		base:      http.DefaultTransport,
		remaining: 100,
		suffix:    "/internal/v1/tombstones",
		status:    http.StatusServiceUnavailable,
		body:      `{"error":{"code":"unavailable","message":"SECRET_PII_SHOULD_NOT_LEAK"}}`,
	}
	orch, server := env.newOrchestrator(t, func(cfg *Config) {
		cfg.MaxAttempts = 2
		cfg.RetryBase = 100 * time.Millisecond
		cfg.RetryMax = time.Second
		cfg.HTTPClient = &http.Client{Transport: transport}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)
	created := createTestRequest(t, server.Client(), ctx, server.URL,
		"maxattempts-"+testutil.MustUUID(t).String(), userID)

	didWork, err := orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("attempt 1 = (%t, %v), want (true, nil)", didWork, err)
	}
	env.clock.Advance(100 * time.Millisecond)
	didWork, err = orch.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("attempt 2 = (%t, %v), want (true, nil)", didWork, err)
	}
	status := getTestStatus(t, server.Client(), ctx, server.URL, created.RequestID.String())
	if status.Status != RequestFailed || status.LastError == nil || strings.Contains(*status.LastError, "SECRET") {
		t.Fatalf("terminal failure status = %+v", status)
	}
	if status.Steps[0].Status != StepFailed || status.Steps[0].Attempts != 2 ||
		status.Steps[0].LastError == nil || !strings.Contains(*status.Steps[0].LastError, "identity: unavailable") {
		t.Fatalf("terminal step = %+v", status.Steps[0])
	}
	env.clock.Advance(time.Second)
	didWork, err = orch.RunOnce(ctx)
	if err != nil || didWork {
		t.Fatalf("RunOnce after max attempts = (%t, %v), want (false, nil)", didWork, err)
	}
	var tombstones int64
	if err := env.identityPool.QueryRow(ctx, `SELECT count(*) FROM tombstones WHERE user_id = $1`, userID).Scan(&tombstones); err != nil {
		t.Fatalf("count tombstones: %v", err)
	}
	if tombstones != 0 {
		t.Fatalf("tombstones after failed attempts = %d, want 0", tombstones)
	}
}
