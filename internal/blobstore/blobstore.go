package blobstore

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
)

var (
	// ErrInvalidBlobID means the blob ID is not a canonical UUID-shaped name.
	ErrInvalidBlobID = errors.New("blob id must be a canonical UUID")
	// ErrBlobNotFound means no blob exists for the requested ID.
	ErrBlobNotFound = errors.New("blob not found")
)

var uuidShape = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// BlobStore stores encrypted backup blobs under opaque identifiers.
type BlobStore interface {
	Put(ctx context.Context, id string, data []byte) error
	Get(ctx context.Context, id string) ([]byte, error)
}

// ValidateID rejects anything that is not a canonical lowercase UUID-shaped
// blob identifier. Blob names never carry user IDs, emails, or path segments.
func ValidateID(id string) error {
	if !uuidShape.MatchString(id) {
		return ErrInvalidBlobID
	}
	return nil
}

// Local stores blobs as files under root, using atomic temp-file renames and
// mode 0600. The root is a local Docker volume in Compose.
type Local struct {
	root string
}

// NewLocal creates the blob root if needed and verifies it is a directory.
func NewLocal(root string) (*Local, error) {
	if root == "" {
		return nil, errors.New("blobstore: root is required")
	}
	if err := os.MkdirAll(root, 0o700); err != nil {
		return nil, fmt.Errorf("create blob root: %w", err)
	}
	info, err := os.Stat(root)
	if err != nil {
		return nil, fmt.Errorf("stat blob root: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("blob root %s is not a directory", root)
	}
	return &Local{root: root}, nil
}

func (l *Local) path(id string) (string, error) {
	if err := ValidateID(id); err != nil {
		return "", err
	}
	return filepath.Join(l.root, id+".bin"), nil
}

// Put atomically writes data as <id>.bin with mode 0600. It writes and syncs a
// temp file in the same directory, renames it over the target, then syncs the
// parent directory.
func (l *Local) Put(ctx context.Context, id string, data []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := l.path(id)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(l.root, ".blob-*")
	if err != nil {
		return fmt.Errorf("create temp blob: %w", err)
	}
	tmpName := tmp.Name()
	committed := false
	defer func() {
		if !committed {
			_ = tmp.Close()
			_ = os.Remove(tmpName)
		}
	}()
	if err := tmp.Chmod(0o600); err != nil {
		return fmt.Errorf("restrict temp blob: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		return fmt.Errorf("write temp blob: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp blob: %w", err)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("commit blob: %w", err)
	}
	committed = true
	dir, err := os.Open(l.root)
	if err != nil {
		return fmt.Errorf("open blob root for sync: %w", err)
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return fmt.Errorf("sync blob root: %w", err)
	}
	return nil
}

// Get reads and returns the blob bytes for id.
func (l *Local) Get(ctx context.Context, id string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := l.path(id)
	if err != nil {
		return nil, err
	}
	data, err := os.ReadFile(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrBlobNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("read blob: %w", err)
	}
	return data, nil
}
