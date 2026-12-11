package storage

import (
	"context"
	"database/sql"
	"errors"
	"strings"
)

// Driver-agnostic error interfaces implemented by PostgreSQL and SQLite drivers
// without pulling any driver dependency into package storage.
type sqlStateError interface {
	SQLState() string
}

type sqliteCodedError interface {
	Code() int
}

const (
	sqlitePrimaryBusy          = 5
	sqlitePrimaryLocked        = 6
	sqliteConstraintForeignKey = 787  // SQLITE_CONSTRAINT_FOREIGNKEY  (19 | 3<<8)
	sqliteConstraintPrimaryKey = 1555 // SQLITE_CONSTRAINT_PRIMARYKEY  (19 | 6<<8)
	sqliteConstraintUnique     = 2067 // SQLITE_CONSTRAINT_UNIQUE      (19 | 8<<8)
	sqliteConstraintRowID      = 2579 // SQLITE_CONSTRAINT_ROWID       (19 | 10<<8)
)

func isContextErr(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

func sqlStateOf(err error) (string, bool) {
	var stateErr sqlStateError
	if errors.As(err, &stateErr) {
		if code := stateErr.SQLState(); code != "" {
			return code, true
		}
	}
	return "", false
}

func sqliteCodeOf(err error) (int, bool) {
	var coded sqliteCodedError
	if errors.As(err, &coded) {
		return coded.Code(), true
	}
	return 0, false
}

// IsUniqueViolation reports whether err represents a unique or primary-key
// constraint violation from PostgreSQL (SQLSTATE 23505) or SQLite
// (SQLITE_CONSTRAINT_UNIQUE / SQLITE_CONSTRAINT_PRIMARYKEY / SQLITE_CONSTRAINT_ROWID).
func IsUniqueViolation(err error) bool {
	if err == nil || isContextErr(err) {
		return false
	}
	if state, ok := sqlStateOf(err); ok {
		return state == "23505"
	}
	if code, ok := sqliteCodeOf(err); ok {
		switch code {
		case sqliteConstraintUnique, sqliteConstraintPrimaryKey, sqliteConstraintRowID:
			return true
		default:
			return false
		}
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlstate 23505") ||
		strings.Contains(msg, "duplicate key value violates unique constraint") ||
		strings.Contains(msg, "unique constraint failed") ||
		strings.Contains(msg, "sqlite_constraint_unique") ||
		strings.Contains(msg, "sqlite_constraint_primarykey")
}

// IsBusyOrLocked reports whether err represents a transient database lock
// conflict (SQLite SQLITE_BUSY / SQLITE_LOCKED or PostgreSQL SQLSTATE 55P03).
// Context cancellation and deadline errors always return false.
func IsBusyOrLocked(err error) bool {
	if err == nil || isContextErr(err) {
		return false
	}
	if state, ok := sqlStateOf(err); ok {
		return strings.EqualFold(state, "55P03")
	}
	if code, ok := sqliteCodeOf(err); ok {
		primary := code & 0xff
		return primary == sqlitePrimaryBusy || primary == sqlitePrimaryLocked
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlite_busy") ||
		strings.Contains(msg, "sqlite_locked") ||
		strings.Contains(msg, "database is locked") ||
		strings.Contains(msg, "database table is locked") ||
		strings.Contains(msg, "sqlstate 55p03")
}

// IsForeignKeyViolation reports whether err represents a foreign-key constraint
// violation from PostgreSQL (SQLSTATE 23503) or SQLite
// (SQLITE_CONSTRAINT_FOREIGNKEY).
func IsForeignKeyViolation(err error) bool {
	if err == nil || isContextErr(err) {
		return false
	}
	if state, ok := sqlStateOf(err); ok {
		return state == "23503"
	}
	if code, ok := sqliteCodeOf(err); ok {
		return code == sqliteConstraintForeignKey
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlstate 23503") ||
		strings.Contains(msg, "violates foreign key constraint") ||
		strings.Contains(msg, "foreign key constraint failed") ||
		strings.Contains(msg, "sqlite_constraint_foreignkey")
}

// IsSerializationFailure reports whether err represents a retryable transaction
// conflict in PostgreSQL: serialization_failure (SQLSTATE 40001) or
// deadlock_detected (SQLSTATE 40P01).
func IsSerializationFailure(err error) bool {
	if err == nil || isContextErr(err) {
		return false
	}
	if state, ok := sqlStateOf(err); ok {
		return state == "40001" || strings.EqualFold(state, "40P01")
	}
	if _, ok := sqliteCodeOf(err); ok {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "sqlstate 40001") ||
		strings.Contains(msg, "sqlstate 40p01") ||
		strings.Contains(msg, "could not serialize access") ||
		strings.Contains(msg, "deadlock detected")
}

// IsNotFound reports whether err indicates that no rows were returned.
func IsNotFound(err error) bool {
	return errors.Is(err, sql.ErrNoRows)
}
