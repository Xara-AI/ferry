package cli

import (
	"log/slog"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/server"
	"github.com/Xara-AI/ferry/internal/store"
)

// buildNotifier wires outgoing notifications. Filled in with the notify
// package.
func buildNotifier(*store.Store, *slog.Logger) (deploy.Notifier, server.Tester) {
	return nil, nil
}
