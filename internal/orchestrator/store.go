package orchestrator

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
)

// Store owns all orchestrator database operations.
type Store struct {
	pool *pgxpool.Pool
}

func NewStore(pool *pgxpool.Pool) *Store {
	return &Store{pool: pool}
}

// CreateResult is returned when a request is created or replayed by idempotency key.
type CreateResult struct {
	RequestID pgtype.UUID
	Status    string
}

// RequestView is the durable request and its ordered steps for status reads.
type RequestView struct {
	RequestID         pgtype.UUID
	UserID            pgtype.UUID
	Status            string
	TombstoneEpoch    *int64
	LastError         *string
	CreatedAt         time.Time
	UpdatedAt         time.Time
	CompletedAt       *time.Time
	Steps             []StepView
	EvidenceAvailable bool
}

// StepView is one step row exposed by the status endpoint.
type StepView struct {
	Name      string
	Position  int
	Status    string
	Attempts  int
	LastError *string
}

// ClaimedStep is a step whose lease this worker owns at a specific attempt.
type ClaimedStep struct {
	RequestID      pgtype.UUID
	UserID         pgtype.UUID
	IdempotencyKey string
	TombstoneEpoch *int64
	StepName       string
	Position       int
	Attempts       int
	LeaseUntil     time.Time
}

