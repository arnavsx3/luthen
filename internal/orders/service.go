package orders

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/fence"
)

// ErrCustomerNotFound means the order references a customer row that does not exist.
var ErrCustomerNotFound = errors.New("customer not found")

// CustomerInput carries the identifying customer fields written by the upsert.
type CustomerInput struct {
	Email    string
	FullName string
	Phone    string
}

// OrderInput carries the fields written when an order is created.
type OrderInput struct {
	CustomerID      pgtype.UUID
	AmountCents     int64
	Currency        string
	Status          string
	ShippingName    string
	ShippingAddress string
}

// EraseResult reports the outcome of anonymizing a customer's orders.
type EraseResult struct {
	Anonymized      bool
	RetainedRecords int64
}

// Attestation is Orders' residual-PII and retention report for one user.
type Attestation struct {
	ResidualPII      int64
	RetainedRecords  int64
	BrokenReferences int64
	CheckedAt        time.Time
}

// hooks holds test-only callbacks. Production wiring leaves them nil.
type hooks struct {
	afterCustomerWrite func(ctx context.Context, userID pgtype.UUID)
	afterOrderWrite    func(ctx context.Context, customerID pgtype.UUID)
}

// Hooks exposes test-only deterministic callbacks. Production wiring leaves
// them nil; they are never exposed over HTTP.
type Hooks struct {
	AfterCustomerWrite func(ctx context.Context, userID pgtype.UUID)
	AfterOrderWrite    func(ctx context.Context, customerID pgtype.UUID)
}

// Option customizes a Service at construction time.
type Option func(*Service)

// WithHooks installs test-only callbacks for deterministic barriers.
func WithHooks(h Hooks) Option {
	return func(s *Service) {
		s.hooks = hooks{
			afterCustomerWrite: h.AfterCustomerWrite,
			afterOrderWrite:    h.AfterOrderWrite,
		}
	}
}

// Service owns Orders' database operations.
type Service struct {
	pool   *pgxpool.Pool
	logger *slog.Logger
	hooks  hooks
}

func NewService(pool *pgxpool.Pool, logger *slog.Logger, opts ...Option) *Service {
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{pool: pool, logger: logger}
	for _, opt := range opts {
		opt(s)
	}
	return s
}

func (s *Service) begin(ctx context.Context) (pgx.Tx, error) {
	return s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
}

