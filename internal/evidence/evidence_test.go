package evidence

import (
	"bytes"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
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

func TestVerifyEnvelopeSignsExactBytesNotRemarshaledJSON(t *testing.T) {
	publicKey, privateKey := testSigningKey(t)
	trusted := testTrustedKey(publicKey, "test-key")
	payload := testPayload()
	payload.VerifierKeyID = trusted.KeyID

	compact, err := MarshalPayload(payload)
	if err != nil {
		t.Fatalf("MarshalPayload: %v", err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, compact, "", "  "); err != nil {
		t.Fatalf("json.Indent: %v", err)
	}
	prettyBytes := pretty.Bytes()
	if bytes.Equal(prettyBytes, compact) {
		t.Fatal("indented payload unexpectedly equals compact payload")
	}

	// Signing non-compact bytes still verifies because verification checks the
	// exact decoded payload_b64 bytes rather than re-marshaling a struct.
	_, prettyRaw, err := SignPayload(prettyBytes, trusted.KeyID, privateKey)
	if err != nil {
		t.Fatalf("SignPayload(pretty): %v", err)
	}
	if _, _, err := VerifyEnvelope(prettyRaw, trusted, nil); err != nil {
		t.Fatalf("VerifyEnvelope rejected exact non-compact signed bytes: %v", err)
	}

	// A signature over compact bytes must not verify when the payload bytes
	// are changed to an equivalent-but-different serialization.
	signature := ed25519.Sign(privateKey, compact)
	tampered := Envelope{
		PayloadB64:   base64.StdEncoding.EncodeToString(prettyBytes),
		SignatureB64: base64.StdEncoding.EncodeToString(signature),
		KeyID:        trusted.KeyID,
	}
	tamperedRaw, err := json.Marshal(tampered)
	if err != nil {
		t.Fatalf("marshal tampered envelope: %v", err)
	}
	if _, _, err := VerifyEnvelope(tamperedRaw, trusted, nil); err == nil {
		t.Fatal("VerifyEnvelope accepted signature over different payload bytes")
	}
}

func TestVerifyEnvelopeRejectsTamperingAndSemanticFailures(t *testing.T) {
	publicKey, privateKey := testSigningKey(t)
	trusted := testTrustedKey(publicKey, "verifier-dev-1")
	_, raw := signedEnvelope(t, testPayload(), trusted.KeyID, privateKey)
	validEnvelope, _, _, err := DecodeEnvelope(raw)
	if err != nil {
		t.Fatalf("DecodeEnvelope(valid): %v", err)
	}

	t.Run("tampered payload bytes", func(t *testing.T) {
		envelope, payloadBytes, signature, err := DecodeEnvelope(raw)
		if err != nil {
			t.Fatalf("DecodeEnvelope: %v", err)
		}
		tamperedPayload := bytes.Replace(payloadBytes, []byte(`"tombstone_epoch":1`), []byte(`"tombstone_epoch":2`), 1)
		if bytes.Equal(tamperedPayload, payloadBytes) {
			t.Fatal("payload replacement did not change bytes")
		}
		tampered := Envelope{
			PayloadB64:   base64.StdEncoding.EncodeToString(tamperedPayload),
			SignatureB64: envelope.SignatureB64,
			KeyID:        envelope.KeyID,
		}
		tamperedRaw, _ := json.Marshal(tampered)
		if _, _, err := VerifyEnvelope(tamperedRaw, trusted, nil); err == nil {
			t.Fatal("accepted tampered payload")
		}
		if len(signature) != ed25519.SignatureSize {
			t.Fatalf("unexpected signature length %d", len(signature))
		}
	})

	t.Run("tampered signature", func(t *testing.T) {
		envelope, _, signature, err := DecodeEnvelope(raw)
		if err != nil {
			t.Fatalf("DecodeEnvelope: %v", err)
		}
		signature[0] ^= 0xff
		envelope.SignatureB64 = base64.StdEncoding.EncodeToString(signature)
		tamperedRaw, _ := json.Marshal(envelope)
		if _, _, err := VerifyEnvelope(tamperedRaw, trusted, nil); err == nil {
			t.Fatal("accepted tampered signature")
		}
	})

	t.Run("key id mismatch with trusted key", func(t *testing.T) {
		envelope, _, _, err := DecodeEnvelope(raw)
		if err != nil {
			t.Fatalf("DecodeEnvelope: %v", err)
		}
		envelope.KeyID = "other-key"
		tamperedRaw, _ := json.Marshal(envelope)
		if _, _, err := VerifyEnvelope(tamperedRaw, trusted, nil); err == nil {
			t.Fatal("accepted envelope with mismatched key_id")
		}
	})

	t.Run("wrong trusted public key", func(t *testing.T) {
		otherPublic, _ := testSigningKey(t)
		otherPublic[0] ^= 0xff
		_, _, err := VerifyEnvelope(raw, testTrustedKey(otherPublic, trusted.KeyID), nil)
		if err == nil {
			t.Fatal("accepted envelope with wrong trusted public key")
		}
	})

	t.Run("envelope invalid encoding", func(t *testing.T) {
		cases := []string{
			``,
			`not json`,
			`{"payload_b64":"` + validEnvelope.PayloadB64 + `","signature_b64":"` + validEnvelope.SignatureB64 + `","key_id":"verifier-dev-1","extra":true}`,
			`{"payload_b64":"` + validEnvelope.PayloadB64 + `","signature_b64":"` + validEnvelope.SignatureB64 + `","key_id":"verifier-dev-1"}{}`,
			`{"payload_b64":"***","signature_b64":"` + validEnvelope.SignatureB64 + `","key_id":"verifier-dev-1"}`,
			`{"payload_b64":"` + validEnvelope.PayloadB64 + `","signature_b64":"` + base64.StdEncoding.EncodeToString([]byte("short")) + `","key_id":"verifier-dev-1"}`,
			`{"payload_b64":"` + validEnvelope.PayloadB64 + `","signature_b64":"` + validEnvelope.SignatureB64 + `","key_id":""}`,
		}
		for i, rawCase := range cases {
			if _, _, _, err := DecodeEnvelope([]byte(rawCase)); err == nil {
				t.Errorf("case %d: DecodeEnvelope accepted malformed envelope", i)
			}
		}
	})

	semanticCases := []struct {
		name   string
		mutate func(*Payload)
	}{
		{name: "schema version", mutate: func(p *Payload) { p.SchemaVersion = 2 }},
		{name: "empty request id", mutate: func(p *Payload) { p.RequestID = "" }},
		{name: "subject ref", mutate: func(p *Payload) { p.SubjectRef = "user:123" }},
		{name: "tombstone epoch", mutate: func(p *Payload) { p.TombstoneEpoch = 0 }},
		{name: "verified at", mutate: func(p *Payload) { p.VerifiedAt = "yesterday" }},
		{name: "verifier key id", mutate: func(p *Payload) { p.VerifierKeyID = "someone-else" }},
		{name: "unsorted services", mutate: func(p *Payload) {
			p.RegisteredServices = []string{"profile", "orders", "search"}
			p.Services[0], p.Services[1] = p.Services[1], p.Services[0]
		}},
		{name: "service count mismatch", mutate: func(p *Payload) {
			p.RegisteredServices = []string{"orders", "profile"}
		}},
		{name: "service name mismatch", mutate: func(p *Payload) {
			p.Services[0].Name = "profile"
		}},
		{name: "manifest hash format", mutate: func(p *Payload) { p.PolicyManifestHash = "md5:abc" }},
		{name: "orders residual pii", mutate: func(p *Payload) { p.Services[0].ResidualPII = 1 }},
		{name: "orders missing retained", mutate: func(p *Payload) { p.Services[0].RetainedRecords = nil }},
		{name: "orders broken references", mutate: func(p *Payload) {
			broken := int64(1)
			p.Services[0].BrokenReferences = &broken
		}},
		{name: "orders search field", mutate: func(p *Payload) {
			outbox := int64(0)
			p.Services[0].OutboxPending = &outbox
		}},
		{name: "profile residual pii", mutate: func(p *Payload) { p.Services[1].ResidualPII = 1 }},
		{name: "profile optional field", mutate: func(p *Payload) {
			retained := int64(0)
			p.Services[1].RetainedRecords = &retained
		}},
		{name: "search residual pii", mutate: func(p *Payload) { p.Services[2].ResidualPII = 2 }},
		{name: "search outbox pending", mutate: func(p *Payload) {
			pending := int64(1)
			p.Services[2].OutboxPending = &pending
		}},
		{name: "search index lag negative", mutate: func(p *Payload) {
			lag := int64(-1)
			p.Services[2].IndexLagMS = &lag
		}},
		{name: "search orders field", mutate: func(p *Payload) {
			retained := int64(0)
			p.Services[2].RetainedRecords = &retained
		}},
		{name: "revocation false", mutate: func(p *Payload) { p.KeyRevocation.Revoked = false }},
		{name: "revocation index", mutate: func(p *Payload) { p.KeyRevocation.LedgerIndex = 0 }},
		{name: "revocation hash", mutate: func(p *Payload) { p.KeyRevocation.LedgerHash = "short" }},
		{name: "revocation time", mutate: func(p *Payload) { p.KeyRevocation.RevokedAt = "not-a-time" }},
		{name: "missing limitation", mutate: func(p *Payload) {
			p.Limitations = p.Limitations[:2]
		}},
		{name: "wrong limitation text", mutate: func(p *Payload) {
			p.Limitations[0] = "all services"
		}},
	}
	for _, tc := range semanticCases {
		t.Run(tc.name, func(t *testing.T) {
			payload := testPayload()
			tc.mutate(&payload)
			payloadBytes, err := MarshalPayload(payload)
			if err != nil {
				t.Fatalf("MarshalPayload: %v", err)
			}
			_, raw, err := SignPayload(payloadBytes, trusted.KeyID, privateKey)
			if err != nil {
				t.Fatalf("SignPayload: %v", err)
			}
			if _, _, err := VerifyEnvelope(raw, trusted, nil); err == nil {
				t.Fatalf("VerifyEnvelope accepted payload case %q", tc.name)
			}
			if _, err := ValidateEnvelope(raw); err == nil {
				t.Fatalf("ValidateEnvelope accepted payload case %q", tc.name)
			}
		})
	}
}

func TestValidateEnvelopeAcceptsSignedValidPayload(t *testing.T) {
	_, privateKey := testSigningKey(t)
	_, raw := signedEnvelope(t, testPayload(), "verifier-dev-1", privateKey)
	envelope, err := ValidateEnvelope(raw)
	if err != nil {
		t.Fatalf("ValidateEnvelope: %v", err)
	}
	if envelope.KeyID != "verifier-dev-1" {
		t.Fatalf("envelope key_id = %q", envelope.KeyID)
	}
	if _, err := ValidateEnvelope([]byte(`{"payload_b64":"e30=","signature_b64":"` +
		base64.StdEncoding.EncodeToString(make([]byte, ed25519.SignatureSize)) + `","key_id":"k"}`)); err == nil {
		t.Fatal("ValidateEnvelope accepted empty JSON object payload")
	}
}

func TestManifestExactBytesHashAndVerification(t *testing.T) {
	path := filepath.Join("..", "..", "config", "policy-manifest.json")
	fileBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read manifest fixture: %v", err)
	}
	manifest, err := LoadManifestFile(path)
	if err != nil {
		t.Fatalf("LoadManifestFile: %v", err)
	}
	sum := sha256.Sum256(fileBytes)
	wantHash := "sha256:" + hex.EncodeToString(sum[:])
	if manifest.Hash != wantHash {
		t.Fatalf("manifest hash = %q, want %q", manifest.Hash, wantHash)
	}
	if manifest.SchemaVersion != 1 || manifest.KeyPolicy != "revoke_by_user" {
		t.Fatalf("manifest = %+v", manifest)
	}
	if got := strings.Join(manifest.RegisteredServices, ","); got != "orders,profile,search" {
		t.Fatalf("registered_services = %q", got)
	}
	if manifest.Policies["orders"] != "anonymize_retain" ||
		manifest.Policies["profile"] != "delete" ||
		manifest.Policies["search"] != "evict" {
		t.Fatalf("policies = %v", manifest.Policies)
	}

	// Changing even trailing whitespace changes the exact-byte hash.
	altBytes := append(append([]byte(nil), fileBytes...), '\n')
	altManifest, err := ParseManifest(altBytes)
	if err != nil {
		t.Fatalf("ParseManifest(alt): %v", err)
	}
	if altManifest.Hash == manifest.Hash {
		t.Fatal("manifest hash did not change when exact bytes changed")
	}

	publicKey, privateKey := testSigningKey(t)
	trusted := testTrustedKey(publicKey, "verifier-dev-1")
	payload := testPayload()
	payload.PolicyManifestHash = manifest.Hash
	_, raw := signedEnvelope(t, payload, trusted.KeyID, privateKey)

	if _, _, err := VerifyEnvelope(raw, trusted, manifest); err != nil {
		t.Fatalf("VerifyEnvelope with matching manifest: %v", err)
	}
	if _, _, err := VerifyEnvelope(raw, trusted, altManifest); err == nil {
		t.Fatal("VerifyEnvelope accepted manifest hash mismatch")
	}

	serviceMismatch := *manifest
	serviceMismatch.RegisteredServices = []string{"orders", "profile"}
	if _, _, err := VerifyEnvelope(raw, trusted, &serviceMismatch); err == nil {
		t.Fatal("VerifyEnvelope accepted manifest service list mismatch")
	}

	// A partial payload that omits a registered service must fail validation
	// against the full manifest even though its signature is valid.
	partial := testPayload()
	partial.PolicyManifestHash = manifest.Hash
	partial.RegisteredServices = []string{"orders", "profile"}
	partial.Services = partial.Services[:2]
	partialBytes, err := MarshalPayload(partial)
	if err != nil {
		t.Fatalf("MarshalPayload(partial): %v", err)
	}
	_, partialRaw, err := SignPayload(partialBytes, trusted.KeyID, privateKey)
	if err != nil {
		t.Fatalf("SignPayload(partial): %v", err)
	}
	if _, _, err := VerifyEnvelope(partialRaw, trusted, manifest); err == nil {
		t.Fatal("VerifyEnvelope accepted partial payload against full manifest")
	}
}

func TestVerifyEnvelopeRejectsUnknownPayloadFieldsAndTrailingData(t *testing.T) {
	publicKey, privateKey := testSigningKey(t)
	trusted := testTrustedKey(publicKey, "verifier-dev-1")
	payloadBytes, err := MarshalPayload(testPayload())
	if err != nil {
		t.Fatalf("MarshalPayload: %v", err)
	}
	withExtra := bytes.Replace(payloadBytes, []byte(`{"schema_version":1`),
		[]byte(`{"schema_version":1,"extra":true`), 1)
	if bytes.Equal(withExtra, payloadBytes) {
		t.Fatal("payload replacement did not apply")
	}
	trailing := append(append([]byte(nil), payloadBytes...), []byte(`{}`)...)

	for name, rawPayload := range map[string][]byte{
		"unknown field": withExtra,
		"trailing data": trailing,
	} {
		t.Run(name, func(t *testing.T) {
			_, raw, err := SignPayload(rawPayload, trusted.KeyID, privateKey)
			if err != nil {
				t.Fatalf("SignPayload: %v", err)
			}
			if _, _, err := VerifyEnvelope(raw, trusted, nil); err == nil {
				t.Fatalf("VerifyEnvelope accepted payload with %s", name)
			}
		})
	}
}

func TestParseManifestRejectsInvalidManifests(t *testing.T) {
	base := `{
  "schema_version": 1,
  "registered_services": ["orders", "profile", "search"],
  "policies": {
    "orders": "anonymize_retain",
    "profile": "delete",
    "search": "evict"
  },
  "key_policy": "revoke_by_user"
}
`
	if _, err := ParseManifest([]byte(base)); err != nil {
		t.Fatalf("ParseManifest(base): %v", err)
	}
	cases := []struct {
		name string
		body string
	}{
		{name: "unknown field", body: strings.Replace(base, `"key_policy"`, `"extra": 1, "key_policy"`, 1)},
		{name: "trailing data", body: base + `{}`},
		{name: "schema version", body: strings.Replace(base, `"schema_version": 1`, `"schema_version": 2`, 1)},
		{name: "empty services", body: `{"schema_version":1,"registered_services":[],"policies":{},"key_policy":"revoke_by_user"}`},
		{name: "unsorted services", body: strings.Replace(base, `["orders", "profile", "search"]`, `["profile", "orders", "search"]`, 1)},
		{name: "unsupported service", body: strings.Replace(base, `"search"`, `"analytics"`, 1)},
		{name: "missing policy", body: strings.Replace(base, `    "orders": "anonymize_retain",
`, ``, 1)},
		{name: "unregistered policy", body: strings.Replace(base, `    "search": "evict"`, `    "search": "evict",
    "analytics": "delete"`, 1)},
		{name: "blank policy", body: strings.Replace(base, `"delete"`, `""`, 1)},
		{name: "bad key policy", body: strings.Replace(base, `"revoke_by_user"`, `"retain"`, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ParseManifest([]byte(tc.body)); err == nil {
				t.Fatalf("ParseManifest accepted case %q", tc.name)
			}
		})
	}
}

func TestTrustedKeyAndSigningKeyFiles(t *testing.T) {
	dir := t.TempDir()
	publicKey, privateKey := testSigningKey(t)

	signingPath := filepath.Join(dir, "keys", "verifier-signing-key")
	if err := WriteSigningKeyFile(signingPath, privateKey); err != nil {
		t.Fatalf("WriteSigningKeyFile: %v", err)
	}
	info, err := os.Stat(signingPath)
	if err != nil {
		t.Fatalf("stat signing key: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("signing key mode = %o, want 600", info.Mode().Perm())
	}
	fileBytes, err := os.ReadFile(signingPath)
	if err != nil {
		t.Fatalf("read signing key: %v", err)
	}
	if strings.Contains(string(fileBytes), string(privateKey)) {
		t.Fatal("signing key file contains raw private key bytes")
	}
	decodedSeed, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(fileBytes)))
	if err != nil || !bytes.Equal(decodedSeed, privateKey.Seed()) {
		t.Fatalf("signing key file is not the base64 seed: err=%v", err)
	}
	loaded, err := LoadSigningKey(signingPath)
	if err != nil {
		t.Fatalf("LoadSigningKey: %v", err)
	}
	if !bytes.Equal(loaded, privateKey) {
		t.Fatal("loaded signing key differs from generated key")
	}

	trusted := TrustedKey{KeyID: "verifier-dev-1", PublicKey: publicKey}
	trustedPath := filepath.Join(dir, "verifier.pub.json")
	if err := WriteTrustedKeyFile(trustedPath, trusted); err != nil {
		t.Fatalf("WriteTrustedKeyFile: %v", err)
	}
	trustedInfo, err := os.Stat(trustedPath)
	if err != nil {
		t.Fatalf("stat trusted key: %v", err)
	}
	if trustedInfo.Mode().Perm() != 0o644 {
		t.Fatalf("trusted key mode = %o, want 644", trustedInfo.Mode().Perm())
	}
	trustedBytes, _ := os.ReadFile(trustedPath)
	if strings.Contains(string(trustedBytes), base64.StdEncoding.EncodeToString(privateKey.Seed())) {
		t.Fatal("trusted key file leaked signing seed")
	}
	var wire map[string]string
	if err := json.Unmarshal(trustedBytes, &wire); err != nil {
		t.Fatalf("decode trusted key JSON: %v", err)
	}
	if len(wire) != 2 || wire["key_id"] != "verifier-dev-1" || wire["public_key_b64"] == "" {
		t.Fatalf("trusted key wire = %v", wire)
	}
	loadedTrusted, err := LoadTrustedKey(trustedPath)
	if err != nil {
		t.Fatalf("LoadTrustedKey: %v", err)
	}
	if loadedTrusted.KeyID != trusted.KeyID || !bytes.Equal(loadedTrusted.PublicKey, trusted.PublicKey) {
		t.Fatal("loaded trusted key differs from written key")
	}

	invalidTrusted := []string{
		`not json`,
		`{"key_id":"k","public_key_b64":"` + base64.StdEncoding.EncodeToString(publicKey) + `"} {}`,
		`{"key_id":"","public_key_b64":"` + base64.StdEncoding.EncodeToString(publicKey) + `"}`,
		`{"key_id":"k","public_key_b64":"***"}`,
		`{"key_id":"k","public_key_b64":"` + base64.StdEncoding.EncodeToString(publicKey[:16]) + `"}`,
		`{"key_id":"k","public_key_b64":"` + base64.StdEncoding.EncodeToString(publicKey) + `","secret":"x"}`,
	}
	for i, raw := range invalidTrusted {
		if _, err := ParseTrustedKey([]byte(raw)); err == nil {
			t.Errorf("invalid trusted key case %d accepted", i)
		}
	}

	invalidSigning := []string{"", "not base64", base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.StdEncoding.EncodeToString(make([]byte, 33))}
	for i, raw := range invalidSigning {
		if _, err := ParseSigningKey([]byte(raw)); err == nil {
			t.Errorf("invalid signing key case %d accepted", i)
		}
	}
}

func TestParsePepperB64(t *testing.T) {
	want := bytes.Repeat([]byte{0x7f}, 32)
	encoded := base64.StdEncoding.EncodeToString(want)
	got, err := ParsePepperB64(" " + encoded + "\n")
	if err != nil {
		t.Fatalf("ParsePepperB64: %v", err)
	}
	if !bytes.Equal(got, want) {
		t.Fatal("parsed pepper differs")
	}
	for _, invalid := range []string{"", "not base64", base64.StdEncoding.EncodeToString(make([]byte, 31)), base64.StdEncoding.EncodeToString(make([]byte, 33))} {
		if _, err := ParsePepperB64(invalid); err == nil {
			t.Errorf("ParsePepperB64 accepted %q", invalid)
		}
	}
}

func TestFormatTimeUsesUTCRFC3339Nano(t *testing.T) {
	ts := time.Date(2026, 12, 21, 21, 30, 0, 123000000, time.FixedZone("IST", 5*3600+1800))
	if got := FormatTime(ts); got != "2026-12-21T16:00:00.123Z" {
		t.Fatalf("FormatTime = %q", got)
	}
}
