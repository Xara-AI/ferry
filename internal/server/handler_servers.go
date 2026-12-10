package server

import (
	"errors"
	"net/http"
	"strings"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/hostkey"
	"github.com/Xara-AI/ferry/internal/keys"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// server loads {p}/{s}, writing a 404 when either is missing.
func (s *Server) server(w http.ResponseWriter, r *http.Request) (*store.Project, *store.Server, bool) {
	p, ok := s.project(w, r)
	if !ok {
		return nil, nil, false
	}
	v, err := s.st.GetServer(r.Context(), p.ID, r.PathValue("s"))
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "server not found")
		return nil, nil, false
	}
	if err != nil {
		internalError(w, err)
		return nil, nil, false
	}
	return p, v, true
}

func (s *Server) serverBusy(id int64) bool {
	running, queued := s.mgr.ServerState(id)
	return running != 0 || len(queued) > 0
}

func (s *Server) handleListServers(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	list, err := s.st.ListServers(r.Context(), p.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]serverDTO, 0, len(list))
	for _, v := range list {
		out = append(out, s.toServer(p.Name, v))
	}
	writeJSON(w, http.StatusOK, map[string]any{"servers": out})
}

type serverInput struct {
	Name             *string       `json:"name"`
	Host             *string       `json:"host"`
	Port             *int          `json:"port"`
	User             *string       `json:"user"`
	RemotePath       *string       `json:"remote_path"`
	Branch           *string       `json:"branch"`
	AutoDeploy       *bool         `json:"auto_deploy"`
	Subdirectory     *string       `json:"subdirectory"`
	ExcludePatterns  *[]string     `json:"exclude_patterns"`
	BeforeCommands   *[]commandDTO `json:"before_commands"`
	AfterCommands    *[]commandDTO `json:"after_commands"`
	CurrentRevision  *string       `json:"current_revision"`
	TransferStrategy *string       `json:"transfer_strategy"`
	TransferMode     *string       `json:"transfer_mode"`
	Locale           *string       `json:"locale"`
}

// apply validates in and writes it onto v. Changing host or port forgets
// the confirmed host key: it belongs to the old address.
func (in serverInput) apply(v *store.Server, fe fieldErrors) {
	if in.Name != nil {
		validName(fe, "name", *in.Name)
		v.Name = *in.Name
	}
	if in.Host != nil {
		h := strings.TrimSpace(*in.Host)
		if h == "" || strings.ContainsAny(h, " /@") || strings.HasPrefix(h, "-") {
			fe.add("host", "must be a host name or IP address")
		}
		if h != v.Host {
			v.HostKey, v.HostKeySeen = "", ""
		}
		v.Host = h
	}
	if in.Port != nil {
		if *in.Port < 1 || *in.Port > 65535 {
			fe.add("port", "must be between 1 and 65535")
		}
		if *in.Port != v.Port {
			v.HostKey, v.HostKeySeen = "", ""
		}
		v.Port = *in.Port
	}
	if in.User != nil {
		if strings.TrimSpace(*in.User) == "" || strings.ContainsAny(*in.User, " @") {
			fe.add("user", "must be an SSH user name")
		}
		v.User = strings.TrimSpace(*in.User)
	}
	if in.RemotePath != nil {
		if strings.TrimSpace(*in.RemotePath) == "" {
			fe.add("remote_path", "is required (relative to the login's home, or absolute)")
		}
		v.RemotePath = strings.TrimSpace(*in.RemotePath)
	}
	if in.Branch != nil {
		if strings.TrimSpace(*in.Branch) == "" || strings.HasPrefix(*in.Branch, "-") {
			fe.add("branch", "must be a branch name")
		}
		v.Branch = strings.TrimSpace(*in.Branch)
	}
	if in.AutoDeploy != nil {
		v.AutoDeploy = *in.AutoDeploy
	}
	if in.Subdirectory != nil {
		sub := strings.Trim(strings.TrimSpace(*in.Subdirectory), "/")
		if sub == ".." || strings.HasPrefix(sub, "../") || strings.Contains(sub, "/../") {
			fe.add("subdirectory", "must be a directory inside the repository")
		}
		v.Subdirectory = sub
	}
	if in.ExcludePatterns != nil {
		validExcludes(fe, *in.ExcludePatterns)
		v.ExcludePatterns = *in.ExcludePatterns
	}
	if in.BeforeCommands != nil {
		v.BeforeCommands = fromCommands("before_commands", *in.BeforeCommands, fe)
	}
	if in.AfterCommands != nil {
		v.AfterCommands = fromCommands("after_commands", *in.AfterCommands, fe)
	}
	if in.CurrentRevision != nil {
		rev := strings.ToLower(strings.TrimSpace(*in.CurrentRevision))
		if rev != "" && !revisionRe.MatchString(rev) {
			fe.add("current_revision", "must be a commit sha (or empty for a full upload on the next deploy)")
		}
		v.CurrentRevision = rev
	}
	if in.TransferStrategy != nil {
		if *in.TransferStrategy != store.TransferIncremental {
			fe.add("transfer_strategy", "only \"incremental\" is supported")
		}
		v.TransferStrategy = *in.TransferStrategy
	}
	if in.TransferMode != nil {
		switch *in.TransferMode {
		case store.TransferModeAuto, store.TransferModeFiles, store.TransferModeArchive:
		default:
			fe.add("transfer_mode", "must be auto, files or archive")
		}
		v.TransferMode = *in.TransferMode
	}
	if in.Locale != nil {
		if strings.ContainsAny(*in.Locale, "'\"$`;\n ") {
			fe.add("locale", "must be a locale name such as C.UTF-8, or empty to not set one")
		}
		v.Locale = *in.Locale
	}
}