// UpsertCustomer runs the fence write protocol before writing customer PII in
// the same READ COMMITTED transaction.
func (s *Service) UpsertCustomer(ctx context.Context, userID pgtype.UUID, input CustomerInput) error {
	tx, err := s.begin(ctx)
	if err != nil {
		return fmt.Errorf("begin customer write tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: no data mutation before the fence is checked in this tx.
	if _, _, err := fence.AcquireForWrite(ctx, tx, userID); err != nil {
		return err
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO customers (user_id, email, full_name, phone)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (user_id) DO UPDATE
		SET email = EXCLUDED.email,
		    full_name = EXCLUDED.full_name,
		    phone = EXCLUDED.phone
	`, userID, input.Email, input.FullName, input.Phone); err != nil {
		return fmt.Errorf("upsert customer: %w", err)
	}
	if s.hooks.afterCustomerWrite != nil {
		s.hooks.afterCustomerWrite(ctx, userID)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit customer write: %w", err)
	}
	return nil
}

// CreateOrder runs the fence write protocol for the customer before inserting
// the order in the same READ COMMITTED transaction.
func (s *Service) CreateOrder(ctx context.Context, input OrderInput) (pgtype.UUID, error) {
	orderID, err := api.NewUUID()
	if err != nil {
		return pgtype.UUID{}, err
	}

	tx, err := s.begin(ctx)
	if err != nil {
		return pgtype.UUID{}, fmt.Errorf("begin order write tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: the fence row is the first lock acquired in this tx.
	if _, _, err := fence.AcquireForWrite(ctx, tx, input.CustomerID); err != nil {
		return pgtype.UUID{}, err
	}

	var exists bool
	if err := tx.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM customers WHERE user_id = $1)
	`, input.CustomerID).Scan(&exists); err != nil {
		return pgtype.UUID{}, fmt.Errorf("check customer exists: %w", err)
	}
	if !exists {
		return pgtype.UUID{}, ErrCustomerNotFound
	}

	if _, err := tx.Exec(ctx, `
		INSERT INTO orders (
			id, customer_id, amount_cents, currency, status,
			shipping_name, shipping_address
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
	`, orderID, input.CustomerID, input.AmountCents, input.Currency, input.Status,
		input.ShippingName, input.ShippingAddress); err != nil {
		return pgtype.UUID{}, fmt.Errorf("insert order: %w", err)
	}
	if s.hooks.afterOrderWrite != nil {
		s.hooks.afterOrderWrite(ctx, input.CustomerID)
	}
	if err := tx.Commit(ctx); err != nil {
		return pgtype.UUID{}, fmt.Errorf("commit order write: %w", err)
	}
	return orderID, nil
}

// InstallFence applies the monotonic fence upsert and returns the resulting
// epoch.
func (s *Service) InstallFence(ctx context.Context, userID pgtype.UUID, epoch int64) (int64, error) {
	tx, err := s.begin(ctx)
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

// Anonymize locks the fenced row first, nulls customer and order shipping PII,
// and retains customers/orders with financial fields untouched. The
// anonymized_at guard and non-null filters make retries safe no-ops.
func (s *Service) Anonymize(ctx context.Context, userID pgtype.UUID, epoch int64) (EraseResult, error) {
	tx, err := s.begin(ctx)
	if err != nil {
		return EraseResult{}, fmt.Errorf("begin anonymize tx: %w", err)
	}
	defer tx.Rollback(ctx)

	// Fence first: erase must never lock or mutate data before this check.
	if err := fence.LockFencedForErase(ctx, tx, userID, epoch); err != nil {
		return EraseResult{}, err
	}

	if _, err := tx.Exec(ctx, `
		UPDATE customers
		SET email = NULL,
		    full_name = NULL,
		    phone = NULL,
		    anonymized_at = now()
		WHERE user_id = $1
		  AND anonymized_at IS NULL
	`, userID); err != nil {
		return EraseResult{}, fmt.Errorf("anonymize customer: %w", err)
	}

	if _, err := tx.Exec(ctx, `
		UPDATE orders
		SET shipping_name = NULL,
		    shipping_address = NULL
		WHERE customer_id = $1
		  AND (shipping_name IS NOT NULL OR shipping_address IS NOT NULL)
	`, userID); err != nil {
		return EraseResult{}, fmt.Errorf("anonymize order shipping: %w", err)
	}

	residual, retained, broken, err := s.counts(ctx, tx, userID)
	if err != nil {
		return EraseResult{}, err
	}
	if residual != 0 {
		return EraseResult{}, fmt.Errorf("orders anonymization left %d residual PII rows", residual)
	}
	if broken != 0 {
		return EraseResult{}, fmt.Errorf("orders anonymization left %d broken references", broken)
	}

	if err := tx.Commit(ctx); err != nil {
		return EraseResult{}, fmt.Errorf("commit anonymize: %w", err)
	}
	return EraseResult{Anonymized: true, RetainedRecords: retained}, nil
}

// Attestation counts residual identifying columns, retained order rows, and
// broken customer references for the user.
func (s *Service) Attestation(ctx context.Context, userID pgtype.UUID) (Attestation, error) {
	residual, retained, broken, err := s.counts(ctx, s.pool, userID)
	if err != nil {
		return Attestation{}, err
	}
	return Attestation{
		ResidualPII:      residual,
		RetainedRecords:  retained,
		BrokenReferences: broken,
		CheckedAt:        time.Now().UTC(),
	}, nil
}

type queryRower interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

func (s *Service) counts(ctx context.Context, q queryRower, userID pgtype.UUID) (residual, retained, broken int64, err error) {
	err = q.QueryRow(ctx, `
		SELECT
			(SELECT count(*) FROM customers
			 WHERE user_id = $1
			   AND (email IS NOT NULL OR full_name IS NOT NULL OR phone IS NOT NULL))
			+
			(SELECT count(*) FROM orders
			 WHERE customer_id = $1
			   AND (shipping_name IS NOT NULL OR shipping_address IS NOT NULL)),
			(SELECT count(*) FROM orders WHERE customer_id = $1),
			(SELECT count(*) FROM orders o
			 WHERE o.customer_id = $1
			   AND NOT EXISTS (SELECT 1 FROM customers c WHERE c.user_id = o.customer_id))
	`, userID).Scan(&residual, &retained, &broken)
	if err != nil {
		return 0, 0, 0, fmt.Errorf("count orders attestation: %w", err)
	}
	return residual, retained, broken, nil
}
