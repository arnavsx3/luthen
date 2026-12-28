// Package evidence defines the signed evidence envelope and payload shared by
// the verifier and the offline CLI. Signatures cover the exact decoded
// payload_b64 bytes; nothing is re-marshaled before verification.
package evidence

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const (
	// SchemaVersion is the supported signed payload schema version.
	SchemaVersion = 1

	SubjectRefPrefix = "hmac-sha256:"
)

// DefaultLimitations are the fixed scope/limitation statements included in
// every payload. Keep them aligned with ADR-007 and Architecture §12.2.
func DefaultLimitations() []string {
	return []string{
		"registered services only",
		"point-in-time observation",
		"scoped key revocation, not true crypto-shredding",
	}
}

// Envelope is the signed wrapper returned by the verifier and stored verbatim
// by the orchestrator. Field order is fixed: payload_b64, signature_b64, key_id.
type Envelope struct {
	PayloadB64   string `json:"payload_b64"`
	SignatureB64 string `json:"signature_b64"`
	KeyID        string `json:"key_id"`
}

// ServiceResult is one registered service's observed attestation result.
// Optional fields are emitted only for the service that reports them, keeping
// the payload field order stable through the fixed struct order.
type ServiceResult struct {
	Name             string `json:"name"`
	ResidualPII      int64  `json:"residual_pii"`
	RetainedRecords  *int64 `json:"retained_records,omitempty"`
	BrokenReferences *int64 `json:"broken_references,omitempty"`
	OutboxPending    *int64 `json:"outbox_pending,omitempty"`
	IndexLagMS       *int64 `json:"index_lag_ms,omitempty"`
	CheckedAt        string `json:"checked_at"`
}

// KeyRevocation records the key service's observed revocation state.
type KeyRevocation struct {
	Revoked     bool   `json:"revoked"`
	RevokedAt   string `json:"revoked_at"`
	LedgerIndex int64  `json:"ledger_index"`
	LedgerHash  string `json:"ledger_hash"`
}

// Payload is the signed JSON object. Struct field order is the payload field
// order; no maps are used so encoding/json emits deterministic bytes.
type Payload struct {
	SchemaVersion      int             `json:"schema_version"`
	RequestID          string          `json:"request_id"`
	SubjectRef         string          `json:"subject_ref"`
	TombstoneEpoch     int64           `json:"tombstone_epoch"`
	VerifiedAt         string          `json:"verified_at"`
	VerifierKeyID      string          `json:"verifier_key_id"`
	RegisteredServices []string        `json:"registered_services"`
	PolicyManifestHash string          `json:"policy_manifest_hash"`
	Services           []ServiceResult `json:"services"`
	KeyRevocation      KeyRevocation   `json:"key_revocation"`
	Limitations        []string        `json:"limitations"`
}

// TrustedKey is a parsed public-only trusted verifier key.
type TrustedKey struct {
	KeyID     string
	PublicKey ed25519.PublicKey
}

type trustedKeyFile struct {
	KeyID        string `json:"key_id"`
	PublicKeyB64 string `json:"public_key_b64"`
}

// SubjectRef computes "hmac-sha256:" + hex(HMAC-SHA256(pepper, lowercase UUID)).
func SubjectRef(pepper []byte, userID string) string {
	canonical := strings.ToLower(strings.TrimSpace(userID))
	mac := hmac.New(sha256.New, pepper)
	_, _ = mac.Write([]byte(canonical))
	return SubjectRefPrefix + hex.EncodeToString(mac.Sum(nil))
}

// FormatTime formats a timestamp as UTC RFC 3339 with nanoseconds.
func FormatTime(t time.Time) string {
	return t.UTC().Format(time.RFC3339Nano)
}

// MarshalPayload serializes the payload once with its fixed struct field order.
func MarshalPayload(payload Payload) ([]byte, error) {
	if len(payload.Limitations) == 0 {
		payload.Limitations = DefaultLimitations()
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal evidence payload: %w", err)
	}
	return data, nil
}

