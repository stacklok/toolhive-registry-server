package database_test

import (
	"context"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/toolhive-registry-server/database"
	"github.com/stacklok/toolhive-registry-server/database/dbtest"
)

const appRole = "toolhive_registry_server"

func TestValidateSchemaName(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name    string
		schema  string
		wantErr string
	}{
		{name: "empty means the default", schema: ""},
		{name: "simple", schema: "registry"},
		{name: "underscore and digits", schema: "_reg_2"},
		{name: "longest allowed", schema: strings.Repeat("a", 63)},
		{name: "too long", schema: strings.Repeat("a", 64), wantErr: "longer than 63"},
		{name: "upper case", schema: "Registry", wantErr: "lower-case"},
		{name: "leading digit", schema: "1registry", wantErr: "lower-case"},
		{name: "hyphen", schema: "my-registry", wantErr: "lower-case"},
		{name: "quote injection", schema: `x"; DROP SCHEMA public; --`, wantErr: "lower-case"},
		{name: "comma path", schema: "registry,public", wantErr: "lower-case"},
		{name: "system prefix", schema: "pg_registry", wantErr: "reserved"},
		{name: "information_schema", schema: "information_schema", wantErr: "reserved"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := database.ValidateSchemaName(tt.schema)
			if tt.wantErr == "" {
				assert.NoError(t, err)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tt.wantErr)
		})
	}
}

func TestWithSchema(t *testing.T) {
	t.Parallel()

	t.Run("empty schema leaves the connection string untouched", func(t *testing.T) {
		t.Parallel()
		const in = "postgres://u:p@host:5432/db?sslmode=require"
		got, err := database.WithSchema(in, "")
		require.NoError(t, err)
		assert.Equal(t, in, got)
	})

	t.Run("sets search_path and keeps the other parts", func(t *testing.T) {
		t.Parallel()
		got, err := database.WithSchema("postgres://u:p%40ss@host:5432/db?sslmode=verify-full", "registry")
		require.NoError(t, err)

		cfg, err := pgx.ParseConfig(got)
		require.NoError(t, err)
		assert.Equal(t, "registry", cfg.RuntimeParams["search_path"])
		assert.Equal(t, "u", cfg.User)
		assert.Equal(t, "p@ss", cfg.Password)
		assert.Equal(t, "host", cfg.Host)
		assert.Equal(t, "db", cfg.Database)
		assert.Contains(t, got, "sslmode=verify-full")
	})

	t.Run("rejects an invalid schema name", func(t *testing.T) {
		t.Parallel()
		_, err := database.WithSchema("postgres://u@host/db", "bad-name")
		assert.Error(t, err)
	})
}

// connectInSchema creates schema when it is missing, as the server does before
// migrating, and opens a connection whose search_path is schema.
func connectInSchema(ctx context.Context, t *testing.T, base *pgx.Conn, schema string) *pgx.Conn {
	t.Helper()
	connString, err := database.WithSchema(base.Config().ConnString(), schema)
	require.NoError(t, err)
	require.NoError(t, database.EnsureSchema(ctx, connString, schema))
	conn, err := pgx.Connect(ctx, connString)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	return conn
}

func queryInt(ctx context.Context, t *testing.T, db *pgx.Conn, sql string, args ...any) int {
	t.Helper()
	var n int
	require.NoError(t, db.QueryRow(ctx, sql, args...).Scan(&n))
	return n
}

func TestMigrateUpInSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	conn := connectInSchema(ctx, t, base, "registry")
	require.NoError(t, database.MigrateUp(ctx, conn))

	// Everything lands in the schema; nothing is left in public.
	assert.Positive(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'registry'`))
	assert.Equal(t, 1, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'registry' AND tablename = 'schema_migrations'`),
		"the version table lives in the schema")
	assert.Zero(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'public'`))
	assert.Zero(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
		 WHERE n.nspname = 'public' AND t.typname IN ('sync_status', 'icon_theme', 'creation_type')`))

	// The application role can use the schema and every table in it.
	var canUse bool
	require.NoError(t, base.QueryRow(ctx,
		`SELECT has_schema_privilege($1, 'registry', 'USAGE')`, appRole).Scan(&canUse))
	assert.True(t, canUse, "the application role can use the schema")
	assert.Zero(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables
		 WHERE schemaname = 'registry'
		   AND NOT has_table_privilege($1, format('%I.%I', schemaname, tablename), 'SELECT, INSERT, UPDATE, DELETE')`,
		appRole), "the application role has DML on every registry table")

	// Running it again is a no-op.
	require.NoError(t, database.MigrateUp(ctx, conn))
}

func TestEnsureSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)
	connString := base.Config().ConnString()
	countSchemas := func(name string) int {
		return queryInt(ctx, t, base, `SELECT count(*) FROM pg_namespace WHERE nspname = $1`, name)
	}

	t.Run("empty schema does nothing", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, database.EnsureSchema(ctx, connString, ""))
	})

	t.Run("creates a missing schema, and again is a no-op", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, database.EnsureSchema(ctx, connString, "created"))
		require.NoError(t, database.EnsureSchema(ctx, connString, "created"))
		assert.Equal(t, 1, countSchemas("created"))
	})

	t.Run("leaves an existing schema as it is", func(t *testing.T) {
		t.Parallel()
		_, err := base.Exec(ctx, `CREATE SCHEMA precreated`)
		require.NoError(t, err)
		require.NoError(t, database.EnsureSchema(ctx, connString, "precreated"))

		conn := connectInSchema(ctx, t, base, "precreated")
		require.NoError(t, database.MigrateUp(ctx, conn))
		assert.Equal(t, 1, queryInt(ctx, t, base,
			`SELECT count(*) FROM pg_tables WHERE schemaname = 'precreated' AND tablename = 'schema_migrations'`))
	})

	t.Run("rejects an invalid schema name", func(t *testing.T) {
		t.Parallel()
		require.Error(t, database.EnsureSchema(ctx, connString, "bad-name"))
	})
}

// The migrate functions take the connection's search_path as it is, so a
// caller's own path (here PostgreSQL's default, spelled out) keeps working.
func TestMigrateUpKeepsCallerSearchPath(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	cfg := base.Config().Copy()
	cfg.RuntimeParams["search_path"] = `"$user", public`
	conn, err := pgx.ConnectConfig(ctx, cfg)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })

	require.NoError(t, database.MigrateUp(ctx, conn))
	assert.Equal(t, 1, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'schema_migrations'`))
}

