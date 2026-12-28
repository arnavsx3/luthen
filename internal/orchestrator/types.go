package orchestrator

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	RequestPending   = "pending"
	RequestRunning   = "running"
	RequestCompleted = "completed"
	RequestFailed    = "failed"

	StepPending = "pending"
	StepRunning = "running"
	StepDone    = "done"
	StepFailed  = "failed"
)

var (
	// ErrIdempotencyConflict means the idempotency key belongs to another user.
	ErrIdempotencyConflict = errors.New("idempotency key belongs to another user")
	// ErrRequestNotFound means no deletion request exists for the ID.
	ErrRequestNotFound = errors.New("deletion request not found")
	// ErrEvidenceNotReady means the request has no completed signed evidence yet.
	ErrEvidenceNotReady = errors.New("evidence is not ready")
	// ErrStepClaimLost means another worker took over the step lease.
	ErrStepClaimLost = errors.New("step claim lost")
	// ErrTombstoneEpochConflict means a retry returned a different epoch.
	ErrTombstoneEpochConflict = errors.New("tombstone epoch conflict")
)

// RequestInProgressError reports the active request that blocks a new one.
type RequestInProgressError struct {
	RequestID pgtype.UUID
}

func (e *RequestInProgressError) Error() string {
	return "user already has an active deletion request"
}

// Clock supplies the current time. Tests inject a controlled clock.
type Clock interface {
	Now() time.Time
}

// SystemClock uses wall-clock time.
type SystemClock struct{}

func (SystemClock) Now() time.Time { return time.Now() }

// Request carries the durable request fields a step handler needs.
type Request struct {
	RequestID      pgtype.UUID
	IdempotencyKey string
	UserID         pgtype.UUID
	TombstoneEpoch *int64
}

// StepFunc executes one idempotent orchestration step.
type StepFunc func(ctx context.Context, req Request) error

// EvidenceStepFunc executes an idempotent step that returns raw evidence
// envelope bytes to store atomically when the step is marked done.
type EvidenceStepFunc func(ctx context.Context, req Request) ([]byte, error)

// Step describes one ordered step in the saga. Exactly one of Run or
// RunEvidence must be set.
type Step struct {
	Name        string
	Position    int
	Run         StepFunc
	RunEvidence EvidenceStepFunc
}

// Hooks holds test-only callbacks. Production wiring leaves them nil.
type Hooks struct {
	// AfterStepEffect runs after a step's downstream effect succeeds and before
	// the step is marked done. It lets tests pause a worker and expire its lease.
	AfterStepEffect func(ctx context.Context, req Request, stepName string)
}

// StepError carries the retry classification and safe stored error message for
// a failed step.
type StepError struct {
	Retryable bool
	Message   string
}

func (e *StepError) Error() string {
	if e.Message == "" {
		return "step failed"
	}
	return e.Message
}

func int64Ptr(value pgtype.Int8) *int64 {
	if !value.Valid {
		return nil
	}
	v := value.Int64
	return &v
}

func textPtr(value pgtype.Text) *string {
	if !value.Valid {
		return nil
	}
	v := value.String
	return &v
}

func timePtr(value pgtype.Timestamptz) *time.Time {
	if !value.Valid {
		return nil
	}
	v := value.Time.UTC()
	return &v
}
