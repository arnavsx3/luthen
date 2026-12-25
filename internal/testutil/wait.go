package testutil

import (
	"context"
	"testing"
	"time"
)

// WaitFor polls cond until it succeeds or timeout elapses. Use it to observe
// state after releasing a deterministic barrier, never to create a race.
func WaitFor(tb testing.TB, timeout time.Duration, description string, cond func(context.Context) (bool, error)) {
	tb.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(time.Millisecond)
	defer ticker.Stop()

	for {
		ok, err := cond(ctx)
		if err != nil {
			tb.Fatalf("wait for %s: %v", description, err)
		}
		if ok {
			return
		}
		select {
		case <-ctx.Done():
			tb.Fatalf("timed out waiting for %s", description)
		case <-ticker.C:
		}
	}
}
