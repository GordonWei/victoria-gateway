// Package pgtest gives integration tests their own throwaway Postgres
// schema with pkg/rag/schema.sql applied, against the database named by
// VG_TEST_POSTGRES_DSN (skipping the test when it's unset), e.g.
//
//	docker run -d --rm --name vg-test-pg -e POSTGRES_PASSWORD=t \
//	  -p 127.0.0.1:55432:5432 pgvector/pgvector:pg16
//	VG_TEST_POSTGRES_DSN=postgres://postgres:t@127.0.0.1:55432/postgres go test -race ./...
//
// Each call creates a fresh schema and points the returned DSN's
// search_path at it, so packages tested in parallel (go test runs one
// process per package) never see each other's rows.
package pgtest

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver
)

// EnvVar names the base DSN.
const EnvVar = "VG_TEST_POSTGRES_DSN"

// Schema returns a DSN whose search_path is a new schema holding every
// table in pkg/rag/schema.sql. The schema is dropped when t ends.
func Schema(t testing.TB) string {
	t.Helper()
	base := os.Getenv(EnvVar)
	if base == "" {
		t.Skip(EnvVar + " not set")
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "vgtest_" + hex.EncodeToString(b)

	admin, err := sql.Open("pgx", base)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = admin.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := admin.ExecContext(ctx, `CREATE EXTENSION IF NOT EXISTS vector`); err != nil {
		// Another package's test process may have created it at the
		// same moment; only fail if it really isn't there.
		var ok bool
		if qerr := admin.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'vector')`).Scan(&ok); qerr != nil || !ok {
			t.Fatalf("pgtest: create extension: %v", err)
		}
	}
	if _, err := admin.ExecContext(ctx, `CREATE SCHEMA `+name); err != nil {
		t.Fatalf("pgtest: create schema: %v", err)
	}
	t.Cleanup(func() {
		db, err := sql.Open("pgx", base)
		if err != nil {
			return
		}
		defer func() { _ = db.Close() }()
		_, _ = db.Exec(`DROP SCHEMA ` + name + ` CASCADE`)
	})

	dsn := WithSearchPath(t, base, name)
	db, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	schema, err := os.ReadFile(SchemaFile())
	if err != nil {
		t.Fatal(err)
	}
	// Twice: re-running schema.sql against a provisioned database is
	// documented as safe, so prove it every time.
	for i := 0; i < 2; i++ {
		if _, err := db.ExecContext(ctx, string(schema)); err != nil {
			t.Fatalf("pgtest: apply schema.sql (pass %d): %v", i+1, err)
		}
	}
	return dsn
}

// WithSearchPath returns dsn with search_path set to schema (then public,
// where the vector extension lives).
func WithSearchPath(t testing.TB, dsn, schema string) string {
	t.Helper()
	u, err := url.Parse(dsn)
	if err != nil || !strings.HasPrefix(u.Scheme, "postgres") {
		t.Fatalf("pgtest: %s must be a postgres:// URL", EnvVar)
	}
	q := u.Query()
	q.Set("search_path", schema+",public")
	u.RawQuery = q.Encode()
	return u.String()
}

// SchemaFile is pkg/rag/schema.sql's path.
func SchemaFile() string {
	_, here, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(here), "..", "..", "pkg", "rag", "schema.sql")
}
