package server

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	"github.com/Xara-AI/ferry/internal/deploy"
	"github.com/Xara-AI/ferry/internal/remote"
	"github.com/Xara-AI/ferry/internal/store"
)

// maxHookBody matches GitHub's 25 MB payload cap.
const maxHookBody = 25 << 20

// VerifySignature checks a GitHub X-Hub-Signature-256 header
// ("sha256=<hex>") against body and secret in constant time.
func VerifySignature(secret string, body []byte, header string) bool {
	hexSig, ok := strings.CutPrefix(header, "sha256=")
	if !ok || secret == "" {
		return false
	}
	got, err := hex.DecodeString(hexSig)
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write(body)
	return hmac.Equal(got, mac.Sum(nil))
}

// handleGitHubHook deploys every auto-deploy server tracking the pushed
// branch, at exactly the pushed commit. Authenticated by HMAC, not tokens.
func (s *Server) handleGitHubHook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxHookBody+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "could not read body")
		return
	}
	if len(body) > maxHookBody {
		writeError(w, http.StatusRequestEntityTooLarge, "payload too large")
		return
	}
	p, err := s.st.GetProject(r.Context(), r.PathValue("p"))
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		internalError(w, err)
		return
	}
	// Same answer for an unknown project and a bad signature: do not let
	// unauthenticated callers probe project names.
	if p == nil || !VerifySignature(p.WebhookSecret, body, r.Header.Get("X-Hub-Signature-256")) {
		writeError(w, http.StatusUnauthorized, "invalid signature")
		return
	}

	switch event := r.Header.Get("X-GitHub-Event"); event {
	case "ping":
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "pong"})
		return
	case "push":
	default:
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "ignored event " + event})
		return
	}

	if p.Paused {
		// 200, not an error: the operator paused on purpose, and a non-2xx
		// would only make GitHub show a failed delivery.
		s.logger.Info("github push ignored: project paused", "project", p.Name)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "paused": true, "reason": p.PausedReason,
			"deployments": []int64{}})
		return
	}

	var push struct {
		Ref     string `json:"ref"`
		After   string `json:"after"`
		Deleted bool   `json:"deleted"`
		Pusher  struct {
			Name string `json:"name"`
		} `json:"pusher"`
	}
	if err := json.Unmarshal(body, &push); err != nil {
		writeError(w, http.StatusBadRequest, "invalid push payload")
		return
	}
	branch, isBranch := strings.CutPrefix(push.Ref, "refs/heads/")
	if !isBranch || push.Deleted || !revisionRe.MatchString(push.After) {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "message": "not a branch push, nothing to deploy", "deployments": []int64{}})
		return
	}

	servers, err := s.st.ListAutoDeployServers(r.Context(), p.ID, branch)
	if err != nil {
		internalError(w, err)
		return
	}
	by := "github"
	if push.Pusher.Name != "" {
		by = "github:" + push.Pusher.Name
	}
	ids := []int64{}
	skipped := map[string]string{}
	for _, v := range servers {
		if st := remote.HostKeyState(v.HostKey, v.HostKeySeen); st != remote.HostKeyConfirmed {
			skipped[v.Name] = "host key is " + st
			continue
		}
		d, err := s.mgr.Enqueue(r.Context(), deploy.Request{Server: v, Revision: push.After,
			Trigger: deploy.TriggerWebhook, TriggeredBy: by})
		if err != nil {
			skipped[v.Name] = err.Error()
			continue
		}
		ids = append(ids, d.ID)
	}
	s.logger.Info("github push", "project", p.Name, "branch", branch, "deployments", len(ids), "skipped", len(skipped))
	writeJSON(w, http.StatusAccepted, map[string]any{"ok": true, "deployments": ids, "skipped": skipped})
}
