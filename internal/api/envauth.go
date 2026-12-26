package api

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"path"
	"strings"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

type environmentCredential struct {
	id                    string
	kind                  domain.EnvironmentKind
	workspaceID, publicID string
}

// authenticateEnvironmentKey resolves a Bearer token to the environment it is
// scoped to and that environment's kind, or "" if the key is unknown, revoked,
// or expired. revoked reports the one of those three the lanes may answer in
// its own words, which lookupEnvironmentKey decides. Expired and unknown take
// the same branch on purpose: the caller turns them into one 401 with one
// message, so a probing client learns nothing about which of them it hit. A
// key that is both revoked and expired is revoked: a revocation is permanent
// and the operator's own act, so a revoked key answers one sentence for the
// rest of its life rather than changing its answer on the day its expiry
// passes. A key minted before keys carried expiries has a NULL expires_at and
// never expires.
//
// The kind rides the same lookup because every lane gates on it, and a second
// query on every poll would be its price. A key dies with its environment (ON
// DELETE CASCADE) and a kind never changes (updateEnvironment), so the join
// drops no live key and the kind cannot go stale within a request.
func authenticateEnvironmentKey(ctx context.Context, pool *pgxpool.Pool, key string) (environmentCredential, bool, error) {
	var keyScope environmentCredential
	var revoked, expired bool
	err := pool.QueryRow(ctx,
		`SELECT k.environment_id, e.kind, w.id, w.public_id, k.revoked_at IS NOT NULL,
		        k.expires_at IS NOT NULL AND k.expires_at <= now()
		   FROM environment_keys k
		   JOIN environments e ON e.id = k.environment_id AND (e.org_id,e.workspace_id)=(k.org_id,k.workspace_id)
		   JOIN workspaces w ON (w.org_id,w.id)=(k.org_id,k.workspace_id) AND w.archived_at IS NULL
		  WHERE k.key_hash = $1`,
		apikey.Hash(key)).Scan(&keyScope.id, &keyScope.kind, &keyScope.workspaceID, &keyScope.publicID, &revoked, &expired)
	switch {
	case err == pgx.ErrNoRows:
		return environmentCredential{}, false, nil
	case err != nil:
		return environmentCredential{}, false, err
	case revoked:
		return environmentCredential{}, true, nil
	case expired:
		return environmentCredential{}, false, nil
	}
	return keyScope, false, nil
}

// errRevokedEnvironmentKey is the 401 a revoked environment key gets, in the
// reference's words: recorded on the work poll (2026-09-19 custom-mixed-tools,
// custom-order-followup and self-hosted-docker `worker-network.json` idx 169,
// 51 and 63), on a skill version's content (2026-09-05 batch1 idx 84
// `rec82.envkey.dead-key-verify.t4-builtin`, batch2 idx 64
// `rec83.control.revoked-key-A.content`) and on GET /v1/models, a route
// outside every environment-key lane (2026-09-19 custom-mixed-tools,
// custom-order-followup and self-hosted-latest-cli `worker-network.json` idx
// 170, 52 and 61). lookupEnvironmentKey returns it to every lane that reads an
// environment key, the management lane included (answerEnvironmentKey); where
// it is answered and where it is not is docs/DIVERGENCES.md's *Environment key
// revocation and expiry*. The September captures had no request ID. The October 31
// work list and poll captures include it in both the header and the body.
var errRevokedEnvironmentKey = errAuth("OAuth access token has been revoked.")

// bearerToken extracts a non-empty Authorization: Bearer token. ok reports
// whether the header used the Bearer scheme at all — the dual-auth dispatcher
// keys the scheme off this, so a request with no Bearer header falls through to
// management auth rather than being rejected.
func bearerToken(r *http.Request) (token string, ok bool) {
	return strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
}

