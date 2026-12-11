package storage

import (
	"fmt"
	"regexp"
	"strings"
)

var (
	sqlIdentPattern          = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
	sqlQualifiedIdentPattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(\.[A-Za-z_][A-Za-z0-9_]*)?$`)
)

// ValidateIdentifier verifies that name is a simple unquoted SQL identifier
// (ASCII letters, digits, and underscores, starting with a letter or underscore).
func ValidateIdentifier(name string) error {
	if !sqlIdentPattern.MatchString(name) {
		return fmt.Errorf("invalid SQL identifier %q: must match [A-Za-z_][A-Za-z0-9_]*", name)
	}
	return nil
}

// ValidateQualifiedIdentifier verifies that name is either a simple SQL
// identifier or a schema-qualified identifier ("schema.table").
func ValidateQualifiedIdentifier(name string) error {
	if !sqlQualifiedIdentPattern.MatchString(name) {
		return fmt.Errorf("invalid SQL identifier %q: must be an identifier or schema.identifier", name)
	}
	return nil
}

// SplitQualifiedIdentifier splits a validated identifier into optional schema
// and base identifier parts.
func SplitQualifiedIdentifier(name string) (schema, ident string, err error) {
	if err := ValidateQualifiedIdentifier(name); err != nil {
		return "", "", err
	}
	if s, t, ok := strings.Cut(name, "."); ok {
		return s, t, nil
	}
	return "", name, nil
}
