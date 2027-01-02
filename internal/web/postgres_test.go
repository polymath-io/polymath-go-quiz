package web

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The environment variables that drive the PostgreSQL-backed tests. They live in
// a _test.go file on purpose: the production binary must never see them.
const (
	// envTestDatabaseURL points at the database to run against. Unset means the
	// PostgreSQL tests skip — except when the second variable says CI is watching.
	envTestDatabaseURL = "QUIZ_TEST_DATABASE_URL"
	// envRequirePostgres turns a missing URL into a failure instead of a skip.
	// Only the CI job that provisions a database sets it, so a misspelled or
	// empty variable in CI fails loudly rather than silently skipping.
	envRequirePostgres = "QUIZ_REQUIRE_POSTGRES"
)

// postgresConn connects to the test database and closes it with the test. The URL
// is never logged: connection strings carry passwords.
func postgresConn(t *testing.T) *pgx.Conn {
	t.Helper()

	url := os.Getenv(envTestDatabaseURL)
	if url == "" {
		if os.Getenv(envRequirePostgres) != "" {
			t.Fatalf("%s is unset even though %s=1: the CI job that requires these tests must configure a database URL", envTestDatabaseURL, envRequirePostgres)
		}
		t.Skip("QUIZ_TEST_DATABASE_URL not set; PostgreSQL tests skipped")
	}

	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("connect to the PostgreSQL test database: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

// freshSchema creates a randomly named schema for this test and drops it at the
// end. Pointing QUIZ_TEST_DATABASE_URL at a database that already holds real
// quizzes must never read from or write into them, so each test's connections pin
// search_path to their own schema alone — which also gives every test, including
// the concurrent one below, a genuinely empty start instead of a shared truncate.
func freshSchema(t *testing.T) string {
	t.Helper()

	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate schema name: %v", err)
	}
	name := "quiz_test_" + hex.EncodeToString(raw[:])
	// The name is generated from hex bytes, so quoting is belt-and-braces.
	schema := pgx.Identifier{name}.Sanitize()

	conn := postgresConn(t)
	if _, err := conn.Exec(context.Background(), "CREATE SCHEMA "+schema); err != nil {
		t.Fatalf("create schema %s: %v", name, err)
	}
	t.Cleanup(func() {
		if _, err := conn.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE"); err != nil {
			t.Errorf("drop test schema %s: %v", name, err)
		}
	})

	return name
}

// schemaConn connects and pins search_path to schema alone — never falling back to
// public, so a missing table errors here instead of silently resolving to someone
// else's real data.
func schemaConn(t *testing.T, schema string) *pgx.Conn {
	t.Helper()

	conn := postgresConn(t)
	sanitized := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(context.Background(), "SET search_path TO "+sanitized); err != nil {
		t.Fatalf("set search_path to %s: %v", schema, err)
	}

	return conn
}

// migrationFileCount is how many versioned schema files ship with this package.
func migrationFileCount(t *testing.T) int {
	t.Helper()

	files, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("read embedded migrations: %v", err)
	}

	count := 0
	for _, file := range files {
		if !file.IsDir() && strings.HasSuffix(file.Name(), ".sql") {
			count++
		}
	}

	return count
}

func migrationRowCount(t *testing.T, conn *pgx.Conn) int {
	t.Helper()

	var rows int
	err := conn.QueryRow(context.Background(), "SELECT COUNT(*) FROM schema_migrations").Scan(&rows)
	if err != nil {
		t.Fatalf("count schema_migrations rows: %v", err)
	}

	return rows
}

// Test_MigrationsApplyUnrecordedFilesAndAreIdempotent runs against a fresh, empty
// schema — the state a brand-new database is in — and then runs again to prove a
// fully applied database is left untouched: same count, no error.
func Test_MigrationsApplyUnrecordedFilesAndAreIdempotent(t *testing.T) {
	schema := freshSchema(t)
	conn := schemaConn(t, schema)
	ctx := context.Background()

	want := migrationFileCount(t)

	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	if got := migrationRowCount(t, conn); got != want {
		t.Errorf("schema_migrations rows after applying = %d, want one per file (%d)", got, want)
	}

	// The second run must be a no-op, not an error and not new versions.
	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("re-run migrations on an applied database: %v", err)
	}
	if got := migrationRowCount(t, conn); got != want {
		t.Errorf("schema_migrations rows after a no-op run = %d, want %d", got, want)
	}
}

