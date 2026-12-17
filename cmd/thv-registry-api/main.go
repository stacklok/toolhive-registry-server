// Package main is the entry point for the ToolHive Registry API server.
package main

import (
	"os"

	"github.com/stacklok/toolhive-registry-server/cmd/thv-registry-api/app"
)

func main() {
	if err := app.Run(); err != nil {
		os.Exit(1)
	}
}
