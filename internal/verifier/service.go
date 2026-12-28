// Package verifier implements the separate trust boundary that observes
// service attestations, checks convergence and key revocation, and signs the
// completion evidence payload with the verifier's Ed25519 key.
package verifier

import (
	"context"
	"crypto/ed25519"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/evidence"
)

const (
	defaultWait         = 5 * time.Second
	defaultPollInterval = 200 * time.Millisecond
	defaultCallTimeout  = 2 * time.Second
)

// Clock supplies the current time. Tests inject a controlled clock.
type Clock interface {
	Now() time.Time
}

// SystemClock uses wall-clock time.
type SystemClock struct{}

// Now returns the current UTC time.
func (SystemClock) Now() time.Time { return time.Now() }

// SleepFunc waits for d or until ctx is done. Tests inject a fake sleeper.
type SleepFunc func(ctx context.Context, d time.Duration) error

// Config wires the verifier's service endpoints, manifest, signing key,
// subject pepper, and bounded convergence wait.
type Config struct {
	ProfileURL   string
	OrdersURL    string
	SearchURL    string
	KeysURL      string
	Manifest     *evidence.Manifest
	SigningKey   ed25519.PrivateKey
	KeyID        string
	Pepper       []byte
	Wait         time.Duration
	PollInterval time.Duration
	CallTimeout  time.Duration
	HTTPClient   *http.Client
	Clock        Clock
	Sleep        SleepFunc
}

// Service verifies attestations and produces signed evidence envelopes.
type Service struct {
	manifest     *evidence.Manifest
	signingKey   ed25519.PrivateKey
	publicKey    ed25519.PublicKey
	keyID        string
	pepper       []byte
	profileURL   string
	ordersURL    string
	searchURL    string
	keysURL      string
	http         *http.Client
	clock        Clock
	sleep        SleepFunc
	wait         time.Duration
	pollInterval time.Duration
	callTimeout  time.Duration
	logger       *slog.Logger
}

type evidenceRequest struct {
	RequestID      pgtype.UUID `json:"request_id"`
	UserID         pgtype.UUID `json:"user_id"`
	TombstoneEpoch int64       `json:"tombstone_epoch"`
}

type verificationFailedDetails struct {
	FailedChecks []string `json:"failed_checks"`
}

type observation struct {
	services   []evidence.ServiceResult
	revocation evidence.KeyRevocation
}

