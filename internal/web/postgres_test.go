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

// The test-only environment variables: unset URL means skip, QUIZ_REQUIRE_POSTGRES
// turns that skip into a failure. Only the CI job sets it; the production binary
// must never see these names.
const (
	envTestDatabaseURL = "QUIZ_TEST_DATABASE_URL"
	envRequirePostgres = "QUIZ_REQUIRE_POSTGRES"
)

func postgresConn(t *testing.T) *pgx.Conn {
	t.Helper()

	url := os.Getenv(envTestDatabaseURL)
	if url == "" {
		if os.Getenv(envRequirePostgres) != "" {
			t.Fatalf("%s is unset even though %s=1", envTestDatabaseURL, envRequirePostgres)
		}
		t.Skip("QUIZ_TEST_DATABASE_URL not set; PostgreSQL tests skipped")
	}

	conn, err := pgx.Connect(context.Background(), url)
	if err != nil {
		t.Fatalf("connect to the PostgreSQL test database: %v", err) // never log the URL: it carries passwords
	}
	t.Cleanup(func() { _ = conn.Close(context.Background()) })

	return conn
}

// freshSchema creates a randomly named schema and drops it at the end. Tests pin
// search_path to their own schema alone, so a database holding real quizzes is
// never touched — and every test starts from a genuinely empty schema.
func freshSchema(t *testing.T) string {
	t.Helper()

	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		t.Fatalf("generate schema name: %v", err)
	}
	name := "quiz_test_" + hex.EncodeToString(raw[:])
	schema := pgx.Identifier{name}.Sanitize() // generated from hex; quoting is belt-and-braces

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

// schemaConn pins search_path to schema alone — never falling back to public, so a
// missing table errors here instead of silently resolving to someone else's data.
func schemaConn(t *testing.T, schema string) *pgx.Conn {
	t.Helper()

	conn := postgresConn(t)
	sanitized := pgx.Identifier{schema}.Sanitize()
	if _, err := conn.Exec(context.Background(), "SET search_path TO "+sanitized); err != nil {
		t.Fatalf("set search_path to %s: %v", schema, err)
	}

	return conn
}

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
// schema — a brand-new database's state — then again to prove an applied one is
// left untouched.
func Test_MigrationsApplyUnrecordedFilesAndAreIdempotent(t *testing.T) {
	conn := schemaConn(t, freshSchema(t))
	ctx := context.Background()

	want := migrationFileCount(t)

	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	if got := migrationRowCount(t, conn); got != want {
		t.Errorf("schema_migrations rows after applying = %d, want one per file (%d)", got, want)
	}

	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("re-run migrations on an applied database: %v", err)
	}
	if got := migrationRowCount(t, conn); got != want {
		t.Errorf("schema_migrations rows after a no-op run = %d, want %d", got, want)
	}
}

// Test_MigrationsCreateTheStoreSchema pins the columns, key types, and foreign key
// inside this test's schema, so an accidental schema edit fails here, not in
// production. A quiz may not exist for a set nobody stored.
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

	for table, wantNames := range map[string]string{
		"quizzes":       "id address created_at expires_at version spec status phase question_set_hash",
		"question_sets": "hash body created_at",
	} {
		want := strings.Fields(wantNames)
		got, ok := columns[table]
		if !ok {
			t.Fatalf("table %q missing from the schema", table)
		}
		if len(got) != len(want) {
			t.Errorf("table %q has %d columns, want %d: got %v", table, len(got), len(want), got)
			continue
		}
		for _, name := range want {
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

	// 'quizzes'::regclass resolves through this connection's search_path, so it
	// finds the table in this test's schema, not anyone else's.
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

// Test_MigrationsConcurrentRunnersOnAColdDatabase simulates two servers cold-starting
// on a genuinely empty database. Both run the schema bootstrap before anything can
// hold a lock; unserialised they collide in PostgreSQL's type catalog (a duplicate
// key on pg_type_typname_nsp_index that IF NOT EXISTS cannot prevent). Under one
// advisory lock in one transaction, one runner applies everything and the other
// waits. This lets PR 2's store assume tables exist after RunMigrations returns.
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