func (s *Server) handleCreateServer(w http.ResponseWriter, r *http.Request) {
	p, ok := s.project(w, r)
	if !ok {
		return
	}
	var in serverInput
	if !decode(w, r, &in) {
		return
	}
	fe := fieldErrors{}
	for field, present := range map[string]bool{"name": in.Name != nil, "host": in.Host != nil, "user": in.User != nil,
		"remote_path": in.RemotePath != nil, "branch": in.Branch != nil} {
		if !present {
			fe.add(field, "is required")
		}
	}
	v := &store.Server{ProjectID: p.ID, Port: 22, Locale: store.DefaultLocale, TransferStrategy: store.TransferIncremental,
		TransferMode:    store.TransferModeAuto,
		ExcludePatterns: []string{}, BeforeCommands: []store.Command{}, AfterCommands: []store.Command{}}
	in.apply(v, fe)
	if fe.write(w) {
		return
	}
	kp, err := keys.Generate("ferry:" + p.Name + "/" + v.Name)
	if err != nil {
		internalError(w, err)
		return
	}
	v.SSHKeyPrivate, v.SSHKeyPublic = kp.Private, kp.Public
	if err := s.st.CreateServer(r.Context(), v); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "this project already has a server with this name")
			return
		}
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, s.toServer(p.Name, v))
}

func (s *Server) handleGetServer(w http.ResponseWriter, r *http.Request) {
	if p, v, ok := s.server(w, r); ok {
		writeJSON(w, http.StatusOK, s.toServer(p.Name, v))
	}
}

func (s *Server) handleUpdateServer(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.server(w, r)
	if !ok {
		return
	}
	var in serverInput
	if !decode(w, r, &in) {
		return
	}
	fe := fieldErrors{}
	before := *v
	in.apply(v, fe)
	if fe.write(w) {
		return
	}
	if err := s.st.UpdateServer(r.Context(), v); err != nil {
		if errors.Is(err, store.ErrConflict) {
			writeError(w, http.StatusConflict, "this project already has a server with this name")
			return
		}
		internalError(w, err)
		return
	}
	// Setting current_revision re-baselines the server, and a new target
	// or root makes the build manifest describe some other place: either
	// way the next deploy uploads every build output.
	if in.CurrentRevision != nil || v.Host != before.Host || v.Port != before.Port || v.User != before.User ||
		v.RemotePath != before.RemotePath || v.Subdirectory != before.Subdirectory {
		if err := s.st.DeleteBuildManifest(r.Context(), v.ID); err != nil {
			internalError(w, err)
			return
		}
	}
	writeJSON(w, http.StatusOK, s.toServer(p.Name, v))
}

func (s *Server) handleDeleteServer(w http.ResponseWriter, r *http.Request) {
	_, v, ok := s.server(w, r)
	if !ok {
		return
	}
	if s.serverBusy(v.ID) {
		writeError(w, http.StatusConflict, "cannot delete a server while a deployment to it is queued or running")
		return
	}
	ids, err := s.st.DeploymentIDsForServer(r.Context(), v.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	if err := s.st.DeleteServer(r.Context(), v.ID); err != nil {
		internalError(w, err)
		return
	}
	deploy.RemoveLogs(s.cfg.DataDir, ids)
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleTestServer(w http.ResponseWriter, r *http.Request) {
	_, v, ok := s.server(w, r)
	if !ok {
		return
	}
	res, err := hostkey.Test(r.Context(), s.st, v)
	if err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": false, "error": err.Error()})
		return
	}
	out := map[string]any{
		"ok":                 res.Authenticated && res.RemotePathExists,
		"host_key_state":     res.State,
		"host_key":           res.HostKey,
		"fingerprint":        res.Fingerprint,
		"authenticated":      res.Authenticated,
		"auth_error":         res.AuthError,
		"remote_path_exists": res.RemotePathExists,
		"remote_path_error":  res.RemotePathError,
	}
	switch res.State {
	case remote.HostKeyPending:
		out["next"] = "verify this fingerprint out of band, confirm it, then test again to check login"
	case remote.HostKeyChanged:
		out["next"] = "the server's host key changed: deploys are blocked until you verify and confirm the new fingerprint"
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleConfirmHostKey(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.server(w, r)
	if !ok {
		return
	}
	var in struct {
		Fingerprint string `json:"fingerprint"`
	}
	if !decode(w, r, &in) {
		return
	}
	if !strings.HasPrefix(in.Fingerprint, "SHA256:") {
		fieldErrors{"fingerprint": "must be the SHA256:... fingerprint the connection test reported"}.write(w)
		return
	}
	err := hostkey.Confirm(r.Context(), s.st, v, in.Fingerprint)
	switch {
	case errors.Is(err, hostkey.ErrNothingToConfirm), errors.Is(err, hostkey.ErrFingerprintMismatch):
		writeError(w, http.StatusConflict, err.Error())
		return
	case err != nil:
		internalError(w, err)
		return
	}
	v, err = s.st.GetServerByID(r.Context(), v.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.toServer(p.Name, v))
}

func (s *Server) handleRotateSSHKey(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.server(w, r)
	if !ok {
		return
	}
	if s.serverBusy(v.ID) {
		writeError(w, http.StatusConflict, "cannot rotate the key while a deployment to this server is queued or running")
		return
	}
	kp, err := keys.Generate("ferry:" + p.Name + "/" + v.Name)
	if err != nil {
		internalError(w, err)
		return
	}
	v.SSHKeyPrivate, v.SSHKeyPublic = kp.Private, kp.Public
	if err := s.st.UpdateServer(r.Context(), v); err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, s.toServer(p.Name, v))
}