// lookupEnvironmentKey resolves token as an environment key for every lane
// that reads one: the live key's environment and kind, or "" for a key that is
// expired, unknown, or revoked without being one this platform minted. A
// revoked key that carries the mint prefix (environmentKeySecretPrefix) is
// errRevokedEnvironmentKey, the one place that answer is chosen; why the
// prefix decides it is docs/DIVERGENCES.md's *Environment key revocation and
// expiry*. Any other error is a failed lookup, the lane's to answer.
func lookupEnvironmentKey(r *http.Request, router *http.ServeMux, pool *pgxpool.Pool, token string) (environmentCredential, error) {
	keyScope, revoked, err := authenticateEnvironmentKey(r.Context(), pool, token)
	switch {
	case err != nil:
		return environmentCredential{}, err
	case revoked && strings.HasPrefix(token, environmentKeySecretPrefix):
		// Revocation ends authentication before the poll handler's noStore
		// wrapper runs. Only the list also carries the recorded retry hint.
		if r.Method == http.MethodGet {
			switch servedPattern(router, r) {
			case "GET /v1/environments/{id}/work":
				return environmentCredential{}, &apiErrorWithHeaders{err: errRevokedEnvironmentKey,
					headers: map[string]string{"Cache-Control": "no-store", "x-should-retry": "false"}}
			case "GET /v1/environments/{id}/work/poll":
				return environmentCredential{}, &apiErrorWithHeaders{err: errRevokedEnvironmentKey,
					headers: map[string]string{"Cache-Control": "no-store"}}
			}
		}
		return environmentCredential{}, errRevokedEnvironmentKey
	}
	return keyScope, nil
}

// resolveEnvironmentKey authenticates a request's Authorization: Bearer
// environment key, returning the environment it is scoped to and its kind. On a
// missing/empty header or a key that is not live it writes the wire auth error
// — a revoked key's own (lookupEnvironmentKey), or the one every other dead
// key shares — and returns ok=false. Every environment-key middleware shares
// it so the Bearer-resolution rules live in one place. Unlike the management
// lane it looks up any Bearer, prefixed or not, since a grandfathered key is
// still a worker's credential here; and a failed lookup is the 500 an outage
// is on every authenticating lane.
func resolveEnvironmentKey(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, router *http.ServeMux) (environmentCredential, bool) {
	token, hasBearer := bearerToken(r)
	if !hasBearer || token == "" {
		writeError(w, r, errAuth("missing Authorization: Bearer environment key"))
		return environmentCredential{}, false
	}
	keyScope, err := lookupEnvironmentKey(r, router, pool, token)
	switch {
	case err != nil:
		// The revoked 401, or an outage's 500.
		writeError(w, r, err)
		return environmentCredential{}, false
	case keyScope.id == "":
		// `x-should-retry: false`, as the reference marks the Bearer it does
		// not take on its work and skill routes (2026-09-02 batch2
		// `work.list.via-console-org-auth`, `work.poll.via-console-org-auth`;
		// 2026-09-03 batch2 `envkey.dead-key-verify`; #842).
		writeError(w, r, noRetry(invalidWorkerBearer(w, r, router, "invalid environment key")))
		return environmentCredential{}, false
	}
	if !workspace.Matches(r.Header.Values("anthropic-workspace-id"), keyScope.publicID) {
		writeError(w, r, errForbidden("workspace is not served by this platform"))
		return environmentCredential{}, false
	}
	markVerified(r.Context())
	return keyScope, true
}

