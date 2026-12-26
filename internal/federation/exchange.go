package federation

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/apikey"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// The stored rule selects the account and its scope. Caller-provided
// identifiers are constraints, never a source of authority.
type ExchangeRequest struct {
	RuleID, OrganizationID, ServiceAccountID, WorkspaceID, Assertion string
}

type Token struct {
	AccessToken string `json:"access_token"`
	TokenType   string `json:"token_type"`
	ExpiresIn   int    `json:"expires_in"`
	Scope       string `json:"scope"`
}

type grant struct {
	issuer                       Issuer
	match                        Match
	principal, workspace         string
	ruleRevision, issuerRevision int64
}

// Exchange completes discovery and signature verification before taking
// locks. No JWT or provider claims are retained after this request.
func (r *Resolver) Exchange(ctx context.Context, pool *pgxpool.Pool, in ExchangeRequest) (Token, error) {
	if !strings.EqualFold(in.OrganizationID, clioauth.OrganizationID) {
		return Token{}, ErrDenied
	}
	var g grant
	var space string
	err := pool.QueryRow(ctx, `SELECT i.issuer_url,i.jwks,i.check_jti,i.max_jwt_lifetime_seconds,
		r.matcher,r.principal_id,r.workspace_id,w.public_id,r.revision,i.revision
		FROM federation_rules r JOIN federation_issuers i ON i.id=r.issuer_id
		JOIN workspaces w ON w.id=r.workspace_id AND w.archived_at IS NULL
		WHERE r.id=$1 AND r.enabled AND i.enabled`, in.RuleID).Scan(
		&g.issuer.URL, &g.issuer.Source, &g.issuer.CheckJTI, &g.issuer.MaxLifetime,
		&g.match, &g.principal, &g.workspace, &space, &g.ruleRevision, &g.issuerRevision)
	if errors.Is(err, pgx.ErrNoRows) {
		return Token{}, ErrDenied
	}
	if err != nil {
		return Token{}, err
	}
	if (in.ServiceAccountID != "" && in.ServiceAccountID != principal.PublicID(g.principal, "service_account")) ||
		(in.WorkspaceID != "" && in.WorkspaceID != space) {
		return Token{}, ErrDenied
	}
	a, err := r.verify(ctx, g.issuer, g.match, in.Assertion)
	if err != nil {
		return Token{}, err
	}
	var result Token
	err = pgx.BeginTxFunc(ctx, pool, pgx.TxOptions{IsoLevel: pgx.ReadCommitted}, func(tx pgx.Tx) error {
		var err error
		result, err = g.issue(ctx, tx, in.RuleID, a)
		return err
	})
	if err != nil {
		return Token{}, err
	}
	return result, nil
}

func (g grant) issue(ctx context.Context, tx pgx.Tx, id string, a assertion) (Token, error) {
	var allowed bool
	if err := tx.QueryRow(ctx, `SELECT lock_workspace_write($1,$2,'','')`, g.workspace, g.principal).Scan(&allowed); err != nil {
		return Token{}, err
	}
	if !allowed {
		return Token{}, ErrDenied
	}
	var auth Authority
	var seconds int
	err := tx.QueryRow(ctx, `SELECT p.role,coalesce(workspace_role(p.id,r.workspace_id),''),r.scope,r.environment_ids,r.token_lifetime_seconds
		FROM federation_rules r JOIN federation_issuers i ON i.id=r.issuer_id
		JOIN principals p ON p.id=r.principal_id AND p.kind='service_account' AND p.status='active' AND p.org_id='default'
		WHERE r.id=$1 AND r.workspace_id=$2 AND r.principal_id=$3
		  AND r.enabled AND r.revision=$4 AND i.enabled AND i.revision=$5
		FOR SHARE OF i,r`, id, g.workspace, g.principal, g.ruleRevision, g.issuerRevision).Scan(
		&auth.Role, &auth.WorkspaceRole, &auth.Scope, &auth.Environments, &seconds)
	if errors.Is(err, pgx.ErrNoRows) {
		return Token{}, ErrDenied
	}
	if err != nil {
		return Token{}, err
	}
	if !auth.CanExchange() {
		return Token{}, ErrDenied
	}
	if err := a.reserve(ctx, tx, g.issuer.URL); err != nil {
		return Token{}, err
	}
	var raw [32]byte
	rand.Read(raw[:])
	token := AccessPrefix + base64.RawURLEncoding.EncodeToString(raw[:])
	_, err = tx.Exec(ctx, `INSERT INTO federation_tokens(access_hash,rule_id,rule_revision,issuer_revision,expires_at)
		VALUES ($1,$2,$3,$4,clock_timestamp()+make_interval(secs=>$5))`,
		apikey.Hash(token), id, g.ruleRevision, g.issuerRevision, seconds)
	if err != nil {
		return Token{}, err
	}
	if err := pruneExpired(ctx, tx); err != nil {
		return Token{}, err
	}
	return Token{AccessToken: token, TokenType: "Bearer", ExpiresIn: seconds, Scope: string(auth.Scope)}, nil
}

func pruneExpired(ctx context.Context, tx pgx.Tx) error {
	// Reclaim a bounded batch per grant. Skip peers' locks and use the
	// database clock. Take the replay reservation first, so concurrent
	// exchanges never wait on each other's cleanup while claiming an ID.
	if _, err := tx.Exec(ctx, `WITH expired AS (
		SELECT issuer_url,jti_hash FROM federation_assertions
		WHERE expires_at <= statement_timestamp()
		ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED
	), pruned AS (
		DELETE FROM federation_assertions a USING expired e
		WHERE a.issuer_url=e.issuer_url AND a.jti_hash=e.jti_hash
	)
	DELETE FROM federation_tokens WHERE access_hash IN (
		SELECT access_hash FROM federation_tokens WHERE expires_at <= statement_timestamp()
		ORDER BY expires_at LIMIT 32 FOR UPDATE SKIP LOCKED
	)`); err != nil {
		return err
	}
	return nil
}
