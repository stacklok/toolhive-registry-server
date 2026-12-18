// Package app provides the entry point for the ToolHive Registry API application.
//
// The exported host-binary seam (Run, SetupLogging, Option, Authenticator, and
// request-context helpers) is experimental and intended for embedding host
// binaries; its API may change without notice.
package app

import (
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/spf13/cobra"
	"github.com/spf13/viper"

	"github.com/stacklok/toolhive-registry-server/internal/versions"
)

// NewRootCmd creates a new root command for the Registry API.
func NewRootCmd(opts ...Option) *cobra.Command {
	cfg := applyOptions(opts)

	root := &cobra.Command{
		Use:               "thv-registry-api",
		DisableAutoGenTag: true,
		Short:             "ToolHive Registry API server",
		Long: `ToolHive Registry API server provides REST endpoints for accessing MCP server registry
data in Kubernetes.`,
		Run: func(cmd *cobra.Command, _ []string) {
			// If no subcommand is provided, print help
			if err := cmd.Help(); err != nil {
				slog.Error("Error displaying help", "error", err)
			}
		},
	}

	// Add persistent flags
	root.PersistentFlags().Bool("debug", false, "Enable debug mode")
	err := viper.BindPFlag("debug", root.PersistentFlags().Lookup("debug"))
	if err != nil {
		slog.Error("Error binding debug flag", "error", err)
	}

	// Add subcommands
	root.AddCommand(newServeCmd(cfg))
	root.AddCommand(newVersionCmd())
	root.AddCommand(newMigrateCmd())
	root.AddCommand(newPrimeDbCmd())

	return root
}

func newVersionCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "version",
		Short: "Print version information",
		Run: func(cmd *cobra.Command, _ []string) {
			info := versions.GetVersionInfo()
			format, err := cmd.Flags().GetString("format")
			if err != nil {
				slog.Error("Error retrieving format flag", "error", err)
				return
			}

			if format == "json" {
				output, err := json.MarshalIndent(info, "", "  ")
				if err != nil {
					slog.Error("Error formatting version info as JSON", "error", err)
					return
				}
				fmt.Println(string(output))
			} else {
				slog.Info("thv-registry-api version",
					"version", info.Version,
					"commit", info.Commit,
					"built", info.BuildDate,
					"go", info.GoVersion,
					"platform", info.Platform)
			}
		},
	}
	cmd.Flags().String("format", "", "Output format (json)")
	return cmd
}