// SignPayload signs the exact payload bytes with Ed25519 and returns the
// envelope plus its compact JSON encoding.
func SignPayload(payloadBytes []byte, keyID string, privateKey ed25519.PrivateKey) (Envelope, []byte, error) {
	if len(payloadBytes) == 0 {
		return Envelope{}, nil, errors.New("sign payload: payload is empty")
	}
	if strings.TrimSpace(keyID) == "" {
		return Envelope{}, nil, errors.New("sign payload: key_id is required")
	}
	if len(privateKey) != ed25519.PrivateKeySize {
		return Envelope{}, nil, errors.New("sign payload: invalid Ed25519 private key")
	}
	signature := ed25519.Sign(privateKey, payloadBytes)
	envelope := Envelope{
		PayloadB64:   base64.StdEncoding.EncodeToString(payloadBytes),
		SignatureB64: base64.StdEncoding.EncodeToString(signature),
		KeyID:        keyID,
	}
	raw, err := json.Marshal(envelope)
	if err != nil {
		return Envelope{}, nil, fmt.Errorf("marshal evidence envelope: %w", err)
	}
	return envelope, raw, nil
}

// DecodeEnvelope parses the envelope, decodes payload_b64 and signature_b64,
// and checks basic encoding bounds. It does not verify the signature.
func DecodeEnvelope(raw []byte) (Envelope, []byte, []byte, error) {
	var envelope Envelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&envelope); err != nil {
		return Envelope{}, nil, nil, fmt.Errorf("decode evidence envelope: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Envelope{}, nil, nil, errors.New("decode evidence envelope: trailing data")
	}
	if strings.TrimSpace(envelope.KeyID) == "" {
		return Envelope{}, nil, nil, errors.New("decode evidence envelope: key_id is required")
	}
	if envelope.PayloadB64 == "" {
		return Envelope{}, nil, nil, errors.New("decode evidence envelope: payload_b64 is required")
	}
	if envelope.SignatureB64 == "" {
		return Envelope{}, nil, nil, errors.New("decode evidence envelope: signature_b64 is required")
	}
	payloadBytes, err := base64.StdEncoding.DecodeString(envelope.PayloadB64)
	if err != nil {
		return Envelope{}, nil, nil, fmt.Errorf("decode evidence envelope: invalid payload_b64: %w", err)
	}
	if len(payloadBytes) == 0 {
		return Envelope{}, nil, nil, errors.New("decode evidence envelope: payload is empty")
	}
	signature, err := base64.StdEncoding.DecodeString(envelope.SignatureB64)
	if err != nil {
		return Envelope{}, nil, nil, fmt.Errorf("decode evidence envelope: invalid signature_b64: %w", err)
	}
	if len(signature) != ed25519.SignatureSize {
		return Envelope{}, nil, nil, fmt.Errorf("decode evidence envelope: signature length %d, want %d", len(signature), ed25519.SignatureSize)
	}
	return envelope, payloadBytes, signature, nil
}

// ValidateEnvelope checks that the response is a well-formed envelope with a
// structurally valid payload. The orchestrator uses this to validate a verifier
// response before storing the raw bytes verbatim. It does not verify a
// signature because the orchestrator does not hold the verifier's public key.
func ValidateEnvelope(raw []byte) (Envelope, error) {
	envelope, payloadBytes, _, err := DecodeEnvelope(raw)
	if err != nil {
		return Envelope{}, err
	}
	payload, err := decodePayload(payloadBytes)
	if err != nil {
		return Envelope{}, err
	}
	if err := validatePayload(payload, envelope.KeyID, nil); err != nil {
		return Envelope{}, err
	}
	return envelope, nil
}

// VerifySignature verifies an Ed25519 signature over exact payload bytes.
func VerifySignature(payloadBytes, signature []byte, publicKey ed25519.PublicKey) error {
	if len(publicKey) != ed25519.PublicKeySize {
		return errors.New("verify evidence: invalid Ed25519 public key")
	}
	if len(signature) != ed25519.SignatureSize {
		return errors.New("verify evidence: invalid Ed25519 signature length")
	}
	if !ed25519.Verify(publicKey, payloadBytes, signature) {
		return errors.New("verify evidence: signature verification failed")
	}
	return nil
}

