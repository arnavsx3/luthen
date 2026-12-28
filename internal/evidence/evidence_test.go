package evidence

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"strings"
	"testing"
)

func TestDefaultLimitations(t *testing.T) {
	want := []string{
		"registered services only",
		"point-in-time observation",
		"scoped key revocation, not true crypto-shredding",
	}
	got := DefaultLimitations()
	if len(got) != len(want) {
		t.Fatalf("DefaultLimitations() = %v, want %v", got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("DefaultLimitations()[%d] = %q, want %q", i, got[i], want[i])
		}
	}
}

func TestSubjectRefUsesHMACOfCanonicalLowercaseUUID(t *testing.T) {
	pepper := bytes.Repeat([]byte{0x42}, 32)
	userID := "11111111-1111-4111-8111-111111111111"
	ref := SubjectRef(pepper, userID)

	mac := hmac.New(sha256.New, pepper)
	mac.Write([]byte(userID))
	want := "hmac-sha256:" + hex.EncodeToString(mac.Sum(nil))
	if ref != want {
		t.Fatalf("SubjectRef() = %q, want %q", ref, want)
	}
	if strings.Contains(ref, userID) {
		t.Fatal("subject_ref contains raw user ID")
	}
	if upper := SubjectRef(pepper, strings.ToUpper(userID)+"  "); upper != ref {
		t.Fatalf("SubjectRef did not canonicalize UUID: %q vs %q", upper, ref)
	}
	if other := SubjectRef(bytes.Repeat([]byte{0x43}, 32), userID); other == ref {
		t.Fatal("subject_ref did not depend on pepper")
	}
}

func testSigningKey(t *testing.T) (ed25519.PublicKey, ed25519.PrivateKey) {
	t.Helper()
	seed := make([]byte, ed25519.SeedSize)
	for i := range seed {
		seed[i] = byte(i + 1)
	}
	privateKey := ed25519.NewKeyFromSeed(seed)
	publicKey := privateKey.Public().(ed25519.PublicKey)
	return publicKey, privateKey
}

func testPayload() Payload {
	retained := int64(2)
	broken := int64(0)
	outbox := int64(0)
	lag := int64(0)
	return Payload{
		SchemaVersion:      SchemaVersion,
		RequestID:          "22222222-2222-4222-8222-222222222222",
		SubjectRef:         SubjectRef(bytes.Repeat([]byte{0x42}, 32), "11111111-1111-4111-8111-111111111111"),
		TombstoneEpoch:     1,
		VerifiedAt:         "2026-12-21T20:00:00.123456789Z",
		VerifierKeyID:      "verifier-dev-1",
		RegisteredServices: []string{"orders", "profile", "search"},
		PolicyManifestHash: "sha256:" + strings.Repeat("ab", 32),
		Services: []ServiceResult{
			{
				Name:             "orders",
				ResidualPII:      0,
				RetainedRecords:  &retained,
				BrokenReferences: &broken,
				CheckedAt:        "2026-12-21T19:59:59Z",
			},
			{
				Name:        "profile",
				ResidualPII: 0,
				CheckedAt:   "2026-12-21T19:59:59Z",
			},
			{
				Name:          "search",
				ResidualPII:   0,
				OutboxPending: &outbox,
				IndexLagMS:    &lag,
				CheckedAt:     "2026-12-21T19:59:59Z",
			},
		},
		KeyRevocation: KeyRevocation{
			Revoked:     true,
			RevokedAt:   "2026-12-21T19:59:58Z",
			LedgerIndex: 1,
			LedgerHash:  strings.Repeat("cd", 32),
		},
		Limitations: DefaultLimitations(),
	}
}

func signedEnvelope(t *testing.T, payload Payload, keyID string, privateKey ed25519.PrivateKey) ([]byte, []byte) {
	t.Helper()
	payloadBytes, err := MarshalPayload(payload)
	if err != nil {
		t.Fatalf("MarshalPayload: %v", err)
	}
	_, raw, err := SignPayload(payloadBytes, keyID, privateKey)
	if err != nil {
		t.Fatalf("SignPayload: %v", err)
	}
	return payloadBytes, raw
}

