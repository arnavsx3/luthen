package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/arnavsx3/luthen/internal/api"
	"github.com/arnavsx3/luthen/internal/config"
)

const usage = `Luthen CLI — Erase the data. Keep the proof.

Usage:
  luthen <command> [flags]

Commands:
  request   start a deletion request
  status    show a deletion request
  report    fetch a signed evidence report
  verify    verify a report offline
  backup    create or restore an encrypted demo backup
`

func main() {
	args := os.Args[1:]
	if len(args) == 0 || args[0] == "-h" || args[0] == "--help" {
		fmt.Print(usage)
		return
	}
	if err := run(args, os.Stdout, os.Stderr); err != nil {
		fmt.Fprintf(os.Stderr, "luthen: %v\n", err)
		os.Exit(1)
	}
}

func run(args []string, stdout, stderr io.Writer) error {
	switch args[0] {
	case "request":
		return runRequest(args[1:], stdout, stderr)
	case "status":
		return runStatus(args[1:], stdout)
	case "report":
		return runReport(args[1:], stdout, stderr)
	case "verify":
		return runVerify(args[1:], stdout, stderr)
	case "backup":
		return runBackup(args[1:], stdout, stderr)
	default:
		return fmt.Errorf("command %q is not implemented yet", args[0])
	}
}

type cliResponse struct {
	Status int
	Body   []byte
}

