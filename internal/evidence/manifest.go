package evidence

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
)

// SupportedServices are the registered services the verifier knows how to
// attest in v1.
var SupportedServices = []string{"orders", "profile", "search"}

// Manifest is the policy manifest loaded and owned by the verifier. Hash is
// computed from the exact file bytes and is not part of the manifest JSON.
type Manifest struct {
	SchemaVersion      int               `json:"schema_version"`
	RegisteredServices []string          `json:"registered_services"`
	Policies           map[string]string `json:"policies"`
	KeyPolicy          string            `json:"key_policy"`
	Hash               string            `json:"-"`
}

// ManifestHash returns "sha256:" + hex(SHA-256(exact file bytes)).
func ManifestHash(data []byte) string {
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// ParseManifest parses the exact manifest bytes, validates its shape, and
// records the hash of those exact bytes.
func ParseManifest(data []byte) (*Manifest, error) {
	var manifest Manifest
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("parse policy manifest: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse policy manifest: trailing data")
	}
	if err := validateManifest(manifest); err != nil {
		return nil, err
	}
	manifest.Hash = ManifestHash(data)
	return &manifest, nil
}

// LoadManifestFile reads, parses, and hashes a policy manifest file.
func LoadManifestFile(path string) (*Manifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read policy manifest: %w", err)
	}
	return ParseManifest(data)
}

func validateManifest(manifest Manifest) error {
	if manifest.SchemaVersion != SchemaVersion {
		return fmt.Errorf("parse policy manifest: unsupported schema_version %d", manifest.SchemaVersion)
	}
	if len(manifest.RegisteredServices) == 0 {
		return errors.New("parse policy manifest: registered_services is empty")
	}
	seen := make(map[string]struct{}, len(manifest.RegisteredServices))
	for i, name := range manifest.RegisteredServices {
		if name == "" {
			return errors.New("parse policy manifest: registered service name is empty")
		}
		if i > 0 && manifest.RegisteredServices[i-1] >= name {
			return errors.New("parse policy manifest: registered_services must be sorted and unique")
		}
		if !isSupportedService(name) {
			return fmt.Errorf("parse policy manifest: unsupported registered service %q", name)
		}
		seen[name] = struct{}{}
		if strings.TrimSpace(manifest.Policies[name]) == "" {
			return fmt.Errorf("parse policy manifest: missing policy for %q", name)
		}
	}
	for name := range manifest.Policies {
		if _, ok := seen[name]; !ok {
			return fmt.Errorf("parse policy manifest: policy for unregistered service %q", name)
		}
	}
	if strings.TrimSpace(manifest.KeyPolicy) != "revoke_by_user" {
		return errors.New("parse policy manifest: key_policy must be revoke_by_user")
	}
	return nil
}

func isSupportedService(name string) bool {
	for _, supported := range SupportedServices {
		if name == supported {
			return true
		}
	}
	return false
}
