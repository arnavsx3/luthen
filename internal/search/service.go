package search

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/fence"
)

// OutboxEvent is a metadata-only event claimed from search_source.outbox.
// It never carries document title/body content.
type OutboxEvent struct {
	ID        int64
	UserID    pgtype.UUID
	DocID     pgtype.UUID
	Op        string
	Epoch     int64
	CreatedAt time.Time
}

// IndexUpsertInput carries the source document state the index handler writes.
type IndexUpsertInput struct {
	UserID    pgtype.UUID
	DocID     pgtype.UUID
	Title     string
	Body      string
	Version   int64
	UpdatedAt time.Time
	Epoch     int64
}

// Attestation is Search's residual and convergence report for one user.
type Attestation struct {
	ResidualPII         int64
	SourceResidualDocs  int64
	DerivedResidualDocs int64
	OutboxPending       int64
	IndexLagMS          int64
	CheckedAt           time.Time
}

// SearchResult is one derived index document returned by the demo search API.
type SearchResult struct {
	UserID    pgtype.UUID
	DocID     pgtype.UUID
	Title     string
	Body      string
	Version   int64
	UpdatedAt time.Time
}

// hooks holds test-only callbacks. Production wiring leaves them nil.
type hooks struct {
	afterDocumentWrite  func(ctx context.Context, userID pgtype.UUID)
	beforeIndexApply    func(ctx context.Context, event OutboxEvent)
	afterIndexFenceLock func(ctx context.Context, userID pgtype.UUID)
	afterIndexApply     func(ctx context.Context, event OutboxEvent) error
}

// Service owns Search's source and derived-index database operations and the
// outbox worker. The two pools are separate databases with separate roles.
type Service struct {
	source *pgxpool.Pool
	index  *pgxpool.Pool
	logger *slog.Logger
	hooks  hooks
	now    func() time.Time
}

// Hooks exposes test-only deterministic callbacks. Production wiring leaves
// them nil; they are never exposed over HTTP.
type Hooks struct {
	AfterDocumentWrite  func(ctx context.Context, userID pgtype.UUID)
	BeforeIndexApply    func(ctx context.Context, event OutboxEvent)
	AfterIndexFenceLock func(ctx context.Context, userID pgtype.UUID)
	AfterIndexApply     func(ctx context.Context, event OutboxEvent) error
}

// Option customizes a Service at construction time.
type Option func(*Service)

// WithHooks installs test-only callbacks for deterministic barriers.
func WithHooks(h Hooks) Option {
	return func(s *Service) {
		s.hooks = hooks{
			afterDocumentWrite:  h.AfterDocumentWrite,
			beforeIndexApply:    h.BeforeIndexApply,
			afterIndexFenceLock: h.AfterIndexFenceLock,
			afterIndexApply:     h.AfterIndexApply,
		}
	}
}

// WithClock injects a controlled clock for deterministic tests and worker
// outbox scheduling. Production callers leave it unset.
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