// VerifyEnvelope verifies the signature over the exact decoded payload_b64
// bytes before parsing or trusting any payload fields. Optional manifest checks
// compare the manifest's exact-file hash and registered services list.
func VerifyEnvelope(raw []byte, trusted TrustedKey, manifest *Manifest) (Envelope, Payload, error) {
	envelope, payloadBytes, signature, err := DecodeEnvelope(raw)
	if err != nil {
		return Envelope{}, Payload{}, err
	}
	if envelope.KeyID != trusted.KeyID {
		return Envelope{}, Payload{}, fmt.Errorf("verify evidence: envelope key_id %q does not match trusted key %q", envelope.KeyID, trusted.KeyID)
	}
	if err := VerifySignature(payloadBytes, signature, trusted.PublicKey); err != nil {
		return Envelope{}, Payload{}, err
	}

	payload, err := decodePayload(payloadBytes)
	if err != nil {
		return Envelope{}, Payload{}, err
	}
	if err := validatePayload(payload, envelope.KeyID, manifest); err != nil {
		return Envelope{}, Payload{}, err
	}
	return envelope, payload, nil
}

func decodePayload(payloadBytes []byte) (Payload, error) {
	var payload Payload
	dec := json.NewDecoder(bytes.NewReader(payloadBytes))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&payload); err != nil {
		return Payload{}, fmt.Errorf("decode evidence payload: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return Payload{}, errors.New("decode evidence payload: trailing data")
	}
	return payload, nil
}

func validatePayload(payload Payload, envelopeKeyID string, manifest *Manifest) error {
	if payload.SchemaVersion != SchemaVersion {
		return fmt.Errorf("verify evidence: unsupported schema_version %d", payload.SchemaVersion)
	}
	if strings.TrimSpace(payload.RequestID) == "" {
		return errors.New("verify evidence: request_id is required")
	}
	if !validSubjectRef(payload.SubjectRef) {
		return errors.New("verify evidence: invalid subject_ref")
	}
	if payload.TombstoneEpoch <= 0 {
		return errors.New("verify evidence: tombstone_epoch must be positive")
	}
	if _, err := time.Parse(time.RFC3339Nano, payload.VerifiedAt); err != nil {
		return errors.New("verify evidence: verified_at must be RFC3339Nano")
	}
	if strings.TrimSpace(payload.VerifierKeyID) == "" || payload.VerifierKeyID != envelopeKeyID {
		return errors.New("verify evidence: payload verifier_key_id does not match envelope key_id")
	}
	if len(payload.RegisteredServices) == 0 {
		return errors.New("verify evidence: registered_services is empty")
	}
	for i, name := range payload.RegisteredServices {
		if name == "" || (i > 0 && payload.RegisteredServices[i-1] >= name) {
			return errors.New("verify evidence: registered_services must be sorted and unique")
		}
	}
	if !validManifestHash(payload.PolicyManifestHash) {
		return errors.New("verify evidence: invalid policy_manifest_hash")
	}
	if len(payload.Services) != len(payload.RegisteredServices) {
		return errors.New("verify evidence: services do not match registered_services")
	}
	for i, result := range payload.Services {
		if result.Name != payload.RegisteredServices[i] {
			return fmt.Errorf("verify evidence: service %d is %q, want %q", i, result.Name, payload.RegisteredServices[i])
		}
		if result.ResidualPII != 0 {
			return fmt.Errorf("verify evidence: service %q residual_pii is %d", result.Name, result.ResidualPII)
		}
		if _, err := time.Parse(time.RFC3339Nano, result.CheckedAt); err != nil {
			return fmt.Errorf("verify evidence: service %q checked_at must be RFC3339Nano", result.Name)
		}
		switch result.Name {
		case "orders":
			if result.RetainedRecords == nil || *result.RetainedRecords < 0 {
				return errors.New("verify evidence: orders retained_records is required")
			}
			if result.BrokenReferences == nil || *result.BrokenReferences != 0 {
				return errors.New("verify evidence: orders broken_references must be 0")
			}
			if result.OutboxPending != nil || result.IndexLagMS != nil {
				return errors.New("verify evidence: orders has search-only fields")
			}
		case "search":
			if result.OutboxPending == nil || *result.OutboxPending != 0 {
				return errors.New("verify evidence: search outbox_pending must be 0")
			}
			if result.IndexLagMS == nil || *result.IndexLagMS < 0 {
				return errors.New("verify evidence: search index_lag_ms is required")
			}
			if result.RetainedRecords != nil || result.BrokenReferences != nil {
				return errors.New("verify evidence: search has orders-only fields")
			}
		default:
			if result.RetainedRecords != nil || result.BrokenReferences != nil ||
				result.OutboxPending != nil || result.IndexLagMS != nil {
				return fmt.Errorf("verify evidence: service %q has unexpected optional fields", result.Name)
			}
		}
	}
	if !payload.KeyRevocation.Revoked || payload.KeyRevocation.LedgerIndex <= 0 ||
		!validHexHash(payload.KeyRevocation.LedgerHash) {
		return errors.New("verify evidence: key_revocation is not confirmed")
	}
	if _, err := time.Parse(time.RFC3339Nano, payload.KeyRevocation.RevokedAt); err != nil {
		return errors.New("verify evidence: key_revocation revoked_at must be RFC3339Nano")
	}
	if !hasLimitations(payload.Limitations) {
		return errors.New("verify evidence: required limitations are missing")
	}
	if manifest != nil {
		if manifest.Hash == "" {
			return errors.New("verify evidence: manifest has no exact-byte hash")
		}
		if payload.PolicyManifestHash != manifest.Hash {
			return fmt.Errorf("verify evidence: manifest hash mismatch: payload %s, expected %s",
				payload.PolicyManifestHash, manifest.Hash)
		}
		if len(payload.RegisteredServices) != len(manifest.RegisteredServices) {
			return errors.New("verify evidence: manifest registered_services mismatch")
		}
		for i, name := range manifest.RegisteredServices {
			if payload.RegisteredServices[i] != name {
				return errors.New("verify evidence: manifest registered_services mismatch")
			}
		}
	}
	return nil
}

