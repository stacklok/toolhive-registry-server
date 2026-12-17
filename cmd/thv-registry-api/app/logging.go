package app

import (
	"log/slog"
	"os"
	"strings"

	"github.com/go-logr/logr"
	"github.com/spf13/viper"
	"github.com/stacklok/toolhive-core/logging"
	ctrl "sigs.k8s.io/controller-runtime/pkg/log"

	"github.com/stacklok/toolhive-registry-server/internal/config"
	"github.com/stacklok/toolhive-registry-server/internal/telemetry"
)

// SetupLogging configures the process-wide default slog logger and the
// controller-runtime logger using structured JSON output with OpenTelemetry
// trace correlation. The log level is read from THV_REGISTRY_LOG_LEVEL,
// falling back to LOG_LEVEL and defaulting to INFO.
func SetupLogging() {
	// Setup structured JSON logging using the shared toolhive-core logging package.
	// Use stderr to keep stdout clean for commands that output data (e.g., version --format json).
	handler := telemetry.NewTraceLogHandler(logging.NewHandler(logging.WithLevel(getLogLevel())))
	logger := slog.New(handler)
	slog.SetDefault(logger)

	// Configure controller-runtime to use same slog handler (with trace injection)
	ctrl.SetLogger(logr.FromSlogHandler(handler))
}

// Run configures process logging and executes the Registry API root command.
// Host binaries can pass Option values (such as WithAuthenticatorFactory) to
// customize server components while preserving upstream logging and CLI behavior.
func Run(opts ...Option) error {
	SetupLogging()
	slog.Info("Starting ToolHive Registry API server")
	return NewRootCmd(opts...).Execute()
}

// getLogLevel parses the THV_REGISTRY_LOG_LEVEL environment variable and returns the corresponding slog.Level.
// Falls back to LOG_LEVEL for backward compatibility.
// Defaults to slog.LevelInfo if neither is set or if the value is invalid.
func getLogLevel() slog.Level {
	// Create a Viper instance for application-level config
	v := viper.New()
	v.SetEnvPrefix(config.EnvPrefix)
	v.AutomaticEnv()
	v.SetEnvKeyReplacer(strings.NewReplacer(".", "_"))

	// Try THV_REGISTRY_LOG_LEVEL first (via Viper with THV_REGISTRY prefix)
	levelStr := v.GetString("LOG_LEVEL")

	// Fall back to LOG_LEVEL without prefix for backward compatibility
	if levelStr == "" {
		levelStr = os.Getenv("LOG_LEVEL")
	}

	switch strings.ToLower(levelStr) {
	case "debug":
		return slog.LevelDebug
	case "info", "":
		return slog.LevelInfo
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		slog.Warn("Invalid LOG_LEVEL, using INFO", "value", levelStr)
		return slog.LevelInfo
	}
}