func NewService(source, index *pgxpool.Pool, logger *slog.Logger, opts ...Option) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		source: source,
		index:  index,
		logger: logger,
		now:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *Service) beginSource(ctx context.Context) (pgx.Tx, error) {
	return s.source.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

func (s *Service) beginIndex(ctx context.Context) (pgx.Tx, error) {
	return s.index.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// PutDocument runs the source fence write protocol, upserts the document with
// a monotonically incremented version, and enqueues a metadata-only upsert
// event in the same READ COMMITTED transaction.
func (s *Service) PutDocument(ctx context.Context, userID, docID pgtype.UUID, title, body string) (int64, error) {
	tx, err := s.beginSource(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin document write tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: no data or outbox mutation before the fence is checked.
	_, epoch, err := fence.AcquireForWrite(ctx, tx, userID)
	if err != nil {
		return 0, err
	}

	var version int64
	if err := tx.QueryRow(ctx, `
		INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
		VALUES ($1, $2, $3, $4, 1, now())
		ON CONFLICT (user_id, doc_id) DO UPDATE
		SET title = EXCLUDED.title,
		    body = EXCLUDED.body,
		    version = documents.version + 1,
		    updated_at = now()
		RETURNING version
	`, userID, docID, title, body).Scan(&version); err != nil {
		return 0, fmt.Errorf("upsert document: %w", err)
	}

	// Outbox rows carry IDs and metadata only, never title/body/PII. The
	// explicit timestamp lets tests advance the worker clock into the future so
	// the Compose worker's wall-clock poller cannot claim their events.
	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox (user_id, doc_id, op, epoch, created_at)
		VALUES ($1, $2, 'upsert', $3, $4)
	`, userID, docID, epoch, s.now()); err != nil {
		return 0, fmt.Errorf("enqueue upsert event: %w", err)
	}
	if s.hooks.afterDocumentWrite != nil {
		s.hooks.afterDocumentWrite(ctx, userID)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit document write: %w", err)
	}
	return version, nil
}

// InstallFence applies the monotonic source fence upsert and returns the
// resulting epoch.
func (s *Service) InstallFence(ctx context.Context, userID pgtype.UUID, epoch int64) (int64, error) {
	tx, err := s.beginSource(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin fence install tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if err := fence.Install(ctx, tx, userID, epoch); err != nil {
		return 0, err
	}
	var actual int64
	if err := tx.QueryRow(ctx, `
		SELECT epoch FROM user_fence WHERE user_id = $1
	`, userID).Scan(&actual); err != nil {
		return 0, fmt.Errorf("read installed fence epoch: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit fence install: %w", err)
	}
	return actual, nil
}

// Erase locks the fenced source row first, deletes the user's source
// documents, and enqueues at most one evict event per (user, epoch). Retries
// are idempotent set operations plus ON CONFLICT DO NOTHING.
func (s *Service) Erase(ctx context.Context, userID pgtype.UUID, epoch int64) (int64, error) {
	tx, err := s.beginSource(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin erase tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: erase must never lock or mutate data before this check.
	if err := fence.LockFencedForErase(ctx, tx, userID, epoch); err != nil {
		return 0, err
	}

	tag, err := tx.Exec(ctx, `
		DELETE FROM documents WHERE user_id = $1
	`, userID)
	if err != nil {
		return 0, fmt.Errorf("delete source documents: %w", err)
	}
	deleted := tag.RowsAffected()

	if _, err := tx.Exec(ctx, `
		INSERT INTO outbox (user_id, doc_id, op, epoch, created_at)
		VALUES ($1, NULL, 'evict', $2, $3)
		ON CONFLICT (user_id, epoch) WHERE op = 'evict' DO NOTHING
	`, userID, epoch, s.now()); err != nil {
		return 0, fmt.Errorf("enqueue evict event: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit erase: %w", err)
	}
	return deleted, nil
}

// ApplyUpsert is the index-side upsert handler. It runs in one READ COMMITTED
// transaction in search_index: lock derived_user_fence FOR SHARE first, drop
// the event if the row is missing/fenced or older than the fence epoch, then
// upsert the document only when the incoming version is not older.
func (s *Service) ApplyUpsert(ctx context.Context, input IndexUpsertInput) (bool, error) {
	tx, err := s.beginIndex(ctx)
	if err != nil {
		return false, fmt.Errorf("begin index upsert tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: the index mutation and fence check share this transaction.
	if _, err := tx.Exec(ctx, `
		INSERT INTO derived_user_fence (user_id) VALUES ($1)
		ON CONFLICT (user_id) DO NOTHING
	`, input.UserID); err != nil {
		return false, fmt.Errorf("ensure derived fence row: %w", err)
	}

	var status string
	var fenceEpoch int64
	err = tx.QueryRow(ctx, `
		SELECT status, epoch
		FROM derived_user_fence
		WHERE user_id = $1
		FOR SHARE
	`, input.UserID).Scan(&status, &fenceEpoch)
	if errors.Is(err, pgx.ErrNoRows) {
		// Missing fence row: fail closed by dropping the event.
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("lock derived fence row: %w", err)
	}
	if s.hooks.afterIndexFenceLock != nil {
		s.hooks.afterIndexFenceLock(ctx, input.UserID)
	}

	if status == "fenced" || input.Epoch < fenceEpoch {
		// Stale or out-of-order event: drop without writing a document.
		return false, nil
	}
	if status != "active" {
		return false, fmt.Errorf("unexpected derived fence status %q", status)
	}

	tag, err := tx.Exec(ctx, `
		INSERT INTO documents (user_id, doc_id, title, body, version, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6)
		ON CONFLICT (user_id, doc_id) DO UPDATE
		SET title = EXCLUDED.title,
		    body = EXCLUDED.body,
		    version = EXCLUDED.version,
		    updated_at = EXCLUDED.updated_at
		WHERE EXCLUDED.version >= documents.version
	`, input.UserID, input.DocID, input.Title, input.Body, input.Version, input.UpdatedAt.UTC())
	if err != nil {
		return false, fmt.Errorf("upsert index document: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit index upsert: %w", err)
	}
	return tag.RowsAffected() > 0, nil
}

// ApplyEvict is the index-side eviction handler: one READ COMMITTED
// transaction monotonically fences derived_user_fence, then deletes all index
// documents for the user. The fence row is never deleted.
func (s *Service) ApplyEvict(ctx context.Context, userID pgtype.UUID, epoch int64) error {
	tx, err := s.beginIndex(ctx)
	if err != nil {
		return fmt.Errorf("begin index evict tx: %w", err)
	}
	defer tx.Rollback(ctx)

	if _, err := tx.Exec(ctx, `
		INSERT INTO derived_user_fence (user_id, epoch, status, fenced_at)
		VALUES ($1, $2, 'fenced', now())
		ON CONFLICT (user_id) DO UPDATE
		SET status = 'fenced',
		    epoch = EXCLUDED.epoch,
		    fenced_at = COALESCE(derived_user_fence.fenced_at, now())
		WHERE derived_user_fence.epoch < EXCLUDED.epoch
		   OR (derived_user_fence.epoch = EXCLUDED.epoch AND derived_user_fence.status <> 'fenced')
	`, userID, epoch); err != nil {
		return fmt.Errorf("install derived fence: %w", err)
	}
	if _, err := tx.Exec(ctx, `
		DELETE FROM documents WHERE user_id = $1
	`, userID); err != nil {
		return fmt.Errorf("delete derived documents: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit index evict: %w", err)
	}
	return nil
}

// Attestation reports residual source and derived documents, pending events,
// and the age of the oldest pending event for the user.
func (s *Service) Attestation(ctx context.Context, userID pgtype.UUID) (Attestation, error) {
	var sourceDocs, derivedDocs int64
	if err := s.source.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&sourceDocs); err != nil {
		return Attestation{}, fmt.Errorf("count source documents: %w", err)
	}
	if err := s.index.QueryRow(ctx, `
		SELECT count(*) FROM documents WHERE user_id = $1
	`, userID).Scan(&derivedDocs); err != nil {
		return Attestation{}, fmt.Errorf("count derived documents: %w", err)
	}

	var pending, lagMS int64
	if err := s.source.QueryRow(ctx, `
		SELECT
			count(*),
			(COALESCE(FLOOR(GREATEST(EXTRACT(EPOCH FROM ($2::timestamptz - min(created_at))) * 1000, 0)), 0))::bigint
		FROM outbox
		WHERE user_id = $1 AND processed_at IS NULL
	`, userID, s.now()).Scan(&pending, &lagMS); err != nil {
		return Attestation{}, fmt.Errorf("count pending outbox events: %w", err)
	}
	if lagMS < 0 {
		lagMS = 0
	}

	return Attestation{
		ResidualPII:         sourceDocs + derivedDocs,
		SourceResidualDocs:  sourceDocs,
		DerivedResidualDocs: derivedDocs,
		OutboxPending:       pending,
		IndexLagMS:          lagMS,
		CheckedAt:           time.Now().UTC(),
	}, nil
}

// Search returns derived index documents matching q with a literal
// case-insensitive substring match.
func (s *Service) Search(ctx context.Context, q string) ([]SearchResult, error) {
	rows, err := s.index.Query(ctx, `
		SELECT user_id, doc_id, title, body, version, updated_at
		FROM documents
		WHERE position(lower($1) IN lower(title)) > 0
		   OR position(lower($1) IN lower(body)) > 0
		ORDER BY user_id, doc_id
		LIMIT 100
	`, q)
	if err != nil {
		return nil, fmt.Errorf("search derived documents: %w", err)
	}
	defer rows.Close()

	results := make([]SearchResult, 0)
	for rows.Next() {
		var result SearchResult
		if err := rows.Scan(&result.UserID, &result.DocID, &result.Title,
			&result.Body, &result.Version, &result.UpdatedAt); err != nil {
			return nil, fmt.Errorf("scan search result: %w", err)
		}
		result.UpdatedAt = result.UpdatedAt.UTC()
		results = append(results, result)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search results: %w", err)
	}
	return results, nil
}