// answerEnvironmentKey is the management lane's answer to an environment key
// presented there as a Bearer, with neither a management key nor a human
// credential beside it (dispatchManagementAuth), and reports whether it wrote
// one. Two things differ from the key lanes, deliberately:
//
//   - The lane looks a key up only when the Bearer carries the prefix every key
//     this platform mints does (environmentKeySecretPrefix), so a management
//     key's request — served before this is asked — and any other Bearer cost
//     no query. A grandfathered pre-0021 key is therefore not recognised here
//     and keeps the missing-key 401.
//   - A failed lookup is not this request's 500. Nothing authenticated it, so
//     the lane fails closed with the missing-key 401 it would give anyway, and
//     the operator's log gets the failure (lookupFailureLevel).
//
// A revoked key gets its own 401 on every route the lane serves
// (lookupEnvironmentKey). A live key gets the reference's recorded refusal on
// the routes it was recorded on (environmentKeyRefusals), read as the router
// reads the request: by the pattern it would serve, and only for a path it
// would serve rather than redirect. Everywhere else, and for an expired or
// unknown key, the lane answers as it always has, so an unauthenticated caller
// learns nothing about SSO or about which dead state a key is in.
func answerEnvironmentKey(w http.ResponseWriter, r *http.Request, pool *pgxpool.Pool, router *http.ServeMux) bool {
	token, ok := bearerToken(r)
	if !ok || !strings.HasPrefix(token, environmentKeySecretPrefix) {
		return false
	}
	keyScope, err := lookupEnvironmentKey(r, router, pool, token)
	switch {
	case errors.Is(err, errRevokedEnvironmentKey):
		writeError(w, r, err)
		return true
	case err != nil:
		slog.Log(r.Context(), lookupFailureLevel(err), "management lane: environment key lookup failed; answering as for no key",
			"request_id", requestIDFrom(r.Context()), "err", err)
		return false
	case keyScope.id == "":
		return false
	}
	pattern := servedPattern(router, r)
	refusal := environmentKeyRefusals[pattern]
	if refusal == nil {
		return false
	}
	markVerified(r.Context())
	slog.InfoContext(r.Context(), "management route refused: environment key",
		"request_id", requestIDFrom(r.Context()), "environment_id", keyScope.id, "route", pattern)
	writeError(w, r, refusal)
	return true
}

// lookupFailureLevel is how loudly a failed management-lane lookup is logged.
// The request it served was not authenticated, so a context ended by the
// client going away is Debug: anyone could otherwise drive the Warn volume by
// hanging up. Anything else — the database unreachable, say — is the
// operator's to see, at Warn.
func lookupFailureLevel(err error) slog.Level {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return slog.LevelDebug
	}
	return slog.LevelWarn
}

// The recorded heartbeat Bearer was redacted. Keep the existing retry
// policy of each credential family and the distinct revoked-key refusal.
func invalidWorkerBearer(w http.ResponseWriter, r *http.Request, router *http.ServeMux, fallback string) error {
	if r.Method == http.MethodPost && servedPattern(router, r) == "POST /v1/environments/{id}/work/{work_id}/heartbeat" {
		w.Header().Set("Cache-Control", "no-store")
		return errAuth("Invalid bearer token")
	}
	return errAuth(fallback)
}

// Authentication runs before ServeMux sets r.Pattern. Handler also names the
// target of a path-cleaning redirect, which must not get that route's refusal.
func servedPattern(router *http.ServeMux, r *http.Request) string {
	if p := r.URL.EscapedPath(); p != canonicalPath(p) {
		return ""
	}
	_, pattern := router.Handler(r)
	return pattern
}

// canonicalPath is p as ServeMux cleans it before routing (net/http's
// cleanPath): dot segments resolved, repeated slashes collapsed, a trailing
// slash kept. A path that differs from it is one the router redirects.
func canonicalPath(p string) string {
	if p == "" {
		return "/"
	}
	if p[0] != '/' {
		p = "/" + p
	}
	np := path.Clean(p)
	if p[len(p)-1] == '/' && np != "/" {
		np += "/"
	}
	return np
}

// skillsScopeRefusal is the reference's 403 for a live environment key on the
// skill collection and a skill's own read, the routes whose OAuth scope its key
// does not carry (2026-09-03 batch2 idx 4 `envkey.skills.collection-list` and
// idx 2 `envkey.skills.get-anthropic`, 2026-09-04 batch2 idx 146
// `rec81.envkey.skills.get.custom`, 2026-09-05 batch1 idx 51
// `rec82.skills.list.envkey`). Environment keys have fixed per-route grants. These names
// reproduce the reference's refusal (#550).
const skillsScopeRefusal = "OAuth token does not meet scope requirement any_of(org:skills, user:developer, user:managed_agents, user:skills, workspace:developer, workspace:skills)"

