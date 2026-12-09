// Package cli implements the ferry command-line surface: serve, token,
// deploy, list, log, version. See CLAUDE.md for the full CLI/API spec.
package cli

import (
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
)

// subcommand runs one ferry subcommand against the given args, writing
// normal output to stdout and errors/usage to stderr.
type subcommand func(args []string, stdout, stderr io.Writer) error

// Run parses os.Args-style args (excluding the program name), dispatches to
// the requested subcommand, and returns the process exit code.
func Run(args []string) int {
	return RunWithIO(args, os.Stdout, os.Stderr)
}

// RunWithIO is Run with injectable stdout/stderr, for testing.
func RunWithIO(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printUsage(stderr)
		return 2
	}

	name, rest := args[0], args[1:]

	if name == "-h" || name == "--help" || name == "help" {
		printUsage(stdout)
		return 0
	}

	cmd, ok := commands()[name]
	if !ok {
		_, _ = fmt.Fprintf(stderr, "ferry: unknown command %q\n\n", name)
		printUsage(stderr)
		return 2
	}

	if err := cmd(rest, stdout, stderr); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		_, _ = fmt.Fprintf(stderr, "ferry %s: %v\n", name, err)
		return 1
	}
	return 0
}

func commands() map[string]subcommand {
	return map[string]subcommand{
		"version": runVersion,
	}
}

func printUsage(w io.Writer) {
	_, _ = fmt.Fprint(w, `ferry: pull a git repo, build it, ship the changes to servers over SSH/SFTP.

Usage:
  ferry <command> [flags]

Commands:
  version  Print the ferry version

Run "ferry <command> -h" for flags on a specific command.
`)
}
