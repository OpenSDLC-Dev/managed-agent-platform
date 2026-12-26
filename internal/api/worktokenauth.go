package api

import (
	"context"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/events"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/worktoken"
)

// The sessions-token lane (plan 36 decision 15). A wtk_ Bearer, minted at poll
// time for an item whose session attaches a memory store, is the reference
// worker's credential for that item, and this lane admits it exactly where the
// worker sends it (checked against anthropic-sdk-go v1.66.0 — worker.go
// EnvironmentWorker.handleItem): the item's own heartbeat and stop, its own
// session's read and events (list, stream, send), the skill reads
// (workspace-global, as they are for the environment key, and the skill's own
// read besides, which the reference refuses an environment key but was never
// recorded answering this token), and the memories of the stores its session
// attaches — list and get on any attachment, create, update and delete only
// on read_write attachments. Other work operations keep their own
// environment-key or management requirements. A sessions token cannot read
// a store itself, manage its versions or perform management operations.
// The lane is chosen by path family and token shape (isWorkTokenBearer): a wtk_
// prefix is what an environment key (sk-map-env01-…) and a JWT (two dots) can
// never carry, so the dispatcher tries it first and nothing else is misrouted.

// isWorkTokenBearer reports whether the request offers a sessions token: a
// Bearer with the wtk_ prefix and no usable x-api-key beside it (the reference
// worker deletes X-Api-Key before attaching the token; a real management key
// alongside means a management caller, as dualAuth rules).
func isWorkTokenBearer(r *http.Request) bool {
	token, ok := bearerToken(r)
	return ok && !apiKeyOffered(r) && strings.HasPrefix(token, worktoken.TokenPrefix)
}

// isWorkTokenPath reports whether p is in a family the lane serves at all —
// the work API, a session's worker-facing routes, the skill reads, the memory
// stores. Within a family the lane refuses what the token does not authorize;
// outside them a wtk_ Bearer falls to the management lane's 401.
func isWorkTokenPath(r *http.Request, p string) bool {
	return isWorkPath(p) || isSessionEventsPath(p) ||
		(r.Method == http.MethodGet && (isBareSessionPath(p) || isWorkTokenSkillPath(p))) ||
		isMemoryStorePath(p)
}

// isWorkTokenSkillPath reports whether p is a skill read the token reaches:
// the environment key's (isSkillReadPath) and the skill's own read
// (isSkillResourcePath), which this lane served before #840 narrowed the
// environment key's to what the reference was recorded serving it. Neither
// worker reads a skill itself; what the reference answers this token there is
// unrecorded, so the lane keeps its own answer.
func isWorkTokenSkillPath(p string) bool {
	return isSkillReadPath(p) || isSkillResourcePath(p)
}

// isMemoryStorePath reports whether p is under one store: /v1/memory_stores/{id}
// and everything beneath it. The collection routes are not.
func isMemoryStorePath(p string) bool {
	return strings.HasPrefix(p, "/v1/memory_stores/") && len(p) > len("/v1/memory_stores/")
}

// splitWork parses /v1/environments/{env}/work/{work_id}/{action} (isWorkPath
// already held), returning empty strings for the parts that are absent.
func splitWork(p string) (env, work, action string) {
	rest := strings.TrimPrefix(p, "/v1/environments/")
	env, rest, _ = strings.Cut(rest, "/")
	rest = strings.TrimPrefix(rest, "work")
	rest = strings.TrimPrefix(rest, "/")
	work, action, _ = strings.Cut(rest, "/")
	return env, work, action
}

// splitMemoryStore parses /v1/memory_stores/{id}[/{rest}] (isMemoryStorePath
// already held).
func splitMemoryStore(p string) (storeID, rest string) {
	storeID, rest, _ = strings.Cut(strings.TrimPrefix(p, "/v1/memory_stores/"), "/")
	return storeID, rest
}

// memoryRouteForWorker reports whether a method and a path beneath a store are
// one of the five memory calls the reference worker makes with its token
// (checked against anthropic-sdk-go v1.66.0 — memories.go
// SessionMemoryStores.listMemories and SessionMemoryStores.upload and
// SessionMemoryStores.pullAll and SessionMemoryStores.deleteRemote): the
// memories' list and create, and a memory's get, update and delete. Nothing
// else beneath a store is — not the store's own read, not its versions (their
// history and actors are the management key's to read), not its lifecycle, not
// a redaction.
func memoryRouteForWorker(method, rest string) bool {
	segs := strings.Split(rest, "/")
	if segs[0] != "memories" {
		return false
	}
	switch len(segs) {
	case 1:
		return method == http.MethodGet || method == http.MethodPost
	case 2:
		return segs[1] != "" && (method == http.MethodGet || method == http.MethodPost || method == http.MethodDelete)
	}
	return false
}

