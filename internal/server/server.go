// Package server implements the ferry HTTP API ("ferry serve"): setup
// (projects, servers, notifications), operation (deploy, preview,
// cancel), history (deployments, steps, logs, files) and the GitHub push
// webhook. See CLAUDE.md, "HTTP API".
package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"time"

	"github.com/Xara-AI/ferry/internal/buildbox"
	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/store"
)

// Notifier is the notification side the API drives (implemented by
// internal/notify): sending a test, and queueing a redelivery.
type Notifier interface {
	Test(ctx context.Context, n *store.Notification) error
	Redeliver(ctx context.Context, deliveryID int64) (*store.Delivery, error)
}

// Server is the ferry HTTP API.
type Server struct {
	cfg    *config.Config
	logger *slog.Logger
	st     *store.Store
	mgr    *deploy.Manager
	tester Notifier

	builder *buildbox.Box // nil = builds.isolation none
}

// SetBuilder tells the API that builds run isolated in b (for
// GET /v1/capabilities). Call before serving.
func (s *Server) SetBuilder(b *buildbox.Box) { s.builder = b }

// New builds a Server. tester may be nil (the notification test and
// redeliver endpoints then answer 501).
func New(cfg *config.Config, logger *slog.Logger, st *store.Store, mgr *deploy.Manager, tester Notifier) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{cfg: cfg, logger: logger, st: st, mgr: mgr, tester: tester}
}

// Run listens on addr and serves until ctx is canceled.
func (s *Server) Run(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", addr, err)
	}
	return s.Serve(ctx, ln)
}

// Serve serves on an open listener until ctx is canceled, then shuts down
// gracefully: no new requests, in-flight ones get 15 seconds.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	hs := &http.Server{Handler: s.Handler(), ReadHeaderTimeout: 10 * time.Second}
	errCh := make(chan error, 1)
	go func() {
		s.logger.Info("serve: listening", "addr", ln.Addr().String())
		if err := hs.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()
	select {
	case <-ctx.Done():
		s.logger.Info("serve: shutting down")
		sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		return hs.Shutdown(sctx)
	case err := <-errCh:
		return err
	}
}

// Handler returns the routed API.
func (s *Server) Handler() http.Handler {
	const (
		read, operate, admin = store.ScopeRead, store.ScopeOperate, store.ScopeAdmin
	)
	mux := http.NewServeMux()
	h := func(pattern, scope string, fn http.HandlerFunc) { mux.HandleFunc(pattern, s.withScope(scope, fn)) }

	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
	})
	h("GET /v1/version", read, s.handleVersion)
	h("GET /v1/capabilities", read, s.handleCapabilities)

	h("GET /v1/projects", read, s.handleListProjects)
	h("POST /v1/projects", admin, s.handleCreateProject)
	h("GET /v1/projects/{p}", read, s.handleGetProject)
	h("PATCH /v1/projects/{p}", admin, s.handleUpdateProject)
	h("DELETE /v1/projects/{p}", admin, s.handleDeleteProject)
	h("POST /v1/projects/{p}/deploy-key/rotate", admin, s.handleRotateDeployKey)
	h("POST /v1/projects/{p}/webhook-secret/rotate", admin, s.handleRotateWebhookSecret)
	h("POST /v1/projects/{p}/test", admin, s.handleTestProject)
	h("GET /v1/projects/{p}/branches", read, s.handleBranches)
	h("GET /v1/projects/{p}/commits", read, s.handleCommits)

	h("GET /v1/projects/{p}/servers", read, s.handleListServers)
	h("POST /v1/projects/{p}/servers", admin, s.handleCreateServer)
	h("GET /v1/projects/{p}/servers/{s}", read, s.handleGetServer)
	h("PATCH /v1/projects/{p}/servers/{s}", admin, s.handleUpdateServer)
	h("DELETE /v1/projects/{p}/servers/{s}", admin, s.handleDeleteServer)
	h("POST /v1/projects/{p}/servers/{s}/test", admin, s.handleTestServer)
	h("POST /v1/projects/{p}/servers/{s}/host-key/confirm", admin, s.handleConfirmHostKey)
	h("POST /v1/projects/{p}/servers/{s}/ssh-key/rotate", admin, s.handleRotateSSHKey)

	h("GET /v1/notifications", read, s.handleListNotifications)
	h("POST /v1/notifications", admin, s.handleCreateNotification)
	h("PATCH /v1/notifications/{id}", admin, s.handleUpdateNotification)
	h("DELETE /v1/notifications/{id}", admin, s.handleDeleteNotification)
	h("POST /v1/notifications/{id}/test", admin, s.handleTestNotification)
	h("GET /v1/notifications/{id}/deliveries", admin, s.handleListDeliveries)
	h("POST /v1/deliveries/{id}/redeliver", admin, s.handleRedeliver)

	h("POST /v1/projects/{p}/servers/{s}/deploy", operate, s.handleDeploy)
	h("GET /v1/projects/{p}/servers/{s}/preview", operate, s.handlePreview)
	h("POST /v1/deployments/{id}/cancel", operate, s.handleCancel)

	h("GET /v1/deployments", read, s.handleListDeployments)
	h("GET /v1/deployments/{id}", read, s.handleGetDeployment)
	h("GET /v1/deployments/{id}/log", read, s.handleLog)
	h("GET /v1/deployments/{id}/files", read, s.handleFiles)

	mux.HandleFunc("POST /v1/hooks/github/{p}", s.handleGitHubHook)

	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "not found")
	})
	return s.withLogging(mux)
}