// NewService validates configuration and constructs a verifier.
func NewService(cfg Config, logger *slog.Logger) (*Service, error) {
	if logger == nil {
		logger = slog.Default()
	}
	cfg.ProfileURL = strings.TrimRight(strings.TrimSpace(cfg.ProfileURL), "/")
	cfg.OrdersURL = strings.TrimRight(strings.TrimSpace(cfg.OrdersURL), "/")
	cfg.SearchURL = strings.TrimRight(strings.TrimSpace(cfg.SearchURL), "/")
	cfg.KeysURL = strings.TrimRight(strings.TrimSpace(cfg.KeysURL), "/")
	if cfg.ProfileURL == "" || cfg.OrdersURL == "" || cfg.SearchURL == "" || cfg.KeysURL == "" {
		return nil, errors.New("verifier: ProfileURL, OrdersURL, SearchURL, and KeysURL are required")
	}
	if cfg.Manifest == nil {
		return nil, errors.New("verifier: policy manifest is required")
	}
	if strings.TrimSpace(cfg.Manifest.Hash) == "" || len(cfg.Manifest.RegisteredServices) == 0 {
		return nil, errors.New("verifier: policy manifest is missing its exact-byte hash or registered services")
	}
	if len(cfg.SigningKey) != ed25519.PrivateKeySize {
		return nil, errors.New("verifier: invalid Ed25519 signing key")
	}
	if strings.TrimSpace(cfg.KeyID) == "" {
		return nil, errors.New("verifier: key_id is required")
	}
	if len(cfg.Pepper) != 32 {
		return nil, errors.New("verifier: subject pepper must be 32 bytes")
	}
	if cfg.Wait < 0 {
		return nil, errors.New("verifier: Wait must not be negative")
	}
	if cfg.Wait == 0 {
		cfg.Wait = defaultWait
	}
	if cfg.PollInterval < 0 {
		return nil, errors.New("verifier: PollInterval must not be negative")
	}
	if cfg.PollInterval == 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.CallTimeout < 0 {
		return nil, errors.New("verifier: CallTimeout must not be negative")
	}
	if cfg.CallTimeout == 0 {
		cfg.CallTimeout = defaultCallTimeout
	}
	if cfg.Clock == nil {
		cfg.Clock = SystemClock{}
	}
	if cfg.Sleep == nil {
		cfg.Sleep = sleepContext
	}
	if cfg.HTTPClient == nil {
		cfg.HTTPClient = &http.Client{}
	}

	manifestCopy := *cfg.Manifest
	manifestCopy.RegisteredServices = append([]string(nil), cfg.Manifest.RegisteredServices...)
	if manifestCopy.Policies != nil {
		manifestCopy.Policies = make(map[string]string, len(cfg.Manifest.Policies))
		for key, value := range cfg.Manifest.Policies {
			manifestCopy.Policies[key] = value
		}
	}
	pepperCopy := append([]byte(nil), cfg.Pepper...)
	signingKeyCopy := append(ed25519.PrivateKey(nil), cfg.SigningKey...)

	return &Service{
		manifest:     &manifestCopy,
		signingKey:   signingKeyCopy,
		publicKey:    signingKeyCopy.Public().(ed25519.PublicKey),
		keyID:        cfg.KeyID,
		pepper:       pepperCopy,
		profileURL:   cfg.ProfileURL,
		ordersURL:    cfg.OrdersURL,
		searchURL:    cfg.SearchURL,
		keysURL:      cfg.KeysURL,
		http:         cfg.HTTPClient,
		clock:        cfg.Clock,
		sleep:        cfg.Sleep,
		wait:         cfg.Wait,
		pollInterval: cfg.PollInterval,
		callTimeout:  cfg.CallTimeout,
		logger:       logger,
	}, nil
}

// Register adds the verifier's internal HTTP endpoint to mux.
func (s *Service) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /internal/v1/evidence", s.handleEvidence)
}

// ManifestHash returns the exact-byte hash of the manifest this verifier owns.
func (s *Service) ManifestHash() string {
	return s.manifest.Hash
}

func (s *Service) handleEvidence(w http.ResponseWriter, r *http.Request) {
	var req evidenceRequest
	if err := api.DecodeJSON(w, r, &req); err != nil {
		api.WriteError(w, http.StatusBadRequest, "invalid_request", "invalid JSON body", nil)
		return
	}
	if !req.RequestID.Valid || !req.UserID.Valid || req.TombstoneEpoch <= 0 {
		api.WriteError(w, http.StatusBadRequest, "invalid_request",
			"request_id and user_id must be UUIDs and tombstone_epoch must be positive", nil)
		return
	}

	raw, failedChecks, err := s.verifyAndSign(r.Context(), req)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		s.logger.Error("verifier evidence generation failed",
			"request_id", req.RequestID.String(), "error", err)
		api.WriteError(w, http.StatusInternalServerError, "internal", "internal server error", nil)
		return
	}
	if len(failedChecks) > 0 {
		s.logger.Warn("verification failed",
			"request_id", req.RequestID.String(),
			"failed_checks", failedChecks,
		)
		api.WriteError(w, http.StatusConflict, "verification_failed", "verification failed",
			verificationFailedDetails{FailedChecks: failedChecks})
		return
	}

	// Write the exact compact envelope bytes the orchestrator will store.
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	if _, err := w.Write(raw); err != nil {
		s.logger.Warn("write evidence response failed", "error", err)
	}
}

func (s *Service) verifyAndSign(ctx context.Context, req evidenceRequest) ([]byte, []string, error) {
	deadline := s.clock.Now().Add(s.wait)
	var lastFailed []string
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		obs, failed := s.observe(ctx, req, deadline)
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		if len(failed) == 0 {
			raw, err := s.buildAndSign(req, obs)
			return raw, nil, err
		}
		lastFailed = failed
		remaining := deadline.Sub(s.clock.Now())
		if remaining <= 0 {
			return nil, lastFailed, nil
		}
		sleepFor := s.pollInterval
		if remaining < sleepFor {
			sleepFor = remaining
		}
		if err := s.sleep(ctx, sleepFor); err != nil {
			return nil, nil, err
		}
	}
}

