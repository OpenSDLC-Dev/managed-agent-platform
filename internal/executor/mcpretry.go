package executor

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// Only preparation can spend this budget. Nothing has dispatched a tool.
// Discovery is one idempotent pass across all threads, while each tool
// use gets a separate budget even if it shares a work item.
const (
	maxMCPLookupAttempts = 3
	discoveryLookup      = "discovery"
	mcpLookupUnavailable = "MCP connection setup is temporarily unavailable after repeated attempts."
)

type mcpLookupFault struct {
	operation string
	cause     error
}

func (f *mcpLookupFault) Error() string { return f.cause.Error() }
func (f *mcpLookupFault) Unwrap() error { return f.cause }

func lastMCPLookup(retry queue.MCPLookupRetry, operation string) bool {
	return retry.Operation == operation && retry.Faults >= maxMCPLookupAttempts-1
}

// Called after the keeper has stopped, with the last acknowledged lease.
// Back off for seconds without waiting out the normal 15-minute lease.
func (e *Executor) recordMCPLookup(ctx context.Context, item *queue.Item, err error) error {
	var fault *mcpLookupFault
	if ctx.Err() != nil || !errors.As(err, &fault) {
		return err
	}
	if updateErr := e.requeueMCPLookup(ctx, e.pool, item, fault); updateErr != nil {
		return fmt.Errorf("record mcp lookup fault: %w", updateErr)
	}
	return err
}

func (e *Executor) requeueMCPLookup(ctx context.Context, db queue.DB, item *queue.Item, fault *mcpLookupFault) error {
	delay := 2 * time.Second
	if item.MCPLookup.Operation == fault.operation && item.MCPLookup.Faults > 0 {
		delay *= 2
	}
	return e.queue.RequeueMCPLookup(ctx, db, item, fault.operation, delay)
}
