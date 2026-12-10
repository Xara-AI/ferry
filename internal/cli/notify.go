package cli

import (
	"log/slog"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/notify"
	"github.com/Xara-AI/ferry/internal/store"
)

// buildNotifier returns the notification dispatcher: the pipeline queues
// deliveries on it, its worker sends them and writes the outcome to the
// deployment's log, and the API tests and redelivers through it. Start
// it after the store is open; Close it after the deploy manager.
func buildNotifier(st *store.Store, logger *slog.Logger, dataDir string) *notify.Dispatcher {
	d := notify.New(st, logger)
	d.SetDeploymentLog(func(id int64, line string) { deploy.AppendLog(dataDir, id, line) })
	return d
}
