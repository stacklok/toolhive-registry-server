package app

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
	"github.com/stacklok/toolhive-core/postgres"

	"github.com/stacklok/toolhive-registry-server/database"
	registryapp "github.com/stacklok/toolhive-registry-server/internal/app"
	"github.com/stacklok/toolhive-registry-server/internal/audit"
	"github.com/stacklok/toolhive-registry-server/internal/config"
	"github.com/stacklok/toolhive-registry-server/internal/db"
	"github.com/stacklok/toolhive-registry-server/internal/telemetry"
)

const (
	defaultGracefulTimeout = 30 * time.Second // Kubernetes-friendly shutdown time
)

func newServeCmd(opts *options) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Start the registry API server",
		Long: `Start the registry API server to serve MCP registry data.

The server requires a configuration file (--config) that specifies:
- Registry name and data sources (Git, API, File, Managed, or Kubernetes)
- Sync policy and filtering rules (per registry)
- Authentication configuration
- All other operational settings

Database configuration is required. Migrations run automatically on startup unless
database.skipMigrations is set. Then run "migrate up" separately; serve waits for it to finish.

See examples/ directory for sample configurations.`,
		SilenceUsage: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runServe(cmd, opts)
		},
	}

	cmd.Flags().String("address", ":8080", "Address to listen on")
	cmd.Flags().String("internal-address", ":8081", "Address to listen on for internal endpoints (health, readiness, version)")
	cmd.Flags().String("config", "", "Path to configuration file (YAML format, required)")
	cmd.Flags().String("auth-mode", "", "Override auth mode from config (anonymous or oauth)")

	err := viper.BindPFlag("address", cmd.Flags().Lookup("address"))
	if err != nil {
		slog.Error("Failed to bind address flag", "error", err)
		os.Exit(1)
	}
	err = viper.BindPFlag("internal-address", cmd.Flags().Lookup("internal-address"))
	if err != nil {
		slog.Error("Failed to bind internal-address flag", "error", err)
		os.Exit(1)
	}
	err = viper.BindPFlag("config", cmd.Flags().Lookup("config"))
	if err != nil {
		slog.Error("Failed to bind config flag", "error", err)
		os.Exit(1)
	}

	// Mark config as required
	if err := cmd.MarkFlagRequired("config"); err != nil {
		slog.Error("Failed to mark config flag as required", "error", err)
		os.Exit(1)
	}

	return cmd
}

