package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

func TestWithRetrySucceedsAfterTransientErrors(t *testing.T) {
	attempts := 0
	transient := errors.New("database is locked")
	cfg := storage.WriteTxRetryConfig{
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		MaxElapsed:     500 * time.Millisecond,
	}

	err := storage.WithRetry(context.Background(), cfg, storage.IsBusyOrLocked, func() error {
		attempts++
		if attempts < 3 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected success after retries, got %v", err)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}

func TestWithRetryDoesNotRetryNonMatchingErrors(t *testing.T) {
	attempts := 0
	permanent := errors.New("syntax error")
	cfg := storage.WriteTxRetryConfig{
		InitialBackoff: 5 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		MaxElapsed:     500 * time.Millisecond,
	}

	err := storage.WithRetry(context.Background(), cfg, storage.IsBusyOrLocked, func() error {
		attempts++
		return permanent
	})
	if !errors.Is(err, permanent) {
		t.Fatalf("err = %v, want %v", err, permanent)
	}
	if attempts != 1 {
		t.Fatalf("attempts = %d, want 1", attempts)
	}
}

func TestWithRetryRespectsMaxElapsed(t *testing.T) {
	transient := errors.New("database is locked")
	cfg := storage.WriteTxRetryConfig{
		InitialBackoff: 10 * time.Millisecond,
		MaxBackoff:     20 * time.Millisecond,
		MaxElapsed:     60 * time.Millisecond,
	}

	start := time.Now()
	err := storage.WithRetry(context.Background(), cfg, storage.IsBusyOrLocked, func() error {
		return transient
	})
	elapsed := time.Since(start)
	if !errors.Is(err, transient) {
		t.Fatalf("err = %v, want %v", err, transient)
	}
	if elapsed > 400*time.Millisecond {
		t.Fatalf("WithRetry exceeded MaxElapsed badly: %v", elapsed)
	}
}

func TestWithRetryRespectsContextCancellation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	transient := errors.New("database is locked")
	cfg := storage.WriteTxRetryConfig{
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     200 * time.Millisecond,
		MaxElapsed:     5 * time.Second,
	}

	start := time.Now()
	err := storage.WithRetry(ctx, cfg, storage.IsBusyOrLocked, func() error {
		return transient
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want context.DeadlineExceeded", err)
	}
	if time.Since(start) > 300*time.Millisecond {
		t.Fatalf("WithRetry did not stop promptly on context deadline: %v", time.Since(start))
	}
}

func TestWithRetryMakesFinalAttemptAfterClampedSleep(t *testing.T) {
	attempts := 0
	transient := errors.New("database is locked")
	cfg := storage.WriteTxRetryConfig{
		InitialBackoff: 100 * time.Millisecond,
		MaxBackoff:     200 * time.Millisecond,
		MaxElapsed:     30 * time.Millisecond,
	}

	err := storage.WithRetry(context.Background(), cfg, storage.IsBusyOrLocked, func() error {
		attempts++
		if attempts == 1 {
			return transient
		}
		return nil
	})
	if err != nil {
		t.Fatalf("expected final attempt after clamped sleep to succeed, got %v (attempts=%d)", err, attempts)
	}
	if attempts != 2 {
		t.Fatalf("attempts = %d, want 2", attempts)
	}
}