func (s *Service) buildAndSign(req evidenceRequest, obs observation) ([]byte, error) {
	payload := evidence.Payload{
		SchemaVersion:      evidence.SchemaVersion,
		RequestID:          req.RequestID.String(),
		SubjectRef:         evidence.SubjectRef(s.pepper, req.UserID.String()),
		TombstoneEpoch:     req.TombstoneEpoch,
		VerifiedAt:         evidence.FormatTime(s.clock.Now().UTC()),
		VerifierKeyID:      s.keyID,
		RegisteredServices: append([]string(nil), s.manifest.RegisteredServices...),
		PolicyManifestHash: s.manifest.Hash,
		Services:           obs.services,
		KeyRevocation:      obs.revocation,
		Limitations:        evidence.DefaultLimitations(),
	}
	payloadBytes, err := evidence.MarshalPayload(payload)
	if err != nil {
		return nil, err
	}
	_, raw, err := evidence.SignPayload(payloadBytes, s.keyID, s.signingKey)
	if err != nil {
		return nil, err
	}
	// Self-verify the exact returned bytes against the owned manifest before
	// handing them to the orchestrator.
	trusted := evidence.TrustedKey{KeyID: s.keyID, PublicKey: s.publicKey}
	if _, _, err := evidence.VerifyEnvelope(raw, trusted, s.manifest); err != nil {
		return nil, fmt.Errorf("self-verify signed evidence: %w", err)
	}
	return raw, nil
}

func (s *Service) observe(ctx context.Context, req evidenceRequest, deadline time.Time) (observation, []string) {
	attemptCtx := ctx
	if s.callTimeout > 0 {
		timeout := s.callTimeout
		if remaining := deadline.Sub(s.clock.Now()); remaining > 0 && remaining < timeout {
			timeout = remaining
		}
		if timeout > 0 {
			var cancel context.CancelFunc
			attemptCtx, cancel = context.WithTimeout(ctx, timeout)
			defer cancel()
		}
	}

	var failed []string
	services := make([]evidence.ServiceResult, 0, len(s.manifest.RegisteredServices))
	for _, name := range s.manifest.RegisteredServices {
		switch name {
		case "orders":
			result, failures := s.observeOrders(attemptCtx, req.UserID)
			services = append(services, result)
			failed = append(failed, failures...)
		case "profile":
			result, failures := s.observeProfile(attemptCtx, req.UserID)
			services = append(services, result)
			failed = append(failed, failures...)
		case "search":
			result, failures := s.observeSearch(attemptCtx, req.UserID)
			services = append(services, result)
			failed = append(failed, failures...)
		default:
			failed = append(failed, "unsupported_service_"+sanitizeCheckName(name))
		}
	}

	revocation, failures := s.observeRevocation(attemptCtx, req.UserID)
	failed = append(failed, failures...)
	return observation{services: services, revocation: revocation}, sortedUnique(failed)
}

func (s *Service) observeProfile(ctx context.Context, userID pgtype.UUID) (evidence.ServiceResult, []string) {
	var response profileAttestation
	if err := s.getJSON(ctx, s.profileURL+"/internal/v1/users/"+userID.String()+"/attestation", &response); err != nil {
		return evidence.ServiceResult{}, []string{"profile_unavailable"}
	}
	if response.Service != "profile" || response.ResidualPII < 0 || response.CheckedAt.IsZero() {
		return evidence.ServiceResult{}, []string{"profile_invalid_response"}
	}
	result := evidence.ServiceResult{
		Name:        "profile",
		ResidualPII: response.ResidualPII,
		CheckedAt:   evidence.FormatTime(response.CheckedAt),
	}
	if response.ResidualPII != 0 {
		return result, []string{"profile_residual_pii"}
	}
	return result, nil
}