func runServe(cmd *cobra.Command, opts *options) error {
	ctx := context.Background()

	// Load and validate configuration
	configPath := viper.GetString("config")
	cfg, err := config.LoadConfig(
		config.WithConfigPath(configPath),
	)
	if err != nil {
		return fmt.Errorf("failed to load configuration: %w", err)
	}

	// Resolve auth mode: apply override if specified, then apply default if still empty
	// Priority: flag > config file > default
	authModeOverride, _ := cmd.Flags().GetString("auth-mode")
	resolveAuthMode(cfg, authModeOverride)
	if err := cfg.ValidateAuthorizationMode(); err != nil {
		return fmt.Errorf("invalid configuration: %w", err)
	}

	slog.Info("Loaded configuration",
		"config_path", configPath,
		"source_count", len(cfg.Sources),
		"registry_count", len(cfg.Registries),
		"auth_mode", cfg.Auth.Mode,
		"authorization_mode", cfg.AuthorizationMode(),
	)

	// Log database configuration (sanitized - no passwords or connection strings)
	if cfg.Database != nil {
		slog.Info("Database configuration",
			"host", cfg.Database.Host,
			"port", cfg.Database.Port,
			"database", cfg.Database.Database,
			"max_open_conns", cfg.Database.MaxOpenConns,
			"max_idle_conns", cfg.Database.MaxIdleConns,
			"conn_max_lifetime", cfg.Database.ConnMaxLifetime,
			"dynamic_auth", cfg.Database.DynamicAuth != nil,
		)
	}

	// Log telemetry configuration
	if cfg.Telemetry != nil {
		slog.Info("Telemetry configuration",
			"enabled", cfg.Telemetry.Enabled,
			"endpoint", cfg.Telemetry.Endpoint,
		)
	}

	// Initialize telemetry (tracing and metrics)
	tel, err := telemetry.New(ctx, telemetry.WithTelemetryConfig(cfg.Telemetry))
	if err != nil {
		return fmt.Errorf("failed to initialize telemetry: %w", err)
	}
	defer func() {
		shutdownCtx, cancel := context.WithTimeout(context.Background(), defaultGracefulTimeout)
		defer cancel()
		if err := tel.Shutdown(shutdownCtx); err != nil {
			slog.Error("Failed to shutdown telemetry", "error", err)
		}
	}()

	// Rebuild the process logger with the audit handler middleware outermost,
	// so audit records skip the operator handlers, trace correlation included.
	logger, err := audit.NewLogger(slog.Default().Handler(), cfg.Audit, tel.MeterProvider())
	if err != nil {
		return fmt.Errorf("failed to create audit logger: %w", err)
	}
	defer func() {
		if err := logger.Close(); err != nil {
			slog.Error("Failed to close audit log", "error", err)
		}
	}()
	slog.SetDefault(logger.Slog())

	// Database is required — validate before proceeding
	if cfg.Database == nil {
		return fmt.Errorf("database configuration is required")
	}

	if err := prepareSchema(ctx, cfg); err != nil {
		return err
	}

	// Build application using the builder pattern
	address := viper.GetString("address")
	internalAddress := viper.GetString("internal-address")
	appOpts := []registryapp.RegistryAppOptions{
		registryapp.WithConfig(cfg),
		registryapp.WithAddress(address),
		registryapp.WithInternalAddress(internalAddress),
		registryapp.WithMeterProvider(tel.MeterProvider()),
		registryapp.WithTracerProvider(tel.TracerProvider()),
		registryapp.WithMetricsHandler(tel.MetricsHandler()),
		registryapp.WithAuditLogger(logger),
	}
	if opts != nil && opts.authenticatorFactory != nil {
		appOpts = append(appOpts,
			registryapp.WithAuthenticatorFactory(adaptAuthenticatorFactory(opts.authenticatorFactory)),
		)
	}
	app, err := registryapp.NewRegistryApp(ctx, appOpts...)
	if err != nil {
		return fmt.Errorf("failed to build application: %w", err)
	}

	slog.Info("Starting registry API server", "address", address)

	// Start application in goroutine
	go func() {
		if err := app.Start(); err != nil {
			slog.Error("Application failed", "error", err)
			os.Exit(1)
		}
	}()

	// Wait for interrupt signal to gracefully shutdown the server
	quit := make(chan os.Signal, 1)
	signal.Notify(quit, syscall.SIGINT, syscall.SIGTERM)
	<-quit

	// Graceful shutdown
	return app.Stop(defaultGracefulTimeout)
}

// prepareSchema applies the database migrations, or, when database.skipMigrations
// leaves them to a separate `migrate up`, waits until that has finished.
func prepareSchema(ctx context.Context, cfg *config.Config) error {
	if cfg.Database.SkipMigrations {
		slog.Info("Skipping database migrations on startup (database.skipMigrations is set)")
		return waitForDatabaseMigrations(ctx, cfg)
	}
	slog.Info("Running database migrations")
	if err := runMigrations(ctx, cfg); err != nil {
		return fmt.Errorf("failed to run database migrations: %w", err)
	}
	return nil
}

// buildMigrationConnString builds a connection string for the migration user.
// Precedence: dynamic auth token > config password > PGPASSFILE.
func buildMigrationConnString(ctx context.Context, dbCfg *config.DatabaseConfig) (string, error) {
	corePgCfg, err := dbCfg.ToCorePostgresConfig()
	if err != nil {
		return "", fmt.Errorf("failed to build migration connection string: %w", err)
	}

	user := corePgCfg.GetMigrationUser()

	// Dynamic auth (e.g. AWS RDS IAM) cannot use a pool BeforeConnect hook for
	// the one-shot migration connection, so materialize a single token here.
	token, err := postgres.NewAuthToken(ctx, corePgCfg, user)
	if err != nil {
		return "", fmt.Errorf("failed to build migration connection string: %w", err)
	}
	// Without a token, fall back to the static password / PGPASSFILE.
	connString := corePgCfg.MigrationConnectionString()
	if token != "" {
		connString = corePgCfg.BuildConnectionStringWithAuth(user, token)
	}

	// A configured schema becomes the connection's search_path, so the
	// migrations and the version table land in it.
	connString, err = database.WithSchema(connString, dbCfg.Schema)
	if err != nil {
		return "", fmt.Errorf("failed to build migration connection string: %w", err)
	}
	return connString, nil
}

