package postgres_test

import (
	"context"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/toolhive-registry-server/database"
	"github.com/stacklok/toolhive-registry-server/database/dbtest"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/persistence"
	"github.com/stacklok/toolhive-registry-server/pkg/registry/postgres"
)

// A registry kept in a schema of its own checks the schema version and writes
// through the pool's search_path, not through public.
func TestDefinitionsWriteInConfiguredSchema(t *testing.T) {
	t.Parallel()
	ctx := t.Context()

	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	connString, err := database.WithSchema(base.Config().ConnString(), "registry")
	require.NoError(t, err)
	require.NoError(t, database.EnsureSchema(ctx, connString, "registry"))

	migrator, err := pgxpoolConn(t, connString)
	require.NoError(t, err)
	require.NoError(t, database.MigrateUp(ctx, migrator))

	pool, err := pgxpool.New(ctx, connString)
	require.NoError(t, err)
	t.Cleanup(pool.Close)
	defs, err := postgres.NewDefinitions(pool)
	require.NoError(t, err)

	_, err = defs.CreateSource(ctx, persistence.SourceDefinition{Name: "item", Managed: &persistence.ManagedSpec{}})
	require.NoError(t, err, "the schema gate reads the version table of the configured schema")

	var inSchema int
	require.NoError(t, base.QueryRow(ctx,
		`SELECT count(*) FROM registry.source WHERE name = 'item'`).Scan(&inSchema))
	require.Equal(t, 1, inSchema)

	// With the version table out of date the gate refuses, which shows it
	// reads the configured schema's table.
	_, err = pool.Exec(ctx, `UPDATE schema_migrations SET version = 26`)
	require.NoError(t, err)
	_, err = defs.CreateSource(ctx, persistence.SourceDefinition{Name: "other", Managed: &persistence.ManagedSpec{}})
	require.ErrorIs(t, err, persistence.ErrUnavailable)
}

// pgxpoolConn opens a single connection for running migrations.
func pgxpoolConn(t *testing.T, connString string) (*pgx.Conn, error) {
	t.Helper()
	conn, err := pgx.Connect(t.Context(), connString)
	if err != nil {
		return nil, err
	}
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(t.Context())) })
	return conn, nil
}
