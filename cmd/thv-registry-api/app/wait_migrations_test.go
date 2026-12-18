package app

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/stacklok/toolhive-registry-server/database"
	"github.com/stacklok/toolhive-registry-server/database/dbtest"
)

type versionRead struct {
	version uint
	dirty   bool
	found   bool
	err     error
}

// sequence returns a reader that yields each read in turn, then repeats the last.
func sequence(reads ...versionRead) schemaVersionReader {
	i := 0
	return func(context.Context) (uint, bool, bool, error) {
		r := reads[min(i, len(reads)-1)]
		i++
		return r.version, r.dirty, r.found, r.err
	}
}

func TestWaitForMigrations(t *testing.T) {
	t.Parallel()
	latest := database.LatestSchemaVersion

	tests := []struct {
		name    string
		reads   []versionRead
		wantErr string
	}{
		{name: "already current", reads: []versionRead{{version: latest, found: true}}},
		{
			name: "waits for a table that does not exist yet",
			reads: []versionRead{
				{},
				{version: latest, found: true},
			},
		},
		{
			name: "waits out an older version",
			reads: []versionRead{
				{version: latest - 1, found: true},
				{version: latest, found: true},
			},
		},
		{
			name: "waits while a migration holds the dirty flag",
			reads: []versionRead{
				{version: latest, dirty: true, found: true},
				{version: latest, found: true},
			},
		},
		{
			name: "retries a read error",
			reads: []versionRead{
				{err: errors.New("connection refused")},
				{version: latest, found: true},
			},
		},
		{
			name:    "refuses a schema newer than this binary at once",
			reads:   []versionRead{{version: latest + 1, found: true}},
			wantErr: "newer than",
		},
		{
			name:    "times out on a schema that never migrates",
			reads:   []versionRead{{version: latest - 1, found: true}},
			wantErr: "timed out",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			err := waitForMigrations(context.Background(), sequence(tt.reads...), time.Millisecond, 200*time.Millisecond)
			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestWaitForMigrationsKeepsLastStatusWhenTheDeadlineInterruptsARead(t *testing.T) {
	t.Parallel()
	calls := 0
	read := func(ctx context.Context) (uint, bool, bool, error) {
		calls++
		if calls == 1 {
			return database.LatestSchemaVersion - 1, false, true, nil
		}
		<-ctx.Done()
		return 0, false, false, ctx.Err()
	}
	err := waitForMigrations(context.Background(), read, time.Millisecond, 100*time.Millisecond)
	require.ErrorContains(t, err, "timed out")
	assert.ErrorContains(t, err, "need", "the last observed version is reported, not the interrupted read")
	assert.NotContains(t, err.Error(), "cannot read")
}

func TestWaitForMigrationsStopsOnCancel(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	err := waitForMigrations(ctx, sequence(versionRead{}), time.Hour, time.Hour)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestSchemaVersionFromRow(t *testing.T) {
	t.Parallel()
	version, dirty := schemaVersionFromRow(-1, true)
	assert.Equal(t, uint(0), version)
	assert.True(t, dirty, "a failed revert of the first migration is a dirty schema")
	version, dirty = schemaVersionFromRow(29, false)
	assert.Equal(t, uint(29), version)
	assert.False(t, dirty)
}

func TestIsMissingVersionTable(t *testing.T) {
	t.Parallel()
	assert.True(t, isMissingVersionTable(&pgconn.PgError{Code: "42P01"}), "undefined table")
	assert.True(t, isMissingVersionTable(&pgconn.PgError{Code: "3F000"}), "invalid schema name")
	assert.False(t, isMissingVersionTable(&pgconn.PgError{Code: "28P01"}), "an authentication failure is a real error")
	assert.False(t, isMissingVersionTable(errors.New("other")))
}

func TestDatabaseSchemaVersionReader(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	conn, cleanup := dbtest.SetupTestDBContainer(t, ctx)
	t.Cleanup(cleanup)

	pool, err := pgxpool.New(ctx, conn.Config().ConnString())
	require.NoError(t, err)
	t.Cleanup(pool.Close)

	_, _, found, err := databaseSchemaVersionReader(pool, "")(ctx)
	require.NoError(t, err)
	assert.False(t, found, "an unmigrated database has no version table")

	_, _, found, err = databaseSchemaVersionReader(pool, "no_such_schema")(ctx)
	require.NoError(t, err)
	assert.False(t, found, "a schema that does not exist yet is not an error")

	require.NoError(t, database.MigrateUp(ctx, conn))

	version, dirty, found, err := databaseSchemaVersionReader(pool, "")(ctx)
	require.NoError(t, err)
	assert.True(t, found)
	assert.False(t, dirty)
	assert.Equal(t, database.LatestSchemaVersion, version)

	require.NoError(t, waitForMigrations(ctx, databaseSchemaVersionReader(pool, ""), time.Millisecond, time.Second))
}
