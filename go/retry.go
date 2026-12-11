package storage

import (
	"context"
	"math/rand/v2"
	"time"
)

func jitteredBackoff(base time.Duration) time.Duration {
	if base <= 0 {
		return 0
	}
	half := base / 2
	if half <= 0 {
		return base
	}
	return half + time.Duration(rand.Int64N(int64(base-half)+1))
}

// WithRetry executes op, retrying with capped jittered exponential backoff
// whenever shouldRetry(err) returns true, until op succeeds, MaxElapsed is
// exhausted, or ctx is canceled. When the remaining budget clamps a wait, one
// final attempt still executes after the wait.
func WithRetry(ctx context.Context, cfg WriteTxRetryConfig, shouldRetry func(error) bool, op func() error) error {
	if ctx == nil {
		ctx = context.Background()
	}
	initial := cfg.InitialBackoff
	if initial <= 0 {
		initial = DefaultWriteTxRetryConfig.InitialBackoff
	}
	maxBackoff := cfg.MaxBackoff
	if maxBackoff <= 0 {
		maxBackoff = DefaultWriteTxRetryConfig.MaxBackoff
	}
	if maxBackoff < initial {
		maxBackoff = initial
	}
	maxElapsed := cfg.MaxElapsed
	if maxElapsed <= 0 {
		maxElapsed = DefaultWriteTxRetryConfig.MaxElapsed
	}

	start := time.Now()
	backoff := initial

	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := op()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if shouldRetry == nil || !shouldRetry(err) {
			return err
		}

		remaining := maxElapsed - time.Since(start)
		if remaining <= 0 {
			return err
		}

		wait := jitteredBackoff(backoff)
		if wait > remaining {
			wait = remaining
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}

		if backoff > maxBackoff/2 {
			backoff = maxBackoff
		} else {
			backoff *= 2
		}
	}
}
