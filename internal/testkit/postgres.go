// Package testkit holds fixtures shared by tests: disposable PostgreSQL
// databases and throwaway TLS identities. It is
// imported only by tests and never by the controller.
//
// BEACON_TEST_POSTGRES_URL names a superuser connection to a throwaway
// PostgreSQL server on loopback. Without it the tests that need a database
// skip, unless BEACON_TEST_REQUIRE_POSTGRES is set, in which case they fail.
package testkit

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// Database is one disposable database.
type Database struct {
	// URL connects as the superuser that owns the fixture.
	URL string
	// RuntimeURL connects as the restricted beacon_runtime role of a managed
	// database. It is empty for a local one.
	RuntimeURL string
	t          testing.TB
}

// Root is the repository root.
func Root() string {
	_, file, _, _ := runtime.Caller(0)
	return filepath.Join(filepath.Dir(file), "..", "..")
}

func server(t testing.TB) *url.URL {
	t.Helper()
	raw := os.Getenv("BEACON_TEST_POSTGRES_URL")
	if raw == "" {
		if os.Getenv("BEACON_TEST_REQUIRE_POSTGRES") != "" {
			t.Fatal("BEACON_TEST_POSTGRES_URL is required")
		}
		t.Skip("set BEACON_TEST_POSTGRES_URL to a disposable PostgreSQL superuser URL to run this test")
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Hostname() != "127.0.0.1" {
		t.Fatal("BEACON_TEST_POSTGRES_URL must name a server on 127.0.0.1")
	}
	return parsed
}

func exec(t testing.TB, target, sql string, args ...any) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	connection, err := pgx.Connect(ctx, target)
	if err != nil {
		t.Fatalf("connect to the test database: %v", err)
	}
	defer connection.Close(ctx)
	if len(args) == 0 {
		_, err = connection.PgConn().Exec(ctx, sql).ReadAll()
	} else {
		_, err = connection.Exec(ctx, sql, args...)
	}
	if err != nil {
		t.Fatalf("test database statement failed: %v\n%s", err, sql)
	}
}

func read(t testing.TB, parts ...string) string {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(append([]string{Root()}, parts...)...))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

// New creates an empty database that is dropped when the test ends.
func New(t testing.TB) *Database {
	t.Helper()
	admin := server(t)
	suffix := make([]byte, 6)
	_, _ = rand.Read(suffix)
	name := "beacon_test_" + hex.EncodeToString(suffix)
	exec(t, admin.String(), "CREATE DATABASE "+name)
	t.Cleanup(func() { exec(t, admin.String(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)") })
	database := *admin
	database.Path = "/" + name
	return &Database{URL: database.String(), t: t}
}

// Local creates a database with the unmanaged local schema.
func Local(t testing.TB) *Database {
	t.Helper()
	database := New(t)
	database.Exec(read(t, "internal", "postgres", "schema", "local_schema.sql"))
	return database
}

// Managed creates a database the way the PostgreSQL sidecar initializes an
// installation: the local schema, then postgres/initialize.sql, which adds
// the schema version and the restricted runtime role.
func Managed(t testing.TB) *Database {
	t.Helper()
	database := Local(t)
	// Roles belong to the server, not the database, so they are created once.
	database.Exec(`
		SELECT pg_advisory_lock(7001);
		DO $$ BEGIN
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'beacon_owner') THEN CREATE ROLE beacon_owner NOLOGIN; END IF;
			IF NOT EXISTS (SELECT FROM pg_roles WHERE rolname = 'beacon_runtime') THEN
				CREATE ROLE beacon_runtime LOGIN PASSWORD 'fixture';
			END IF;
		END $$;`)
	var statements []string
	for _, line := range strings.Split(read(t, "postgres", "initialize.sql"), "\n") {
		if !strings.HasPrefix(line, `\getenv`) && !strings.HasPrefix(line, "CREATE ROLE ") {
			statements = append(statements, line)
		}
	}
	database.Exec(strings.Join(statements, "\n"))
	database.Exec(ReleaseSchema(t))
	runtime, _ := url.Parse(database.URL)
	runtime.User = url.UserPassword("beacon_runtime", "fixture")
	database.RuntimeURL = runtime.String()
	return database
}

// ReleaseSchema is the file the PostgreSQL image applies at every start.
func ReleaseSchema(t testing.TB) string {
	t.Helper()
	return read(t, "internal", "postgres", "schema", "release.sql")
}

// Exec runs statements as the fixture superuser.
func (d *Database) Exec(sql string, args ...any) {
	d.t.Helper()
	exec(d.t, d.URL, sql, args...)
}

// Query returns the rows of a query as text columns.
func (d *Database) Query(sql string, args ...any) [][]string {
	d.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	connection, err := pgx.Connect(ctx, d.URL)
	if err != nil {
		d.t.Fatalf("connect to the test database: %v", err)
	}
	defer connection.Close(ctx)
	// The simple protocol returns every value as text.
	rows, err := connection.Query(ctx, sql, append([]any{pgx.QueryExecModeSimpleProtocol}, args...)...)
	if err != nil {
		d.t.Fatalf("test query failed: %v", err)
	}
	defer rows.Close()
	var result [][]string
	for rows.Next() {
		values := rows.RawValues()
		row := make([]string, len(values))
		for i, value := range values {
			row[i] = string(value)
		}
		result = append(result, row)
	}
	if rows.Err() != nil {
		d.t.Fatalf("test query failed: %v", rows.Err())
	}
	return result
}

// UUID returns a random version 4 UUID.
func UUID() string {
	var id [16]byte
	_, _ = rand.Read(id[:])
	id[6], id[8] = id[6]&0x0f|0x40, id[8]&0x3f|0x80
	text := hex.EncodeToString(id[:])
	return text[:8] + "-" + text[8:12] + "-" + text[12:16] + "-" + text[16:20] + "-" + text[20:]
}
