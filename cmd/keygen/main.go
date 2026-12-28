// Command keygen creates the local verifier Ed25519 signing key and its public
// trusted-key file. It is a local development helper invoked by `make keys`.
package main

import (
	"crypto/ed25519"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/arnavsx3/luthen/internal/evidence"
)

func main() {
	if err := run(os.Args[1:], os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "keygen: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("keygen", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	privateKeyPath := fs.String("private-key", "", "path to the verifier signing key seed file")
	trustedKeyPath := fs.String("trusted-key", "", "path to the verifier trusted public-key JSON file")
	keyID := fs.String("key-id", "verifier-dev-1", "verifier key identifier")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if strings.TrimSpace(*privateKeyPath) == "" {
		return errors.New("--private-key is required")
	}
	if strings.TrimSpace(*trustedKeyPath) == "" {
		return errors.New("--trusted-key is required")
	}
	id := strings.TrimSpace(*keyID)
	if id == "" {
		return errors.New("--key-id must not be blank")
	}

	privateExists, err := pathExists(*privateKeyPath)
	if err != nil {
		return fmt.Errorf("check private key: %w", err)
	}
	trustedExists, err := pathExists(*trustedKeyPath)
	if err != nil {
		return fmt.Errorf("check trusted key: %w", err)
	}

	if privateExists {
		privateKey, err := evidence.LoadSigningKey(*privateKeyPath)
		if err != nil {
			return err
		}
		publicKey := privateKey.Public().(ed25519.PublicKey)
		if trustedExists {
			trusted, err := evidence.LoadTrustedKey(*trustedKeyPath)
			if err != nil {
				return fmt.Errorf("load existing trusted key: %w", err)
			}
			if trusted.KeyID != id || !trusted.PublicKey.Equal(publicKey) {
				return errors.New("existing trusted key does not match the signing key or key_id; remove both files and rerun make keys")
			}
			fmt.Fprintf(stdout, "keys: existing verifier keypair kept (%s)\n", id)
			return nil
		}
		if err := evidence.WriteTrustedKeyFile(*trustedKeyPath, evidence.TrustedKey{
			KeyID:     id,
			PublicKey: publicKey,
		}); err != nil {
			return err
		}
		fmt.Fprintf(stdout, "keys: wrote trusted key for existing signing key (%s)\n", id)
		return nil
	}

	publicKey, privateKey, err := evidence.GenerateSigningKey()
	if err != nil {
		return err
	}
	if err := evidence.WriteSigningKeyFile(*privateKeyPath, privateKey); err != nil {
		return err
	}
	if err := evidence.WriteTrustedKeyFile(*trustedKeyPath, evidence.TrustedKey{
		KeyID:     id,
		PublicKey: publicKey,
	}); err != nil {
		_ = os.Remove(*privateKeyPath)
		return err
	}
	fmt.Fprintf(stdout, "keys: generated verifier keypair (%s)\n", id)
	return nil
}

func pathExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}