// requireWorkToken is the lane: it resolves the token (a 401 when it is
// unknown or no longer names a live item — worktoken.Authenticate's join
// conditions), then admits the request only on the route family the token's
// principal reaches, which for a StopOnly principal is its own item's
// heartbeat and stop alone. A session other than its own — a sibling in the
// same environment included — and an unattached store answer the not-found
// the environment-key lane gives for another environment's session, so a
// worker can neither reach them nor learn they exist. The request continues
// with the environment in context (workScope's check) and the session for the
// memory handlers' attribution.
func requireWorkToken(pool *pgxpool.Pool, next *http.ServeMux) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		token, _ := bearerToken(r)
		principal, err := worktoken.Authenticate(r.Context(), pool, token)
		if err != nil {
			writeError(w, r, err)
			return
		}
		if principal.WorkID == "" {
			writeError(w, r, invalidWorkerBearer(w, r, next, "invalid sessions token"))
			return
		}
		if !workspace.Matches(r.Header.Values("anthropic-workspace-id"), principal.WorkspacePublicID) {
			writeError(w, r, errForbidden("workspace is not served by this platform"))
			return
		}
		markVerified(r.Context())
		refused := errAuth("the sessions token does not authorize this route")
		p := r.URL.EscapedPath()
		switch {
		case principal.StopOnly && !isWorkPath(p):
			writeError(w, r, errAuth("the sessions token's work is past its wind-down; it authorizes only the work's heartbeat and stop"))
			return
		case isWorkPath(p):
			env, work, action := splitWork(p)
			if r.Method != http.MethodPost || env != principal.EnvironmentID || work != principal.WorkID ||
				(action != "heartbeat" && action != "stop") {
				writeError(w, r, refused)
				return
			}
		case isSessionEventsPath(p), isBareSessionPath(p):
			// The decoded path's id, as requireEnvironmentKeyForSession reads
			// it, so the handler and this check agree on the session.
			id, _, _ := splitSession(r.URL.Path)
			sid := normalizeSessionID(id)
			if err := checkID(sid, "session"); err != nil {
				writeError(w, r, err)
				return
			}
			if sid != principal.SessionID {
				writeError(w, r, errNotFound("session %s not found", sid))
				return
			}
		case isWorkTokenSkillPath(p):
			// Workspace-global, as for the environment key.
		case isMemoryStorePath(p):
			storeID, rest := splitMemoryStore(p)
			if !memoryRouteForWorker(r.Method, rest) {
				writeError(w, r, refused)
				return
			}
			if err := checkID(storeID, "memory store"); err != nil {
				writeError(w, r, err)
				return
			}
			// Count only the requested store's attachments. A session deleted
			// since Authenticate also yields zero matches and the same 404.
			var attached, writable bool
			if err := pool.QueryRow(r.Context(),
				`SELECT count(*) > 0, count(*) FILTER (WHERE resource->>'access' = 'read_write') > 0
				   FROM sessions CROSS JOIN LATERAL jsonb_array_elements(resources) AS resource
				  WHERE id = $1 AND workspace_id = $3
				    AND resource->>'type' = 'memory_store' AND resource->>'memory_store_id' = $2`,
				principal.SessionID, storeID, principal.WorkspaceID).Scan(&attached, &writable); err != nil {
				writeError(w, r, err)
				return
			}
			if !attached {
				writeError(w, r, errNotFound("memory store %s not found", storeID))
				return
			}
			if r.Method != http.MethodGet && !writable {
				writeError(w, r, errForbidden("writing memories requires read_write access to the memory store"))
				return
			}
		default:
			writeError(w, r, refused)
			return
		}
		ctx := context.WithValue(workspace.WithID(r.Context(), principal.WorkspaceID), ctxKeyEnvironment, principal.EnvironmentID)
		ctx = context.WithValue(ctx, ctxKeyWorkSession, principal.SessionID)
		ctx = context.WithValue(ctx, ctxKeyCredential, events.EnvironmentCredential)
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// workSessionFrom returns the session a sessions token authorised, or ""
// outside the lane.
func workSessionFrom(ctx context.Context) string {
	s, _ := ctx.Value(ctxKeyWorkSession).(string)
	return s
}
