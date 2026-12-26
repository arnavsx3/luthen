package keys

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func validLedgerRecordLine(t *testing.T, record LedgerRecord) []byte {
	t.Helper()
	payload, err := json.Marshal(record)
	if err != nil {
		t.Fatalf("marshal ledger record: %v", err)
	}
	sum := sha256.Sum256(payload)
	line := make([]byte, 0, len(payload)+66)
	line = append(line, []byte(hex.EncodeToString(sum[:]))...)
	line = append(line, ' ')
	line = append(line, payload...)
	line = append(line, '\n')
	return line
}

func testRecord(index int64, prevHash string, userID, requestID string, epoch int64, at time.Time) LedgerRecord {
	return LedgerRecord{
		Index:           index,
		PrevHash:        prevHash,
		Type:            ledgerTypeRevoke,
		UserID:          userID,
		KeyIDs:          []string{},
		RevocationEpoch: epoch,
		RequestID:       requestID,
		RevokedAt:       at,
	}
}

func TestLedgerAppendVerifyAndReplay(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revocations.log")
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("OpenLedger: %v", err)
	}
	defer ledger.Close()

	info, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat ledger: %v", err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("ledger permissions = %o, want 600", info.Mode().Perm())
	}

	userA := mustTestUUID(t)
	userB := mustTestUUID(t)
	requestA := mustTestUUID(t)
	keyA := mustTestUUID(t).String()
	nowA := time.Date(2099, 1, 2, 3, 4, 5, 123456789, time.UTC)
	nowB := nowA.Add(time.Second)

	revA, err := ledger.AppendRevoke(userA, requestA, []string{keyA}, 1, nowA)
	if err != nil {
		t.Fatalf("append first revocation: %v", err)
	}
	if revA.LedgerIndex != 1 || len(revA.LedgerHash) != 64 || !revA.RevokedAt.Equal(nowA) {
		t.Fatalf("first revocation = %+v", revA)
	}
	if len(revA.KeyIDs) != 1 || revA.KeyIDs[0] != keyA {
		t.Fatalf("first revocation key_ids = %v, want [%s]", revA.KeyIDs, keyA)
	}

	requestB := mustTestUUID(t)
	revB, err := ledger.AppendRevoke(userB, requestB, nil, 2, nowB)
	if err != nil {
		t.Fatalf("append second revocation: %v", err)
	}
	if revB.LedgerIndex != 2 || revB.LedgerHash == revA.LedgerHash {
		t.Fatalf("second revocation = %+v", revB)
	}
	if revB.KeyIDs == nil || len(revB.KeyIDs) != 0 {
		t.Fatalf("second revocation key_ids = %#v, want empty array", revB.KeyIDs)
	}

	// Replaying a revoked user returns the existing record without writing.
	replay, err := ledger.AppendRevoke(userA, mustTestUUID(t), []string{mustTestUUID(t).String()}, 9, nowB)
	if err != nil {
		t.Fatalf("replay revocation: %v", err)
	}
	if replay.LedgerIndex != revA.LedgerIndex || replay.LedgerHash != revA.LedgerHash ||
		replay.RevocationEpoch != revA.RevocationEpoch || !replay.RevokedAt.Equal(revA.RevokedAt) ||
		len(replay.KeyIDs) != 1 || replay.KeyIDs[0] != keyA {
		t.Fatalf("replayed revocation = %+v, want original %+v", replay, revA)
	}

	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}
	lines := strings.Split(strings.TrimSuffix(string(data), "\n"), "\n")
	if len(lines) != 2 {
		t.Fatalf("ledger has %d lines, want 2:\n%s", len(lines), data)
	}
	space := strings.IndexByte(lines[0], ' ')
	if space != 64 {
		t.Fatalf("checksum prefix length = %d, want 64", space)
	}
	payload := lines[0][space+1:]
	sum := sha256.Sum256([]byte(payload))
	if lines[0][:space] != hex.EncodeToString(sum[:]) {
		t.Fatal("ledger checksum does not match payload bytes")
	}
	var decoded LedgerRecord
	if err := json.Unmarshal([]byte(payload), &decoded); err != nil {
		t.Fatalf("decode ledger payload: %v", err)
	}
	if decoded.PrevHash != zeroHash || decoded.Index != 1 || decoded.Type != ledgerTypeRevoke ||
		decoded.UserID != userA.String() || decoded.RequestID != requestA.String() ||
		decoded.RevocationEpoch != 1 || !decoded.RevokedAt.Equal(nowA) {
		t.Fatalf("first ledger record = %+v", decoded)
	}
	var second LedgerRecord
	space2 := strings.IndexByte(lines[1], ' ')
	if err := json.Unmarshal([]byte(lines[1][space2+1:]), &second); err != nil {
		t.Fatalf("decode second ledger payload: %v", err)
	}
	if second.PrevHash != revA.LedgerHash || second.Index != 2 {
		t.Fatalf("second ledger record prev_hash/index = %s/%d", second.PrevHash, second.Index)
	}

	// Reopen from disk rebuilds the same map and supports a third record chaining to the second.
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	reopened, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("reopen ledger: %v", err)
	}
	defer reopened.Close()
	gotA, ok, err := reopened.Revocation(userA)
	if err != nil || !ok || gotA.LedgerHash != revA.LedgerHash || gotA.LedgerIndex != 1 {
		t.Fatalf("reopened revocation A = (%+v, %t, %v)", gotA, ok, err)
	}
	if _, ok, err := reopened.Revocation(mustTestUUID(t)); err != nil || ok {
		t.Fatalf("unknown user revoked = (%t, %v), want (false, nil)", ok, err)
	}
	revocations, err := reopened.Revocations()
	if err != nil || len(revocations) != 2 || revocations[0].UserID != userA || revocations[1].UserID != userB {
		t.Fatalf("Revocations = (%+v, %v), want A then B", revocations, err)
	}
	userC := mustTestUUID(t)
	revC, err := reopened.AppendRevoke(userC, mustTestUUID(t), nil, 1, nowB)
	if err != nil {
		t.Fatalf("append third revocation: %v", err)
	}
	if revC.LedgerIndex != 3 {
		t.Fatalf("third revocation index = %d, want 3", revC.LedgerIndex)
	}
	if err := ValidateLedgerFile(path); err != nil {
		t.Fatalf("valid ledger failed validation: %v", err)
	}
}

