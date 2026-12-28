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

	"github.com/jackc/pgx/v5/pgtype"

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
	for i := 0; i < 6; i++ {
		didWork, err = orch.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("remaining step %d = (%t, %v), want (true, nil)", i, didWork, err)
		}
	}
	drainSearchOutbox(t, env, ctx)
	for i := 0; i < 2; i++ {
		didWork, err = orch.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("final step %d = (%t, %v), want (true, nil)", i, didWork, err)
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
	for i := 2; i < len(status.Steps); i++ {
		if status.Steps[i].Status != StepPending {
			t.Fatalf("later step %d = %+v, want pending", i, status.Steps[i])
		}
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

func TestOrchestratorLeaseExpiryResumesWithoutDuplicateEffects(t *testing.T) {
	env := newOrchestratorTestEnv(t)
	effectReached := make(chan struct{})
	release := make(chan struct{})
	var effectOnce sync.Once
	var releaseOnce sync.Once
	releaseEffect := func() {
		releaseOnce.Do(func() { close(release) })
	}
	t.Cleanup(releaseEffect)

	orchA, serverA := env.newOrchestrator(t, func(cfg *Config) {
		cfg.LeaseDuration = 30 * time.Second
		cfg.Hooks.AfterStepEffect = func(ctx context.Context, req Request, stepName string) {
			if stepName != "tombstone_identity" {
				return
			}
			effectOnce.Do(func() { close(effectReached) })
			select {
			case <-release:
			case <-ctx.Done():
			}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	userID := testutil.MustUUID(t)
	seedProfile(t, env, userID)
	seedSession(t, env, userID)
	created := createTestRequest(t, serverA.Client(), ctx, serverA.URL,
		"lease-"+testutil.MustUUID(t).String(), userID)
	t0 := env.clock.Now()

	type runResult struct {
		didWork bool
		err     error
	}
	resultA := make(chan runResult, 1)
	go func() {
		didWork, err := orchA.RunOnce(context.Background())
		resultA <- runResult{didWork: didWork, err: err}
	}()

	select {
	case <-effectReached:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for first worker to pause after tombstone effect")
	}

	var stepStatus string
	var attempts int
	var leaseUntil pgtype.Timestamptz
	if err := env.orchPool.QueryRow(ctx, `
		SELECT status, attempts, lease_until
		FROM deletion_steps
		WHERE request_id = $1 AND step_name = 'tombstone_identity'
	`, created.RequestID).Scan(&stepStatus, &attempts, &leaseUntil); err != nil {
		t.Fatalf("read in-flight step: %v", err)
	}
	if stepStatus != StepRunning || attempts != 1 || !leaseUntil.Valid ||
		!leaseUntil.Time.Equal(t0.Add(30*time.Second)) {
		t.Fatalf("in-flight step = (%s, %d, %v), want running attempt 1 lease %s",
			stepStatus, attempts, leaseUntil, t0.Add(30*time.Second))
	}
	var tombstones int64
	if err := env.identityPool.QueryRow(ctx, `
		SELECT count(*) FROM tombstones WHERE user_id = $1
	`, userID).Scan(&tombstones); err != nil {
		t.Fatalf("count tombstones after effect: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("tombstones after paused effect = %d, want 1", tombstones)
	}

	// Expire the lease and start a second worker sharing the same durable state.
	env.clock.Advance(31 * time.Second)
	orchB, _ := env.newOrchestrator(t, nil)
	didWork, err := orchB.RunOnce(ctx)
	if err != nil || !didWork {
		t.Fatalf("second worker reclaim = (%t, %v), want (true, nil)", didWork, err)
	}
	if err := env.identityPool.QueryRow(ctx, `
		SELECT count(*) FROM tombstones WHERE user_id = $1
	`, userID).Scan(&tombstones); err != nil {
		t.Fatalf("count tombstones after retry: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("tombstones after retry = %d, want 1 (idempotent tombstone)", tombstones)
	}
	for i := 0; i < 6; i++ {
		didWork, err = orchB.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("second worker remaining step %d = (%t, %v), want (true, nil)", i, didWork, err)
		}
	}
	drainSearchOutbox(t, env, ctx)
	for i := 0; i < 2; i++ {
		didWork, err = orchB.RunOnce(ctx)
		if err != nil || !didWork {
			t.Fatalf("second worker final step %d = (%t, %v), want (true, nil)", i, didWork, err)
		}
	}

	completed := getTestStatus(t, serverA.Client(), ctx, serverA.URL, created.RequestID.String())
	if completed.Status != RequestCompleted || completed.TombstoneEpoch == nil ||
		*completed.TombstoneEpoch != 1 || completed.CompletedAt == nil {
		t.Fatalf("completed status = %+v", completed)
	}
	if len(completed.Steps) != 9 {
		t.Fatalf("completed steps = %+v, want 9 steps", completed.Steps)
	}
	for i, step := range completed.Steps {
		wantAttempts := 1
		if i == 0 {
			wantAttempts = 2
		}
		if step.Status != StepDone || step.Attempts != wantAttempts {
			t.Fatalf("completed step %d = %+v, want done attempts %d", i, step, wantAttempts)
		}
	}

	var profileRows int64
	if err := env.profilePool.QueryRow(ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, userID).Scan(&profileRows); err != nil {
		t.Fatalf("count profiles: %v", err)
	}
	if profileRows != 0 {
		t.Fatalf("profile rows after erase = %d, want 0", profileRows)
	}
	var activeSessions int64
	if err := env.identityPool.QueryRow(ctx, `
		SELECT count(*) FROM sessions WHERE user_id = $1 AND revoked_at IS NULL
	`, userID).Scan(&activeSessions); err != nil {
		t.Fatalf("count active sessions: %v", err)
	}
	if activeSessions != 0 {
		t.Fatalf("active sessions = %d, want 0", activeSessions)
	}

	// Release the stale first worker. Its completion update must lose to the
	// newer attempt and must not duplicate or alter any effect.
	releaseEffect()
	select {
	case res := <-resultA:
		if res.err != nil || !res.didWork {
			t.Fatalf("stale worker result = (%t, %v), want (true, nil)", res.didWork, res.err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for stale worker to finish")
	}

	after := getTestStatus(t, serverA.Client(), ctx, serverA.URL, created.RequestID.String())
	if after.Status != RequestCompleted || after.CompletedAt == nil || len(after.Steps) != 9 {
		t.Fatalf("status after stale worker released = %+v", after)
	}
	for i, step := range after.Steps {
		wantAttempts := 1
		if i == 0 {
			wantAttempts = 2
		}
		if step.Status != StepDone || step.Attempts != wantAttempts {
			t.Fatalf("step %d after stale worker released = %+v, want attempts %d", i, step, wantAttempts)
		}
	}
	if err := env.identityPool.QueryRow(ctx, `
		SELECT count(*) FROM tombstones WHERE user_id = $1
	`, userID).Scan(&tombstones); err != nil {
		t.Fatalf("count tombstones after stale release: %v", err)
	}
	if tombstones != 1 {
		t.Fatalf("tombstones after stale release = %d, want 1", tombstones)
	}
	if err := env.profilePool.QueryRow(ctx, `
		SELECT count(*) FROM profiles WHERE user_id = $1
	`, userID).Scan(&profileRows); err != nil {
		t.Fatalf("count profiles after stale release: %v", err)
	}
	if profileRows != 0 {
		t.Fatalf("profile rows after stale release = %d, want 0", profileRows)
	}
}
