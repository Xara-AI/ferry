package server

import (
	"context"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/Xara-AI/ferry/internal/config"
	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/store"
	"github.com/Xara-AI/ferry/internal/version"
)

func (s *Server) handleVersion(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{
		"version": version.Version, "commit": version.Commit, "date": version.Date,
	})
}

// handleCapabilities reports what this ferry can do, so a front end can
// decide what to offer: today, how builds are isolated.
func (s *Server) handleCapabilities(w http.ResponseWriter, _ *http.Request) {
	b := map[string]any{"isolation": config.IsolationNone, "runtime": "", "default_image": "",
		"available": true, "checking": false, "error": ""}
	if s.builder != nil {
		done, err := s.builder.Status()
		b["isolation"], b["runtime"], b["default_image"] = config.IsolationContainer, s.builder.Runtime(), s.builder.DefaultImage()
		b["checking"], b["available"] = !done, done && err == nil
		if err != nil {
			b["error"] = err.Error()
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{"version": version.Version, "builds": b})
}

// imageRe is a loose container image reference: registry/path:tag or
// @digest, no spaces, not starting with "-" (it lands on a command line).
var imageRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@+-]*$`)

// project loads {p}, writing a 404 when missing.
func (s *Server) project(w http.ResponseWriter, r *http.Request) (*store.Project, bool) {
	p, err := s.st.GetProject(r.Context(), r.PathValue("p"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "project not found")
		return nil, false
	}
	if err != nil {
		internalError(w, err)
		return nil, false
	}
	return p, true
}

// projectBusy reports whether any server of the project has a deployment
// queued or running.
func (s *Server) projectBusy(ctx context.Context, projectID int64) (bool, error) {
	servers, err := s.st.ListServers(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, v := range servers {
		if running, queued := s.mgr.ServerState(v.ID); running != 0 || len(queued) > 0 {
			return true, nil
		}
	}
	return false, nil
}

func (s *Server) handleListProjects(w http.ResponseWriter, r *http.Request) {
	list, err := s.st.ListProjects(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]projectDTO, 0, len(list))
	for _, p := range list {
		out = append(out, s.toProject(p))
	}
	writeJSON(w, http.StatusOK, map[string]any{"projects": out})
}

type projectInput struct {
	Name             *string       `json:"name"`
	RepoURL          *string       `json:"repo_url"`
	BuildCommands    *[]commandDTO `json:"build_commands"`
	BuildOutputPaths *[]string     `json:"build_output_paths"`
	BuildImage       *string       `json:"build_image"`
	WebhookSecret    *string       `json:"webhook_secret"`
	Paused           *bool         `json:"paused"`
	PausedReason     *string       `json:"paused_reason"`
}

// maxPausedReason is the longest paused_reason accepted, in characters.
const maxPausedReason = 200

// apply validates in and writes it onto p. Absent fields stay unchanged.
func (in projectInput) apply(p *store.Project, fe fieldErrors) {
	if in.Name != nil {
		validName(fe, "name", *in.Name)
		p.Name = *in.Name
	}
	if in.RepoURL != nil {
		if strings.TrimSpace(*in.RepoURL) == "" || strings.HasPrefix(*in.RepoURL, "-") {
			fe.add("repo_url", "must be a git URL")
		}
		p.RepoURL = strings.TrimSpace(*in.RepoURL)
	}
	if in.BuildCommands != nil {
		p.BuildCommands = fromCommands("build_commands", *in.BuildCommands, fe)
	}
	if in.BuildOutputPaths != nil {
		for _, o := range *in.BuildOutputPaths {
			if o == "" || strings.HasPrefix(o, "/") || o == ".." || strings.HasPrefix(o, "../") || strings.Contains(o, "/../") {
				fe.add("build_output_paths", "paths must be relative to the shipped subdirectory and stay inside it")
			}
		}
		p.BuildOutputPaths = *in.BuildOutputPaths
	}
	if in.BuildImage != nil {
		img := strings.TrimSpace(*in.BuildImage)
		if img != "" && (len(img) > 255 || !imageRe.MatchString(img)) {
			fe.add("build_image", "must be an image reference like docker.io/library/node:22, or empty for the default")
		}
		p.BuildImage = img
	}
	if in.WebhookSecret != nil {
		if len(*in.WebhookSecret) < 16 {
			fe.add("webhook_secret", "must be at least 16 characters")
		}
		p.WebhookSecret = *in.WebhookSecret
	}
	if in.Paused != nil {
		p.Paused = *in.Paused
		if !p.Paused && in.PausedReason == nil {
			p.PausedReason = "" // unpausing forgets why, unless told otherwise
		}
	}
	if in.PausedReason != nil {
		if utf8.RuneCountInString(*in.PausedReason) > maxPausedReason {
			fe.add("paused_reason", "must be at most 200 characters")
		}
		p.PausedReason = strings.TrimSpace(*in.PausedReason)
	}
}

func (s *Server) handleCreateProject(w http.ResponseWriter, r *http.Request) {
	var in projectInput
	if !decode(w, r, &in) {
		return
	}
	fe := fieldErrors{}
	if in.Name == nil {
		fe.add("name", "is required")
	}
	if in.RepoURL == nil {
		fe.add("repo_url", "is required")
	}
	p := &store.Project{BuildCommands: []store.Command{}, BuildOutputPaths: []string{}}
	in.apply(p, fe)
	if fe.write(w) {
		return
	}
	kp, err := keys.Generate("ferry:" + p.Name)
	if err != nil {
		internalError(w, err)
		return
	}
	p.DeployKeyPrivate, p.DeployKeyPublic = kp.Private, kp.Public
	generated := p.WebhookSecret == ""
	if generated {
		p.WebhookSecret = store.NewSecret("")
	}
	if err := s.st.CreateProject(r.Context(), p); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "a project with this name already exists")
			return
		}
		internalError(w, err)
		return
	}
	out := s.toProject(p)
	if generated {
		// Shown once so it can be pasted into GitHub; masked from now on.
		out.WebhookSecret = p.WebhookSecret
	}
	writeJSON(w, http.StatusCreated, out)
}

func (s *Server) handleGetProject(w http.ResponseWriter, r *http.Request) {
	if p, ok := s.project(w, r); ok {
		writeJSON(w, http.StatusOK, s.toProject(p))
	}
}

func (s *Server) handleUpdateProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	var in projectInput
	if !decode(w, r, &in) {
		return
	}
	oldName := p.Name
	fe := fieldErrors{}
	in.apply(p, fe)
	if fe.write(w) {
		return
	}
	if p.Name != oldName {
		busy, err := s.projectBusy(r.Context(), p.ID)
		if err != nil {
			internalError(w, err)
			return
		}
		if busy {
			writeError(w, http.StatusConflict, "cannot rename a project while one of its deployments is queued or running")
			return
		}
	}
	if err := s.st.UpdateProject(r.Context(), p); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "a project with this name already exists")
			return
		}
		internalError(w, err)
		return
	}
	if p.Name != oldName {
		_ = s.mgr.Repos().Remove(oldName) // mirrors are keyed by name and re-creatable
	}
	writeJSON(w, http.StatusOK, s.toProject(p))
}

func (s *Server) handleDeleteProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	busy, err := s.projectBusy(r.Context(), p.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	if busy {
		writeError(w, http.StatusConflict, "cannot delete a project while one of its deployments is queued or running")
		return
	}
	ids, err := s.st.DeploymentIDsForProject(r.Context(), p.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	if err := s.st.DeleteProject(r.Context(), p.ID); err != nil {
		internalError(w, err)
		return
	}
	deploy.RemoveLogs(s.cfg.DataDir, ids)
	_ = s.mgr.Repos().Remove(p.Name)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleRotateDeployKey(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	kp, err := keys.Generate("ferry:" + p.Name)
	if err != nil {
		internalError(w, err)
		return
	}
	p.DeployKeyPrivate, p.DeployKeyPublic = kp.Private, kp.Public
	if err := s.st.UpdateProject(r.Context(), p); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.toProject(p))
}

func (s *Server) handleRotateWebhookSecret(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	p.WebhookSecret = store.NewSecret("")
	if err := s.st.UpdateProject(r.Context(), p); err != nil {
		internalError(w, err)
		return
	}
	out := s.toProject(p)
	out.WebhookSecret = p.WebhookSecret // shown once
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleTestProject(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	m := s.mgr.Repos().Mirror(p.Name, p.RepoURL, p.DeployKeyPrivate)
	if err := m.LsRemote(r.Context()); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleBranches(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	m := s.mgr.Repos().Mirror(p.Name, p.RepoURL, p.DeployKeyPrivate)
	m.Lock()
	err := m.Fetch(r.Context())
	m.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	bs, err := m.Branches(r.Context())
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]map[string]string, 0, len(bs))
	for _, b := range bs {
		out = append(out, map[string]string{"name": b.Name, "commit": b.Commit})
	}
	writeJSON(w, http.StatusOK, map[string]any{"branches": out})
}

func (s *Server) handleCommits(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	limit, ok := intQuery(w, r, "limit", 20, 1, 200)
	if !ok {
		return
	}
	branch := r.URL.Query().Get("branch")
	if branch == "" {
		branch = "HEAD"
	}
	m := s.mgr.Repos().Mirror(p.Name, p.RepoURL, p.DeployKeyPrivate)
	m.Lock()
	err := m.Fetch(r.Context())
	m.Unlock()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}
	cs, err := m.Log(r.Context(), branch, limit)
	if err != nil {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	out := make([]map[string]string, 0, len(cs))
	for _, c := range cs {
		out = append(out, map[string]string{"sha": c.SHA, "author": c.Author, "date": c.Date, "subject": c.Subject})
	}
	writeJSON(w, http.StatusOK, map[string]any{"commits": out})
}
