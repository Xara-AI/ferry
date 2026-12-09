// Command ferry is a single-binary deploy server: it pulls a git repo,
// optionally builds it, ships the changes to servers over SSH/SFTP, runs
// commands there, and exposes everything over a JSON HTTP API.
package main

import (
	"os"

	"github.com/Xara-AI/ferry/internal/cli"
)

func main() {
	os.Exit(cli.Run(os.Args[1:]))
}
