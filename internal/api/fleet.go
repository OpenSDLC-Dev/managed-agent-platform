package api

import (
	"errors"
	"net/http"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/jackc/pgx/v5"
)

const fleetKeyPattern = "POST /v1/organizations/environments/{id}/tokens"

// This endpoint issues a standard Worker credential. No account, workspace
// or expiry is caller-selectable. The human and CLI lanes cannot issue it.
func (s *server) createFleetKey(r *http.Request) (any, error) {
	ctx := r.Context()
	id := r.PathValue("id")
	a, ok := workloadFrom(ctx)
	denied := errForbidden("workload cannot issue a key for this environment")
	if !ok || !a.MayIssueKey(id) {
		return nil, denied
	}
	edit, err := federationBody(r, "name")
	if err != nil {
		return nil, err
	}
	name, err := environmentKeyName(edit.object)
	if err != nil {
		return nil, err
	}
	key, err := newEnvironmentKeySecret()
	if err != nil {
		return nil, err
	}
	tx, err := s.pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return nil, err
	}
	defer tx.Rollback(ctx)
	var admin bool
	if err := tx.QueryRow(ctx, `SELECT lock_workspace_write($1,$2,'','admin')`, a.WorkspaceKey, a.PrincipalID).Scan(&admin); err != nil {
		return nil, err
	}
	if !admin {
		return nil, denied
	}
	err = tx.QueryRow(ctx, `SELECT id FROM environments WHERE id=$1 AND workspace_id=$2
		AND kind='self_hosted' AND archived_at IS NULL FOR SHARE`, id, a.WorkspaceKey).Scan(nil)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	// Re-read the token and rule after waiting on any of these locks. Rule
	// and issuer edits serialize with this insert and revoke it on commit.
	fresh, err := a.Recheck(ctx, tx)
	if errors.Is(err, federation.ErrDenied) || err == nil && !fresh.MayIssueKey(id) {
		return nil, denied
	}
	if err != nil {
		return nil, err
	}
	var left int
	err = tx.QueryRow(ctx, `INSERT INTO environment_keys
		(id,environment_id,name,key_hash,workspace_id,expires_at,federation_rule_id)
		VALUES ($1,$2,$3,$4,$5,$6,$7)
		RETURNING floor(extract(epoch FROM expires_at-clock_timestamp()))::integer`,
		domain.NewID(domain.PrefixEnvironmentKey), id, name, apikey.Hash(key), fresh.WorkspaceKey, fresh.ExpiresAt, fresh.RuleID).Scan(&left)
	if err != nil {
		return nil, err
	}
	if left <= 0 {
		return nil, denied
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, err
	}
	return environmentKeyIssuedJSON{AccessToken: key, ExpiresIn: left}, nil
}
