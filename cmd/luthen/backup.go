package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/backup"
	"github.com/arnavsx3/luthen/internal/blobstore"
	"github.com/arnavsx3/luthen/internal/config"
)

func runBackup(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		return errors.New("backup requires a subcommand: create or restore")
	}
	switch args[0] {
	case "create":
		return runBackupCreate(args[1:], stdout)
	case "restore":
		return runBackupRestore(args[1:], stdout)
	default:
		return fmt.Errorf("unknown backup subcommand %q", args[0])
	}
}

func keysBaseURL() string {
	return config.Env("KEYS_URL", "http://127.0.0.1:8085")
}

func blobRoot() string {
	return config.Env("BLOB_ROOT", "/var/lib/luthen/blobs")
}

func runBackupCreate(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("backup create", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	user := fs.String("user", "", "user UUID")
	in := fs.String("in", "", "input file to encrypt")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *user == "" {
		return errors.New("--user is required")
	}
	userID, err := api.ParseUUID(*user)
	if err != nil {
		return errors.New("--user must be a UUID")
	}
	if *in == "" {
		return errors.New("--in is required")
	}
	plaintext, err := os.ReadFile(*in)
	if err != nil {
		return fmt.Errorf("read backup input: %w", err)
	}
	defer clear(plaintext)

	blobs, err := blobstore.NewLocal(blobRoot())
	if err != nil {
		return fmt.Errorf("open blob store: %w", err)
	}
	client := backup.NewHTTPClient(keysBaseURL(), &http.Client{Timeout: 15 * time.Second})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	created, err := backup.Create(ctx, client, blobs, userID, plaintext)
	if err != nil {
		return fmt.Errorf("backup create: %w", err)
	}
	if err := json.NewEncoder(stdout).Encode(created); err != nil {
		return fmt.Errorf("write backup result: %w", err)
	}
	return nil
}

func runBackupRestore(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("backup restore", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	user := fs.String("user", "", "user UUID")
	blobID := fs.String("blob-id", "", "encrypted blob UUID")
	keyIDFlag := fs.String("key-id", "", "key UUID")
	out := fs.String("out", "", "output file (default stdout)")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *user == "" || *blobID == "" || *keyIDFlag == "" {
		return errors.New("--user, --blob-id, and --key-id are required")
	}
	userID, err := api.ParseUUID(*user)
	if err != nil {
		return errors.New("--user must be a UUID")
	}
	keyID, err := api.ParseUUID(*keyIDFlag)
	if err != nil {
		return errors.New("--key-id must be a UUID")
	}
	if err := blobstore.ValidateID(*blobID); err != nil {
		return errors.New("--blob-id must be a canonical UUID")
	}

	blobs, err := blobstore.NewLocal(blobRoot())
	if err != nil {
		return fmt.Errorf("open blob store: %w", err)
	}
	client := backup.NewHTTPClient(keysBaseURL(), &http.Client{Timeout: 15 * time.Second})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	plaintext, err := backup.Restore(ctx, client, blobs, userID, keyID, *blobID)
	if err != nil {
		return fmt.Errorf("backup restore: %w", err)
	}
	defer clear(plaintext)
	if *out != "" {
		if err := os.WriteFile(*out, plaintext, 0o600); err != nil {
			return fmt.Errorf("write restored backup: %w", err)
		}
		if err := os.Chmod(*out, 0o600); err != nil {
			return fmt.Errorf("restrict restored backup permissions: %w", err)
		}
		return nil
	}
	if _, err := stdout.Write(plaintext); err != nil {
		return fmt.Errorf("write restored backup to stdout: %w", err)
	}
	return nil
}