func (s *Store) begin(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// CreateRequest persists the request and all currently registered steps in one
// transaction. Duplicate keys and active requests are resolved by returning the
// existing request or a typed conflict.
func (s *Store) CreateRequest(ctx context.Context, key string, userID pgtype.UUID, plan []Step, now time.Time) (CreateResult, error) {
	for attempt := 0; attempt < 3; attempt++ {
		requestID, err := api.NewUUID()
		if err != nil {
			return CreateResult{}, err
		}
		result, err := s.createRequestOnce(ctx, requestID, key, userID, plan, now)
		if err == nil {
			return result, nil
		}
		if !isUniqueViolation(err) {
			return CreateResult{}, err
		}
		result, resolveErr := s.resolveExisting(ctx, key, userID)
		if resolveErr == nil {
			return result, nil
		}
		if !errors.Is(resolveErr, pgx.ErrNoRows) {
			return CreateResult{}, resolveErr
		}
		// The conflicting transaction rolled back; retry with a new request ID.
	}
	return CreateResult{}, errors.New("create deletion request: repeated unique conflicts")
}

func (s *Store) createRequestOnce(ctx context.Context, requestID pgtype.UUID, key string, userID pgtype.UUID, plan []Step, now time.Time) (CreateResult, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return CreateResult{}, fmt.Errorf("begin create request: %w", err)
	}
	defer tx.Rollback(ctx)

	var existingID, existingUser pgtype.UUID
	var existingStatus string
	err = tx.QueryRow(ctx, `
		SELECT request_id, user_id, status
		FROM deletion_requests
		WHERE idempotency_key = $1
	`, key).Scan(&existingID, &existingUser, &existingStatus)
	switch {
	case err == nil:
		if existingUser != userID {
			return CreateResult{}, ErrIdempotencyConflict
		}
		return CreateResult{RequestID: existingID, Status: existingStatus}, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return CreateResult{}, fmt.Errorf("lookup idempotency key: %w", err)
	}

	err = tx.QueryRow(ctx, `
		SELECT request_id
		FROM deletion_requests
		WHERE user_id = $1 AND status IN ('pending', 'running')
	`, userID).Scan(&existingID)
	switch {
	case err == nil:
		return CreateResult{}, &RequestInProgressError{RequestID: existingID}
	case !errors.Is(err, pgx.ErrNoRows):
		return CreateResult{}, fmt.Errorf("lookup active request: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO deletion_requests
			(request_id, idempotency_key, user_id, status, created_at, updated_at)
		VALUES ($1, $2, $3, 'pending', $4, $4)
	`, requestID, key, userID, now); err != nil {
		return CreateResult{}, fmt.Errorf("insert deletion request: %w", err)
	}
	for _, step := range plan {
		if _, err := tx.Exec(ctx, `
			INSERT INTO deletion_steps
				(request_id, step_name, position, status, next_attempt_at)
			VALUES ($1, $2, $3, 'pending', $4)
		`, requestID, step.Name, step.Position, now); err != nil {
			return CreateResult{}, fmt.Errorf("insert deletion step %s: %w", step.Name, err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return CreateResult{}, fmt.Errorf("commit create request: %w", err)
	}
	return CreateResult{RequestID: requestID, Status: RequestPending}, nil
}

func (s *Store) resolveExisting(ctx context.Context, key string, userID pgtype.UUID) (CreateResult, error) {
	var result CreateResult
	var existingUser pgtype.UUID
	err := s.pool.QueryRow(ctx, `
		SELECT request_id, user_id, status
		FROM deletion_requests
		WHERE idempotency_key = $1
	`, key).Scan(&result.RequestID, &existingUser, &result.Status)
	switch {
	case err == nil:
		if existingUser != userID {
			return CreateResult{}, ErrIdempotencyConflict
		}
		return result, nil
	case !errors.Is(err, pgx.ErrNoRows):
		return CreateResult{}, fmt.Errorf("resolve idempotency key: %w", err)
	}

	var activeID pgtype.UUID
	err = s.pool.QueryRow(ctx, `
		SELECT request_id
		FROM deletion_requests
		WHERE user_id = $1 AND status IN ('pending', 'running')
	`, userID).Scan(&activeID)
	switch {
	case err == nil:
		return CreateResult{}, &RequestInProgressError{RequestID: activeID}
	case errors.Is(err, pgx.ErrNoRows):
		return CreateResult{}, pgx.ErrNoRows
	default:
		return CreateResult{}, fmt.Errorf("resolve active request: %w", err)
	}
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// GetRequest returns one request, its steps in position order, and whether
// stored evidence exists.
func (s *Store) GetRequest(ctx context.Context, requestID pgtype.UUID) (RequestView, error) {
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return RequestView{}, fmt.Errorf("begin request read: %w", err)
	}
	defer tx.Rollback(ctx)

	var view RequestView
	var epoch pgtype.Int8
	var lastErr pgtype.Text
	var completedAt pgtype.Timestamptz
	err = tx.QueryRow(ctx, `
		SELECT r.request_id, r.user_id, r.status, r.tombstone_epoch, r.last_error,
		       r.created_at, r.updated_at, r.completed_at,
		       EXISTS (SELECT 1 FROM evidence_reports e WHERE e.request_id = r.request_id)
		FROM deletion_requests r
		WHERE r.request_id = $1
	`, requestID).Scan(
		&view.RequestID, &view.UserID, &view.Status, &epoch, &lastErr,
		&view.CreatedAt, &view.UpdatedAt, &completedAt, &view.EvidenceAvailable,
	)
	if errors.Is(err, pgx.ErrNoRows) {
		return RequestView{}, ErrRequestNotFound
	}
	if err != nil {
		return RequestView{}, fmt.Errorf("get deletion request: %w", err)
	}
	view.TombstoneEpoch = int64Ptr(epoch)
	view.LastError = textPtr(lastErr)
	view.CompletedAt = timePtr(completedAt)
	view.CreatedAt = view.CreatedAt.UTC()
	view.UpdatedAt = view.UpdatedAt.UTC()

	rows, err := tx.Query(ctx, `
		SELECT step_name, position, status, attempts, last_error
		FROM deletion_steps
		WHERE request_id = $1
		ORDER BY position
	`, requestID)
	if err != nil {
		return RequestView{}, fmt.Errorf("get deletion steps: %w", err)
	}
	defer rows.Close()
	view.Steps = make([]StepView, 0)
	for rows.Next() {
		var step StepView
		var stepErr pgtype.Text
		if err := rows.Scan(&step.Name, &step.Position, &step.Status, &step.Attempts, &stepErr); err != nil {
			return RequestView{}, fmt.Errorf("scan deletion step: %w", err)
		}
		step.LastError = textPtr(stepErr)
		view.Steps = append(view.Steps, step)
	}
	if err := rows.Err(); err != nil {
		return RequestView{}, fmt.Errorf("iterate deletion steps: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return RequestView{}, fmt.Errorf("commit request read: %w", err)
	}
	return view, nil
}

// GetEvidence returns the exact stored envelope bytes for a completed request.
func (s *Store) GetEvidence(ctx context.Context, requestID pgtype.UUID) ([]byte, error) {
	var status string
	var envelope []byte
	err := s.pool.QueryRow(ctx, `
		SELECT r.status, e.envelope
		FROM deletion_requests r
		LEFT JOIN evidence_reports e ON e.request_id = r.request_id
		WHERE r.request_id = $1
	`, requestID).Scan(&status, &envelope)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrRequestNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get evidence: %w", err)
	}
	if status != RequestCompleted || envelope == nil {
		return nil, ErrEvidenceNotReady
	}
	return envelope, nil
}

// SetTombstoneEpoch records the epoch returned by Identity for later steps.
func (s *Store) SetTombstoneEpoch(ctx context.Context, requestID pgtype.UUID, epoch int64, now time.Time) error {
	if epoch <= 0 {
		return fmt.Errorf("invalid tombstone epoch %d", epoch)
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE deletion_requests
		SET tombstone_epoch = $2, updated_at = $3
		WHERE request_id = $1
		  AND status IN ('pending', 'running')
		  AND (tombstone_epoch IS NULL OR tombstone_epoch = $2)
	`, requestID, epoch, now)
	if err != nil {
		return fmt.Errorf("set tombstone epoch: %w", err)
	}
	if tag.RowsAffected() == 1 {
		return nil
	}

	var status string
	var existing pgtype.Int8
	err = s.pool.QueryRow(ctx, `
		SELECT status, tombstone_epoch
		FROM deletion_requests
		WHERE request_id = $1
	`, requestID).Scan(&status, &existing)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrRequestNotFound
	}
	if err != nil {
		return fmt.Errorf("check tombstone epoch: %w", err)
	}
	if status != RequestPending && status != RequestRunning {
		return fmt.Errorf("set tombstone epoch: request is %s", status)
	}
	if existing.Valid && existing.Int64 != epoch {
		return ErrTombstoneEpochConflict
	}
	return errors.New("set tombstone epoch: update did not apply")
}
