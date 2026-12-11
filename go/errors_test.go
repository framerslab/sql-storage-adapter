package storage_test

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"testing"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

type fakePGError struct {
	state string
	msg   string
}

func (e *fakePGError) Error() string    { return e.msg }
func (e *fakePGError) SQLState() string { return e.state }

type fakeSQLiteError struct {
	code int
	msg  string
}

func (e *fakeSQLiteError) Error() string { return e.msg }
func (e *fakeSQLiteError) Code() int     { return e.code }

func TestErrorClassification(t *testing.T) {
	// Unique violations
	if !storage.IsUniqueViolation(&fakePGError{state: "23505", msg: "duplicate"}) {
		t.Fatal("expected PG 23505 to be unique violation")
	}
	if !storage.IsUniqueViolation(fmt.Errorf("wrapped: %w", &fakeSQLiteError{code: 2067, msg: "constraint"})) {
		t.Fatal("expected wrapped SQLITE_CONSTRAINT_UNIQUE to be unique violation")
	}
	if !storage.IsUniqueViolation(&fakeSQLiteError{code: 1555, msg: "pk"}) {
		t.Fatal("expected SQLITE_CONSTRAINT_PRIMARYKEY to be unique violation")
	}
	if !storage.IsUniqueViolation(errors.New("UNIQUE constraint failed: users.email")) {
		t.Fatal("expected message fallback unique violation")
	}
	if storage.IsUniqueViolation(errors.New("syntax error")) {
		t.Fatal("unrelated error classified as unique violation")
	}

	// Busy / locked
	if !storage.IsBusyOrLocked(&fakeSQLiteError{code: 5, msg: "busy"}) {
		t.Fatal("expected SQLITE_BUSY (5) to be busy/locked")
	}
	if !storage.IsBusyOrLocked(&fakeSQLiteError{code: 5 | (1 << 8), msg: "busy recovery"}) {
		t.Fatal("expected extended SQLITE_BUSY_RECOVERY to be busy/locked")
	}
	if !storage.IsBusyOrLocked(&fakeSQLiteError{code: 6, msg: "locked"}) {
		t.Fatal("expected SQLITE_LOCKED (6) to be busy/locked")
	}
	if !storage.IsBusyOrLocked(&fakePGError{state: "55P03", msg: "lock not available"}) {
		t.Fatal("expected PG 55P03 to be busy/locked")
	}
	if !storage.IsBusyOrLocked(errors.New("database is locked (SQLITE_BUSY)")) {
		t.Fatal("expected message fallback busy/locked")
	}

	// Context cancellation/deadline must NEVER be classified as busy/locked or DB errors
	if storage.IsBusyOrLocked(context.Canceled) || storage.IsBusyOrLocked(context.DeadlineExceeded) {
		t.Fatal("context errors must never be classified as busy/locked")
	}
	wrappedCancel := fmt.Errorf("database is locked: %w", context.Canceled)
	if storage.IsBusyOrLocked(wrappedCancel) {
		t.Fatal("wrapped context.Canceled must never be classified as busy/locked")
	}
	wrappedDeadline := fmt.Errorf("SQLITE_BUSY: %w", context.DeadlineExceeded)
	if storage.IsBusyOrLocked(wrappedDeadline) {
		t.Fatal("wrapped context.DeadlineExceeded must never be classified as busy/locked")
	}

	// Foreign key violation
	if !storage.IsForeignKeyViolation(&fakePGError{state: "23503", msg: "fk"}) {
		t.Fatal("expected PG 23503 to be foreign key violation")
	}
	if !storage.IsForeignKeyViolation(&fakeSQLiteError{code: 787, msg: "fk"}) {
		t.Fatal("expected SQLITE_CONSTRAINT_FOREIGNKEY (787) to be foreign key violation")
	}
	if !storage.IsForeignKeyViolation(errors.New("FOREIGN KEY constraint failed")) {
		t.Fatal("expected message fallback foreign key violation")
	}

	// Serialization failure / deadlock
	if !storage.IsSerializationFailure(&fakePGError{state: "40001", msg: "serialize"}) {
		t.Fatal("expected PG 40001 to be serialization failure")
	}
	if !storage.IsSerializationFailure(&fakePGError{state: "40P01", msg: "deadlock"}) {
		t.Fatal("expected PG 40P01 to be serialization failure")
	}
	if !storage.IsSerializationFailure(errors.New("ERROR: deadlock detected (SQLSTATE 40P01)")) {
		t.Fatal("expected message fallback serialization failure")
	}

	// Not found
	if !storage.IsNotFound(sql.ErrNoRows) || !storage.IsNotFound(fmt.Errorf("get user: %w", sql.ErrNoRows)) {
		t.Fatal("expected sql.ErrNoRows to be not found")
	}
	if storage.IsNotFound(nil) || storage.IsNotFound(errors.New("other")) {
		t.Fatal("unrelated error classified as not found")
	}

	// Typed DB errors with non-matching codes must NOT fall through to message substring matching.
	if storage.IsBusyOrLocked(&fakePGError{state: "42601", msg: "database is locked in user text"}) {
		t.Fatal("typed PG 42601 should not fall through to busy message fallback")
	}
	if storage.IsUniqueViolation(&fakeSQLiteError{code: 1, msg: "UNIQUE constraint failed in trigger text"}) {
		t.Fatal("typed SQLITE_ERROR (1) should not fall through to unique message fallback")
	}
}
