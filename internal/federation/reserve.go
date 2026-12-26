package federation

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// Use the issuer's identity across all its rules. Reserve in the same
// transaction as issuance, then read the database clock after any wait.
func (a assertion) reserve(ctx context.Context, tx pgx.Tx, issuer string) error {
	if len(a.replay) != 0 {
		if issuer == "" {
			return ErrDenied
		}
		result, err := tx.Exec(ctx, `INSERT INTO federation_assertions(issuer_url,jti_hash,expires_at) VALUES ($1,$2,$3)
    ON CONFLICT (issuer_url,jti_hash) DO UPDATE SET expires_at=EXCLUDED.expires_at
    WHERE federation_assertions.expires_at<=clock_timestamp()`, issuer, a.replay, a.until.UTC().Truncate(time.Microsecond).Add(time.Microsecond))
		if err != nil {
			return err
		}
		if result.RowsAffected() != 1 {
			return ErrDenied
		}
	}
	var now time.Time
	if err := tx.QueryRow(ctx, `SELECT clock_timestamp()`).Scan(&now); err != nil {
		return err
	}
	if !a.validAt(now) {
		return ErrDenied
	}
	return nil
}
