package app

import (
	"bytes"
	"context"
	"log/slog"
	"os"
	"testing"

	"github.com/spf13/viper"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetLogLevel(t *testing.T) {
	tests := []struct {
		name           string
		thvRegistryEnv string
		logLevelEnv    string
		want           slog.Level
	}{
		{name: "defaults to info when unset", want: slog.LevelInfo},
		{name: "uses THV_REGISTRY_LOG_LEVEL debug", thvRegistryEnv: "debug", want: slog.LevelDebug},
		{name: "uses THV_REGISTRY_LOG_LEVEL warn", thvRegistryEnv: "WARN", want: slog.LevelWarn},
		{name: "uses THV_REGISTRY_LOG_LEVEL warning", thvRegistryEnv: "warning", want: slog.LevelWarn},
		{name: "uses THV_REGISTRY_LOG_LEVEL error", thvRegistryEnv: "error", want: slog.LevelError},
		{name: "falls back to LOG_LEVEL", logLevelEnv: "debug", want: slog.LevelDebug},
		{name: "THV_REGISTRY_LOG_LEVEL takes precedence over LOG_LEVEL", thvRegistryEnv: "error", logLevelEnv: "debug", want: slog.LevelError},
		{name: "invalid value falls back to info", thvRegistryEnv: "verbose", want: slog.LevelInfo},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("THV_REGISTRY_LOG_LEVEL", tt.thvRegistryEnv)
			t.Setenv("LOG_LEVEL", tt.logLevelEnv)
			assert.Equal(t, tt.want, getLogLevel())
		})
	}
}

func TestSetupLoggingAndNewRootCmd(t *testing.T) { //nolint:paralleltest // mutates process-wide logger and cobra/viper globals
	origLogger := slog.Default()
	t.Cleanup(func() { slog.SetDefault(origLogger) })

	SetupLogging()
	assert.NotNil(t, slog.Default())

	// NewRootCmd with no options works identically to upstream.
	rootDefault := NewRootCmd()
	require.NotNil(t, rootDefault)
	assert.Equal(t, "thv-registry-api", rootDefault.Use)
	for _, sub := range []string{"serve", "version", "migrate", "prime-db"} {
		found, _, err := rootDefault.Find([]string{sub})
		require.NoError(t, err)
		assert.Equal(t, sub, found.Name())
	}

	// NewRootCmd accepts WithAuthenticatorFactory and nil options cleanly,
	// producing independent subcommand trees on each call without clobbering
	// serve's --config viper binding.
	rootCustom := NewRootCmd(nil, WithAuthenticatorFactory(func(_ context.Context, _ AuthenticatorConfig) (*Authenticator, error) {
		return nil, nil
	}))
	require.NotNil(t, rootCustom)
	for _, sub := range []string{"serve", "version", "migrate", "prime-db"} {
		a, _, err := rootDefault.Find([]string{sub})
		require.NoError(t, err)
		b, _, err := rootCustom.Find([]string{sub})
		require.NoError(t, err)
		assert.NotSame(t, a, b, "repeated NewRootCmd calls must create independent %s subcommands", sub)
	}

	serveCmd, _, err := rootCustom.Find([]string{"serve"})
	require.NoError(t, err)
	require.NoError(t, serveCmd.Flags().Set("config", "/tmp/test-config.yaml"))
	assert.Equal(t, "/tmp/test-config.yaml", viper.GetString("config"))

	rootCustom.SetArgs([]string{"--help"})
	rootCustom.SetOut(&bytes.Buffer{})
	require.NoError(t, rootCustom.Execute())
}

func TestRun(t *testing.T) { //nolint:paralleltest // mutates os.Args and process-wide logger
	origLogger := slog.Default()
	origArgs := os.Args
	t.Cleanup(func() {
		slog.SetDefault(origLogger)
		os.Args = origArgs
	})

	os.Args = []string{"thv-registry-api", "version", "--format", "json"}
	require.NoError(t, Run(WithAuthenticatorFactory(func(_ context.Context, _ AuthenticatorConfig) (*Authenticator, error) {
		return nil, nil
	})))
}
