package server

import (
	"errors"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// maxLogChunk is the most log bytes one GET returns.
const maxLogChunk = 64 << 10

func (s *Server) handleDeploy(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.server(w, r)
	if !ok {
		return
	}
	var in struct {
		Revision        string  `json:"revision"`
		TriggeredBy     *string `json:"triggered_by"`
		FullBuildUpload bool    `json:"full_build_upload"`
	}
	if !decodeOptional(w, r, &in) {
		return
	}
	by := tokenName(r)
	if in.TriggeredBy != nil {
		if msg := validTriggeredBy(*in.TriggeredBy); msg != "" {
			fieldErrors{"triggered_by": msg}.write(w)
			return
		}
		by = *in.TriggeredBy
	}
	if p.Paused {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "project is paused", "reason": p.PausedReason})
		return
	}
	if st := remote.HostKeyState(v.HostKey, v.HostKeySeen); st != remote.HostKeyConfirmed {
		writeError(w, http.StatusConflict, "host key is "+st+": test the server and confirm its fingerprint before deploying")
		return
	}
	d, err := s.mgr.Enqueue(r.Context(), deploy.Request{Server: v, Revision: in.Revision,
		Trigger: deploy.TriggerManual, TriggeredBy: by, Token: tokenName(r),
		FullBuildUpload: in.FullBuildUpload})
	if errors.Is(err, deploy.ErrClosed) {
		writeError(w, http.StatusServiceUnavailable, err.Error())
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": d.ID, "status": d.Status})
}

func (s *Server) handlePreview(w http.ResponseWriter, r *http.Request) {
	p, v, ok := s.server(w, r)
	if !ok {
		return
	}
	q := r.URL.Query()
	fullBuild := false
	if v := q.Get("full_build_upload"); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			fieldErrors{"full_build_upload": "must be true or false"}.write(w)
			return
		}
		fullBuild = b
	}
	plan, err := s.mgr.Preview(r.Context(), p, v, q.Get("revision"), fullBuild)
	if err != nil {
		writeError(w, http.StatusUnprocessableEntity, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"start_revision": plan.StartRevision, "end_revision": plan.EndRevision, "full_upload": plan.FullUpload,
		"uploads": plan.Uploads, "deletes": plan.Deletes, "build_outputs": plan.BuildOutputs,
		"build_pending": plan.BuildPending, "build_uploads": plan.BuildUploads, "build_deletes": plan.BuildDeletes,
		"build_full_upload": plan.BuildFullUpload, "build_full_upload_reason": plan.BuildFullReason,
		"build_manifest_files": plan.BuildManifest,
	})
}

func (s *Server) deployment(w http.ResponseWriter, r *http.Request) (*store.Deployment, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		writeError(w, http.StatusNotFound, "deployment not found")
		return nil, false
	}
	d, err := s.st.GetDeployment(r.Context(), id)
	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusNotFound, "deployment not found")
		return nil, false
	}
	if err != nil {
		internalError(w, err)
		return nil, false
	}
	return d, true
}

func (s *Server) handleCancel(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	err := s.mgr.Cancel(r.Context(), d.ID)
	if errors.Is(err, deploy.ErrFinished) {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusAccepted, map[string]any{"id": d.ID, "cancel_requested": true})
}

func (s *Server) handleListDeployments(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := intQuery(w, r, "limit", 50, 1, 500)
	if !ok {
		return
	}
	f := store.DeploymentFilter{Limit: limit, Status: q.Get("status")}
	if b := q.Get("before"); b != "" {
		n, err := strconv.ParseInt(b, 10, 64)
		if err != nil {
			fieldErrors{"before": "must be a deployment id"}.write(w)
			return
		}
		f.Before = n
	}
	if name := q.Get("project"); name != "" {
		p, err := s.st.GetProject(r.Context(), name)
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusNotFound, "project not found")
			return
		} else if err != nil {
			internalError(w, err)
			return
		}
		f.ProjectID = p.ID
		if sname := q.Get("server"); sname != "" {
			v, err := s.st.GetServer(r.Context(), p.ID, sname)
			if errors.Is(err, store.ErrNotFound) {
				writeError(w, http.StatusNotFound, "server not found")
				return
			} else if err != nil {
				internalError(w, err)
				return
			}
			f.ServerID = v.ID
		}
	} else if q.Get("server") != "" {
		fieldErrors{"server": "needs project too (server names are per project)"}.write(w)
		return
	}
	list, err := s.st.ListDeployments(r.Context(), f)
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]deploymentDTO, 0, len(list))
	for _, d := range list {
		out = append(out, toDeployment(d, false))
	}
	resp := map[string]any{"deployments": out}
	if len(list) == limit {
		resp["next_before"] = list[len(list)-1].ID
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleGetDeployment(w http.ResponseWriter, r *http.Request) {
	if d, ok := s.deployment(w, r); ok {
		writeJSON(w, http.StatusOK, toDeployment(d, true))
	}
}

// handleLog returns a chunk of the log from ?after= and the offset to ask
// for next. A client tails by polling with next until finished is true and
// a poll returns no data.
func (s *Server) handleLog(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	var after int64
	if a := r.URL.Query().Get("after"); a != "" {
		n, err := strconv.ParseInt(a, 10, 64)
		if err != nil || n < 0 {
			fieldErrors{"after": "must be a byte offset >= 0"}.write(w)
			return
		}
		after = n
	}
	data, next, err := deploy.ReadLog(s.cfg.DataDir, d.ID, after, maxLogChunk)
	if err != nil {
		internalError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": string(data), "next": next, "finished": d.Finished()})
}

func (s *Server) handleFiles(w http.ResponseWriter, r *http.Request) {
	d, ok := s.deployment(w, r)
	if !ok {
		return
	}
	files, err := s.st.ListFiles(r.Context(), d.ID)
	if err != nil {
		internalError(w, err)
		return
	}
	out := make([]map[string]string, 0, len(files))
	for _, f := range files {
		out = append(out, map[string]string{"action": f.Action, "path": f.Path})
	}
	writeJSON(w, http.StatusOK, map[string]any{"files": out})
}

// maxTriggeredBy is the longest triggered_by accepted, in characters.
const maxTriggeredBy = 100

// validTriggeredBy returns why v is not acceptable as triggered_by, or "".
// It is stored as given, so it must be printable: no control characters
// that could forge log lines or break a UI.
func validTriggeredBy(v string) string {
	if strings.TrimSpace(v) == "" {
		return "must not be empty (leave it out to use the token name)"
	}
	if !utf8.ValidString(v) || utf8.RuneCountInString(v) > maxTriggeredBy {
		return "must be valid text of at most 100 characters"
	}
	for _, r := range v {
		if !unicode.IsPrint(r) {
			return "must contain printable characters only"
		}
	}
	return ""
}

func intQuery(w http.ResponseWriter, r *http.Request, name string, def, lo, hi int) (int, bool) {
	v := r.URL.Query().Get(name)
	if v == "" {
		return def, true
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < lo || n > hi {
		fieldErrors{name: "must be an integer between " + strconv.Itoa(lo) + " and " + strconv.Itoa(hi)}.write(w)
		return 0, false
	}
	return n, true
}
