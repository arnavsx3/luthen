package api

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

const readyCheckTimeout = 3 * time.Second

// CheckFunc reports whether a readiness dependency is available.
type CheckFunc func(context.Context) error

// ReadyCheck is a named dependency checked by /readyz.
type ReadyCheck struct {
	Name  string
	Check CheckFunc
}

type healthResponse struct {
	Status string `json:"status"`
}

// ErrorResponse is the consistent JSON error shape used by all services.
type ErrorResponse struct {
	Error ErrorDetail `json:"error"`
}

// ErrorDetail carries a stable machine-readable code and safe message.
type ErrorDetail struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Details any    `json:"details,omitempty"`
}

// NewMux builds the common HTTP surface for a service. Later milestones add
// service routes to the returned mux.
func NewMux(logger *slog.Logger, service string, readyChecks ...ReadyCheck) *http.ServeMux {
	if logger == nil {
		logger = slog.Default()
	}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		WriteJSON(w, http.StatusOK, healthResponse{Status: "ok"})
	})
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		ctx, cancel := context.WithTimeout(r.Context(), readyCheckTimeout)
		defer cancel()

		for _, check := range readyChecks {
			if err := check.Check(ctx); err != nil {
				logger.Warn("readiness check failed",
					"service", service,
					"check", check.Name,
					"error", err,
				)
				WriteJSON(w, http.StatusServiceUnavailable, healthResponse{Status: "unavailable"})
				return
			}
		}
		WriteJSON(w, http.StatusOK, healthResponse{Status: "ok"})
	})
	return mux
}

// DatabaseCheck pings the pool and verifies that the service's schema table
// exists. An empty table name skips the schema check.
func DatabaseCheck(name string, pool *pgxpool.Pool, table string) ReadyCheck {
	return ReadyCheck{
		Name: name,
		Check: func(ctx context.Context) error {
			if err := pool.Ping(ctx); err != nil {
				return fmt.Errorf("ping %s database: %w", name, err)
			}
			if table == "" {
				return nil
			}
			var exists bool
			if err := pool.QueryRow(ctx,
				"SELECT to_regclass($1) IS NOT NULL",
				"public."+table,
			).Scan(&exists); err != nil {
				return fmt.Errorf("check %s schema: %w", name, err)
			}
			if !exists {
				return fmt.Errorf("table %s.%s is missing; run migrations", name, table)
			}
			return nil
		},
	}
}

// WriteJSON writes a JSON response with the given status code.
func WriteJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

// WriteError writes the standard JSON error response shape.
func WriteError(w http.ResponseWriter, status int, code, message string, details any) {
	WriteJSON(w, status, ErrorResponse{
		Error: ErrorDetail{
			Code:    code,
			Message: message,
			Details: details,
		},
	})
}
