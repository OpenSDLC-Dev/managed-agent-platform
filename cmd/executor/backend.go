package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/executor"
	"github.com/jackc/pgx/v5/pgxpool"
)

var errBackendUsage = errors.New("usage: executor backend status | executor backend switch --from CURRENT_ID --to TARGET_ID")

func backendCommand(ctx context.Context, args []string, out io.Writer) error {
	status := len(args) == 2 && args[0] == "backend" && args[1] == "status"
	if !status && (len(args) != 6 || args[0] != "backend" || args[1] != "switch" ||
		args[2] != "--from" || args[4] != "--to" || strings.TrimSpace(args[3]) == "" ||
		strings.TrimSpace(args[5]) == "" || args[3] == args[5]) {
		return errBackendUsage
	}
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL is required")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	target, err := sandboxProvider(ctx, nil)
	if err != nil {
		return err
	}

	// The maintenance path must not migrate the database or bind an empty one.
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		return errors.New("could not parse DATABASE_URL")
	}
	defer pool.Close()
	if status {
		current, err := executor.CurrentBackend(ctx, pool)
		if err != nil {
			return err
		}
		id, err := target.BackendID(ctx)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(out, "current=%s\ntarget=%s\n", current, id)
		return err
	}
	revoked, err := executor.SwitchBackend(ctx, pool, target, args[3], args[5])
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(out, "current=%s\nrevoked_cloud_gate_tokens=%d\n", args[5], revoked)
	return err
}
