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
	return retry[operation] >= maxMCPLookupAttempts-1
}

// An interrupted call can disappear between claims. Keep only the
// budgets that can still be spent, including a discovery pass preempted
// by a newly runnable call.
func pendingMCPLookups(retry queue.MCPLookupRetry, calls []mcpToolUse) queue.MCPLookupRetry {
	if len(retry) == 0 {
		return nil
	}
	pending := make(queue.MCPLookupRetry)
	if n := retry[discoveryLookup]; n > 0 {
		pending[discoveryLookup] = n
	}
	for _, u := range calls {
		if n := retry[u.id.String()]; n > 0 {
			pending[u.id.String()] = n
		}
	}
	return pending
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
	if item.MCPLookup[fault.operation] > 0 {
		delay *= 2
	}
	return e.queue.RequeueMCPLookup(ctx, db, item, fault.operation, delay)
}
