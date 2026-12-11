package storage

import (
	"fmt"
	"regexp"
	"strings"
)

// MaxSegmentLength is PostgreSQL's unquoted identifier byte limit (NAMEDATALEN - 1).
const MaxSegmentLength = 63

var segmentPattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// ValidateSegment verifies that segment is a safe, portable schema/file segment
// identifier: lower-case letters, digits, and underscores, starting with a
// letter or underscore, at most 63 bytes, and not reserved by PostgreSQL
// (public, information_schema, or pg_*).
func ValidateSegment(segment string) (string, error) {
	if !segmentPattern.MatchString(segment) || len(segment) > MaxSegmentLength {
		return "", fmt.Errorf(
			"invalid segment %q: a segment name must contain lower-case letters, digits and underscores, start with a letter or underscore, and be at most %d characters",
			segment, MaxSegmentLength,
		)
	}
	if segment == "public" || segment == "information_schema" || strings.HasPrefix(segment, "pg_") {
		return "", fmt.Errorf(
			"invalid segment %q: PostgreSQL reserves public, information_schema, and names starting with pg_",
			segment,
		)
	}
	return segment, nil
}

// SegmentName returns name followed by "-" and segment, or name unchanged when
// segment is empty.
func SegmentName(name, segment string) (string, error) {
	if segment == "" {
		return name, nil
	}
	valid, err := ValidateSegment(segment)
	if err != nil {
		return "", err
	}
	return name + "-" + valid, nil
}

// NamesInMemoryDatabase reports whether filePath refers to an in-memory SQLite
// database that has no backing file.
func NamesInMemoryDatabase(filePath string) bool {
	if filePath == "" || filePath == ":memory:" {
		return true
	}
	if !strings.HasPrefix(filePath, "file:") {
		return false
	}
	rest := filePath[len("file:"):]
	if idx := strings.IndexAny(rest, "?#"); idx >= 0 {
		rest = rest[:idx]
	}
	return rest == ":memory:"
}

// SegmentFilePath inserts "-<segment>" between the file name and its extension
// (e.g. "/data/app.sqlite3" + "agentos" -> "/data/app-agentos.sqlite3"),
// preserving any query/fragment on a file: URI. In-memory paths are returned
// unchanged after validating segment.
func SegmentFilePath(filePath, segment string) (string, error) {
	if segment == "" {
		return filePath, nil
	}
	if _, err := ValidateSegment(segment); err != nil {
		return "", err
	}
	if NamesInMemoryDatabase(filePath) {
		return filePath, nil
	}

	pathPart := filePath
	rest := ""
	if strings.HasPrefix(filePath, "file:") {
		if idx := strings.IndexAny(filePath, "?#"); idx >= 0 {
			pathPart = filePath[:idx]
			rest = filePath[idx:]
		}
	}

	slash := strings.LastIndexByte(pathPart, '/')
	backslash := strings.LastIndexByte(pathPart, '\\')
	filePrefixEnd := -1
	if strings.HasPrefix(pathPart, "file:") {
		filePrefixEnd = 4
	}
	nameAt := max(slash, backslash, filePrefixEnd) + 1
	directory := pathPart[:nameAt]
	name := pathPart[nameAt:]

	// A leading dot (e.g. ".store") does not start a file extension.
	extAt := strings.LastIndexByte(name, '.')
	var segmented string
	if extAt > 0 {
		segmented = name[:extAt] + "-" + segment + name[extAt:]
	} else {
		segmented = name + "-" + segment
	}
	return directory + segmented + rest, nil
}
