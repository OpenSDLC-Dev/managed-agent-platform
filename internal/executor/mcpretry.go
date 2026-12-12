package executor

import (
	"fmt"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// Only preparation can spend this budget. Nothing has dispatched a tool.
// Threads starting discovery together share a pass. Each tool use gets
// its own budget even when the queue item is shared.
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
	for key, n := range retry {
		if strings.HasPrefix(key, discoveryLookup+":") {
			pending[key] = n
		}
	}
	for _, u := range calls {
		if n := retry[u.id.String()]; n > 0 {
			pending[u.id.String()] = n
		}
	}
	return pending
}

func lookupDelay(faults int) time.Duration {
	if faults == 0 {
		return 2 * time.Second
	}
	return 4 * time.Second
}

func (th threadServers) lookupID() string {
	return fmt.Sprintf("%s:%s:%d", discoveryLookup, th.id, th.generation)
}

// A failed listing can be rediscovered on a later work item. Exclude
// completed threads while this item finishes other work cycles.
const discoverySettled = -1

func hasPendingDiscovery(retry queue.MCPLookupRetry) bool {
	for key, n := range retry {
		if strings.HasPrefix(key, discoveryLookup+":") && n != discoverySettled {
			return true
		}
	}
	return false
}

// A directed message can restart one child while its peers keep the
// same item. Finish the earlier pass first. Each new generation starts
// with a full budget, even if it declares the same URLs.
func discoveryBatch(item *queue.Item, threads []threadServers) ([]threadServers, int) {
	next := make(queue.MCPLookupRetry)
	var batch []threadServers
	attempts := 0
	for _, th := range threads {
		if len(th.servers) == 0 {
			continue
		}
		key := th.lookupID()
		n := item.MCPLookup[key]
		next[key] = n
		if n > attempts {
			attempts = n
			batch = batch[:0]
		}
		if n == attempts {
			batch = append(batch, th)
		}
	}
	item.MCPLookup = next
	return batch, attempts
}
