package api

import (
	"net/http"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
)

const consoleSessionsPath = consoleWorkspacePath + "/sessions"
const consoleSessionCreatorsPath = consoleWorkspacePath + "/session_creators"

// Only an actual actor may be attributed to a principal. An automatic run
// borrows its initiator's authority without that person having created it.
const sessionCreatorSQL = `SELECT source.*,
 CASE WHEN p.id IS NOT NULL THEN p.kind WHEN source.created_by IS NULL AND source.deployment_id IS NOT NULL THEN 'deployment'
      WHEN starts_with(source.creator_key,'apikey_') THEN 'api_key' ELSE 'unknown' END AS creator_kind,
 coalesce(nullif(p.display_name,''), CASE WHEN p.kind='service_account' THEN p.subject END,
          nullif(d.name,''),nullif(k.name,''),'') AS creator_name
 FROM (SELECT s.*, coalesce(CASE WHEN s.created_by IS NOT NULL
          THEN coalesce(s.initiator_principal_id,s.created_by) ELSE s.deployment_id END,'') AS creator_key
       FROM sessions s WHERE s.workspace_id=$1) source
 LEFT JOIN principals p ON p.id=source.creator_key AND p.org_id=source.org_id
 LEFT JOIN deployments d ON d.id=source.creator_key AND d.workspace_id=source.workspace_id
 LEFT JOIN api_keys k ON k.id=source.creator_key AND k.workspace_id=source.workspace_id`

type sessionCreator struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Name string `json:"name"`
}

func (c sessionCreator) public() *sessionCreator {
	if c.ID == "" {
		return nil
	}
	if alias := principal.PublicID(c.ID, c.Type); alias != "" {
		c.ID = alias
	}
	if c.Name == "" {
		c.Name = c.ID
	}
	return &c
}

func sessionCreatorKey(id string) (string, string) {
	if key, kind, ok := principal.ParsePublicID(id); ok {
		return key, kind
	}
	switch {
	case strings.HasPrefix(id, "depl_"):
		return id, "deployment"
	case strings.HasPrefix(id, "apikey_"):
		return id, "api_key"
	default:
		return id, "unknown"
	}
}

func directoryEntry(session sessionJSON, creator sessionCreator) any {
	return struct {
		sessionJSON
		CreatedBy *sessionCreator `json:"created_by"`
	}{session, creator.public()}
}

func (s *server) consoleSessions(r *http.Request) (any, error) {
	if err := requireConsoleSessionsWorkspace(r); err != nil {
		return nil, err
	}
	return s.readSessions(r, true)
}

func (s *server) sessionCreators(r *http.Request) (any, error) {
	if err := requireConsoleSessionsWorkspace(r); err != nil {
		return nil, err
	}
	rows, err := s.pool.Query(r.Context(), `SELECT DISTINCT creator_key,creator_kind,creator_name FROM (`+sessionCreatorSQL+`) dir
 WHERE creator_key<>'' ORDER BY creator_name,creator_key`, workspace.ID(r.Context()))
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(row pgx.CollectableRow) (*sessionCreator, error) {
		var c sessionCreator
		err := row.Scan(&c.ID, &c.Type, &c.Name)
		return c.public(), err
	})
	return struct {
		Data []*sessionCreator `json:"data"`
	}{items}, err
}

// requireConsoleSessionsWorkspace applies the same sessions-family Console
// authorization as serveConsoleProxy so limited_developer cannot bypass the
// proxy deny list via cookie-only directory or session-backed overview routes.
func requireConsoleSessionsWorkspace(r *http.Request) error {
	session, err := requireCookieSession(r)
	if err != nil {
		return err
	}
	if err := consoleWorkspace(r); err != nil {
		return err
	}
	if !consoleResourceAllowed(session.WorkspaceRole, r.Method, "/v1/sessions") {
		return errForbidden("this workspace role cannot use this Console resource")
	}
	return nil
}