// environmentKeyRefusals is the reference's answer to a live environment key
// on a management route, for each route it was recorded on, keyed by the
// pattern server.go registers that route under. answerEnvironmentKey asks the
// router which pattern a request reaches (ServeMux.Handler) rather than
// matching paths of its own, so the table reads the request exactly as the
// router does: a HEAD, which the router serves through a GET registration,
// and a percent-encoded spelling it decodes (/v1/%61gents) take the route's
// refusal as they would take its handler. The refusal cannot sit on the
// registration itself, since every lane answers before the router runs
// (dispatchAuth), and a handler would run only after the lane had answered.
//
// An unrecorded route keeps this platform's answer: the reference's refusals
// differ route by route — a 401 on the agents list, a 403 naming the route's
// scopes on the skills — so nothing says which a third route takes.
//
// The skills' 403s carry `x-should-retry: false`, as every recording of them
// does; the agents list's 401 was recorded without it (#842).
var environmentKeyRefusals = map[string]error{
	// 2026-09-03 batch2 idx 5 `envkey.agents.list-should-refuse`.
	"GET /v1/agents":      errAuth("Authentication failed"),
	"GET /v1/skills":      noRetry(errForbidden(skillsScopeRefusal)),
	"GET /v1/skills/{id}": noRetry(errForbidden(skillsScopeRefusal)),
}

// withEnvironmentKey records what an environment key resolved to: its
// environment, and that environment's kind beside it.
func withEnvironmentKey(ctx context.Context, envID string, kind domain.EnvironmentKind) context.Context {
	return context.WithValue(context.WithValue(ctx, ctxKeyEnvironment, envID), ctxKeyEnvironmentKind, kind)
}

// errNotSelfHostedKey is the one refusal a key on an environment that is not
// self_hosted gets on the session lane. Since #820 the console issues a key on
// a cloud environment, as the reference does, and that environment's work is
// the platform executor's: the key has no worker to serve, so it must not read
// the environment's sessions, post to them — a tool confirmation the executor
// would act on included — stream their events, or download the files they
// mount. A 404, as the work listing answers such a key, with a message of ours;
// it is answered before any session is looked up, so it says nothing about
// one. The file content download refuses the same key with the same status in
// the reference's recorded words instead (requireSelfHostedEnvironmentKey).
// The skill reads are not refused: they are workspace-global, and the
// reference was recorded serving them to a cloud environment's key.
func errNotSelfHostedKey(envID string) error {
	return errNotFound("environment %s is not a self_hosted environment; only a self_hosted environment's key reaches its sessions and the files they mount", envID)
}

// requireEnvironmentKey authenticates the environment-key arm of work routes.
// The resolved environment is stored in the request context. Handlers check it
// matches the path's {id}, so a key scoped to one environment cannot drive
// another's queue. A key of any kind is admitted, because the work API answers
// a cloud environment's key route by route, as the reference was recorded
// answering it (pollWork, listWork, statsWork read the kind from the context).
// It is the skill reads' environment-key lane too, where a cloud key is
// served, as recorded (2026-09-05 batch2 idx 57, 59, 62).
func requireEnvironmentKey(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyScope, ok := resolveEnvironmentKey(w, r, pool, next)
		if !ok {
			return
		}
		next.ServeHTTP(w, r.WithContext(withEnvironmentKey(workspace.WithID(r.Context(), keyScope.workspaceID), keyScope.id, keyScope.kind)))
	})
}

// requireSelfHostedEnvironmentKey is the environment-key lane of the file
// content download: requireEnvironmentKey, refusing a key whose environment is
// not self_hosted before any file is looked up. The refusal is the reference's
// bare "Not found" (2026-09-03 batch2 `envkey.files.content-original`,
// `envkey.files.content-session-copy`; #540), the words and the
// `x-should-retry: false` every other 404 on this lane takes (downloadFile;
// #842), so it says nothing about the file either. Which reason fired is the
// operator's, in the log.
func requireSelfHostedEnvironmentKey(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyScope, ok := resolveEnvironmentKey(w, r, pool, next)
		if !ok {
			return
		}
		if keyScope.kind != domain.EnvSelfHosted {
			slog.InfoContext(r.Context(), "file download refused: environment key is not self_hosted",
				"request_id", requestIDFrom(r.Context()), "environment_id", keyScope.id, "environment_kind", keyScope.kind)
			writeError(w, r, noRetry(errNotFound("Not found")))
			return
		}
		next.ServeHTTP(w, r.WithContext(withEnvironmentKey(workspace.WithID(r.Context(), keyScope.workspaceID), keyScope.id, keyScope.kind)))
	})
}

