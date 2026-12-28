package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const (
	defaultMaxAttempts  = 5
	defaultRetryBase    = 200 * time.Millisecond
	defaultRetryMax     = 5 * time.Second
	defaultLease        = 30 * time.Second
	defaultPollInterval = 100 * time.Millisecond
	defaultHTTPTimeout  = 10 * time.Second
)

// Config wires the orchestrator's service endpoints, tuning, clock, and hooks.
type Config struct {
	IdentityURL   string
	ProfileURL    string
	OrdersURL     string
	SearchURL     string
	KeysURL       string
	VerifierURL   string
	MaxAttempts   int
	RetryBase     time.Duration
	RetryMax      time.Duration
	LeaseDuration time.Duration
	PollInterval  time.Duration
	HTTPClient    *http.Client
	Clock         Clock
	Hooks         Hooks
}

// Orchestrator owns the request API and the step worker.
type Orchestrator struct {
	store  *Store
	worker *Worker
	logger *slog.Logger
}

// New validates configuration and builds the currently registered step plan.
func New(pool *pgxpool.Pool, cfg Config, logger *slog.Logger) (*Orchestrator, error) {
	if pool == nil {
		return nil, errors.New("orchestrator: database pool is required")
	}
	if logger == nil {
		logger = slog.Default()
	}
	cfg.IdentityURL = strings.TrimRight(strings.TrimSpace(cfg.IdentityURL), "/")
	cfg.ProfileURL = strings.TrimRight(strings.TrimSpace(cfg.ProfileURL), "/")
	cfg.OrdersURL = strings.TrimRight(strings.TrimSpace(cfg.OrdersURL), "/")
	cfg.SearchURL = strings.TrimRight(strings.TrimSpace(cfg.SearchURL), "/")
	cfg.KeysURL = strings.TrimRight(strings.TrimSpace(cfg.KeysURL), "/")
	cfg.VerifierURL = strings.TrimRight(strings.TrimSpace(cfg.VerifierURL), "/")
	if cfg.IdentityURL == "" || cfg.ProfileURL == "" || cfg.OrdersURL == "" || cfg.SearchURL == "" || cfg.KeysURL == "" || cfg.VerifierURL == "" {
		return nil, errors.New("orchestrator: IdentityURL, ProfileURL, OrdersURL, SearchURL, KeysURL, and VerifierURL are required")
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{Timeout: defaultHTTPTimeout}
	}
	if cfg.MaxAttempts < 0 {
		return nil, errors.New("orchestrator: MaxAttempts must be positive")
	}
	if cfg.MaxAttempts == 0 {
		cfg.MaxAttempts = defaultMaxAttempts
	}
	var err error
	if cfg.RetryBase, err = positiveDuration("RetryBase", cfg.RetryBase, defaultRetryBase); err != nil {
		return nil, err
	}
	if cfg.RetryMax, err = positiveDuration("RetryMax", cfg.RetryMax, defaultRetryMax); err != nil {
		return nil, err
	}
	if cfg.LeaseDuration, err = positiveDuration("LeaseDuration", cfg.LeaseDuration, defaultLease); err != nil {
		return nil, err
	}
	if cfg.PollInterval, err = positiveDuration("PollInterval", cfg.PollInterval, defaultPollInterval); err != nil {
		return nil, err
	}
	if cfg.RetryMax < cfg.RetryBase {
		return nil, errors.New("orchestrator: RetryMax must be greater than or equal to RetryBase")
	}

	store := NewStore(pool)
	identity := &identityClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.IdentityURL,
		store:   store,
		clock:   cfg.Clock,
	}
	profile := &profileClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.ProfileURL,
	}
	orders := &ordersClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.OrdersURL,
	}
	search := &searchClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.SearchURL,
	}
	keys := &keysClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.KeysURL,
	}
	verifier := &verifierClient{
		http:    cfg.HTTPClient,
		baseURL: cfg.VerifierURL,
	}

	plan := []Step{
		{Name: "tombstone_identity", Position: 1, Run: identity.Tombstone},
		{Name: "fence_profile", Position: 2, Run: profile.Fence},
		{Name: "fence_orders", Position: 3, Run: orders.Fence},
		{Name: "fence_search", Position: 4, Run: search.Fence},
		{Name: "delete_profile", Position: 5, Run: profile.Erase},
		{Name: "anonymize_orders", Position: 6, Run: orders.Anonymize},
		{Name: "evict_search", Position: 7, Run: search.Evict},
		{Name: "revoke_keys", Position: 8, Run: keys.Revoke},
		{Name: "verify_and_sign", Position: 9, RunEvidence: verifier.Verify},
	}
	sort.Slice(plan, func(i, j int) bool { return plan[i].Position < plan[j].Position })
	steps := make(map[string]Step, len(plan))
	positions := make(map[int]struct{}, len(plan))
	for _, step := range plan {
		if step.Name == "" || step.Position <= 0 ||
			(step.Run == nil) == (step.RunEvidence == nil) {
			return nil, fmt.Errorf("orchestrator: invalid step %q", step.Name)
		}
		if _, exists := steps[step.Name]; exists {
			return nil, fmt.Errorf("orchestrator: duplicate step name %q", step.Name)
		}
		if _, exists := positions[step.Position]; exists {
			return nil, fmt.Errorf("orchestrator: duplicate step position %d", step.Position)
		}
		steps[step.Name] = step
		positions[step.Position] = struct{}{}
	}

	worker := &Worker{
		store:  store,
		clock:  cfg.Clock,
		config: cfg,
		logger: logger,
		steps:  steps,
		plan:   plan,
		hooks:  cfg.Hooks,
	}
	return &Orchestrator{store: store, worker: worker, logger: logger}, nil
}