// Test_MigrationsCreateTheStoreSchema pins the shape of both tables inside this
// test's schema: every column a store implementation may rely on exists with its
// declared type, so an accidental schema edit fails here instead of in production.
// The foreign key from quizzes to question_sets is part of the contract too — a
// quiz may not exist for a set nobody stored.
func Test_MigrationsCreateTheStoreSchema(t *testing.T) {
	schema := freshSchema(t)
	conn := schemaConn(t, schema)

	if err := RunMigrations(context.Background(), conn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}

	rows, err := conn.Query(context.Background(), `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = $1`, schema)
	if err != nil {
		t.Fatalf("read the schema: %v", err)
	}
	defer rows.Close()

	columns := map[string]map[string]string{}
	for rows.Next() {
		var table, column, dataType string
		if err := rows.Scan(&table, &column, &dataType); err != nil {
			t.Fatalf("scan schema row: %v", err)
		}
		if columns[table] == nil {
			columns[table] = map[string]string{}
		}
		columns[table][column] = dataType
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("iterate the schema: %v", err)
	}

	want := map[string][]string{
		"quizzes": {
			"id", "address", "created_at", "expires_at", "version",
			"spec", "status", "phase", "question_set_hash",
		},
		"question_sets": {"hash", "body", "created_at"},
	}

	for table, names := range want {
		got, ok := columns[table]
		if !ok {
			t.Fatalf("table %q missing from the schema", table)
		}
		if len(got) != len(names) {
			t.Errorf("table %q has %d columns (%v), want %d (%v)", table, len(got), keysOf(got), len(names), names)
			continue
		}
		for _, name := range names {
			if _, ok := got[name]; !ok {
				t.Errorf("table %q is missing column %q", table, name)
			}
		}
	}

	typeChecks := [][3]string{
		{"quizzes", "expires_at", "timestamp with time zone"},
		{"quizzes", "version", "bigint"},
		{"question_sets", "body", "jsonb"},
	}
	for _, check := range typeChecks {
		if got := columns[check[0]][check[1]]; got != check[2] {
			t.Errorf("%s.%s has type %q, want %q", check[0], check[1], got, check[2])
		}
	}

	// 'quizzes'::regclass resolves through the same search_path this connection
	// uses, so it finds the table in this test's schema, not anyone else's.
	var foreignKeys int
	err = conn.QueryRow(context.Background(), `
		SELECT COUNT(*) FROM pg_constraint
		WHERE contype = 'f' AND conrelid = 'quizzes'::regclass`).Scan(&foreignKeys)
	if err != nil {
		t.Fatalf("count foreign keys on quizzes: %v", err)
	}
	if foreignKeys != 1 {
		t.Errorf("quizzes has %d foreign keys, want the one to question_sets", foreignKeys)
	}
}

// Test_MigrationsConcurrentRunnersOnAColdDatabase simulates two servers
// cold-starting on a genuinely empty database — no tables at all, which is what a
// brand-new database looks like. Both run the schema bootstrap before anything can
// hold a lock; unserialised they collide inside PostgreSQL's own catalog (a
// duplicate key on pg_type_typname_nsp_index). With every step under one advisory
// lock in one transaction, one runner applies everything and the other waits, then
// finds it all recorded. This is the property that lets PR 2's store assume a table
// exists after RunMigrations returns without coordinating with anyone else.
func Test_MigrationsConcurrentRunnersOnAColdDatabase(t *testing.T) {
	schema := freshSchema(t)

	first := schemaConn(t, schema)
	second := schemaConn(t, schema)

	var wg sync.WaitGroup
	runners := [...]*pgx.Conn{first, second}
	results := make([]error, len(runners))
	for i, runner := range runners {
		wg.Go(func() { results[i] = RunMigrations(context.Background(), runner) })
	}
	wg.Wait()

	for i, err := range results {
		if err != nil {
			t.Fatalf("migration runner %d: %v", i, err)
		}
	}

	want := migrationFileCount(t)
	if got := migrationRowCount(t, first); got != want {
		t.Errorf("schema_migrations rows after two racing runners = %d, want one per file (%d)", got, want)
	}
}

// keysOf lists a map's keys, for the error message when column counts disagree.
func keysOf(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}

	return keys
}
