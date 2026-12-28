package verifier

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const maxResponseBytes = 1 << 20

type profileAttestation struct {
	Service     string    `json:"service"`
	ResidualPII int64     `json:"residual_pii"`
	CheckedAt   time.Time `json:"checked_at"`
}

type ordersAttestation struct {
	Service          string    `json:"service"`
	ResidualPII      int64     `json:"residual_pii"`
	RetainedRecords  int64     `json:"retained_records"`
	BrokenReferences int64     `json:"broken_references"`
	CheckedAt        time.Time `json:"checked_at"`
}

type searchAttestation struct {
	Service             string    `json:"service"`
	ResidualPII         int64     `json:"residual_pii"`
	SourceResidualDocs  int64     `json:"source_residual_docs"`
	DerivedResidualDocs int64     `json:"derived_residual_docs"`
	OutboxPending       int64     `json:"outbox_pending"`
	IndexLagMS          int64     `json:"index_lag_ms"`
	CheckedAt           time.Time `json:"checked_at"`
}

type revocationResponse struct {
	UserID      pgtype.UUID `json:"user_id"`
	Revoked     bool        `json:"revoked"`
	RevokedAt   *time.Time  `json:"revoked_at"`
	LedgerIndex int64       `json:"ledger_index"`
	LedgerHash  string      `json:"ledger_hash"`
}

func (s *Service) getJSON(ctx context.Context, target string, dst any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return errors.New("build dependency request")
	}
	resp, err := s.http.Do(req)
	if err != nil {
		return errors.New("dependency request failed")
	}
	defer resp.Body.Close()

	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes+1))
	if err != nil {
		return errors.New("read dependency response")
	}
	if len(data) > maxResponseBytes {
		return errors.New("dependency response too large")
	}
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("dependency returned status %d", resp.StatusCode)
	}

	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return errors.New("decode dependency response")
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("dependency response has trailing data")
	}
	return nil
}

func validLedgerHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}
