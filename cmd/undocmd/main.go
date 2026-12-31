//go:build linux || darwin

// Command undocmd is Ctrl+Z for files changed by a command or an AI agent.
package main

import (
	"os"

	"github.com/Richie11747/undocmd/internal/cli"
)

func main() { os.Exit(cli.Main(os.Args[1:])) }
