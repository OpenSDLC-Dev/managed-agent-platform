package api

import (
	"context"
	"net/http"
	"net/url"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

const (
	consoleProxyPath     = "/api/organizations/{org}/proxy/v1/{resource...}"
	consoleProxyRootPath = "/api/organizations/{org}/proxy/v1"
)

// serveConsoleProxy reuses the authenticated dispatcher, not the bare mux. The
// cookie's context may enter its management arm only; it is never a worker key.
func (s *server) serveConsoleProxy(mux *http.ServeMux) http.HandlerFunc {
	next := dispatchAuth(s.pool, mux)
	return func(w http.ResponseWriter, r *http.Request) {
		if _, err := requireCookieSession(r); err != nil {
			writeError(w, r, err)
			return
		}
		parts := strings.Split(r.URL.EscapedPath(), "/")
		if !privateCookiePath(r) || len(parts) < 6 {
			writeError(w, r, errNotFound("Not found"))
			return
		}
		for i, want := range [...]string{"", "api", "organizations", r.PathValue("org"), "proxy", "v1"} {
			if value, _ := url.PathUnescape(parts[i]); value != want {
				writeError(w, r, errNotFound("Not found"))
				return
			}
		}
		if err := consoleOrganization(r); err != nil {
			writeError(w, r, err)
			return
		}
		target := "/" + strings.Join(parts[5:], "/")
		forwarded := r.Clone(r.Context())
		forwarded.URL.Path, _ = url.PathUnescape(target)
		forwarded.URL.RawPath = target
		forwarded.RequestURI = forwarded.URL.RequestURI()
		if !consoleResourcePath(target, managedWorkRoute(mux, forwarded)) {
			writeError(w, r, errNotFound("Not found"))
			return
		}
		decoded := forwarded.URL.Path
		allowed := func(session login.Session) bool {
			return consoleResourceAllowed(session.WorkspaceRole, r.Method, decoded)
		}
		session, _ := cookieSessionFrom(r.Context())
		if !allowed(session) {
			writeError(w, r, errForbidden("this workspace role cannot use this Console resource"))
			return
		}
		ctx, stop := s.login.WatchAuthority(w, r, allowed)
		defer stop()
		if !consoleResourceAllowed(workspace.LimitedDeveloper, r.Method, decoded) {
			ctx = context.WithValue(ctx, writeRoleKey{}, workspace.Developer)
		}
		forwarded = forwarded.WithContext(ctx)
		forwarded.Header.Del("x-api-key")
		forwarded.Header.Del("Authorization")
		if s.verifier != nil && s.verifier.AssertionHeader() != "" {
			forwarded.Header.Del(s.verifier.AssertionHeader())
		}

		next.ServeHTTP(&consoleProxyWriter{ResponseWriter: w, prefix: "/" + strings.Join(parts[1:5], "/"), host: r.Host}, forwarded)
	}
}

func consoleResourceAllowed(role workspace.Role, method, resourcePath string) bool {
	if role != workspace.LimitedDeveloper {
		return role.CanUseResources()
	}
	if isWorkPath(resourcePath) {
		return false
	}
	family, rest, _ := strings.Cut(strings.TrimPrefix(resourcePath, "/v1/"), "/")
	switch family {
	case "sessions", "memory_stores", "dreams", "deployments", "deployment_runs":
		return false
	case "files":
		return method != http.MethodDelete && !strings.HasSuffix(rest, "/content")
	}
	return true
}

// consoleResourcePath bounds both dispatch and redirect rewriting to management
// families. Decode segments individually, as ServeMux does: encoded literals
// work, while encoded separators and cleaning redirects cannot change lanes.
func consoleResourcePath(escaped string, allowWork bool) bool {
	parts := strings.Split(escaped, "/")
	if len(parts) < 3 || parts[0] != "" {
		return false
	}
	for i := 1; i < len(parts); i++ {
		value, err := url.PathUnescape(parts[i])
		if err != nil || value == "" || value == "." || value == ".." || strings.Contains(value, "/") {
			return false
		}
		parts[i] = value
	}
	if parts[1] != "v1" || !allowWork && isWorkPath(strings.Join(parts, "/")) {
		return false
	}
	switch parts[2] {
	case "agents", "environments", "sessions", "deployments", "deployment_runs", "vaults", "skills", "files", "memory_stores", "dreams":
		return true
	}
	return false
}

// Headers and bytes otherwise pass through unchanged, except private cache policy.
// Unwrap and Flush retain
// the real connection's streaming/cancellation behavior, without buffering SSE.
type consoleProxyWriter struct {
	http.ResponseWriter
	prefix, host string
	wrote        bool
}

func (w *consoleProxyWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *consoleProxyWriter) WriteHeader(status int) {
	if w.wrote {
		return
	}
	w.wrote = true
	// Always override downstream storage policies, including blob metadata.
	// Keep the event stream's instruction to leave the frames intact.
	cache := "no-store, private"
	if status == http.StatusOK && w.Header().Get("Cache-Control") == eventStreamCacheControl {
		cache += ", no-transform"
	}
	w.Header().Set("Cache-Control", cache)
	if status >= 300 && status < 400 {
		u, err := url.Parse(w.Header().Get("Location"))
		if err == nil && u.User == nil && u.Opaque == "" && consoleResourcePath(u.EscapedPath(), false) &&
			(u.Host == "" && u.Scheme == "" || u.Host == w.host && (u.Scheme == "" || u.Scheme == "http" || u.Scheme == "https")) {
			escaped := w.prefix + u.EscapedPath()
			u.Path, _ = url.PathUnescape(escaped)
			u.RawPath = escaped
			w.Header().Set("Location", u.String())
		}
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *consoleProxyWriter) Write(b []byte) (int, error) {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(b)
}

func (w *consoleProxyWriter) Flush() {
	if !w.wrote {
		w.WriteHeader(http.StatusOK)
	}
	_ = http.NewResponseController(w.ResponseWriter).Flush()
}
