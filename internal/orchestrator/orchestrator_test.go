package orchestrator

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestRetryDelayBacksOffAndCaps(t *testing.T) {
	base := 200 * time.Millisecond
	max := 5 * time.Second
	cases := []struct {
		attempt int
		want    time.Duration
	}{
		{attempt: -1, want: base},
		{attempt: 0, want: base},
		{attempt: 1, want: 200 * time.Millisecond},
		{attempt: 2, want: 400 * time.Millisecond},
		{attempt: 3, want: 800 * time.Millisecond},
		{attempt: 4, want: 1600 * time.Millisecond},
		{attempt: 5, want: 3200 * time.Millisecond},
		{attempt: 6, want: 5 * time.Second},
		{attempt: 50, want: 5 * time.Second},
	}
	for _, tc := range cases {
		if got := retryDelay(tc.attempt, base, max); got != tc.want {
			t.Errorf("retryDelay(%d) = %s, want %s", tc.attempt, got, tc.want)
		}
	}

	if got := retryDelay(3, time.Second, time.Second); got != time.Second {
		t.Errorf("retryDelay with base=max = %s, want 1s", got)
	}
}

func TestSanitizeErrorMessage(t *testing.T) {
	input := "line one\nline two\t" + strings.Repeat("x", 400) + "\x00"
	got := sanitizeErrorMessage(input)
	if strings.ContainsAny(got, "\n\r\t\x00") {
		t.Fatalf("sanitized message still contains control characters: %q", got)
	}
	if len([]rune(got)) != maxErrorMessageRunes {
		t.Fatalf("sanitized message runes = %d, want %d", len([]rune(got)), maxErrorMessageRunes)
	}
	if !strings.HasPrefix(got, "line one line two ") {
		t.Fatalf("sanitized message = %q", got[:min(len(got), 40)])
	}
}

func TestCallServiceClassifiesErrorsAndHidesBodies(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/retryable":
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = io.WriteString(w, `{"error":{"code":"unavailable","message":"SECRET_PII_SHOULD_NOT_LEAK"}}`)
		case "/ratelimit":
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"code":"rate_limited","message":"SECRET_PII"}}`)
		case "/timeout":
			w.WriteHeader(http.StatusRequestTimeout)
			_, _ = io.WriteString(w, `{"error":{"code":"timeout","message":"SECRET_PII"}}`)
		case "/conflict":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"not_fenced","message":"SECRET_PII"}}`)
		case "/verifier":
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `{"error":{"code":"verification_failed","message":"SECRET_PII"}}`)
		case "/badjson":
			_, _ = io.WriteString(w, `not-json`)
		case "/ok":
			_, _ = io.WriteString(w, `{"value":"ok"}`)
		default:
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer server.Close()

	client := server.Client()
	ctx := context.Background()

	var stepErr *StepError
	err := callService(ctx, client, "identity", http.MethodPost, server.URL+"/retryable", map[string]string{"x": "y"}, nil)
	if !errors.As(err, &stepErr) || !stepErr.Retryable {
		t.Fatalf("503 error = %#v, want retryable StepError", err)
	}
	if !strings.Contains(stepErr.Message, "unavailable") || !strings.Contains(stepErr.Message, "503") {
		t.Fatalf("503 message = %q, want code and status", stepErr.Message)
	}
	if strings.Contains(stepErr.Message, "SECRET") {
		t.Fatalf("503 message leaked response body: %q", stepErr.Message)
	}

	err = callService(ctx, client, "identity", http.MethodPost, server.URL+"/ratelimit", nil, nil)
	if !errors.As(err, &stepErr) || !stepErr.Retryable {
		t.Fatalf("429 error = %#v, want retryable StepError", err)
	}

	err = callService(ctx, client, "identity", http.MethodPost, server.URL+"/timeout", nil, nil)
	if !errors.As(err, &stepErr) || !stepErr.Retryable {
		t.Fatalf("408 error = %#v, want retryable StepError", err)
	}

	err = callService(ctx, client, "profile", http.MethodPost, server.URL+"/conflict", nil, nil)
	if !errors.As(err, &stepErr) || stepErr.Retryable {
		t.Fatalf("409 error = %#v, want non-retryable StepError", err)
	}
	if !strings.Contains(stepErr.Message, "not_fenced") || strings.Contains(stepErr.Message, "SECRET") {
		t.Fatalf("409 message = %q", stepErr.Message)
	}

	err = callService(ctx, client, "verifier", http.MethodPost, server.URL+"/verifier", nil, nil)
	if !errors.As(err, &stepErr) || !stepErr.Retryable {
		t.Fatalf("verifier 409 error = %#v, want retryable StepError", err)
	}

	var dst struct {
		Value string `json:"value"`
	}
	err = callService(ctx, client, "identity", http.MethodPost, server.URL+"/badjson", nil, &dst)
	if !errors.As(err, &stepErr) || stepErr.Retryable {
		t.Fatalf("bad JSON error = %#v, want non-retryable StepError", err)
	}

	err = callService(ctx, client, "identity", http.MethodPost, server.URL+"/ok", nil, &dst)
	if err != nil || dst.Value != "ok" {
		t.Fatalf("ok call = dst %+v, err %v", dst, err)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func TestCallServiceNetworkErrorHidesURLAndIsRetryable(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New("connection refused")
	})}
	err := callService(context.Background(), client, "identity", http.MethodPost,
		"http://identity.internal/internal/v1/users/secret-user-id/fence", nil, nil)
	var stepErr *StepError
	if !errors.As(err, &stepErr) || !stepErr.Retryable {
		t.Fatalf("network error = %#v, want retryable StepError", err)
	}
	if strings.Contains(stepErr.Message, "secret-user-id") {
		t.Fatalf("network message leaked URL path: %q", stepErr.Message)
	}
	if !strings.Contains(stepErr.Message, "connection refused") {
		t.Fatalf("network message = %q, want cause", stepErr.Message)
	}
}

