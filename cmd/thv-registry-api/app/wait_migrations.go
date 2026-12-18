package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	corepg "github.com/stacklok/toolhive-core/postgres"

	"github.com/stacklok/toolhive-registry-server/database"
	"github.com/stacklok/toolhive-registry-server/internal/config"
)

const (
	// migrationWaitTimeout bounds how long serve waits for a separate
	// `migrate up` to finish when database.skipMigrations is set.
	migrationWaitTimeout = 5 * time.Minute
	// migrationPollInterval is the pause between schema version reads.
	migrationPollInterval = 5 * time.Second
)

// schemaVersionReader reads the recorded migration version and its dirty flag.
// It returns found=false while the version table or its row does not exist yet.
type schemaVersionReader func(ctx context.Context) (version uint, dirty bool, found bool, err error)

// waitForMigrations blocks until the schema is at the newest embedded
// migration and clean, so serve never starts against a schema a separate
// `migrate up` has not finished. A missing or older schema and a dirty version
// (a migration in progress) are retried until the timeout. A schema newer than
// this binary can never become ready, so it fails at once.
func waitForMigrations(
	ctx context.Context, read schemaVersionReader, interval, timeout time.Duration,
) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	status := ""
	for {
		version, dirty, found, err := read(ctx)
		ready, observed, fatal := classifySchema(version, dirty, found, err)
		if fatal != nil {
			return fatal
		}
		if ready {
			slog.Info("Database schema is up to date", "version", version)
			return nil
		}
		// A read the deadline cut short says nothing new; keep the last state seen.
		if err == nil || ctx.Err() == nil || status == "" {
			status = observed
		}
		slog.Info("Waiting for database migrations (database.skipMigrations is set)", "status", status)

		select {
		case <-ctx.Done():
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				return fmt.Errorf("timed out after %s waiting for database migrations: %s; "+
					"run `thv-registry-api migrate up` first", timeout, status)
			}
			return ctx.Err()
		case <-time.After(interval):
		}
	}
}

// classifySchema decides what one read of the version row means: ready, a
// failure that waiting cannot fix, or a state to wait out (described by status).
func classifySchema(version uint, dirty, found bool, err error) (ready bool, status string, fatal error) {
	switch {
	case err != nil:
		return false, fmt.Sprintf("cannot read the schema version: %v", err), nil
	case !found:
		return false, "the schema has not been migrated yet", nil
	case version > database.LatestSchemaVersion:
		return false, "", fmt.Errorf("database schema version %d is newer than the %d this server supports; "+
			"run a server release that includes it", version, database.LatestSchemaVersion)
	case dirty:
		return false, fmt.Sprintf("schema version %d is dirty (a migration is running or failed)", version), nil
	case version < database.LatestSchemaVersion:
		return false, fmt.Sprintf("schema version %d, need %d", version, database.LatestSchemaVersion), nil
	default:
		return true, "", nil
	}
}

// databaseSchemaVersionReader reads the version through the application user's
// connection, so waiting needs no migration credentials.
func databaseSchemaVersionReader(pool *pgxpool.Pool, schema string) schemaVersionReader {
	table := pgx.Identifier{"schema_migrations"}
	if schema != "" {
		table = pgx.Identifier{schema, "schema_migrations"}
	}
	query := "SELECT version, dirty FROM " + table.Sanitize() + " LIMIT 1"
	return func(ctx context.Context) (uint, bool, bool, error) {
		var version int64
		var dirty bool
		err := pool.QueryRow(ctx, query).Scan(&version, &dirty)
		switch {
		case err == nil:
			v, d := schemaVersionFromRow(version, dirty)
			return v, d, true, nil
		case errors.Is(err, pgx.ErrNoRows) || isMissingVersionTable(err):
			return 0, false, false, nil
		default:
			return 0, false, false, err
		}
	}
}

// schemaVersionFromRow converts the version row. golang-migrate records -1,
// dirty, when the first migration's revert fails part-way; that is a dirty
// schema, not a version newer than this server.
func schemaVersionFromRow(version int64, dirty bool) (uint, bool) {
	if version < 0 {
		return 0, true
	}
	return uint(version), dirty
}

// isMissingVersionTable reports whether err means the version table, or the
// schema that would hold it, does not exist yet.
func isMissingVersionTable(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && (pgErr.Code == "42P01" || pgErr.Code == "3F000")
}

// waitForDatabaseMigrations opens an application connection pool and waits for
// the schema to reach the newest migration. The pool carries no AfterConnect
// hook: the enum codecs it would register exist only after the migrations.
func waitForDatabaseMigrations(ctx context.Context, cfg *config.Config) error {
	corePgCfg, err := cfg.Database.ToCorePostgresConfig()
	if err != nil {
		return fmt.Errorf("failed to build database configuration: %w", err)
	}
	// One idle-free connection is enough for a single query every few seconds.
	corePgCfg.MaxOpenConns = 1
	corePgCfg.MinConns = 0
	pool, err := corepg.NewPool(ctx, corePgCfg)
	if err != nil {
		return fmt.Errorf("failed to connect while waiting for migrations: %w", err)
	}
	defer pool.Close()
	read := databaseSchemaVersionReader(pool, cfg.Database.Schema)
	return waitForMigrations(ctx, read, migrationPollInterval, migrationWaitTimeout)
}
