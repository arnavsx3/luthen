package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/evidence"
)

func runReport(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("report", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	requestID := fs.String("request", "", "request UUID")
	outPath := fs.String("out", "", "write the raw envelope to this file instead of stdout")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *requestID == "" {
		return errors.New("--request is required")
	}
	if _, err := api.ParseUUID(*requestID); err != nil {
		return errors.New("--request must be a UUID")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 15 * time.Second}
	resp, err := doCLIRequest(ctx, client, http.MethodGet,
		orchestratorBaseURL()+"/v1/deletion-requests/"+*requestID+"/evidence", nil, nil)
	if err != nil {
		return fmt.Errorf("fetch evidence: %w", err)
	}
	switch resp.Status {
	case http.StatusOK:
	case http.StatusNotFound:
		return fmt.Errorf("deletion request %s not found", *requestID)
	case http.StatusConflict:
		code := decodeAPIError(resp.Body)
		if code == "evidence_not_ready" || strings.HasPrefix(code, "evidence_not_ready:") {
			return fmt.Errorf("evidence not ready for deletion request %s", *requestID)
		}
		return fmt.Errorf("fetch evidence: %s", code)
	default:
		return fmt.Errorf("fetch evidence: %s", decodeAPIError(resp.Body))
	}
	if len(resp.Body) == 0 {
		return errors.New("fetch evidence: empty response")
	}

	if *outPath != "" {
		if err := os.WriteFile(*outPath, resp.Body, 0o644); err != nil {
			return fmt.Errorf("write report: %w", err)
		}
		return nil
	}
	if _, err := stdout.Write(resp.Body); err != nil {
		return fmt.Errorf("write report: %w", err)
	}
	return nil
}

func runVerify(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("verify", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	reportPath := fs.String("report", "", "evidence report file")
	trustedKeyPath := fs.String("trusted-key", "", "trusted verifier public-key file")
	manifestPath := fs.String("manifest", "", "optional policy manifest file")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *reportPath == "" {
		return errors.New("--report is required")
	}
	if *trustedKeyPath == "" {
		return errors.New("--trusted-key is required")
	}

	raw, err := os.ReadFile(*reportPath)
	if err != nil {
		return fmt.Errorf("read report: %w", err)
	}
	trusted, err := evidence.LoadTrustedKey(*trustedKeyPath)
	if err != nil {
		return err
	}
	var manifest *evidence.Manifest
	if *manifestPath != "" {
		manifest, err = evidence.LoadManifestFile(*manifestPath)
		if err != nil {
			return err
		}
	}

	envelope, payload, err := evidence.VerifyEnvelope(raw, trusted, manifest)
	if err != nil {
		return fmt.Errorf("report verification failed: %w", err)
	}

	fmt.Fprintln(stdout, "report valid: signature verified; tamper-evident completion evidence, not proof of deletion")
	fmt.Fprintf(stdout, "key_id %s\n", envelope.KeyID)
	fmt.Fprintf(stdout, "request_id %s\n", payload.RequestID)
	fmt.Fprintf(stdout, "subject_ref %s\n", payload.SubjectRef)
	fmt.Fprintf(stdout, "tombstone_epoch %d\n", payload.TombstoneEpoch)
	fmt.Fprintf(stdout, "verified_at %s\n", payload.VerifiedAt)
	fmt.Fprintf(stdout, "verifier_key_id %s\n", payload.VerifierKeyID)
	fmt.Fprintf(stdout, "policy_manifest_hash %s\n", payload.PolicyManifestHash)
	fmt.Fprintf(stdout, "registered_services %s\n", strings.Join(payload.RegisteredServices, ","))
	fmt.Fprintln(stdout, "services:")
	for _, service := range payload.Services {
		line := fmt.Sprintf("  %s residual_pii=%d", service.Name, service.ResidualPII)
		if service.RetainedRecords != nil {
			line += fmt.Sprintf(" retained_records=%d", *service.RetainedRecords)
		}
		if service.BrokenReferences != nil {
			line += fmt.Sprintf(" broken_references=%d", *service.BrokenReferences)
		}
		if service.OutboxPending != nil {
			line += fmt.Sprintf(" outbox_pending=%d", *service.OutboxPending)
		}
		if service.IndexLagMS != nil {
			line += fmt.Sprintf(" index_lag_ms=%d", *service.IndexLagMS)
		}
		line += " checked_at=" + service.CheckedAt
		fmt.Fprintln(stdout, line)
	}
	fmt.Fprintf(stdout, "key_revocation revoked=%t revoked_at=%s ledger_index=%d ledger_hash=%s\n",
		payload.KeyRevocation.Revoked, payload.KeyRevocation.RevokedAt,
		payload.KeyRevocation.LedgerIndex, payload.KeyRevocation.LedgerHash)
	fmt.Fprintln(stdout, "limitations:")
	for _, limitation := range payload.Limitations {
		fmt.Fprintf(stdout, "  - %s\n", limitation)
	}
	return nil
}
