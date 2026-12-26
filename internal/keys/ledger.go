package keys

import (
	"bytes"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgtype"
)

const (
	ledgerTypeRevoke = "revoke_user"
)

var zeroHash = strings.Repeat("0", 64)

// LedgerRecord is one hash-chained revocation record. Field order is fixed so
// the compact JSON payload bytes are stable.
type LedgerRecord struct {
	Index           int64     `json:"index"`
	PrevHash        string    `json:"prev_hash"`
	Type            string    `json:"type"`
	UserID          string    `json:"user_id"`
	KeyIDs          []string  `json:"key_ids"`
	RevocationEpoch int64     `json:"revocation_epoch"`
	RequestID       string    `json:"request_id"`
	RevokedAt       time.Time `json:"revoked_at"`
}

// Revocation is the durable ledger answer for a revoked user.
type Revocation struct {
	UserID          pgtype.UUID
	RevokedAt       time.Time
	LedgerIndex     int64
	LedgerHash      string
	KeyIDs          []string
	RevocationEpoch int64
	RequestID       pgtype.UUID
}

type ledgerScan struct {
	entries     []LedgerRecord
	hashes      []string
	byUser      map[pgtype.UUID]Revocation
	validOffset int64
	torn        bool
}

// Ledger owns the append-only revocation file. Callers serialize all access;
// the key service uses one mutex for both ledger and key database operations.
type Ledger struct {
	path    string
	file    *os.File
	entries []LedgerRecord
	hashes  []string
	byUser  map[pgtype.UUID]Revocation
	size    int64
	failed  error
}

// OpenLedger opens or creates the ledger file, verifies the whole chain, and
// truncates an invalid final complete record or trailing fragment. Corruption
// before the tail is fatal and leaves the file untouched.
func OpenLedger(path string) (*Ledger, error) {
	if strings.TrimSpace(path) == "" {
		return nil, errors.New("ledger path is required")
	}
	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	if err != nil {
		return nil, fmt.Errorf("stat ledger directory: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("ledger directory %s is not a directory", dir)
	}

	_, statErr := os.Stat(path)
	created := errors.Is(statErr, os.ErrNotExist)
	if statErr != nil && !created {
		return nil, fmt.Errorf("stat ledger file: %w", statErr)
	}

	file, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open ledger file: %w", err)
	}
	cleanup := true
	defer func() {
		if cleanup {
			_ = file.Close()
		}
	}()
	if err := file.Chmod(0o600); err != nil {
		return nil, fmt.Errorf("restrict ledger permissions: %w", err)
	}
	if created {
		if err := syncDir(dir); err != nil {
			return nil, fmt.Errorf("sync ledger directory: %w", err)
		}
	}

	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read ledger: %w", err)
	}
	scan, err := scanLedgerData(data)
	if err != nil {
		return nil, err
	}

	ledger := &Ledger{
		path:    path,
		file:    file,
		entries: scan.entries,
		hashes:  scan.hashes,
		byUser:  scan.byUser,
		size:    scan.validOffset,
	}
	if scan.torn {
		if err := file.Truncate(scan.validOffset); err != nil {
			return nil, fmt.Errorf("truncate torn ledger tail: %w", err)
		}
		if err := file.Sync(); err != nil {
			return nil, fmt.Errorf("sync truncated ledger: %w", err)
		}
	}
	cleanup = false
	return ledger, nil
}