func positiveDuration(name string, value, fallback time.Duration) (time.Duration, error) {
	if value < 0 {
		return 0, fmt.Errorf("orchestrator: %s must be positive", name)
	}
	if value == 0 {
		return fallback, nil
	}
	return value, nil
}

// Worker executes at-least-once steps with leases and retry backoff.
type Worker struct {
	store  *Store
	clock  Clock
	config Config
	logger *slog.Logger
	steps  map[string]Step
	plan   []Step
	hooks  Hooks
}

// Run processes runnable steps until ctx is canceled.
func (w *Worker) Run(ctx context.Context) error {
	for {
		if ctx.Err() != nil {
			return nil
		}
		didWork, err := w.RunOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			w.logger.Error("orchestrator worker iteration failed", "error", err)
		}
		if didWork && err == nil {
			continue
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(w.config.PollInterval):
		}
	}
}

// RunOnce claims and executes at most one runnable step.
func (w *Worker) RunOnce(ctx context.Context) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	now := w.clock.Now().UTC()
	claim, ok, err := w.store.ClaimNextStep(ctx, now, w.config.LeaseDuration)
	if err != nil {
		return false, err
	}
	if !ok {
		return false, nil
	}

	step, ok := w.steps[claim.StepName]
	if !ok {
		if err := w.handleFailure(ctx, claim, &StepError{
			Retryable: false,
			Message:   "unknown step " + sanitizeErrorMessage(claim.StepName),
		}); err != nil {
			return true, err
		}
		return true, nil
	}

	req := Request{
		RequestID:      claim.RequestID,
		IdempotencyKey: claim.IdempotencyKey,
		UserID:         claim.UserID,
		TombstoneEpoch: claim.TombstoneEpoch,
	}
	var evidenceBytes []byte
	var runErr error
	if step.RunEvidence != nil {
		evidenceBytes, runErr = step.RunEvidence(ctx, req)
		if runErr == nil && len(evidenceBytes) == 0 {
			runErr = &StepError{Retryable: false, Message: "empty evidence response"}
		}
	} else {
		runErr = step.Run(ctx, req)
	}
	if runErr != nil {
		if ctx.Err() != nil {
			// Leave the lease to expire so a restarted worker resumes the step.
			return true, ctx.Err()
		}
		if err := w.handleFailure(ctx, claim, runErr); err != nil {
			return true, err
		}
		return true, nil
	}

	if w.hooks.AfterStepEffect != nil {
		w.hooks.AfterStepEffect(ctx, req, claim.StepName)
	}
	if err := ctx.Err(); err != nil {
		return true, err
	}

	completed, err := w.store.MarkStepDone(ctx, claim, w.clock.Now().UTC(), evidenceBytes)
	if errors.Is(err, ErrStepClaimLost) {
		w.logger.Info("step completion skipped; claim was taken over",
			"request_id", claim.RequestID.String(),
			"step", claim.StepName,
			"attempt", claim.Attempts,
		)
		return true, nil
	}
	if err != nil {
		return true, err
	}
	if completed {
		w.logger.Info("deletion request completed",
			"request_id", claim.RequestID.String(),
		)
	}
	return true, nil
}

func (w *Worker) handleFailure(ctx context.Context, claim ClaimedStep, runErr error) error {
	retryable := true
	message := sanitizeErrorMessage(runErr.Error())
	var stepErr *StepError
	if errors.As(runErr, &stepErr) {
		retryable = stepErr.Retryable
		message = sanitizeErrorMessage(stepErr.Message)
	}
	if message == "" {
		message = "step failed"
	}

	now := w.clock.Now().UTC()
	terminal := !retryable || claim.Attempts >= w.config.MaxAttempts
	var err error
	if terminal {
		err = w.store.FailStep(ctx, claim, now, message)
	} else {
		nextAttempt := now.Add(retryDelay(claim.Attempts, w.config.RetryBase, w.config.RetryMax))
		err = w.store.RetryStep(ctx, claim, now, nextAttempt, message)
	}
	if errors.Is(err, ErrStepClaimLost) {
		w.logger.Info("step failure update skipped; claim was taken over",
			"request_id", claim.RequestID.String(),
			"step", claim.StepName,
			"attempt", claim.Attempts,
		)
		return nil
	}
	if err != nil {
		return err
	}
	w.logger.Warn("step attempt failed",
		"request_id", claim.RequestID.String(),
		"step", claim.StepName,
		"attempt", claim.Attempts,
		"retryable", retryable,
		"terminal", terminal,
		"error", message,
	)
	return nil
}

func retryDelay(attempt int, base, max time.Duration) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := base
	for i := 1; i < attempt; i++ {
		if delay >= max/2 {
			return max
		}
		delay *= 2
		if delay >= max {
			return max
		}
	}
	if delay > max {
		return max
	}
	return delay
}
