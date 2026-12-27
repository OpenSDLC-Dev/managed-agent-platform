// Package gatetoken issues and authenticates the per-session bearer tokens a
// session's egress gate presents to the controlplane's internal gate-config
// endpoint (docs/plan/12_vaults-credentials.md slice 4). Only the hash is stored
// (the internal/api environment-key precedent); a token is valid for its
// session's life, so it is minted once when the gate is created and never
// rotated on the wall clock — a controlplane outage longer than a TTL therefore
// cannot be misread as a revocation.
package gatetoken

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base32"
	"encoding/hex"
	"errors"
	"fmt"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// TokenPrefix marks a session-gate token value. Internal-only (never on the /v1
// wire), like the apikey_/envkey_ credential values — deliberately NOT in
// domain/id.go knownPrefixes. The gtk_ prefix makes a leaked token
// secret-scanner-recognizable.
const TokenPrefix = "gtk_"

const tokenRandomBytes = 32 // 256 bits of entropy

// tokenEncoding is Crockford base32 (lowercased, no padding) — the same alphabet
// as domain IDs, so a token value carries no shell- or env-var-hostile
// characters (it travels to the gate container as GATE_TOKEN).
var tokenEncoding = base32.NewEncoding("0123456789abcdefghjkmnpqrstvwxyz").WithPadding(base32.NoPadding)

// Mint returns a fresh opaque gate token value.
func Mint() string { return MintWithPrefix(TokenPrefix) }

// MintWithPrefix returns a fresh opaque token value under prefix — 32 random
// bytes in the encoding above. It is the one mint for every internal bearer
// the platform issues (the gate's gtk_, the work item's wtk_ in
// internal/worktoken), so their entropy and alphabet cannot drift. It panics
// only if the system CSPRNG fails, which is unrecoverable for a server that
// must mint credentials.
func MintWithPrefix(prefix string) string {
	b := make([]byte, tokenRandomBytes)
	if _, err := rand.Read(b); err != nil {
		panic("gatetoken: crypto/rand failed: " + err.Error())
	}
	return prefix + tokenEncoding.EncodeToString(b)
}

// HashToken is the digest stored in place of a token — sha256, hex — shared
// by every table that keeps one, for MintWithPrefix's reason.
func HashToken(token string) string {
	sum := sha256.Sum256([]byte(token))
	return hex.EncodeToString(sum[:])
}

// revokeSQL marks every live token for a session revoked. Ensure runs it
// before inserting a successor; Revoke runs it alone.
const revokeSQL = `UPDATE session_gate_tokens SET revoked_at = now()
	 WHERE session_id = $1 AND revoked_at IS NULL`

// RevokeCloud retires the old backend's gates in the same transaction as
// a switch. Wait for any final token writes before taking the UPDATE snapshot.
func RevokeCloud(ctx context.Context, tx pgx.Tx) (int64, error) {
	if _, err := tx.Exec(ctx, `LOCK TABLE session_gate_tokens IN SHARE ROW EXCLUSIVE MODE`); err != nil {
		return 0, err
	}
	tag, err := tx.Exec(ctx, `UPDATE session_gate_tokens t SET revoked_at=clock_timestamp()
        FROM sessions s JOIN environments e ON e.workspace_id=s.workspace_id AND e.id=s.environment_id
        WHERE s.id=t.session_id AND e.kind='cloud' AND t.revoked_at IS NULL`)
	return tag.RowsAffected(), err
}

type transactionStarter interface {
	Begin(context.Context) (pgx.Tx, error)
}

