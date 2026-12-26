package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"regexp"

	"github.com/jackc/pgx/v5"
)

var helmSharedID = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,128}$`)

// CheckExistingBinding checks the same deployment boundary as migration
// without claiming a database or changing its sharing policy. Hold the
// migration lock until the maintenance transaction has finished.
func CheckExistingBinding(ctx context.Context, tx pgx.Tx) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock_shared($1)`, migrateLockID); err != nil {
		return fmt.Errorf("lock database binding: %w", err)
	}
	return checkDatabaseBinding(ctx, tx, false)
}

// The first successful external Helm migration owns this database. The
// advisory lock serializes the first claim with all other migrations. Use
// one database-wide marker even if two DSNs specify different search paths.
func checkDatabaseBinding(ctx context.Context, tx pgx.Tx, migrate bool) error {
	release := os.Getenv("DATABASE_HELM_RELEASE")
	shared := os.Getenv("DATABASE_HELM_SHARED_ID")
	if shared != "" && (release == "" || !helmSharedID.MatchString(shared)) {
		return errors.New("invalid DATABASE_HELM_SHARED_ID or missing DATABASE_HELM_RELEASE")
	}
	var bound bool
	// Unbound installations can use a private schema without USAGE on
	// public. Check the catalog first. A binding we cannot read must still
	// stop migration.
	if err := tx.QueryRow(ctx, `SELECT EXISTS (
		SELECT 1 FROM pg_catalog.pg_class c
		JOIN pg_catalog.pg_namespace n ON n.oid = c.relnamespace
		WHERE n.nspname = 'public' AND c.relname = 'map_helm_binding'
	)`).Scan(&bound); err != nil {
		return err
	}
	if !bound {
		if release == "" {
			return nil
		}
		if !migrate {
			return errors.New("database has no binding for this Helm release")
		}
		if _, err := tx.Exec(ctx, `CREATE TABLE public.map_helm_binding (
			singleton boolean PRIMARY KEY DEFAULT true CHECK (singleton),
			release_name text NOT NULL,
			shared_id text NOT NULL
		)`); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO public.map_helm_binding (release_name, shared_id) VALUES ($1, $2)`, release, shared)
		return err
	}

	var owner, group string
	if err := tx.QueryRow(ctx, `SELECT release_name, shared_id FROM public.map_helm_binding WHERE singleton`).Scan(&owner, &group); err != nil {
		return err
	}
	if group != "" {
		if shared == group {
			return nil
		}
		return errors.New("database requires the same externalDatabase.sharedId on every release, including after rollback. Verify the target database and redeploy with the ID used to enable sharing")
	}
	if release == "" || owner != release {
		return fmt.Errorf("database is bound to Helm release %q, check the target database and release namespace/name", owner)
	}
	// Only the original release can opt an existing private binding into sharing.
	if shared != "" {
		if !migrate {
			return errors.New("database is not configured for shared Helm access")
		}
		_, err := tx.Exec(ctx, `UPDATE public.map_helm_binding SET shared_id=$1 WHERE singleton`, shared)
		return err
	}
	return nil
}
