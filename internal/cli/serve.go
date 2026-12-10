package cli

import (
	"context"
	"flag"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/gitrepo"
	"github.com/Xara-AI/ferry/internal/server"
	"github.com/Xara-AI/ferry/internal/store"
	"github.com/Xara-AI/ferry/internal/version"
)

// shutdownGrace is how long running deployments get to finish on SIGTERM
// before their commands are killed. Keep it under the systemd unit's
// TimeoutStopSec.
const shutdownGrace = 45 * time.Second

func runServe(args []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	fs.SetOutput(stderr)
	configPath := fs.String("config", "", "path to ferry.yaml (optional)")
	addr := fs.String("addr", "", "listen address, overrides config listen")
	usage(fs, stderr, "ferry serve [--config ferry.yaml] [--addr :8090]")
	if _, err := parseArgs(fs, args); err != nil {
		return err
	}
	cfg, err := config.Load(*configPath)
	if err != nil {
		return err
	}
	if *addr != "" {
		cfg.Listen = *addr
	}
	logger := slog.New(slog.NewJSONHandler(stdout, &slog.HandlerOptions{Level: logLevel(cfg.LogLevel)}))

	st, err := store.Open(cfg.DataDir)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	notifier := buildNotifier(st, logger, cfg.DataDir)
	var builder *buildbox.Box
	if cfg.Builds.Isolation == config.IsolationContainer {
		builder = buildbox.New(buildbox.Config{Runtime: cfg.Builds.Runtime, DefaultImage: cfg.Builds.DefaultImage,
			CPUs: cfg.Builds.CPUs, Memory: cfg.Builds.Memory, Logger: logger})
		// In the background: it may pull the default image. Builds wait
		// for it; if it fails they fail with its error, and projects
		// without build commands keep deploying.
		builder.StartCheck()
	}
	mgr := deploy.NewManager(st, gitrepo.New(cfg.DataDir), deploy.Options{
		DataDir: cfg.DataDir, Concurrency: cfg.Concurrency, Retention: cfg.LogRetention,
		Logger: logger, Notifier: notifier, Builder: builder, ArchiveThreshold: cfg.Transfer.ArchiveThreshold,
	})

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := mgr.Start(ctx); err != nil {
		return err
	}
	notifier.Start() // sends deliveries left pending by a previous run, too
	logger.Info("ferry starting", "version", version.Version, "data_dir", cfg.DataDir, "concurrency", cfg.Concurrency,
		"build_isolation", cfg.Builds.Isolation)
	if cfg.PublicURL == "" {
		logger.Warn("public_url is not set: webhook URLs shown by the API will be relative paths")
	}

	api := server.New(cfg, logger, st, mgr, notifier)
	api.SetBuilder(builder)
	err = api.Run(ctx, cfg.Listen)
	if mgr.Active() {
		logger.Info("waiting for running deployments", "grace", shutdownGrace.String())
	}
	mgr.Close(shutdownGrace)
	notifier.Close() // after the manager: its final notifications are queued by then
	return err
}

func logLevel(s string) slog.Level {
	switch s {
	case "debug":
		return slog.LevelDebug
	case "warn":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	default:
		return slog.LevelInfo
	}
}
