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

// DefaultSchema is the schema the registry uses when none is configured.
const DefaultSchema = "public"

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
// An empty name means DefaultSchema and is valid. PostgreSQL reserves the pg_
// prefix for system schemas, and information_schema belongs to the system, so
// neither can be created.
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

// SetSearchPath returns a pool AfterConnect hook that points each new
// connection at schema. An empty schema returns nil: the connection keeps the
// server's default search_path. Run it before any hook that resolves types by
// name.
func SetSearchPath(schema string) (func(ctx context.Context, conn *pgx.Conn) error, error) {
	if schema == "" {
		return nil, nil
	}
	if err := ValidateSchemaName(schema); err != nil {
		return nil, err
	}
	stmt := "SET search_path TO " + pgx.Identifier{schema}.Sanitize()
	return func(ctx context.Context, conn *pgx.Conn) error {
		if _, err := conn.Exec(ctx, stmt); err != nil {
			return fmt.Errorf("failed to set the search path to schema %q: %w", schema, err)
		}
		return nil
	}, nil
}

// schemaToCreate returns the schema a connection string selects through its
// search_path, or "" when it selects none or selects DefaultSchema. A string
// pgx cannot parse selects none: golang-migrate reports that error itself.
func schemaToCreate(connString string) (string, error) {
	cfg, err := pgx.ParseConfig(connString)
	if err != nil {
		return "", nil //nolint:nilerr // reported when the connection is opened
	}
	schema := strings.TrimSpace(cfg.RuntimeParams["search_path"])
	if schema == "" || schema == DefaultSchema {
		return "", nil
	}
	if err := ValidateSchemaName(schema); err != nil {
		return "", err
	}
	return schema, nil
}

// ensureSchema creates the schema a connection string selects through its
// search_path, if it is missing. golang-migrate creates its version table
// before any migration runs, so the schema has to exist first. It runs on a
// connection of its own so the schema is committed before golang-migrate opens
// its connection. An existing schema is left as it is, and the migration role
// then needs no CREATE privilege on the database.
func ensureSchema(ctx context.Context, connString string) error {
	schema, err := schemaToCreate(connString)
	if err != nil || schema == "" {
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