func testTrustedKey(publicKey ed25519.PublicKey, keyID string) TrustedKey {
	return TrustedKey{KeyID: keyID, PublicKey: publicKey}
}

func TestMarshalPayloadFieldOrderAndOptionalFields(t *testing.T) {
	payload := testPayload()
	payload.Limitations = nil
	payloadBytes, err := MarshalPayload(payload)
	if err != nil {
		t.Fatalf("MarshalPayload: %v", err)
	}
	got := string(payloadBytes)

	order := []string{
		`"schema_version"`, `"request_id"`, `"subject_ref"`, `"tombstone_epoch"`,
		`"verified_at"`, `"verifier_key_id"`, `"registered_services"`,
		`"policy_manifest_hash"`, `"services"`, `"key_revocation"`, `"limitations"`,
	}
	last := -1
	for _, field := range order {
		idx := strings.Index(got, field)
		if idx < 0 {
			t.Fatalf("payload missing %s: %s", field, got)
		}
		if idx <= last {
			t.Fatalf("payload field %s out of order: %s", field, got)
		}
		last = idx
	}

	if !strings.Contains(got, `"name":"orders","residual_pii":0,"retained_records":2,"broken_references":0,`) {
		t.Fatalf("orders service result unexpected: %s", got)
	}
	if !strings.Contains(got, `"name":"profile","residual_pii":0,"checked_at":`) {
		t.Fatalf("profile service result should omit orders/search fields: %s", got)
	}
	if !strings.Contains(got, `"name":"search","residual_pii":0,"outbox_pending":0,"index_lag_ms":0,`) {
		t.Fatalf("search service result unexpected: %s", got)
	}
	if !strings.Contains(got, `"limitations":["registered services only","point-in-time observation","scoped key revocation, not true crypto-shredding"]`) {
		t.Fatalf("default limitations missing from payload: %s", got)
	}
}

func TestEnvelopeFieldOrderAndSignVerify(t *testing.T) {
	publicKey, privateKey := testSigningKey(t)
	trusted := testTrustedKey(publicKey, "verifier-dev-1")
	payload := testPayload()
	payloadBytes, raw := signedEnvelope(t, payload, trusted.KeyID, privateKey)

	gotRaw := string(raw)
	first := strings.Index(gotRaw, `"payload_b64"`)
	second := strings.Index(gotRaw, `"signature_b64"`)
	third := strings.Index(gotRaw, `"key_id"`)
	if first < 0 || second <= first || third <= second {
		t.Fatalf("envelope field order wrong: %s", gotRaw)
	}
	if strings.Contains(gotRaw, payload.RequestID) || strings.Contains(gotRaw, "11111111-1111-4111-8111-111111111111") {
		t.Fatal("envelope JSON unexpectedly contains raw IDs")
	}

	envelope, decodedPayload, signature, err := DecodeEnvelope(raw)
	if err != nil {
		t.Fatalf("DecodeEnvelope: %v", err)
	}
	if !bytes.Equal(decodedPayload, payloadBytes) {
		t.Fatal("decoded payload bytes differ from signed payload bytes")
	}
	if envelope.KeyID != trusted.KeyID {
		t.Fatalf("envelope key_id = %q, want %q", envelope.KeyID, trusted.KeyID)
	}
	if len(signature) != ed25519.SignatureSize {
		t.Fatalf("signature length = %d, want %d", len(signature), ed25519.SignatureSize)
	}
	if err := VerifySignature(decodedPayload, signature, publicKey); err != nil {
		t.Fatalf("VerifySignature: %v", err)
	}

	verifiedEnvelope, verifiedPayload, err := VerifyEnvelope(raw, trusted, nil)
	if err != nil {
		t.Fatalf("VerifyEnvelope: %v", err)
	}
	if verifiedEnvelope != envelope {
		t.Fatalf("verified envelope = %+v, want %+v", verifiedEnvelope, envelope)
	}
	if verifiedPayload.RequestID != payload.RequestID ||
		verifiedPayload.SubjectRef != payload.SubjectRef ||
		verifiedPayload.TombstoneEpoch != payload.TombstoneEpoch {
		t.Fatalf("verified payload = %+v", verifiedPayload)
	}
}
