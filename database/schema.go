package database

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// SQLSTATE codes a concurrent CREATE SCHEMA can fail with.
const (
	sqlStateDuplicateSchema = "42P06"
	sqlStateUniqueViolation = "23505"
)

// maxSchemaNameLen is PostgreSQL's identifier limit (NAMEDATALEN - 1).
const maxSchemaNameLen = 63

// schemaNamePattern is the shape of a configurable schema name: a lower-case
// identifier that needs no quoting anywhere it is used.
var schemaNamePattern = regexp.MustCompile(`^[a-z_][a-z0-9_]*$`)

// ValidateSchemaName reports whether name can be used as the registry schema.
// An empty name means the connection's default search_path and is valid.
// PostgreSQL reserves the pg_ prefix for system schemas, and information_schema
// belongs to the system, so neither can be created.
func ValidateSchemaName(name string) error {
	if name == "" {
		return nil
	}
	if len(name) > maxSchemaNameLen {
		return fmt.Errorf("schema name %q is longer than %d characters", name, maxSchemaNameLen)
	}
	if !schemaNamePattern.MatchString(name) {
		return fmt.Errorf("schema name %q must start with a lower-case letter or underscore "+
			"and contain only lower-case letters, digits and underscores", name)
	}
	if strings.HasPrefix(name, "pg_") || name == "information_schema" {
		return fmt.Errorf("schema name %q is reserved for PostgreSQL", name)
	}
	return nil
}

// WithSchema returns connString with the PostgreSQL search_path set to schema,
// so the migrations and golang-migrate's version table resolve inside it. An
// empty schema returns connString unchanged: the connection keeps the server's
// default search_path.
func WithSchema(connString, schema string) (string, error) {
	if schema == "" {
		return connString, nil
	}
	if err := ValidateSchemaName(schema); err != nil {
		return "", err
	}
	u, err := url.Parse(connString)
	if err != nil {
		return "", fmt.Errorf("failed to parse the connection string: %w", err)
	}
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	return u.String(), nil
}

// AfterConnect returns the pool AfterConnect hook that prepares each new
// connection: it points the connection at schema, then registers the enum
// array codecs, which resolve types by name through the search path. An empty
// schema keeps the server's default search_path, so no SET is sent.
func AfterConnect(schema string) func(ctx context.Context, conn *pgx.Conn) error {
	var setSearchPath string
	if schema != "" {
		setSearchPath = "SET search_path TO " + pgx.Identifier{schema}.Sanitize()
	}
	return func(ctx context.Context, conn *pgx.Conn) error {
		if setSearchPath != "" {
			if _, err := conn.Exec(ctx, setSearchPath); err != nil {
				return fmt.Errorf("failed to set the search path to schema %q: %w", schema, err)
			}
		}
		return RegisterEnumArrayCodecs(ctx, conn)
	}
}

// EnsureSchema creates schema if it is missing, so the migrations can run in
// it: golang-migrate creates its version table before any migration runs. An
// empty schema does nothing. An existing schema is left as it is, so a
// migration role without CREATE on the database can use a schema a DBA created
// first, provided the migration role owns it (see docs/database.md). It runs
// on a connection of its own, which commits the schema before the migrations
// open theirs.
func EnsureSchema(ctx context.Context, connString, schema string) error {
	if schema == "" {
		return nil
	}
	if err := ValidateSchemaName(schema); err != nil {
		return err
	}
	conn, err := pgx.Connect(ctx, connString)
	if err != nil {
		return fmt.Errorf("failed to connect to create schema %q: %w", schema, err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()

	var exists bool
	if err := conn.QueryRow(ctx,
		"SELECT EXISTS (SELECT 1 FROM pg_namespace WHERE nspname = $1)", schema).Scan(&exists); err != nil {
		return fmt.Errorf("failed to look up schema %q: %w", schema, err)
	}
	if exists {
		return nil
	}
	if _, err := conn.Exec(ctx, "CREATE SCHEMA "+pgx.Identifier{schema}.Sanitize()); err != nil {
		// A replica starting at the same time may have created it first; the
		// loser of that race gets a duplicate-schema or unique-violation error.
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && (pgErr.Code == sqlStateDuplicateSchema || pgErr.Code == sqlStateUniqueViolation) {
			return nil
		}
		return fmt.Errorf("failed to create schema %q: %w", schema, err)
	}
	return nil
}
