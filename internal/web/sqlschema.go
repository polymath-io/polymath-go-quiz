package web

import (
	"context"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// migrationFS holds the schema changes of this service, one file per step. The
// files are applied in lexical order, which is also version order: each name
// starts with a zero-padded number ("0001_init.sql"). A hand-written new file
// never renumbers the old ones — it appends after them, like any migration tool.
//
//go:embed migrations
var migrationFS embed.FS

// migrationAdvisoryKey serialises RunMigrations against every other process
// starting on the same database, so two servers cold-starting together cannot
// both create the tables or both record a version. The lock is session-scoped:
// if the connection dies mid-run PostgreSQL drops it with the session, leaving
// no lock for anyone to release by hand. The number itself is arbitrary and
// never changes; only new databases ever take it from another holder.
const migrationAdvisoryKey = int64(729_301)

// migrationBootstrapSQL creates the bookkeeping table RunMigrations needs
// before it can ask which versions have been applied — a chicken-and-egg the
// versioned files cannot solve for themselves, since the first file to check
// this table would be the one creating it. IF NOT EXISTS makes repeats harmless.
const migrationBootstrapSQL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    bigint PRIMARY KEY,
	applied_at timestamptz NOT NULL DEFAULT now()
)`

// RunMigrations applies every embedded migration file that has not been applied
// yet and returns nil once the database is at the latest step. It blocks on an
// advisory lock while other processes migrate, so concurrent cold starts are safe:
// whoever gets there first creates the schema and the others wait, then find
// everything already recorded. Each unapplied file runs inside one transaction
// together with its version row, so a half-applied step can never be observed.
//
// The caller provides a single connection — typically at startup before any
// request is served; the lock and the per-step transactions want a dedicated
// session, not a pool that might hand requests elsewhere mid-run. A cancelled or
// already-cancelled context stops the run between steps and after taking the lock.
func RunMigrations(ctx context.Context, conn *pgx.Conn) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	if _, err := conn.Exec(ctx, migrationBootstrapSQL); err != nil {
		return fmt.Errorf("create schema_migrations: %w", err)
	}

	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1)", migrationAdvisoryKey); err != nil {
		return fmt.Errorf("take schema lock: %w", err)
	}
	defer func() {
		// Best effort: losing the connection ends its session and PostgreSQL
		// releases the lock anyway, so a failed unlock is not worth reporting.
		_, _ = conn.Exec(context.Background(), "SELECT pg_advisory_unlock($1)", migrationAdvisoryKey)
	}()

	files, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	for _, file := range files {
		if file.IsDir() || !strings.HasSuffix(file.Name(), ".sql") {
			continue
		}

		version, err := migrationVersion(file.Name())
		if err != nil {
			return err
		}

		var applied bool
		err = conn.QueryRow(ctx,
			"SELECT EXISTS (SELECT 1 FROM schema_migrations WHERE version = $1)", version).Scan(&applied)
		if err != nil {
			return fmt.Errorf("check migration %d: %w", version, err)
		}
		if applied {
			continue
		}

		body, err := migrationFS.ReadFile("migrations/" + file.Name())
		if err != nil {
			return fmt.Errorf("read migration %s: %w", file.Name(), err)
		}

		tx, err := conn.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", file.Name(), err)
		}

		// One transaction per file: the whole schema change plus its version row
		// commit together, so a crash never leaves a table without its record.
		if _, err := tx.Exec(ctx, string(body)); err != nil {
			noteRollbackFailure(tx, file.Name())
			return fmt.Errorf("apply migration %s: %w", file.Name(), err)
		}
		if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", version); err != nil {
			noteRollbackFailure(tx, file.Name())
			return fmt.Errorf("record migration %s: %w", file.Name(), err)
		}

		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", file.Name(), err)
		}
	}

	return nil
}

// noteRollbackFailure abandons tx and logs if even that fails: the step is
// reported as failed either way, and a rollback that itself breaks usually means
// the connection is gone — facts an operator wants once, not repeatedly.
func noteRollbackFailure(tx pgx.Tx, migration string) {
	if err := tx.Rollback(context.Background()); err != nil && !errors.Is(err, pgx.ErrTxClosed) {
		slog.Warn("Could not roll back a failed migration", "migration", migration, "err", err)
	}
}

// migrationVersion parses the leading number of a migration file name such as
// "0001_init.sql" into its version. A name without one is rejected instead of
// sorted somewhere surprising.
func migrationVersion(name string) (int64, error) {
	digits := strings.SplitN(name, "_", 2)[0]

	version, err := strconv.ParseInt(digits, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("migration file %q has no numeric version prefix", name)
	}

	return version, nil
}
