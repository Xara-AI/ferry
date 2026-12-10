package server

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/store"
)

var validEvents = map[string]bool{deploy.EventStarted: true, deploy.EventSucceeded: true, deploy.EventFailed: true}

type notificationInput struct {
	Project *string   `json:"project"` // project name; "" or absent on create = global
	Name    *string   `json:"name"`
	URL     *string   `json:"url"`
	Secret  *string   `json:"secret"` // write-only; "" removes it
	Format  *string   `json:"format"`
	Events  *[]string `json:"events"`
	Enabled *bool     `json:"enabled"`
}

func (s *Server) applyNotification(ctx context.Context, in notificationInput, n *store.Notification, fe fieldErrors) error {
	if in.Project != nil {
		n.ProjectID = 0
		if *in.Project != "" {
			p, err := s.st.GetProject(ctx, *in.Project)
			switch {
			case errors.Is(err, store.ErrNotFound):
				fe.add("project", "no such project")
			case err != nil:
				return err
			default:
				n.ProjectID = p.ID
			}
		}
	}
	if in.Name != nil {
		n.Name = *in.Name
	}
	if in.URL != nil {
		u, err := url.Parse(*in.URL)
		if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
			fe.add("url", "must be an http(s) URL")
		}
		n.URL = *in.URL
	}
	if in.Secret != nil {
		if *in.Secret != "" && len(*in.Secret) < 16 {
			fe.add("secret", "must be at least 16 characters, or empty to remove it")
		}
		n.Secret = *in.Secret
	}
	if in.Format != nil {
		if *in.Format != "generic" && *in.Format != "discord" {
			fe.add("format", `must be "generic" or "discord"`)
		}
		n.Format = *in.Format
	}
	if in.Events != nil {
		for _, e := range *in.Events {
			if !validEvents[e] {
				fe.add("events", "unknown event "+strconv.Quote(e)+"; use deployment.started, deployment.succeeded, deployment.failed")
			}
		}
		n.Events = *in.Events
	}
	if in.Enabled != nil {
		n.Enabled = *in.Enabled
	}
	return nil
}

func (s *Server) projectNames(ctx context.Context) (map[int64]string, error) {
	list, err := s.st.ListProjects(ctx)
	if err != nil {
		return nil, err
	}
	names := map[int64]string{}
	for _, p := range list {
		names[p.ID] = p.Name
	}
	return names, nil
}

func (s *Server) handleListNotifications(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListNotifications(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	names, err := s.projectNames(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]notificationDTO, 0, len(list))
	for _, n := range list {
		out = append(out, toNotification(n, names[n.ProjectID]))
	}
	writeJSON(w, http.StatusOK, map[string]any{"notifications": out})
}

func (s *Server) handleCreateNotification(w http.ResponseWriter, r *http.Request) {
	var in notificationInput
	if !decode(w, r, &in) {
		return
	}
	fe := fieldErrors{}
	if in.URL == nil {
		fe.add("url", "is required")
	}
	if in.Format == nil {
		fe.add("format", "is required")
	}
	n := &store.Notification{Enabled: true, Events: []string{deploy.EventStarted, deploy.EventSucceeded, deploy.EventFailed}}
	if err := s.applyNotification(r.Context(), in, n, fe); err != nil {
		internalError(w, err)
		return
	}
	if fe.write(w) {
		return
	}
	if err := s.st.CreateNotification(r.Context(), n); err != nil {
		internalError(w, err)
		return
	}
	s.writeNotification(w, r, http.StatusCreated, n)
}

func (s *Server) notification(w http.ResponseWriter, r *http.Request) (*store.Notification, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "notification not found")
		return nil, false
	}
	n, err := s.st.GetNotification(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notification not found")
		return nil, false
	}
	if err != nil {
		internalError(w, err)
		return nil, false
	}
	return n, true
}

func (s *Server) writeNotification(w http.ResponseWriter, r *http.Request, status int, n *store.Notification) {
	project := ""
	if n.ProjectID != 0 {
		if p, err := s.st.GetProjectByID(r.Context(), n.ProjectID); err == nil {
			project = p.Name
		}
	}
	writeJSON(w, status, toNotification(n, project))
}

func (s *Server) handleUpdateNotification(w http.ResponseWriter, r *http.Request) {
	n, ok := s.notification(w, r)
	if !ok {
		return
	}
	var in notificationInput
	if !decode(w, r, &in) {
		return
	}
	fe := fieldErrors{}
	if err := s.applyNotification(r.Context(), in, n, fe); err != nil {
		internalError(w, err)
		return
	}
	if fe.write(w) {
		return
	}
	if err := s.st.UpdateNotification(r.Context(), n); err != nil {
		internalError(w, err)
		return
	}
	s.writeNotification(w, r, http.StatusOK, n)
}

func (s *Server) handleDeleteNotification(w http.ResponseWriter, r *http.Request) {
	n, ok := s.notification(w, r)
	if !ok {
		return
	}
	if err := s.st.DeleteNotification(r.Context(), n.ID); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestNotification(w http.ResponseWriter, r *http.Request) {
	n, ok := s.notification(w, r)
	if !ok {
		return
	}
	if s.tester == nil {
		writeError(w, http.StatusNotImplemented, "notifications are not available")
		return
	}
	if err := s.tester.Test(r.Context(), n); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleListDeliveries(w http.ResponseWriter, r *http.Request) {
	n, ok := s.notification(w, r)
	if !ok {
		return
	}
	limit, ok := intQuery(w, r, "limit", 50, 1, 500)
	if !ok {
		return
	}
	var before int64
	if b := r.URL.Query().Get("before"); b != "" {
		v, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			fieldErrors{"before": "must be a delivery id"}.write(w)
			return
		}
		before = v
	}
	list, err := s.st.ListDeliveries(r.Context(), n.ID, before, limit)
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]deliveryDTO, 0, len(list))
	for _, d := range list {
		out = append(out, toDelivery(d))
	}
	resp := map[string]any{"deliveries": out}
	if len(list) == limit {
		resp["next_before"] = list[len(list)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleRedeliver(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "delivery not found")
		return
	}
	if s.tester == nil {
		writeError(w, http.StatusNotImplemented, "notifications are not available")
		return
	}
	d, err := s.tester.Redeliver(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "delivery not found")
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, toDelivery(d))
}