func TestAfterConnectWithoutSchemaKeepsSearchPath(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)
	require.NoError(t, database.MigrateUp(ctx, base))

	conn, err := pgx.Connect(ctx, base.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
	require.NoError(t, database.AfterConnect("")(ctx, conn))

	var searchPath string
	require.NoError(t, conn.QueryRow(ctx, `SHOW search_path`).Scan(&searchPath))
	assert.Equal(t, `"$user", public`, searchPath)
}

func TestMigrateUpDefaultSchemaIsPublic(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	require.NoError(t, database.MigrateUp(ctx, base))

	assert.Equal(t, 1, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'public' AND tablename = 'schema_migrations'`))
	assert.Zero(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables
		 WHERE schemaname = 'public'
		   AND NOT has_table_privilege($1, format('%I.%I', schemaname, tablename), 'SELECT, INSERT, UPDATE, DELETE')`,
		appRole), "the grants on public are unchanged")
}

func TestTwoSchemasShareOneDatabase(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	first := connectInSchema(ctx, t, base, "registry_a")
	second := connectInSchema(ctx, t, base, "registry_b")
	require.NoError(t, database.MigrateUp(ctx, first))
	require.NoError(t, database.MigrateUp(ctx, second))

	// Each schema has its own version table and its own enum types.
	for _, schema := range []string{"registry_a", "registry_b"} {
		assert.Equal(t, 1, queryInt(ctx, t, base,
			`SELECT count(*) FROM pg_tables WHERE schemaname = $1 AND tablename = 'schema_migrations'`, schema))
		assert.Equal(t, 1, queryInt(ctx, t, base,
			`SELECT count(*) FROM pg_type t JOIN pg_namespace n ON n.oid = t.typnamespace
			 WHERE n.nspname = $1 AND t.typname = 'sync_status'`, schema))
	}

	// The codec lookup resolves the type of the connection's own schema, not
	// the first one with that name.
	for _, schema := range []string{"registry_a", "registry_b"} {
		conn, err := pgx.Connect(ctx, base.Config().ConnString())
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close(context.WithoutCancel(ctx)) })
		require.NoError(t, database.AfterConnect(schema)(ctx, conn))

		var want uint32
		require.NoError(t, conn.QueryRow(ctx, `SELECT $1::regtype::oid`, schema+".sync_status").Scan(&want))
		registered, ok := conn.TypeMap().TypeForName("sync_status[]")
		require.True(t, ok)
		var gotElem uint32
		require.NoError(t, conn.QueryRow(ctx,
			`SELECT typelem FROM pg_type WHERE oid = $1`, registered.OID).Scan(&gotElem))
		assert.Equal(t, want, gotElem, "the array codec is built from the %s enum", schema)
	}
}

func TestMigrateDownAndUpInSchema(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	base, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	connString, err := database.WithSchema(base.Config().ConnString(), "registry")
	require.NoError(t, err)
	require.NoError(t, database.EnsureSchema(ctx, connString, "registry"))
	m, err := database.GetMigrate(connString)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = m.Close() })

	require.NoError(t, m.Up())
	require.NoError(t, m.Down())
	assert.Zero(t, queryInt(ctx, t, base,
		`SELECT count(*) FROM pg_tables WHERE schemaname = 'registry' AND tablename <> 'schema_migrations'`),
		"the down migrations remove the registry tables")
	require.NoError(t, m.Up(), "the schema can be migrated up again")
}
