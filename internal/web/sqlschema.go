package web

import (
	"context"
	"embed"
	"fmt"
	"io/fs"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

// migrationFS holds the schema changes of this service, one file per step, applied
// in lexical order — which is also version order, since every name begins with a
// zero-padded number. New steps append after the old ones; nothing renumbers.
//
//go:embed migrations
var migrationFS embed.FS

// migrationAdvisoryKey serialises migrations against every other process on this
// database, transaction-scoped because the whole run lives in one transaction.
// The number is arbitrary and never changes.
const migrationAdvisoryKey = int64(729_301)

// migrationBootstrapSQL creates the bookkeeping table RunMigrations needs before it
// can ask which versions were applied — a chicken-and-egg solved by running it
// inside the locked transaction below. Outside that lock, two cold-starting servers
// race PostgreSQL's type catalog (duplicate key on pg_type_typname_nsp_index),
// something IF NOT EXISTS cannot prevent.
const migrationBootstrapSQL = `CREATE TABLE IF NOT EXISTS schema_migrations (
	version    bigint PRIMARY KEY,
	applied_at timestamptz NOT NULL DEFAULT now()
)`

// RunMigrations applies every embedded migration that is not yet recorded and
// returns nil once the database is up to date. The whole run — lock, bootstrap, each
// file with its version row — happens inside one transaction: concurrent cold starts
// serialise on the advisory lock, a failure anywhere rolls everything back leaving no
// half-applied step, and a dead connection ends both the transaction and the lock.
// PostgreSQL's DDL is transactional, which lets schema changes share the transaction
// with their version rows; pgx.BeginTxFunc commits when the callback returns nil and
// rolls back otherwise, so there is no commit or rollback code to get wrong. The
// caller provides one dedicated connection — typically at startup: the lock wants a
// session, not a pool that might hand requests elsewhere mid-run.
func RunMigrations(ctx context.Context, conn *pgx.Conn) error {
	if err := ctx.Err(); err != nil {
		return err
	}

	files, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	return pgx.BeginTxFunc(ctx, conn, pgx.TxOptions{}, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock($1)", migrationAdvisoryKey); err != nil {
			return fmt.Errorf("take schema lock: %w", err)
		}

		if _, err := tx.Exec(ctx, migrationBootstrapSQL); err != nil {
			return fmt.Errorf("create schema_migrations: %w", err)
		}

		for _, file := range files {
			if file.IsDir() || !strings.HasSuffix(file.Name(), ".sql") {
				continue
			}

			// File names carry their version as a zero-padded prefix ("0001_init.sql");
			// one without it is rejected rather than sorted somewhere surprising.
			version, err := strconv.ParseInt(strings.SplitN(file.Name(), "_", 2)[0], 10, 64)
			if err != nil {
				return fmt.Errorf("migration file %q has no numeric version prefix", file.Name())
			}

			var applied bool
			err = tx.QueryRow(ctx,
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

			if _, err := tx.Exec(ctx, string(body)); err != nil {
				return fmt.Errorf("apply migration %s: %w", file.Name(), err)
			}
			if _, err := tx.Exec(ctx, "INSERT INTO schema_migrations (version) VALUES ($1)", version); err != nil {
				return fmt.Errorf("record migration %s: %w", file.Name(), err)
			}
		}

		return nil
	})
}
