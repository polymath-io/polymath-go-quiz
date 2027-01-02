package web

import (
	"context"
	"io/fs"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/jackc/pgx/v5"
)

// The environment variables that drive the PostgreSQL-backed tests. They live
// in a _test.go file on purpose: the production binary must never see, let alone
// depend on, a test-only variable name.
const (
	// envTestDatabaseURL points at the database to run against. Unset means the
	// PostgreSQL tests skip — except when the second variable says CI is watching.
	envTestDatabaseURL = "QUIZ_TEST_DATABASE_URL"
	// envRequirePostgres turns a missing URL into a failure instead of a skip.
	// Only the CI job that provisions a database sets it, so a misspelled or
	// empty variable in CI fails loudly in setup rather than silently skipping.
	envRequirePostgres = "QUIZ_REQUIRE_POSTGRES"
)

// postgresConn connects to the test database and closes it with the test. The
// URL is never logged or embedded in an error message: connection strings carry
// passwords, and pgx's own errors may quote them back.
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

// openPostgres returns a migrated connection whose store tables are empty. The
// test database survives between runs, so every caller starts from a known empty
// state by truncating instead of relying on (or cleaning up after) what the last
// run left behind. Nothing here may call t.Parallel: all these tests share one
// database and truncate it at start.
func openPostgres(t *testing.T) *pgx.Conn {
	t.Helper()

	conn := postgresConn(t)
	ctx := context.Background()

	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("apply migrations: %v", err)
	}
	if _, err := conn.Exec(ctx, "TRUNCATE question_sets, quizzes"); err != nil {
		t.Fatalf("reset the store tables: %v", err)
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

// Test_MigrationsApplyUnrecordedFilesAndAreIdempotent drops every version row so
// the next run re-applies the real files onto existing tables (their IF NOT
// EXISTS makes that safe), then runs again to prove a fully applied database is
// left untouched: same count, no error, no duplicate work.
func Test_MigrationsApplyUnrecordedFilesAndAreIdempotent(t *testing.T) {
	conn := openPostgres(t)
	ctx := context.Background()

	if _, err := conn.Exec(ctx, "DELETE FROM schema_migrations"); err != nil {
		t.Fatalf("drop recorded versions: %v", err)
	}

	want := migrationFileCount(t)

	if err := RunMigrations(ctx, conn); err != nil {
		t.Fatalf("re-apply migrations: %v", err)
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

// Test_MigrationsCreateTheStoreSchema pins the shape of both tables: every column
// a store implementation may rely on exists with its declared type, so an
// accidental schema edit fails here instead of in production. The foreign key from
// quizzes to question_sets is part of the contract too — a quiz may not exist for
// a set nobody stored.
func Test_MigrationsCreateTheStoreSchema(t *testing.T) {
	conn := openPostgres(t)

	rows, err := conn.Query(context.Background(), `
		SELECT table_name, column_name, data_type
		FROM information_schema.columns
		WHERE table_schema = 'public' AND table_name IN ('quizzes', 'question_sets')`)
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

	// Types the store writes without conversion; a silent change here would
	// corrupt every read that relies on them.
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

// Test_MigrationsConcurrentRunnersRecordEveryVersionOnce simulates two servers
// cold-starting on the same empty database: with every version row deleted and
// both connections racing for the advisory lock, exactly one of them applies the
// files and the other waits — afterwards every file has exactly one record and no
// runner saw an error. This is the property that lets PR 2's store assume a table
// exists after RunMigrations returns without coordinating with anyone else.
func Test_MigrationsConcurrentRunnersOnAColdDatabase(t *testing.T) {
	conn := openPostgres(t)

	if _, err := conn.Exec(context.Background(), "DELETE FROM schema_migrations"); err != nil {
		t.Fatalf("drop recorded versions: %v", err)
	}

	first := postgresConn(t)
	second := postgresConn(t)

	var wg sync.WaitGroup
	runners := [...]*pgx.Conn{first, second}
	results := make([]error, len(runners))
	for i, runner := range runners {
		// Go 1.22+ gives each iteration its own i and runner; the goroutines
		// never share a result slot or a connection.
		wg.Go(func() { results[i] = RunMigrations(context.Background(), runner) })
	}
	wg.Wait()

	for i, err := range results {
		if err != nil {
			t.Fatalf("migration runner %d: %v", i, err)
		}
	}

	want := migrationFileCount(t)
	if got := migrationRowCount(t, conn); got != want {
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