func TestLedgerTornTailRecovery(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revocations.log")
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("OpenLedger: %v", err)
	}
	userID := mustTestUUID(t)
	requestID := mustTestUUID(t)
	rev, err := ledger.AppendRevoke(userID, requestID, []string{mustTestUUID(t).String()}, 1,
		time.Date(2099, 2, 3, 4, 5, 6, 0, time.UTC))
	if err != nil {
		t.Fatalf("append revocation: %v", err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}
	validData, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger: %v", err)
	}

	cases := []struct {
		name  string
		tail  []byte
		label string
	}{
		{name: "fragment without newline", tail: []byte(`{"index":2,"prev_hash":"`), label: "partial JSON fragment"},
		{name: "checksum valid but no newline", tail: []byte("deadbeef "), label: "checksum without newline"},
		{name: "bad checksum final complete line", tail: []byte(strings.Repeat("0", 64) + ` {"index":2}` + "\n"), label: "bad checksum line"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			corrupt := append(append([]byte(nil), validData...), tc.tail...)
			if err := os.WriteFile(path, corrupt, 0o600); err != nil {
				t.Fatalf("write torn ledger: %v", err)
			}
			// Readiness/validation fails closed until startup recovery runs.
			if err := ValidateLedgerFile(path); err == nil {
				t.Fatalf("ValidateLedgerFile accepted %s", tc.label)
			}
			recovered, err := OpenLedger(path)
			if err != nil {
				t.Fatalf("OpenLedger with %s: %v", tc.label, err)
			}
			after, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read recovered ledger: %v", err)
			}
			if !bytes.Equal(after, validData) {
				t.Fatalf("recovered ledger bytes = %q, want %q", after, validData)
			}
			got, ok, err := recovered.Revocation(userID)
			if err != nil || !ok || got.LedgerHash != rev.LedgerHash || got.LedgerIndex != 1 {
				t.Fatalf("recovered revocation = (%+v, %t, %v)", got, ok, err)
			}
			if err := ValidateLedgerFile(path); err != nil {
				t.Fatalf("recovered ledger failed validation: %v", err)
			}
			next, err := recovered.AppendRevoke(mustTestUUID(t), mustTestUUID(t), nil, 1,
				time.Date(2099, 2, 3, 4, 5, 7, 0, time.UTC))
			if err != nil {
				t.Fatalf("append after recovery: %v", err)
			}
			if next.LedgerIndex != 2 {
				t.Fatalf("next index after recovery = %d, want 2", next.LedgerIndex)
			}
			if err := recovered.Close(); err != nil {
				t.Fatalf("close recovered ledger: %v", err)
			}
			if err := os.WriteFile(path, validData, 0o600); err != nil {
				t.Fatalf("restore base fixture: %v", err)
			}
		})
	}
}

