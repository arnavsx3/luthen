package keys

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/arnavsx3/luthen/internal/api"
)

var (
	// ErrUserRevoked means the user appears in the revocation ledger.
	ErrUserRevoked = errors.New("user is revoked")
	// ErrKeyNotFound means no live wrapped DEK exists for the user/key pair.
	ErrKeyNotFound = errors.New("key not found")
	// ErrInvalidUserID means user_id is not a valid UUID.
	ErrInvalidUserID = errors.New("user_id must be a UUID")
	// ErrInvalidKeyID means key_id is not a valid UUID.
	ErrInvalidKeyID = errors.New("key_id must be a UUID")
	// ErrInvalidRequestID means request_id is not a valid UUID.
	ErrInvalidRequestID = errors.New("request_id must be a UUID")
	// ErrInvalidEpoch means the revocation epoch is not positive.
	ErrInvalidEpoch = errors.New("revocation epoch must be positive")
)

// KeyMaterial is a wrapped-key operation result. DEK is plaintext key bytes
// returned only to the caller; it is never logged or cached by the service.
type KeyMaterial struct {
	KeyID pgtype.UUID
	DEK   []byte
}

// hooks holds test-only callbacks. Production wiring leaves them nil.
type hooks struct {
	beforeLedgerAppend func(ctx context.Context, userID pgtype.UUID)
	afterLedgerAppend  func(ctx context.Context, userID pgtype.UUID)
	beforeKeyDelete    func(ctx context.Context, userID pgtype.UUID) error
}

// Hooks exposes test-only deterministic callbacks. Production wiring leaves
// them nil; they are never exposed over HTTP.
type Hooks struct {
	BeforeLedgerAppend func(ctx context.Context, userID pgtype.UUID)
	AfterLedgerAppend  func(ctx context.Context, userID pgtype.UUID)
	BeforeKeyDelete    func(ctx context.Context, userID pgtype.UUID) error
}

// Option customizes a Service at construction time.
type Option func(*Service)

// WithHooks installs test-only callbacks for deterministic barriers.
func WithHooks(h Hooks) Option {
	return func(s *Service) {
		s.hooks = hooks{
			beforeLedgerAppend: h.BeforeLedgerAppend,
			afterLedgerAppend:  h.AfterLedgerAppend,
			beforeKeyDelete:    h.BeforeKeyDelete,
		}
	}
}

// WithClock injects a controlled clock for deterministic tests.
func WithClock(now func() time.Time) Option {
	return func(s *Service) {
		if now != nil {
			s.now = now
		}
	}
}

// Service owns the key database, the revocation ledger, and the single mutex
// that serializes all key operations in this process.
type Service struct {
	pool   *pgxpool.Pool
	ledger *Ledger
	kek    []byte
	logger *slog.Logger
	now    func() time.Time
	mu     sync.Mutex
	hooks  hooks
}

// NewService validates dependencies and returns a key service. The KEK must
// be exactly 32 bytes; callers parse it from configuration and never persist
// or log it.
func NewService(pool *pgxpool.Pool, ledger *Ledger, kek []byte, logger *slog.Logger, opts ...Option) (*Service, error) {
	if pool == nil {
		return nil, errors.New("keys: database pool is required")
	}
	if ledger == nil {
		return nil, errors.New("keys: ledger is required")
	}
	if len(kek) != KeySize {
		return nil, errors.New("keys: KEK must be 32 bytes")
	}
	if logger == nil {
		logger = slog.Default()
	}
	s := &Service{
		pool:   pool,
		ledger: ledger,
		kek:    append([]byte(nil), kek...),
		logger: logger,
		now:    func() time.Time { return time.Now().UTC() },
	}
	for _, opt := range opts {
		opt(s)
	}
	if s.now == nil {
		s.now = func() time.Time { return time.Now().UTC() }
	}
	return s, nil
}

// CheckLedger verifies the ledger file still matches a complete valid chain.
func (s *Service) CheckLedger(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.ledger.Failed(); err != nil {
		return err
	}
	return ValidateLedgerFile(s.ledger.Path())
}

