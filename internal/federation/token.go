package federation

import (
	"context"
	"errors"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/jackc/pgx/v5"
)

// Human tokens have 43 characters after the common prefix. A human
// token whose random part starts with the workload marker stays human.
func IsAccess(token string) bool {
	return strings.HasPrefix(token, AccessPrefix) && len(token) == len(AccessPrefix)+43
}

func Authenticate(ctx context.Context, db apikey.Querier, token string) (Authority, error) {
	if !IsAccess(token) {
		return Authority{}, ErrDenied
	}
	return lookup(ctx, db, apikey.Hash(token), false)
}

// Recheck under the principal and workspace locks taken by the calling
// mutation. A concurrent change to either policy must wait for commit.
func (a Authority) Recheck(ctx context.Context, tx pgx.Tx) (Authority, error) {
	fresh, err := lookup(ctx, tx, a.accessHash, true)
	if err != nil {
		return Authority{}, err
	}
	if fresh.RuleID != a.RuleID || fresh.PrincipalID != a.PrincipalID || fresh.WorkspaceKey != a.WorkspaceKey || fresh.Scope != a.Scope {
		return Authority{}, ErrDenied
	}
	return fresh, nil
}

func lookup(ctx context.Context, db apikey.Querier, hash string, lock bool) (Authority, error) {
	query := `SELECT r.id,p.id,p.role,w.id,w.public_id,coalesce(workspace_role(p.id,w.id),''),r.scope,r.environment_ids,t.expires_at
   FROM federation_tokens t
   JOIN federation_rules r ON r.id=t.rule_id AND r.revision=t.rule_revision AND r.enabled
   JOIN federation_issuers i ON i.id=r.issuer_id AND i.revision=t.issuer_revision AND i.enabled
   JOIN principals p ON p.id=r.principal_id AND p.kind='service_account' AND p.status='active' AND p.org_id='default'
   JOIN workspaces w ON w.id=r.workspace_id AND w.org_id=p.org_id AND w.archived_at IS NULL
  WHERE t.access_hash=$1 AND t.expires_at>clock_timestamp()`
	if lock {
		query += " FOR SHARE OF i,r,t"
	}
	a := Authority{accessHash: hash}
	err := db.QueryRow(ctx, query, hash).Scan(&a.RuleID, &a.PrincipalID, &a.Role, &a.WorkspaceKey, &a.WorkspaceID, &a.WorkspaceRole, &a.Scope, &a.Environments, &a.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return Authority{}, ErrDenied
	}
	if err != nil {
		return Authority{}, err
	}
	if lock {
		var valid bool
		if err := db.QueryRow(ctx, `SELECT clock_timestamp()<$1::timestamptz`, a.ExpiresAt).Scan(&valid); err != nil {
			return Authority{}, err
		}
		if !valid {
			return Authority{}, ErrDenied
		}
	}
	return a, nil
}
