package server

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/Xara-AI/ferry/internal/store"
)

type ctxKey int

const tokenKey ctxKey = 0

var scopeRank = map[string]int{store.ScopeRead: 1, store.ScopeOperate: 2, store.ScopeAdmin: 3}

// withScope requires a bearer token whose scope is at least scope.
func (s *Server) withScope(scope string, next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		raw, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
		if !ok || strings.TrimSpace(raw) == "" {
			writeError(w, http.StatusUnauthorized, "missing bearer token")
			return
		}
		tok, err := s.st.LookupToken(r.Context(), store.HashToken(strings.TrimSpace(raw)))
		if errors.Is(err, store.ErrNotFound) {
			writeError(w, http.StatusUnauthorized, "invalid bearer token")
			return
		}
		if err != nil {
			internalError(w, err)
			return
		}
		if scopeRank[tok.Scope] < scopeRank[scope] {
			writeError(w, http.StatusForbidden, "token scope "+tok.Scope+" cannot do this, needs "+scope)
			return
		}
		next(w, r.WithContext(context.WithValue(r.Context(), tokenKey, tok)))
	}
}

func tokenName(r *http.Request) string {
	if tok, ok := r.Context().Value(tokenKey).(*store.Token); ok {
		return tok.Name
	}
	return ""
}

// withLogging logs one structured line per request. It never logs headers
// or bodies (tokens, secrets).
func (s *Server) withLogging(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		defer func() {
			if v := recover(); v != nil {
				s.logger.Error("http panic", "method", r.Method, "path", r.URL.Path, "panic", v)
				if !rec.wrote {
					writeError(rec, http.StatusInternalServerError, "internal error")
				}
			}
			s.logger.Info("http request",
				"method", r.Method, "path", r.URL.Path, "status", rec.status,
				"duration_ms", time.Since(start).Milliseconds())
		}()
		next.ServeHTTP(rec, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	wrote  bool
}

func (r *statusRecorder) WriteHeader(code int) {
	r.status, r.wrote = code, true
	r.ResponseWriter.WriteHeader(code)
}

func (r *statusRecorder) Write(b []byte) (int, error) {
	r.wrote = true
	return r.ResponseWriter.Write(b)
}