// requireEnvironmentKeyForSession is the worker-auth middleware for a session's
// worker-facing routes (GET/POST .../events, GET .../events/stream, and the GET
// /v1/sessions/{id} read): a BYOC worker drives its own session over the same
// Authorization: Bearer environment key it polls the work queue with. The key
// must be valid AND the target session must belong to its environment. For a
// given id, a session in another environment and a session that does not exist
// take the identical branch and return the same 404 (status, type, message), so
// a worker probing an id cannot tell "exists elsewhere" from "does not exist" —
// it can neither reach another environment's sessions nor learn they exist.
// Mutating session CRUD stays management-only; only these worker routes are
// dual-auth. A key whose environment is not self_hosted is refused before the
// session is looked up (errNotSelfHostedKey), so it neither reaches nor probes
// any session.
func requireEnvironmentKeyForSession(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		keyScope, ok := resolveEnvironmentKey(w, r, pool, next)
		if !ok {
			return
		}
		if keyScope.kind != domain.EnvSelfHosted {
			writeError(w, r, errNotSelfHostedKey(keyScope.id))
			return
		}
		// Extract the id from the decoded path so that, for a real (slashless)
		// session id, it matches what the routed handler reads via PathValue. The
		// two diverge only for an id that encodes a %2F, which is never a real
		// session, so the handler 404s either way (see splitSession).
		id, _, _ := splitSession(r.URL.Path)
		sid := normalizeSessionID(id)
		// A malformed session id (an unstorable byte, a wrong prefix/alphabet)
		// cannot name a stored session; reject it on shape here, before it binds
		// into this ownership lookup as a 500 — the same 404 an absent or
		// other-environment session gets, so a worker still cannot probe ids.
		if err := checkID(sid, "session"); err != nil {
			writeError(w, r, err)
			return
		}
		var sessEnv string
		err := pool.QueryRow(r.Context(),
			`SELECT environment_id FROM sessions WHERE id = $1 AND workspace_id=$2`, sid, keyScope.workspaceID).Scan(&sessEnv)
		if errors.Is(err, pgx.ErrNoRows) || (err == nil && sessEnv != keyScope.id) {
			writeError(w, r, errNotFound("session %s not found", sid))
			return
		}
		if err != nil {
			writeError(w, r, err)
			return
		}
		ctx := withEnvironmentKey(workspace.WithID(r.Context(), keyScope.workspaceID), keyScope.id, keyScope.kind)
		next.ServeHTTP(w, r.WithContext(context.WithValue(ctx, ctxKeyCredential, events.EnvironmentCredential)))
	})
}

// environmentFrom returns the environment a worker's Bearer key authorised, or
// "" outside a worker-authenticated request.
func environmentFrom(ctx context.Context) string {
	e, _ := ctx.Value(ctxKeyEnvironment).(string)
	return e
}

// selfHostedKeyFrom reports whether the request's environment key resolved to
// a self_hosted environment. False outside the environment-key lanes — the
// sessions-token lane included, whose routes on the work API (an item's
// heartbeat and stop) never ask — so a handler gating on it fails closed.
func selfHostedKeyFrom(ctx context.Context) bool {
	k, _ := ctx.Value(ctxKeyEnvironmentKind).(domain.EnvironmentKind)
	return k == domain.EnvSelfHosted
}

// credentialFrom returns the class of credential that signed the request:
// EnvironmentCredential where one of the two lanes that admit a worker to its
// session's events marked it (requireEnvironmentKeyForSession,
// requireWorkToken), and the zero value, ManagementCredential, everywhere
// else. It is its own value rather than read off environmentFrom, so a lane
// that stores an environment for some other reason fails closed.
func credentialFrom(ctx context.Context) events.Credential {
	c, _ := ctx.Value(ctxKeyCredential).(events.Credential)
	return c
}
