package storage_test

import (
	"strings"
	"testing"

	storage "github.com/framerslab/sql-storage-adapter/go"
)

func TestValidateSegment(t *testing.T) {
	valid := []string{"a", "_agentos_2", "tenant_1", strings.Repeat("a", 63)}
	for _, seg := range valid {
		got, err := storage.ValidateSegment(seg)
		if err != nil {
			t.Fatalf("ValidateSegment(%q) unexpected error: %v", seg, err)
		}
		if got != seg {
			t.Fatalf("ValidateSegment(%q) = %q", seg, got)
		}
	}

	invalid := []string{
		"",
		"AgentOS",
		"agent-os",
		"agent os",
		"1agent",
		"pg_agent",
		"pg_",
		"public",
		"information_schema",
		strings.Repeat("a", 64),
	}
	for _, seg := range invalid {
		if _, err := storage.ValidateSegment(seg); err == nil {
			t.Fatalf("ValidateSegment(%q) expected error, got nil", seg)
		}
	}
}

func TestSegmentFilePath(t *testing.T) {
	tests := []struct {
		filePath string
		segment  string
		want     string
	}{
		{"/data/app.sqlite3", "agentos", "/data/app-agentos.sqlite3"},
		{`C:\data\app.db`, "agentos", `C:\data\app-agentos.db`},
		{"db_data/archive.tar.db", "agentos", "db_data/archive.tar-agentos.db"},
		{"notes", "agentos", "notes-agentos"},
		{"/data/.store", "agentos", "/data/.store-agentos"},
		{"file:data/app.db?mode=ro", "agentos", "file:data/app-agentos.db?mode=ro"},
		{"file:app.db?cache=shared", "agentos", "file:app-agentos.db?cache=shared"},
		{":memory:", "agentos", ":memory:"},
		{"file::memory:?cache=shared", "agentos", "file::memory:?cache=shared"},
		{"file::memory:#frag", "agentos", "file::memory:#frag"},
		{"file::memory:backup.db", "agentos", "file::memory:backup-agentos.db"},
		{"", "agentos", ""},
		{"/data/app.sqlite3", "", "/data/app.sqlite3"},
	}

	for _, tc := range tests {
		got, err := storage.SegmentFilePath(tc.filePath, tc.segment)
		if err != nil {
			t.Fatalf("SegmentFilePath(%q, %q) unexpected error: %v", tc.filePath, tc.segment, err)
		}
		if got != tc.want {
			t.Fatalf("SegmentFilePath(%q, %q) = %q, want %q", tc.filePath, tc.segment, got, tc.want)
		}
	}

	if _, err := storage.SegmentFilePath(":memory:", "BAD"); err == nil {
		t.Fatal("expected error for invalid segment even on :memory:")
	}
}

func TestNamesInMemoryDatabase(t *testing.T) {
	if !storage.NamesInMemoryDatabase("") ||
		!storage.NamesInMemoryDatabase(":memory:") ||
		!storage.NamesInMemoryDatabase("file::memory:") ||
		!storage.NamesInMemoryDatabase("file::memory:?cache=shared") ||
		!storage.NamesInMemoryDatabase("file::memory:#frag") {
		t.Fatal("expected in-memory paths to return true")
	}
	if storage.NamesInMemoryDatabase("/tmp/test.db") ||
		storage.NamesInMemoryDatabase("file:test.db?mode=ro") ||
		storage.NamesInMemoryDatabase("file::memory:backup.db") {
		t.Fatal("expected file paths to return false")
	}
}

func TestValidateIdentifier(t *testing.T) {
	if err := storage.ValidateIdentifier("schema_migrations"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if err := storage.ValidateQualifiedIdentifier("app.schema_migrations"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, bad := range []string{"", "1bad", "a-b", "a; DROP TABLE x", "a.b.c", "a."} {
		if err := storage.ValidateQualifiedIdentifier(bad); err == nil {
			t.Fatalf("ValidateQualifiedIdentifier(%q) expected error", bad)
		}
	}
}