func validSubjectRef(value string) bool {
	if !strings.HasPrefix(value, SubjectRefPrefix) {
		return false
	}
	digest := strings.TrimPrefix(value, SubjectRefPrefix)
	return validHexHash(digest)
}

func validManifestHash(value string) bool {
	if !strings.HasPrefix(value, "sha256:") {
		return false
	}
	return validHexHash(strings.TrimPrefix(value, "sha256:"))
}

func validHexHash(value string) bool {
	if len(value) != 64 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32
}

func hasLimitations(limitations []string) bool {
	for _, want := range DefaultLimitations() {
		found := false
		for _, got := range limitations {
			if got == want {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// GenerateSigningKey creates a fresh Ed25519 keypair.
func GenerateSigningKey() (ed25519.PublicKey, ed25519.PrivateKey, error) {
	publicKey, privateKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, nil, fmt.Errorf("generate Ed25519 keypair: %w", err)
	}
	return publicKey, privateKey, nil
}

// MarshalSigningKeyFile encodes the 32-byte Ed25519 seed as base64 with a
// trailing newline. This is the local VERIFIER_SIGNING_KEY_PATH file format.
func MarshalSigningKeyFile(privateKey ed25519.PrivateKey) ([]byte, error) {
	if len(privateKey) != ed25519.PrivateKeySize {
		return nil, errors.New("encode signing key: invalid Ed25519 private key")
	}
	seed := privateKey.Seed()
	return []byte(base64.StdEncoding.EncodeToString(seed) + "\n"), nil
}

// ParseSigningKey parses the base64 32-byte seed file format.
func ParseSigningKey(data []byte) (ed25519.PrivateKey, error) {
	encoded := strings.TrimSpace(string(data))
	if encoded == "" {
		return nil, errors.New("parse signing key: file is empty")
	}
	seed, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("parse signing key: invalid base64: %w", err)
	}
	defer clear(seed)
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("parse signing key: seed is %d bytes, want %d", len(seed), ed25519.SeedSize)
	}
	return ed25519.NewKeyFromSeed(seed), nil
}

// LoadSigningKey reads and parses a local verifier signing key file.
func LoadSigningKey(path string) (ed25519.PrivateKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read signing key: %w", err)
	}
	defer clear(data)
	return ParseSigningKey(data)
}