// Ensure makes token the one live gate token for sessionID: in one transaction
// it revokes every prior unrevoked token for the session and inserts the new
// hash. Re-minting on a replacement gate therefore invalidates the predecessor
// (revoke-on-re-mint), and the partial unique index keeps at most one live token
// per session. Only the hash is stored. It takes the session row before either
// of those, the order a session delete takes and load-bearing against it (#313)
// — the body says why.
func Ensure(ctx context.Context, db transactionStarter, sessionID, token string) error {
	tx, err := db.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// The session row first, then its token rows — the order a session delete
	// takes: it holds the session (internal/api, requireNotRunning's FOR UPDATE)
	// and then needs the token rows, because migration 0012 cascades the delete
	// into them. Revoking first and inserting second took those in the opposite
	// order, so a delete racing a re-mint closed a cycle and Postgres aborted one
	// side of it (#313).
	//
	// KEY SHARE is the mode the insert's foreign key check takes below, so on the
	// path that reaches the insert this acquires the same tuple and relation
	// locks the transaction would have acquired anyway — earlier, and before the
	// token rows rather than after. Two Ensures still do not block each other on
	// it: a statement about what this costs, not a claim that they are otherwise
	// ordered.
	//
	// It is deliberately not read for existence — the foreign key
	// remains the one authority on whether the session is there, and a second
	// answer here could only disagree with it.
	if _, err := tx.Exec(ctx,
		`SELECT 1 FROM sessions WHERE id = $1 FOR KEY SHARE`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, revokeSQL, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx,
		`INSERT INTO session_gate_tokens (id, session_id, token_hash) VALUES ($1, $2, $3)`,
		domain.NewID("gatetok").String(), sessionID, HashToken(token)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// Revoke marks sessionID's live gate token revoked without minting a successor
// — the gated→ungated teardown, where a provision dismantles the session's gate
// for good and Ensure's revoke-on-re-mint will never run (#197). Idempotent: a
// session with no live token is a no-op, so a provider that revokes before
// tearing the pair down can safely retry both if the teardown fails partway.
func Revoke(ctx context.Context, db interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
}, sessionID string) error {
	_, err := db.Exec(ctx, revokeSQL, sessionID)
	return err
}

// RevokeIfCurrent retires the token of one failed gate without affecting a
// successor issued for the same session.
func RevokeIfCurrent(ctx context.Context, pool *pgxpool.Pool, sessionID, token string) error {
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.ReadCommitted})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Ensure may still be committing after its caller lost the reply. Wait
	// for its key-share lock, then take a fresh snapshot in the UPDATE.
	if _, err := tx.Exec(ctx, `SELECT 1 FROM sessions WHERE id = $1 FOR UPDATE`, sessionID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, revokeSQL+" AND token_hash = $2", sessionID, HashToken(token)); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// ErrStateUnavailable distinguishes a failed lookup from an ownership
// refusal. Neither authorizes running a tool or migrating a sandbox.
var ErrStateUnavailable = errors.New("gate credential state unavailable")

// State checks a credential in the caller's workspace. It distinguishes a
// crashed creator from a retired Gate that still owns files. A live successor,
// a different session or an archived owner prevents both forms of recovery.
func State(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, sessionID, token string) (domain.GateTokenState, error) {
	var recorded, retired bool
	err := db.QueryRow(ctx, `SELECT t.id IS NOT NULL,t.revoked_at IS NOT NULL
        FROM sessions s
        JOIN workspaces w ON w.id=s.workspace_id AND w.archived_at IS NULL
        LEFT JOIN session_gate_tokens t ON t.token_hash=$2
        WHERE s.id=$1 AND s.workspace_id=$3 AND s.archived_at IS NULL
          AND (t.id IS NULL OR t.session_id=s.id)
          AND NOT EXISTS (SELECT 1 FROM session_gate_tokens live
              WHERE live.session_id=s.id AND live.revoked_at IS NULL AND live.token_hash<>$2)`,
		sessionID, HashToken(token), workspace.ID(ctx)).Scan(&recorded, &retired)
	if errors.Is(err, pgx.ErrNoRows) {
		return domain.GateTokenUnknown, errors.New("gate credential does not match the active session")
	}
	if err != nil {
		return domain.GateTokenUnknown, fmt.Errorf("%w: %w", ErrStateUnavailable, err)
	}
	if !recorded {
		return domain.GateTokenUnpersisted, nil
	}
	if retired {
		return domain.GateTokenRetired, nil
	}
	return domain.GateTokenActive, nil
}

// Authenticate resolves a gate token to the session it is scoped to, or "" if
// the token is unknown, revoked, or its session has been archived (fail-closed:
// an archived session's gate must stop being served). There is no wall-clock
// expiry — validity is the session's lifetime. A deleted session's token is
// cascade-removed and resolves to "" with no error.
func Authenticate(ctx context.Context, pool *pgxpool.Pool, token string) (string, error) {
	var sessionID string
	err := pool.QueryRow(ctx,
		`SELECT t.session_id FROM session_gate_tokens t
		    JOIN sessions s ON s.id = t.session_id
		    JOIN workspaces w ON w.id = s.workspace_id AND w.archived_at IS NULL
		  WHERE t.token_hash = $1 AND t.revoked_at IS NULL AND s.archived_at IS NULL`,
		HashToken(token)).Scan(&sessionID)
	if err == pgx.ErrNoRows {
		return "", nil
	}
	return sessionID, err
}