// ValidateLedgerFile verifies the ledger read-only without truncating or
// repairing it. A missing file in an existing ledger directory is an empty,
// valid ledger; a torn tail or corrupt record is reported as an error.
func ValidateLedgerFile(path string) error {
	if strings.TrimSpace(path) == "" {
		return errors.New("ledger path is required")
	}
	dir := filepath.Dir(path)
	info, err := os.Stat(dir)
	if err != nil {
		return fmt.Errorf("ledger directory %s: %w", dir, err)
	}
	if !info.IsDir() {
		return fmt.Errorf("ledger directory path %s is not a directory", dir)
	}
	info, err = os.Stat(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return fmt.Errorf("stat ledger file: %w", err)
	}
	if info.IsDir() {
		return fmt.Errorf("ledger path %s is a directory", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return fmt.Errorf("read ledger: %w", err)
	}
	scan, err := scanLedgerData(data)
	if err != nil {
		return err
	}
	if scan.torn {
		return errors.New("ledger has incomplete or invalid final record")
	}
	return nil
}

func syncDir(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

func scanLedgerData(data []byte) (ledgerScan, error) {
	scan := ledgerScan{
		entries: make([]LedgerRecord, 0),
		hashes:  make([]string, 0),
		byUser:  make(map[pgtype.UUID]Revocation),
	}
	prevHash := zeroHash
	pos := 0

	for pos < len(data) {
		relNewline := bytes.IndexByte(data[pos:], '\n')
		if relNewline < 0 {
			// Trailing bytes without a newline are an incomplete append.
			scan.torn = true
			break
		}
		lineEnd := pos + relNewline
		line := data[pos:lineEnd]
		next := lineEnd + 1
		expectedIndex := int64(len(scan.entries) + 1)

		record, userID, requestID, hash, parseErr := parseLedgerLine(line, expectedIndex, prevHash)
		if parseErr != nil {
			if next == len(data) {
				// An invalid final complete record is treated like a torn tail.
				scan.torn = true
				break
			}
			return ledgerScan{}, fmt.Errorf("ledger corruption at record %d: %w", expectedIndex, parseErr)
		}
		if _, exists := scan.byUser[userID]; exists {
			return ledgerScan{}, fmt.Errorf("ledger corruption at record %d: duplicate revocation for user", expectedIndex)
		}

		scan.entries = append(scan.entries, record)
		scan.hashes = append(scan.hashes, hash)
		keyIDs := append([]string(nil), record.KeyIDs...)
		scan.byUser[userID] = Revocation{
			UserID:          userID,
			RevokedAt:       record.RevokedAt.UTC(),
			LedgerIndex:     record.Index,
			LedgerHash:      hash,
			KeyIDs:          keyIDs,
			RevocationEpoch: record.RevocationEpoch,
			RequestID:       requestID,
		}
		prevHash = hash
		pos = next
		scan.validOffset = int64(next)
	}
	return scan, nil
}

func parseLedgerLine(line []byte, expectedIndex int64, expectedPrev string) (LedgerRecord, pgtype.UUID, pgtype.UUID, string, error) {
	space := bytes.IndexByte(line, ' ')
	if space <= 0 || space == len(line)-1 {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("line must be '<checksum> <payload>'")
	}
	hashText := string(line[:space])
	payload := line[space+1:]
	if len(hashText) != 64 {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("checksum must be 64 hex characters")
	}
	provided, err := hex.DecodeString(hashText)
	if err != nil {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("checksum is not hex")
	}
	sum := sha256.Sum256(payload)
	if subtle.ConstantTimeCompare(provided, sum[:]) != 1 {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("checksum mismatch")
	}

	var record LedgerRecord
	dec := json.NewDecoder(bytes.NewReader(payload))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&record); err != nil {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("decode payload: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("payload has trailing data")
	}
	if record.Index != expectedIndex {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("record index %d, want %d", record.Index, expectedIndex)
	}
	if record.PrevHash != expectedPrev {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("prev_hash does not match previous checksum")
	}
	if record.Type != ledgerTypeRevoke {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("unexpected record type %q", record.Type)
	}
	if record.RevocationEpoch <= 0 {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("revocation epoch must be positive")
	}
	if record.RevokedAt.IsZero() {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("revoked_at is required")
	}
	userID, err := canonicalUUID(record.UserID)
	if err != nil {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("invalid user_id: %w", err)
	}
	requestID, err := canonicalUUID(record.RequestID)
	if err != nil {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("invalid request_id: %w", err)
	}
	if record.KeyIDs == nil {
		return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", errors.New("key_ids must be an array")
	}
	for _, keyID := range record.KeyIDs {
		if _, err := canonicalUUID(keyID); err != nil {
			return LedgerRecord{}, pgtype.UUID{}, pgtype.UUID{}, "", fmt.Errorf("invalid key_id in key_ids: %w", err)
		}
	}
	return record, userID, requestID, hashText, nil
}

func canonicalUUID(value string) (pgtype.UUID, error) {
	var id pgtype.UUID
	if err := id.Scan(value); err != nil || !id.Valid {
		return pgtype.UUID{}, errors.New("not a UUID")
	}
	if id.String() != value {
		return pgtype.UUID{}, errors.New("not a canonical lowercase UUID")
	}
	return id, nil
}

// Path returns the ledger file path.
func (l *Ledger) Path() string {
	return l.path
}

// Failed returns any terminal ledger failure observed by this process.
func (l *Ledger) Failed() error {
	return l.failed
}

// Revocations returns a snapshot of every durable revocation in ledger order.
func (l *Ledger) Revocations() ([]Revocation, error) {
	if l.failed != nil {
		return nil, l.failed
	}
	revocations := make([]Revocation, 0, len(l.entries))
	for _, record := range l.entries {
		userID, err := canonicalUUID(record.UserID)
		if err != nil {
			return nil, fmt.Errorf("ledger entry has invalid user_id: %w", err)
		}
		revocation, ok := l.byUser[userID]
		if !ok {
			return nil, errors.New("ledger index is inconsistent")
		}
		revocations = append(revocations, cloneRevocation(revocation))
	}
	return revocations, nil
}

// Revocation returns the existing revocation record for userID, if any.
func (l *Ledger) Revocation(userID pgtype.UUID) (Revocation, bool, error) {
	if l.failed != nil {
		return Revocation{}, false, l.failed
	}
	revocation, ok := l.byUser[userID]
	if !ok {
		return Revocation{}, false, nil
	}
	return cloneRevocation(revocation), true, nil
}

// AppendRevoke appends one revoke_user record and fsyncs it before updating
// the in-memory map. Re-appending for an existing user returns that record
// without writing another line.
func (l *Ledger) AppendRevoke(userID, requestID pgtype.UUID, keyIDs []string, epoch int64, now time.Time) (Revocation, error) {
	if l.failed != nil {
		return Revocation{}, l.failed
	}
	if !userID.Valid || !requestID.Valid {
		return Revocation{}, errors.New("user_id and request_id are required")
	}
	if epoch <= 0 {
		return Revocation{}, errors.New("revocation epoch must be positive")
	}
	if existing, ok := l.byUser[userID]; ok {
		return cloneRevocation(existing), nil
	}

	copiedKeyIDs := make([]string, len(keyIDs))
	copy(copiedKeyIDs, keyIDs)
	if copiedKeyIDs == nil || len(copiedKeyIDs) == 0 {
		copiedKeyIDs = make([]string, 0)
	}
	prevHash := zeroHash
	if len(l.hashes) > 0 {
		prevHash = l.hashes[len(l.hashes)-1]
	}
	record := LedgerRecord{
		Index:           int64(len(l.entries) + 1),
		PrevHash:        prevHash,
		Type:            ledgerTypeRevoke,
		UserID:          userID.String(),
		KeyIDs:          copiedKeyIDs,
		RevocationEpoch: epoch,
		RequestID:       requestID.String(),
		RevokedAt:       now.UTC().Round(0),
	}
	payload, err := json.Marshal(record)
	if err != nil {
		return Revocation{}, fmt.Errorf("encode ledger record: %w", err)
	}
	sum := sha256.Sum256(payload)
	hash := hex.EncodeToString(sum[:])
	line := make([]byte, 0, len(hash)+1+len(payload)+1)
	line = append(line, hash...)
	line = append(line, ' ')
	line = append(line, payload...)
	line = append(line, '\n')

	previousSize := l.size
	n, err := l.file.Write(line)
	if err != nil || n != len(line) {
		cleanupErr := l.rollbackAppend(previousSize)
		if err != nil {
			return Revocation{}, fmt.Errorf("append ledger record: %w", err)
		}
		if cleanupErr != nil {
			l.failed = fmt.Errorf("ledger write rolled back: %w", cleanupErr)
			return Revocation{}, l.failed
		}
		return Revocation{}, errors.New("append ledger record: short write")
	}
	if err := l.file.Sync(); err != nil {
		cleanupErr := l.rollbackAppend(previousSize)
		if cleanupErr != nil {
			l.failed = fmt.Errorf("ledger fsync failed and rollback failed: %w", cleanupErr)
			return Revocation{}, l.failed
		}
		return Revocation{}, fmt.Errorf("fsync ledger record: %w", err)
	}

	revocation := Revocation{
		UserID:          userID,
		RevokedAt:       record.RevokedAt,
		LedgerIndex:     record.Index,
		LedgerHash:      hash,
		KeyIDs:          copiedKeyIDs,
		RevocationEpoch: record.RevocationEpoch,
		RequestID:       requestID,
	}
	l.entries = append(l.entries, record)
	l.hashes = append(l.hashes, hash)
	l.byUser[userID] = revocation
	l.size += int64(len(line))
	return cloneRevocation(revocation), nil
}

func (l *Ledger) rollbackAppend(previousSize int64) error {
	if err := l.file.Truncate(previousSize); err != nil {
		return err
	}
	return l.file.Sync()
}

func cloneRevocation(revocation Revocation) Revocation {
	revocation.KeyIDs = append([]string(nil), revocation.KeyIDs...)
	if revocation.KeyIDs == nil {
		revocation.KeyIDs = make([]string, 0)
	}
	return revocation
}

// Close closes the ledger file handle. Repeated calls are safe.
func (l *Ledger) Close() error {
	if l == nil || l.file == nil {
		return nil
	}
	file := l.file
	l.file = nil
	return file.Close()
}