func doCLIRequest(ctx context.Context, client *http.Client, method, target string, headers map[string]string, body any) (cliResponse, error) {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return cliResponse{}, fmt.Errorf("encode request: %w", err)
		}
		reader = bytes.NewReader(encoded)
	}
	req, err := http.NewRequestWithContext(ctx, method, target, reader)
	if err != nil {
		return cliResponse{}, fmt.Errorf("build request: %w", err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	resp, err := client.Do(req)
	if err != nil {
		return cliResponse{}, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return cliResponse{}, fmt.Errorf("read response: %w", err)
	}
	return cliResponse{Status: resp.StatusCode, Body: data}, nil
}

func decodeAPIError(body []byte) string {
	var envelope api.ErrorResponse
	if json.Unmarshal(body, &envelope) == nil && envelope.Error.Code != "" {
		if envelope.Error.Message != "" {
			return envelope.Error.Code + ": " + envelope.Error.Message
		}
		return envelope.Error.Code
	}
	return "unexpected response"
}

func orchestratorBaseURL() string {
	return strings.TrimRight(config.Env("ORCHESTRATOR_URL", "http://127.0.0.1:8080"), "/")
}

func runRequest(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("request", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	user := fs.String("user", "", "user UUID")
	idempotencyKey := fs.String("idempotency-key", "", "idempotency key")
	wait := fs.Bool("wait", false, "wait for the request to reach a terminal status")
	if err := fs.Parse(args); err != nil {
		return fmt.Errorf("invalid flags: %w", err)
	}
	if fs.NArg() != 0 {
		return errors.New("unexpected positional arguments")
	}
	if *user == "" {
		return errors.New("--user is required")
	}
	if _, err := api.ParseUUID(*user); err != nil {
		return errors.New("--user must be a UUID")
	}
	key := *idempotencyKey
	if key == "" {
		generated, err := api.NewUUID()
		if err != nil {
			return err
		}
		key = generated.String()
	}
	if strings.TrimSpace(key) == "" {
		return errors.New("--idempotency-key must not be blank")
	}
	if len(key) > 128 {
		return errors.New("--idempotency-key must be at most 128 characters")
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 15 * time.Second}
	base := orchestratorBaseURL()
	resp, err := doCLIRequest(ctx, client, http.MethodPost, base+"/v1/deletion-requests",
		map[string]string{"Idempotency-Key": key},
		map[string]string{"user_id": *user})
	if err != nil {
		return fmt.Errorf("create deletion request: %w", err)
	}
	if resp.Status != http.StatusAccepted && resp.Status != http.StatusOK {
		return fmt.Errorf("create deletion request: %s", decodeAPIError(resp.Body))
	}
	var created struct {
		RequestID string `json:"request_id"`
		Status    string `json:"status"`
	}
	if err := json.Unmarshal(resp.Body, &created); err != nil || created.RequestID == "" {
		return errors.New("create deletion request: invalid response")
	}
	fmt.Fprintln(stdout, created.RequestID)
	if !*wait {
		return nil
	}

	final, err := waitForRequest(ctx, client, base, created.RequestID, stderr)
	if err != nil {
		return err
	}
	if final.Status == "failed" {
		message := "unknown error"
		if final.LastError != nil && *final.LastError != "" {
			message = *final.LastError
		}
		return fmt.Errorf("deletion request %s failed: %s", final.RequestID, message)
	}
	return nil
}

type stepStatusView struct {
	Name      string  `json:"name"`
	Position  int     `json:"position"`
	Status    string  `json:"status"`
	Attempts  int     `json:"attempts"`
	LastError *string `json:"last_error"`
}

type requestStatusView struct {
	RequestID         string           `json:"request_id"`
	UserID            string           `json:"user_id"`
	Status            string           `json:"status"`
	TombstoneEpoch    *int64           `json:"tombstone_epoch"`
	CreatedAt         string           `json:"created_at"`
	UpdatedAt         string           `json:"updated_at"`
	CompletedAt       *string          `json:"completed_at"`
	LastError         *string          `json:"last_error"`
	Steps             []stepStatusView `json:"steps"`
	EvidenceAvailable bool             `json:"evidence_available"`
}

func fetchStatus(ctx context.Context, client *http.Client, base, requestID string) (requestStatusView, error) {
	resp, err := doCLIRequest(ctx, client, http.MethodGet,
		base+"/v1/deletion-requests/"+url.PathEscape(requestID), nil, nil)
	if err != nil {
		return requestStatusView{}, fmt.Errorf("get deletion request: %w", err)
	}
	if resp.Status != http.StatusOK {
		if resp.Status == http.StatusNotFound {
			return requestStatusView{}, fmt.Errorf("deletion request %s not found", requestID)
		}
		return requestStatusView{}, fmt.Errorf("get deletion request: %s", decodeAPIError(resp.Body))
	}
	var view requestStatusView
	if err := json.Unmarshal(resp.Body, &view); err != nil {
		return requestStatusView{}, fmt.Errorf("decode status response: %w", err)
	}
	return view, nil
}

func waitForRequest(ctx context.Context, client *http.Client, base, requestID string, statusOut io.Writer) (requestStatusView, error) {
	ticker := time.NewTicker(150 * time.Millisecond)
	defer ticker.Stop()
	lastStatus := ""
	for {
		view, err := fetchStatus(ctx, client, base, requestID)
		if err != nil {
			return requestStatusView{}, err
		}
		if view.Status != lastStatus {
			fmt.Fprintf(statusOut, "status: %s\n", view.Status)
			lastStatus = view.Status
		}
		if view.Status == "completed" || view.Status == "failed" {
			return view, nil
		}
		select {
		case <-ctx.Done():
			return requestStatusView{}, ctx.Err()
		case <-ticker.C:
		}
	}
}

func runStatus(args []string, stdout io.Writer) error {
	fs := flag.NewFlagSet("status", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	requestID := fs.String("request", "", "request UUID")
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
	view, err := fetchStatus(ctx, client, orchestratorBaseURL(), *requestID)
	if err != nil {
		return err
	}

	fmt.Fprintf(stdout, "request %s\n", view.RequestID)
	fmt.Fprintf(stdout, "user %s\n", view.UserID)
	fmt.Fprintf(stdout, "status %s\n", view.Status)
	if view.TombstoneEpoch != nil {
		fmt.Fprintf(stdout, "tombstone_epoch %d\n", *view.TombstoneEpoch)
	} else {
		fmt.Fprintln(stdout, "tombstone_epoch -")
	}
	fmt.Fprintf(stdout, "created_at %s\n", view.CreatedAt)
	fmt.Fprintf(stdout, "updated_at %s\n", view.UpdatedAt)
	if view.CompletedAt != nil {
		fmt.Fprintf(stdout, "completed_at %s\n", *view.CompletedAt)
	}
	if view.LastError != nil {
		fmt.Fprintf(stdout, "last_error %s\n", *view.LastError)
	}
	fmt.Fprintf(stdout, "evidence_available %t\n", view.EvidenceAvailable)
	fmt.Fprintln(stdout, "steps:")
	for _, step := range view.Steps {
		line := fmt.Sprintf("  %d %s %s attempts=%d", step.Position, step.Name, step.Status, step.Attempts)
		if step.LastError != nil {
			line += " last_error=" + *step.LastError
		}
		fmt.Fprintln(stdout, line)
	}
	return nil
}
