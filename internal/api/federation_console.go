package api

import (
	"errors"
	"net/http"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

const (
	consoleIssuersPath = "/api/console/organizations/{org}/federation_issuers"
	consoleIssuerPath  = consoleIssuersPath + "/{issuer_id}"
	consoleRulesPath   = "/api/console/organizations/{org}/federation_rules"
	consoleRulePath    = consoleRulesPath + "/{rule_id}"

	selectIssuer = `SELECT c.id,c.name,c.enabled,c.created_at,c.updated_at,
		c.issuer_url,c.jwks,c.max_jwt_lifetime_seconds,c.check_jti FROM federation_issuers c`
	selectRule = `SELECT c.id,c.name,c.enabled,c.created_at,c.updated_at,
		c.issuer_id,c.principal_id,w.public_id,c.scope,c.matcher,c.environment_ids,c.token_lifetime_seconds
		FROM federation_rules c JOIN workspaces w ON w.id=c.workspace_id AND w.org_id='default'`
)

func scanIssuer(row pgx.Row) (issuerConfig, error) {
	var i issuerConfig
	i.Type = "federation_issuer"
	err := row.Scan(&i.ID, &i.Name, &i.Enabled, &i.CreatedAt, &i.UpdatedAt, &i.URL, &i.Source, &i.MaxLifetime, &i.CheckJTI)
	if errors.Is(err, pgx.ErrNoRows) {
		return issuerConfig{}, errNotFound("Not found")
	}
	return i, err
}

func scanRule(row pgx.Row) (ruleConfig, error) {
	var c ruleConfig
	c.Type = "federation_rule"
	var account string
	err := row.Scan(&c.ID, &c.Name, &c.Enabled, &c.CreatedAt, &c.UpdatedAt, &c.IssuerID, &account, &c.WorkspaceID, &c.Scope, &c.Match, &c.Environments, &c.Lifetime)
	if errors.Is(err, pgx.ErrNoRows) {
		return ruleConfig{}, errNotFound("Not found")
	}
	c.Target = serviceTarget{"service_account", principal.PublicID(account, "service_account")}
	return c, err
}

type federationPage struct {
	Data     []any   `json:"data"`
	HasMore  bool    `json:"has_more"`
	NextPage *string `json:"next_page"`
}

func (s *server) getFederationIssuer(r *http.Request) (any, error) {
	if _, err := requireHumanAdmin(r); err != nil {
		return nil, err
	}
	if id := r.PathValue("issuer_id"); id != "" {
		if !domain.WellFormedID(id, "fdis") {
			return nil, errNotFound("Not found")
		}
		return scanIssuer(s.pool.QueryRow(r.Context(), selectIssuer+` WHERE c.id=$1`, id))
	}
	return s.listFederation(r, cursorFederationIssuers)
}

func (s *server) getFederationRule(r *http.Request) (any, error) {
	if _, err := requireHumanAdmin(r); err != nil {
		return nil, err
	}
	if id := r.PathValue("rule_id"); id != "" {
		if !domain.WellFormedID(id, "fdrl") {
			return nil, errNotFound("Not found")
		}
		return scanRule(s.pool.QueryRow(r.Context(), selectRule+` WHERE c.id=$1`, id))
	}
	return s.listFederation(r, cursorFederationRules)
}

func (s *server) listFederation(r *http.Request, list cursorList) (any, error) {
	q, err := managementQuery(r, "page", "limit")
	if err != nil {
		return nil, err
	}
	p, err := parsePage("", q)
	if err != nil {
		return nil, err
	}
	if _, err = managementLimit(q, 100); err != nil {
		return nil, err
	}
	query, prefix := selectIssuer, "fdis"
	if list == cursorFederationRules {
		query, prefix = selectRule, "fdrl"
	}
	var at *time.Time
	var id string
	if p.cur != nil {
		if p.cur.foreignToTime(list) || p.cur.dir != dirNext || !domain.WellFormedID(p.cur.id, prefix) {
			return nil, errPageCursor
		}
		at, id = &p.cur.t, p.cur.id
	}
	rows, err := s.pool.Query(r.Context(), query+` WHERE $1::timestamptz IS NULL OR (c.created_at,c.id)<($1,$2)
		ORDER BY c.created_at DESC,c.id DESC LIMIT $3`, at, id, p.limit+1)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	page := federationPage{Data: []any{}}
	var last federationMetadata
	for rows.Next() {
		if len(page.Data) == p.limit {
			page.HasMore = true
			next := encodeTimeCursor(p.space, list, dirNext, last.CreatedAt, last.ID)
			page.NextPage = &next
			break
		}
		if list == cursorFederationRules {
			c, err := scanRule(rows)
			if err != nil {
				return nil, err
			}
			last = c.federationMetadata
			page.Data = append(page.Data, c)
		} else {
			i, err := scanIssuer(rows)
			if err != nil {
				return nil, err
			}
			last = i.federationMetadata
			page.Data = append(page.Data, i)
		}
	}
	return page, rows.Err()
}

// All federation edits share the principal administration transaction. No
// network access while holding the registry lock. Every edit rolls the
// corresponding generation, even if a disabled object is re-enabled.
func (s *server) saveFederationIssuer(r *http.Request) (any, error) {
	edit, err := readFederationEdit(r, "name", "enabled", "issuer_url", "jwks", "max_jwt_lifetime_seconds", "check_jti")
	if err != nil {
		return nil, err
	}
	tx, _, err := s.beginPrincipalMutation(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	defer tx.Rollback(ctx)
	var i issuerConfig
	id := r.PathValue("issuer_id")
	if id != "" {
		if !domain.WellFormedID(id, "fdis") {
			return nil, errNotFound("Not found")
		}
		i, err = scanIssuer(tx.QueryRow(ctx, selectIssuer+` WHERE c.id=$1 FOR UPDATE`, id))
		if err != nil {
			return nil, err
		}
	} else {
		i.ID = string(domain.NewID("fdis"))
		i.Enabled = true
		i.Issuer = federation.Issuer{Source: federation.JWKS{Type: "discovery"}, CheckJTI: true, MaxLifetime: 3600}
	}
	if err = i.apply(edit); err != nil {
		return nil, err
	}
	query := `INSERT INTO federation_issuers(id,name,enabled,issuer_url,jwks,max_jwt_lifetime_seconds,check_jti)
		VALUES($1,$2,$3,$4,$5,$6,$7)`
	if id != "" {
		query = `UPDATE federation_issuers SET name=$2,enabled=$3,issuer_url=$4,jwks=$5,max_jwt_lifetime_seconds=$6,check_jti=$7 WHERE id=$1`
	}
	_, err = tx.Exec(ctx, query, i.ID, i.Name, i.Enabled, i.URL, i.Source, i.MaxLifetime, i.CheckJTI)
	var pe *pgconn.PgError
	if errors.As(err, &pe) && pe.Code == "23505" {
		return nil, errConflict("issuer_url is already registered")
	}
	if err != nil {
		return nil, err
	}
	out, err := scanIssuer(tx.QueryRow(ctx, selectIssuer+` WHERE c.id=$1`, i.ID))
	if err != nil {
		return nil, err
	}
	return out, tx.Commit(ctx)
}

func (s *server) saveFederationRule(r *http.Request) (any, error) {
	edit, err := readFederationEdit(r, "name", "enabled", "issuer_id", "workspace_id", "target", "oauth_scope", "match", "environment_ids", "token_lifetime_seconds")
	if err != nil {
		return nil, err
	}
	tx, _, err := s.beginPrincipalMutation(r)
	if err != nil {
		return nil, err
	}
	ctx := r.Context()
	defer tx.Rollback(ctx)
	var c ruleConfig
	id := r.PathValue("rule_id")
	if id != "" {
		if !domain.WellFormedID(id, "fdrl") {
			return nil, errNotFound("Not found")
		}
		c, err = scanRule(tx.QueryRow(ctx, selectRule+` WHERE c.id=$1`, id))
		if err != nil {
			return nil, err
		}
		// Keep revocation available even if the service account or workspace
		// was already archived or lost its membership.
		if value, ok := edit.fields["enabled"].(bool); ok && !value && len(edit.fields) == 1 {
			if _, err = tx.Exec(ctx, `UPDATE federation_rules SET enabled=false WHERE id=$1`, id); err != nil {
				return nil, err
			}
			return finishFederationRule(r, tx, id)
		}
	} else {
		c.ID = string(domain.NewID("fdrl"))
		c.Enabled = true
		c.Lifetime = 3600
		c.Environments = []string{}
	}
	if err = c.apply(edit); err != nil {
		return nil, err
	}
	account, space, err := c.checkTarget(r, tx)
	if err != nil {
		return nil, err
	}
	query := `INSERT INTO federation_rules(id,name,enabled,issuer_id,principal_id,workspace_id,scope,matcher,environment_ids,token_lifetime_seconds)
		VALUES($1,$2,$3,$4,$5,$6,$7,$8,$9,$10)`
	if id != "" {
		query = `UPDATE federation_rules SET name=$2,enabled=$3,issuer_id=$4,principal_id=$5,workspace_id=$6,scope=$7,matcher=$8,environment_ids=$9,token_lifetime_seconds=$10 WHERE id=$1`
	}
	if _, err = tx.Exec(ctx, query, c.ID, c.Name, c.Enabled, c.IssuerID, account, space, c.Scope, c.Match, c.Environments, c.Lifetime); err != nil {
		return nil, err
	}
	return finishFederationRule(r, tx, c.ID)
}

func finishFederationRule(r *http.Request, tx pgx.Tx, id string) (any, error) {
	c, err := scanRule(tx.QueryRow(r.Context(), selectRule+` WHERE c.id=$1`, id))
	if err != nil {
		return nil, err
	}
	return c, tx.Commit(r.Context())
}

// Serialize with workspace archive and grant changes. A public alias alone
// cannot establish the account kind, workspace membership or environment kind.
func (c ruleConfig) checkTarget(r *http.Request, tx pgx.Tx) (string, string, error) {
	ctx := r.Context()
	account, _, _ := principal.ParsePublicID(c.Target.AccountID)
	var space string
	err := tx.QueryRow(ctx, `SELECT id FROM workspaces WHERE public_id=$1 AND org_id='default' AND archived_at IS NULL FOR SHARE`, c.WorkspaceID).Scan(&space)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", "", errInvalid("workspace_id must select an active workspace")
	}
	if err != nil {
		return "", "", err
	}
	a := federation.Authority{Scope: c.Scope, Environments: c.Environments}
	err = tx.QueryRow(ctx, `SELECT p.role,coalesce(workspace_role(p.id,$2),'') FROM principals p
		WHERE p.id=$1 AND p.kind='service_account' AND p.status='active' AND p.org_id='default'
		AND EXISTS(SELECT 1 FROM federation_issuers WHERE id=$3)`, account, space, c.IssuerID).Scan(&a.Role, &a.WorkspaceRole)
	if errors.Is(err, pgx.ErrNoRows) || err == nil && !a.CanExchange() {
		return "", "", errInvalid("expected an existing issuer and an active service account with the required role")
	}
	if err != nil {
		return "", "", err
	}
	if len(c.Environments) > 0 {
		tag, err := tx.Exec(ctx, `SELECT id FROM environments WHERE workspace_id=$1 AND id=ANY($2)
			AND kind='self_hosted' AND archived_at IS NULL ORDER BY id FOR SHARE`, space, c.Environments)
		if err != nil {
			return "", "", err
		}
		if tag.RowsAffected() != int64(len(c.Environments)) {
			return "", "", errInvalid("environment_ids must select active self-hosted environments in the workspace")
		}
	}
	return account, space, nil
}