// connectForMigration creates the configured schema when it is missing, since
// golang-migrate creates its version table in it before any migration runs,
// logs the current schema version and opens the migration connection.
func connectForMigration(ctx context.Context, connString, schema string) (*pgx.Conn, error) {
	if err := database.EnsureSchema(ctx, connString, schema); err != nil {
		return nil, err
	}
	if version, _, err := database.GetVersion(connString); err == nil {
		slog.Info("Current database schema version", "version", version)
	}
	conn, err := pgx.Connect(ctx, connString)
	if err != nil {
		return nil, fmt.Errorf("failed to connect to database: %w", err)
	}
	return conn, nil
}

// runMigrations executes database migrations on startup
func runMigrations(ctx context.Context, cfg *config.Config) error {
	connString, err := buildMigrationConnString(ctx, cfg.Database)
	if err != nil {
		return err
	}

	// Log which user is running migrations
	slog.Info("Running migrations as user", "user", cfg.Database.GetMigrationUser())

	conn, err := connectForMigration(ctx, connString, cfg.Database.Schema)
	if err != nil {
		return err
	}
	defer func() {
		if closeErr := conn.Close(ctx); closeErr != nil {
			slog.Error("Error closing database connection", "error", closeErr)
		}
	}()

	tx, err := conn.BeginTx(
		ctx,
		pgx.TxOptions{
			IsoLevel:   pgx.Serializable,
			AccessMode: pgx.ReadWrite,
		},
	)
	if err != nil {
		return fmt.Errorf("failed to begin transaction: %w", err)
	}
	defer func() {
		_ = tx.Rollback(ctx)
	}()

	// Run migrations
	slog.Info("Applying database migrations...")
	if err := database.MigrateUp(ctx, tx.Conn()); err != nil {
		return fmt.Errorf("failed to apply migrations: %w", err)
	}

	// Commit transaction
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("failed to commit migration transaction: %w", err)
	}

	if err := repairLatestPointers(ctx, conn); err != nil {
		return err
	}

	// Get and log new version.
	// Note: This reuses the same connString (and embedded auth token) from above.
	// AWS RDS IAM tokens are valid for 15 minutes, so this is safe for typical
	// migration durations. If the token has expired, GetVersion will fail
	// gracefully (logged as a warning below).
	version, dirty, err := database.GetVersion(connString)
	if err != nil {
		slog.Warn("Unable to get migration version", "error", err)
	} else if dirty {
		slog.Warn("Database is in a dirty state", "version", version)
	} else {
		slog.Info("Database migrations completed successfully. Current version", "version", version)
	}

	return nil
}

// resolveAuthMode resolves the final auth mode after all configuration sources have been combined.
// It applies the override if provided, then applies the default if mode is still empty.
// Validation of the mode value is handled by NewAuthMiddleware.
//
// Priority: flag > config file > default
func resolveAuthMode(cfg *config.Config, override string) {
	// Ensure Auth config exists
	if cfg.Auth == nil {
		cfg.Auth = &config.AuthConfig{}
	}

	// Apply override if provided (from --auth-mode flag)
	if override != "" {
		cfg.Auth.Mode = config.AuthMode(override)
		slog.Info("Auth mode overridden", "mode", override)
	}

	// Apply default if mode is still empty
	if cfg.Auth.Mode == "" {
		cfg.Auth.Mode = config.DefaultAuthMode
		slog.Info("Auth mode defaulting", "mode", config.DefaultAuthMode)
	}
}

// repairLatestPointers runs the one-time latest-pointer rebuild that migration
// 25 schedules. After it has run once this only reads the repair mark. It logs
// only when existing pointers were rebuilt, not when a fresh install clears
// the mark.
func repairLatestPointers(ctx context.Context, conn *pgx.Conn) error {
	repaired, err := db.RepairPendingLatestVersions(ctx, conn)
	if err != nil {
		return fmt.Errorf("failed to repair latest version pointers: %w", err)
	}
	if repaired {
		slog.Info("Rebuilt latest version pointers after schema upgrade")
	}
	return nil
}
