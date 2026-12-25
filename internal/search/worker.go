package search

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

const (
	defaultPollInterval = 200 * time.Millisecond
	maxErrorRunes       = 200
)

// RunWorker drains pending outbox events until ctx is canceled. One goroutine
// is enough in v1; the derived fence makes duplicate or delayed delivery safe
// even with multiple workers.
func (s *Service) RunWorker(ctx context.Context, pollInterval time.Duration) error {
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	for {
		if ctx.Err() != nil {
			return nil
		}
		didWork, err := s.ProcessOnce(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			s.logger.Error("search worker iteration failed", "error", err)
		}
		if didWork && err == nil {
			continue
		}
		timer := time.NewTimer(pollInterval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

// ProcessOnce claims and applies at most one pending outbox event. The source
// transaction locks the outbox row with SKIP LOCKED and marks it processed
// only after the index transaction commits. On error the source transaction
// rolls back, leaving the event pending for re-delivery.
func (s *Service) ProcessOnce(ctx context.Context) (bool, error) {
	tx, err := s.beginSource(ctx)
	if err != nil {
		return false, fmt.Errorf("begin outbox claim: %w", err)
	}
	defer tx.Rollback(ctx)

	var event OutboxEvent
	var docID pgtype.UUID
	// Future-dated rows are skipped; production uses wall time here, while
	// deterministic tests move the service clock forward so the Compose
	// worker cannot claim their events.
	err = tx.QueryRow(ctx, `
		SELECT id, user_id, doc_id, op, epoch, created_at
		FROM outbox
		WHERE processed_at IS NULL AND created_at <= $1
		ORDER BY id
		LIMIT 1
		FOR UPDATE SKIP LOCKED
	`, s.now()).Scan(&event.ID, &event.UserID, &docID, &event.Op, &event.Epoch, &event.CreatedAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("claim outbox event: %w", err)
	}
	event.DocID = docID
	event.CreatedAt = event.CreatedAt.UTC()

	if err := s.applyEvent(ctx, tx, event); err != nil {
		// Roll back the source transaction first so the event stays pending,
		// then record a sanitized error in a separate best-effort update.
		_ = tx.Rollback(ctx)
		s.recordOutboxError(ctx, event.ID, err)
		return true, err
	}
	if s.hooks.afterIndexApply != nil {
		if err := s.hooks.afterIndexApply(ctx, event); err != nil {
			_ = tx.Rollback(ctx)
			s.recordOutboxError(ctx, event.ID, err)
			return true, err
		}
	}

	if _, err := tx.Exec(ctx, `
		UPDATE outbox
		SET processed_at = now(), last_error = NULL
		WHERE id = $1
	`, event.ID); err != nil {
		return true, fmt.Errorf("mark outbox event processed: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return true, fmt.Errorf("commit outbox event: %w", err)
	}
	return true, nil
}

func (s *Service) applyEvent(ctx context.Context, tx pgx.Tx, event OutboxEvent) error {
	switch event.Op {
	case "upsert":
		// The event carries IDs only; read the current source document. If it
		// is already gone, there is nothing to index and the event is dropped.
		var title, body string
		var version int64
		var updatedAt time.Time
		err := tx.QueryRow(ctx, `
			SELECT title, body, version, updated_at
			FROM documents
			WHERE user_id = $1 AND doc_id = $2
		`, event.UserID, event.DocID).Scan(&title, &body, &version, &updatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read source document: %w", err)
		}
		if s.hooks.beforeIndexApply != nil {
			s.hooks.beforeIndexApply(ctx, event)
		}
		_, err = s.ApplyUpsert(ctx, IndexUpsertInput{
			UserID:    event.UserID,
			DocID:     event.DocID,
			Title:     title,
			Body:      body,
			Version:   version,
			UpdatedAt: updatedAt.UTC(),
			Epoch:     event.Epoch,
		})
		if err != nil {
			return fmt.Errorf("apply index upsert: %w", err)
		}
		return nil
	case "evict":
		if s.hooks.beforeIndexApply != nil {
			s.hooks.beforeIndexApply(ctx, event)
		}
		if err := s.ApplyEvict(ctx, event.UserID, event.Epoch); err != nil {
			return fmt.Errorf("apply index evict: %w", err)
		}
		return nil
	default:
		return fmt.Errorf("unknown outbox op %q", event.Op)
	}
}

func (s *Service) recordOutboxError(ctx context.Context, eventID int64, cause error) {
	message := sanitizeErrorMessage(cause.Error())
	if message == "" {
		message = "index apply failed"
	}
	_, _ = s.source.Exec(ctx, `
		UPDATE outbox
		SET last_error = $2
		WHERE id = $1 AND processed_at IS NULL
	`, eventID, message)
}

func sanitizeErrorMessage(value string) string {
	value = strings.Map(func(r rune) rune {
		if r == '\n' || r == '\r' || r == '\t' {
			return ' '
		}
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, value)
	value = strings.Join(strings.Fields(value), " ")
	runes := []rune(value)
	if len(runes) > maxErrorRunes {
		value = string(runes[:maxErrorRunes])
	}
	return value
}