// Reconcile deletes live key rows for every user already revoked in the ledger.
// Startup runs this before serving requests so a key-DB restore cannot leave
// resurrected wrapped keys around while the ledger denies access.
func (s *Service) Reconcile(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	revocations, err := s.ledger.Revocations()
	if err != nil {
		return fmt.Errorf("list ledger revocations: %w", err)
	}
	for _, revocation := range revocations {
		if err := s.deleteUserKeys(ctx, revocation.UserID); err != nil {
			return err
		}
	}
	return nil
}

// Revocation reports whether userID is revoked in the ledger.
func (s *Service) Revocation(ctx context.Context, userID pgtype.UUID) (Revocation, bool, error) {
	if err := ctx.Err(); err != nil {
		return Revocation{}, false, err
	}
	if !userID.Valid {
		return Revocation{}, false, ErrInvalidUserID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.ledger.Revocation(userID)
}

// GetOrCreateDEK checks the ledger first, then returns the user's latest live
// DEK or mints and wraps a new one. A revoked user never gets a DEK.
func (s *Service) GetOrCreateDEK(ctx context.Context, userID pgtype.UUID) (KeyMaterial, error) {
	if err := ctx.Err(); err != nil {
		return KeyMaterial{}, err
	}
	if !userID.Valid {
		return KeyMaterial{}, ErrInvalidUserID
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureNotRevoked(userID); err != nil {
		return KeyMaterial{}, err
	}

	var keyID pgtype.UUID
	var wrapped []byte
	err := s.pool.QueryRow(ctx, `
		SELECT key_id, wrapped_dek
		FROM user_keys
		WHERE user_id = $1
		ORDER BY created_at DESC, key_id DESC
		LIMIT 1
	`, userID).Scan(&keyID, &wrapped)
	if err == nil {
		dek, unwrapErr := UnwrapDEK(s.kek, wrapped, userID, keyID)
		if unwrapErr != nil {
			return KeyMaterial{}, fmt.Errorf("unwrap existing DEK: %w", unwrapErr)
		}
		return KeyMaterial{KeyID: keyID, DEK: dek}, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return KeyMaterial{}, fmt.Errorf("lookup user key: %w", err)
	}

	dek, err := GenerateDEK()
	if err != nil {
		return KeyMaterial{}, err
	}
	keyID, err = api.NewUUID()
	if err != nil {
		clear(dek)
		return KeyMaterial{}, err
	}
	wrapped, err = WrapDEK(s.kek, dek, userID, keyID)
	if err != nil {
		clear(dek)
		return KeyMaterial{}, fmt.Errorf("wrap new DEK: %w", err)
	}
	if _, err := s.pool.Exec(ctx, `
		INSERT INTO user_keys (user_id, key_id, wrapped_dek, created_at)
		VALUES ($1, $2, $3, $4)
	`, userID, keyID, wrapped, s.now().UTC()); err != nil {
		clear(dek)
		return KeyMaterial{}, fmt.Errorf("insert wrapped key: %w", err)
	}
	return KeyMaterial{KeyID: keyID, DEK: dek}, nil
}

// Unwrap checks the ledger first, looks up the wrapped DEK, and returns the
// plaintext DEK. Revoked users and missing keys fail without decrypting.
func (s *Service) Unwrap(ctx context.Context, userID, keyID pgtype.UUID) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !userID.Valid {
		return nil, ErrInvalidUserID
	}
	if !keyID.Valid {
		return nil, ErrInvalidKeyID
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureNotRevoked(userID); err != nil {
		return nil, err
	}

	var wrapped []byte
	err := s.pool.QueryRow(ctx, `
		SELECT wrapped_dek
		FROM user_keys
		WHERE user_id = $1 AND key_id = $2
	`, userID, keyID).Scan(&wrapped)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrKeyNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("lookup wrapped key: %w", err)
	}
	return s.unwrapLocked(userID, keyID, wrapped)
}

// UnwrapWrapped unwraps caller-supplied wrapped DEK bytes for a user/key pair.
// Restore and library paths that persisted a wrapped DEK elsewhere must use
// this method so the ledger check happens before any decryption; revoked users
// fail with ErrUserRevoked.
func (s *Service) UnwrapWrapped(ctx context.Context, userID, keyID pgtype.UUID, wrapped []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !userID.Valid {
		return nil, ErrInvalidUserID
	}
	if !keyID.Valid {
		return nil, ErrInvalidKeyID
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	if err := s.ensureNotRevoked(userID); err != nil {
		return nil, err
	}
	return s.unwrapLocked(userID, keyID, wrapped)
}

func (s *Service) unwrapLocked(userID, keyID pgtype.UUID, wrapped []byte) ([]byte, error) {
	dek, err := UnwrapDEK(s.kek, wrapped, userID, keyID)
	if err != nil {
		return nil, fmt.Errorf("unwrap DEK: %w", err)
	}
	return dek, nil
}

// Revoke records the user's revocation in the ledger first, fsyncs it, and
// only then deletes live key rows. Replays return the original record and
// still ensure database cleanup. A DB failure after the durable append leaves
// the user revoked in memory and returns an error so callers retry/reconcile.
func (s *Service) Revoke(ctx context.Context, userID, requestID pgtype.UUID, epoch int64) (Revocation, error) {
	if err := ctx.Err(); err != nil {
		return Revocation{}, err
	}
	if !userID.Valid {
		return Revocation{}, ErrInvalidUserID
	}
	if !requestID.Valid {
		return Revocation{}, ErrInvalidRequestID
	}
	if epoch <= 0 {
		return Revocation{}, ErrInvalidEpoch
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	existing, ok, err := s.ledger.Revocation(userID)
	if err != nil {
		return Revocation{}, err
	}
	if ok {
		if err := s.deleteUserKeys(ctx, userID); err != nil {
			return Revocation{}, err
		}
		return existing, nil
	}

	keyIDs, err := s.liveKeyIDs(ctx, userID)
	if err != nil {
		return Revocation{}, err
	}
	if s.hooks.beforeLedgerAppend != nil {
		s.hooks.beforeLedgerAppend(ctx, userID)
	}
	revocation, err := s.ledger.AppendRevoke(userID, requestID, keyIDs, epoch, s.now().UTC())
	if err != nil {
		return Revocation{}, err
	}
	if s.hooks.afterLedgerAppend != nil {
		s.hooks.afterLedgerAppend(ctx, userID)
	}
	if s.hooks.beforeKeyDelete != nil {
		if err := s.hooks.beforeKeyDelete(ctx, userID); err != nil {
			return Revocation{}, fmt.Errorf("delete revoked live keys: %w", err)
		}
	}
	if err := s.deleteUserKeys(ctx, userID); err != nil {
		return Revocation{}, err
	}
	return revocation, nil
}

func (s *Service) ensureNotRevoked(userID pgtype.UUID) error {
	_, revoked, err := s.ledger.Revocation(userID)
	if err != nil {
		return fmt.Errorf("check revocation ledger: %w", err)
	}
	if revoked {
		return ErrUserRevoked
	}
	return nil
}

func (s *Service) liveKeyIDs(ctx context.Context, userID pgtype.UUID) ([]string, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT key_id
		FROM user_keys
		WHERE user_id = $1
		ORDER BY key_id
	`, userID)
	if err != nil {
		return nil, fmt.Errorf("list live key ids: %w", err)
	}
	defer rows.Close()
	keyIDs := make([]string, 0)
	for rows.Next() {
		var keyID pgtype.UUID
		if err := rows.Scan(&keyID); err != nil {
			return nil, fmt.Errorf("scan live key id: %w", err)
		}
		keyIDs = append(keyIDs, keyID.String())
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate live key ids: %w", err)
	}
	return keyIDs, nil
}

func (s *Service) deleteUserKeys(ctx context.Context, userID pgtype.UUID) error {
	if _, err := s.pool.Exec(ctx, `DELETE FROM user_keys WHERE user_id = $1`, userID); err != nil {
		return fmt.Errorf("delete live user keys: %w", err)
	}
	return nil
}