func TestNewConfigValidationAndDefaults(t *testing.T) {
	pool := &pgxpool.Pool{}
	if _, err := New(nil, Config{IdentityURL: "http://i", ProfileURL: "http://p", OrdersURL: "http://o", SearchURL: "http://s"}, nil); err == nil {
		t.Fatal("New with nil pool returned nil error")
	}
	if _, err := New(pool, Config{IdentityURL: "http://i", OrdersURL: "http://o", SearchURL: "http://s"}, nil); err == nil {
		t.Fatal("New without ProfileURL returned nil error")
	}
	if _, err := New(pool, Config{IdentityURL: "http://i", ProfileURL: "http://p", SearchURL: "http://s"}, nil); err == nil {
		t.Fatal("New without OrdersURL returned nil error")
	}
	if _, err := New(pool, Config{IdentityURL: "http://i", ProfileURL: "http://p", OrdersURL: "http://o"}, nil); err == nil {
		t.Fatal("New without SearchURL returned nil error")
	}
	if _, err := New(pool, Config{
		IdentityURL: "http://i",
		ProfileURL:  "http://p",
		OrdersURL:   "http://o",
		SearchURL:   "http://s",
		RetryBase:   time.Second,
		RetryMax:    100 * time.Millisecond,
	}, nil); err == nil {
		t.Fatal("New with RetryMax < RetryBase returned nil error")
	}

	orch, err := New(pool, Config{
		IdentityURL: "http://i/",
		ProfileURL:  "http://p/",
		OrdersURL:   "http://o/",
		SearchURL:   "http://s/",
	}, nil)
	if err != nil {
		t.Fatalf("New with defaults: %v", err)
	}
	cfg := orch.worker.config
	if cfg.MaxAttempts != defaultMaxAttempts ||
		cfg.RetryBase != defaultRetryBase ||
		cfg.RetryMax != defaultRetryMax ||
		cfg.LeaseDuration != defaultLease ||
		cfg.PollInterval != defaultPollInterval {
		t.Fatalf("default config not applied: %+v", cfg)
	}
	if cfg.IdentityURL != "http://i" || cfg.ProfileURL != "http://p" ||
		cfg.OrdersURL != "http://o" || cfg.SearchURL != "http://s" {
		t.Fatalf("URLs not trimmed: %+v", cfg)
	}
	if got := len(orch.worker.plan); got != 7 {
		t.Fatalf("plan length = %d, want 7", got)
	}
	wantPlan := []struct {
		name     string
		position int
	}{
		{"tombstone_identity", 1},
		{"fence_profile", 2},
		{"fence_orders", 3},
		{"fence_search", 4},
		{"delete_profile", 5},
		{"anonymize_orders", 6},
		{"evict_search", 7},
	}
	for i, want := range wantPlan {
		got := orch.worker.plan[i]
		if got.Name != want.name || got.Position != want.position {
			t.Fatalf("plan[%d] = (%s, %d), want (%s, %d)",
				i, got.Name, got.Position, want.name, want.position)
		}
	}
}