func (k TrustedKey) wire() trustedKeyFile {
	return trustedKeyFile{
		KeyID:        k.KeyID,
		PublicKeyB64: base64.StdEncoding.EncodeToString(k.PublicKey),
	}
}

// MarshalTrustedKeyFile returns compact trusted-key JSON with a trailing newline.
func MarshalTrustedKeyFile(key TrustedKey) ([]byte, error) {
	if strings.TrimSpace(key.KeyID) == "" {
		return nil, errors.New("encode trusted key: key_id is required")
	}
	if len(key.PublicKey) != ed25519.PublicKeySize {
		return nil, errors.New("encode trusted key: invalid Ed25519 public key")
	}
	data, err := json.Marshal(key.wire())
	if err != nil {
		return nil, fmt.Errorf("encode trusted key: %w", err)
	}
	return append(data, '\n'), nil
}

// ParseTrustedKey parses public-key-only trusted key JSON.
func ParseTrustedKey(data []byte) (TrustedKey, error) {
	var wire trustedKeyFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&wire); err != nil {
		return TrustedKey{}, fmt.Errorf("parse trusted key: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return TrustedKey{}, errors.New("parse trusted key: trailing data")
	}
	if strings.TrimSpace(wire.KeyID) == "" {
		return TrustedKey{}, errors.New("parse trusted key: key_id is required")
	}
	publicKey, err := base64.StdEncoding.DecodeString(wire.PublicKeyB64)
	if err != nil {
		return TrustedKey{}, fmt.Errorf("parse trusted key: invalid public_key_b64: %w", err)
	}
	if len(publicKey) != ed25519.PublicKeySize {
		return TrustedKey{}, fmt.Errorf("parse trusted key: public key is %d bytes, want %d",
			len(publicKey), ed25519.PublicKeySize)
	}
	return TrustedKey{KeyID: wire.KeyID, PublicKey: ed25519.PublicKey(publicKey)}, nil
}

// LoadTrustedKey reads and parses a trusted-key JSON file.
func LoadTrustedKey(path string) (TrustedKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return TrustedKey{}, fmt.Errorf("read trusted key: %w", err)
	}
	return ParseTrustedKey(data)
}

// ParsePepperB64 parses the verifier's 32-byte HMAC pepper.
func ParsePepperB64(value string) ([]byte, error) {
	encoded := strings.TrimSpace(value)
	if encoded == "" {
		return nil, errors.New("parse pepper: value is empty")
	}
	pepper, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, fmt.Errorf("parse pepper: invalid base64: %w", err)
	}
	if len(pepper) != 32 {
		return nil, fmt.Errorf("parse pepper: decoded to %d bytes, want 32", len(pepper))
	}
	return pepper, nil
}

// WriteSigningKeyFile writes a private seed file atomically with mode 0600.
func WriteSigningKeyFile(path string, privateKey ed25519.PrivateKey) error {
	data, err := MarshalSigningKeyFile(privateKey)
	if err != nil {
		return err
	}
	defer clear(data)
	return writeFileAtomic(path, data, 0o600)
}

// WriteTrustedKeyFile writes a public trusted-key JSON file with mode 0644.
func WriteTrustedKeyFile(path string, key TrustedKey) error {
	data, err := MarshalTrustedKeyFile(key)
	if err != nil {
		return err
	}
	return writeFileAtomic(path, data, 0o644)
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create key directory: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	if err := tmp.Chmod(mode); err != nil {
		cleanup()
		return fmt.Errorf("set file mode: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		cleanup()
		return fmt.Errorf("write file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		cleanup()
		return fmt.Errorf("sync file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("close file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		_ = os.Remove(tmpName)
		return fmt.Errorf("rename file: %w", err)
	}
	if err := os.Chmod(path, mode); err != nil {
		return fmt.Errorf("restrict file permissions: %w", err)
	}
	dirHandle, err := os.Open(dir)
	if err != nil {
		return fmt.Errorf("open key directory for sync: %w", err)
	}
	defer dirHandle.Close()
	if err := dirHandle.Sync(); err != nil {
		return fmt.Errorf("sync key directory: %w", err)
	}
	return nil
}
