package cli

import (
	"log/slog"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/notify"
	"github.com/Xara-AI/ferry/internal/server"
	"github.com/Xara-AI/ferry/internal/store"
)

// buildNotifier wires outgoing notifications into the pipeline and the
// API's test endpoint.
func buildNotifier(st *store.Store, logger *slog.Logger) (deploy.Notifier, server.Tester) {
	d := notify.New(st, logger)
	return d, d
}