func (s *Service) observeOrders(ctx context.Context, userID pgtype.UUID) (evidence.ServiceResult, []string) {
	var response ordersAttestation
	if err := s.getJSON(ctx, s.ordersURL+"/internal/v1/users/"+userID.String()+"/attestation", &response); err != nil {
		return evidence.ServiceResult{}, []string{"orders_unavailable"}
	}
	if response.Service != "orders" || response.ResidualPII < 0 ||
		response.RetainedRecords < 0 || response.BrokenReferences < 0 || response.CheckedAt.IsZero() {
		return evidence.ServiceResult{}, []string{"orders_invalid_response"}
	}
	retained := response.RetainedRecords
	broken := response.BrokenReferences
	result := evidence.ServiceResult{
		Name:             "orders",
		ResidualPII:      response.ResidualPII,
		RetainedRecords:  &retained,
		BrokenReferences: &broken,
		CheckedAt:        evidence.FormatTime(response.CheckedAt),
	}
	var failed []string
	if response.ResidualPII != 0 {
		failed = append(failed, "orders_residual_pii")
	}
	if response.BrokenReferences != 0 {
		failed = append(failed, "orders_broken_references")
	}
	return result, failed
}

func (s *Service) observeSearch(ctx context.Context, userID pgtype.UUID) (evidence.ServiceResult, []string) {
	var response searchAttestation
	if err := s.getJSON(ctx, s.searchURL+"/internal/v1/users/"+userID.String()+"/attestation", &response); err != nil {
		return evidence.ServiceResult{}, []string{"search_unavailable"}
	}
	if response.Service != "search" || response.ResidualPII < 0 ||
		response.SourceResidualDocs < 0 || response.DerivedResidualDocs < 0 ||
		response.OutboxPending < 0 || response.IndexLagMS < 0 || response.CheckedAt.IsZero() ||
		response.ResidualPII != response.SourceResidualDocs+response.DerivedResidualDocs {
		return evidence.ServiceResult{}, []string{"search_invalid_response"}
	}
	outbox := response.OutboxPending
	lag := response.IndexLagMS
	result := evidence.ServiceResult{
		Name:          "search",
		ResidualPII:   response.ResidualPII,
		OutboxPending: &outbox,
		IndexLagMS:    &lag,
		CheckedAt:     evidence.FormatTime(response.CheckedAt),
	}
	var failed []string
	if response.ResidualPII != 0 {
		failed = append(failed, "search_residual_pii")
	}
	if response.SourceResidualDocs != 0 {
		failed = append(failed, "search_source_residual")
	}
	if response.DerivedResidualDocs != 0 {
		failed = append(failed, "search_derived_residual")
	}
	if response.OutboxPending != 0 {
		failed = append(failed, "search_outbox_pending")
	}
	return result, failed
}

func (s *Service) observeRevocation(ctx context.Context, userID pgtype.UUID) (evidence.KeyRevocation, []string) {
	var response revocationResponse
	if err := s.getJSON(ctx, s.keysURL+"/internal/v1/users/"+userID.String()+"/revocation", &response); err != nil {
		return evidence.KeyRevocation{}, []string{"keys_unavailable"}
	}
	if !response.Revoked {
		if response.UserID.Valid && response.UserID != userID {
			return evidence.KeyRevocation{}, []string{"keys_invalid_record"}
		}
		return evidence.KeyRevocation{}, []string{"keys_not_revoked"}
	}
	if !response.UserID.Valid || response.UserID != userID ||
		response.RevokedAt == nil || response.RevokedAt.IsZero() ||
		response.LedgerIndex <= 0 || !validLedgerHash(response.LedgerHash) {
		return evidence.KeyRevocation{}, []string{"keys_invalid_record"}
	}
	return evidence.KeyRevocation{
		Revoked:     true,
		RevokedAt:   evidence.FormatTime(*response.RevokedAt),
		LedgerIndex: response.LedgerIndex,
		LedgerHash:  response.LedgerHash,
	}, nil
}

func sanitizeCheckName(value string) string {
	value = strings.TrimSpace(value)
	if len(value) > 32 {
		value = value[:32]
	}
	var b strings.Builder
	for _, r := range value {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return "unknown"
	}
	return b.String()
}

func sortedUnique(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	sort.Strings(values)
	unique := values[:0]
	for _, value := range values {
		if len(unique) == 0 || unique[len(unique)-1] != value {
			unique = append(unique, value)
		}
	}
	return unique
}

func sleepContext(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