func TestLedgerMidFileCorruptionFailsStartup(t *testing.T) {
	path := filepath.Join(t.TempDir(), "revocations.log")
	user1, user2 := mustTestUUID(t), mustTestUUID(t)
	now := time.Date(2099, 3, 4, 5, 6, 7, 0, time.UTC)
	record1 := testRecord(1, zeroHash, user1.String(), mustTestUUID(t).String(), 1, now)
	line1 := validLedgerRecordLine(t, record1)
	rev1HashBytes := sha256.Sum256(line1[65 : len(line1)-1])
	record2 := testRecord(2, hex.EncodeToString(rev1HashBytes[:]), user2.String(), mustTestUUID(t).String(), 1, now)
	line2 := validLedgerRecordLine(t, record2)
	validData := append(append([]byte(nil), line1...), line2...)

	if err := os.WriteFile(path, validData, 0o600); err != nil {
		t.Fatalf("write valid ledger: %v", err)
	}
	ledger, err := OpenLedger(path)
	if err != nil {
		t.Fatalf("OpenLedger valid crafted ledger: %v", err)
	}
	if got, ok, err := ledger.Revocation(user2); err != nil || !ok || got.LedgerIndex != 2 {
		t.Fatalf("crafted second revocation = (%+v, %t, %v)", got, ok, err)
	}
	if err := ledger.Close(); err != nil {
		t.Fatalf("close ledger: %v", err)
	}

	// Corrupt a byte in the first record's payload while keeping a later line.
	corrupt := append([]byte(nil), validData...)
	corrupt[70] ^= 0x01
	if err := os.WriteFile(path, corrupt, 0o600); err != nil {
		t.Fatalf("write corrupt ledger: %v", err)
	}
	if _, err := OpenLedger(path); err == nil {
		t.Fatal("OpenLedger accepted corruption before the final record")
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read ledger after failed open: %v", err)
	}
	if !bytes.Equal(after, corrupt) {
		t.Fatal("failed OpenLedger mutated the corrupt ledger")
	}
	if err := ValidateLedgerFile(path); err == nil {
		t.Fatal("ValidateLedgerFile accepted mid-file corruption")
	}

	// Duplicate user records are also chain-invalid ledger state.
	dupUser := mustTestUUID(t)
	dup1 := testRecord(1, zeroHash, dupUser.String(), mustTestUUID(t).String(), 1, now)
	dupLine1 := validLedgerRecordLine(t, dup1)
	dupHash := sha256.Sum256(dupLine1[65 : len(dupLine1)-1])
	dup2 := testRecord(2, hex.EncodeToString(dupHash[:]), dupUser.String(), mustTestUUID(t).String(), 1, now)
	dupData := append(append([]byte(nil), dupLine1...), validLedgerRecordLine(t, dup2)...)
	if err := os.WriteFile(path, dupData, 0o600); err != nil {
		t.Fatalf("write duplicate-user ledger: %v", err)
	}
	if _, err := OpenLedger(path); err == nil {
		t.Fatal("OpenLedger accepted duplicate revocation for one user")
	}
}
