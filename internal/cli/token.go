package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"

	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/store"
)

// runToken manages API tokens directly in the database: the first admin
// token has to come from somewhere other than the API.
func runToken(args []string, stdout, stderr io.Writer) error {
	if len(args) == 0 {
		_, _ = fmt.Fprint(stderr, tokenUsage)
		return fmt.Errorf("missing subcommand")
	}
	switch args[0] {
	case "create":
		return tokenCreate(args[1:], stdout, stderr)
	case "list":
		return tokenList(args[1:], stdout, stderr)
	case "revoke":
		return tokenRevoke(args[1:], stdout, stderr)
	case "-h", "--help", "help":
		_, _ = fmt.Fprint(stdout, tokenUsage)
		return nil
	}
	_, _ = fmt.Fprint(stderr, tokenUsage)
	return fmt.Errorf("unknown subcommand %q", args[0])
}

const tokenUsage = `Usage:
  ferry token create --name NAME --scope read|operate|admin [--config ferry.yaml]
  ferry token list [--config ferry.yaml]
  ferry token revoke NAME [--config ferry.yaml]

Tokens are stored as hashes; create prints the token once.
`

func openStore(configPath string) (*store.Store, error) {
	cfg, err := config.Load(configPath)
	if err != nil {
		return nil, err
	}
	return store.Open(cfg.DataDir)
}

func tokenCreate(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	name := fs.String("name", "", "token name (unique)")
	scope := fs.String("scope", "", "read | operate | admin")
	configPath := fs.String("config", "", "path to ferry.yaml (optional)")
	usage(fs, stderr, "ferry token create --name NAME --scope read|operate|admin")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	if *name == "" {
		return fmt.Errorf("--name is required")
	}
	if *scope != store.ScopeRead && *scope != store.ScopeOperate && *scope != store.ScopeAdmin {
		return fmt.Errorf("--scope must be read, operate or admin")
	}
	st, err := openStore(*configPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	token := store.NewSecret("ferry_")
	if _, err := st.CreateToken(context.Background(), *name, *scope, store.HashToken(token)); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("a token named %q already exists", *name)
		}
		return err
	}
	_, _ = fmt.Fprintln(stdout, token)
	_, _ = fmt.Fprintf(stderr, "token %q (%s) created; it is shown only once\n", *name, *scope)
	return nil
}

func tokenList(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token list", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to ferry.yaml (optional)")
	usage(fs, stderr, "ferry token list")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	st, err := openStore(*configPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	list, err := st.ListTokens(context.Background())
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(stdout, "%-24s %-8s %-20s %s\n", "NAME", "SCOPE", "CREATED", "LAST USED")
	for _, t := range list {
		last := "never"
		if !t.LastUsedAt.IsZero() {
			last = t.LastUsedAt.Format("2006-01-02 15:04:05")
		}
		_, _ = fmt.Fprintf(stdout, "%-24s %-8s %-20s %s\n", t.Name, t.Scope, t.CreatedAt.Format("2006-01-02 15:04:05"), last)
	}
	return nil
}

func tokenRevoke(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("token revoke", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to ferry.yaml (optional)")
	usage(fs, stderr, "ferry token revoke NAME")
	pos, err := parseArgs(fs, args)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return fmt.Errorf("give exactly one token name")
	}
	st, err := openStore(*configPath)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if err := st.RevokeToken(context.Background(), pos[0]); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("no token named %q", pos[0])
		}
		return err
	}
	_, _ = fmt.Fprintf(stdout, "token %q revoked\n", pos[0])
	return nil
}
