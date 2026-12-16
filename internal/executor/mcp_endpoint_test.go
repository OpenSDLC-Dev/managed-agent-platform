package executor

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

type mcpNoRequest struct{ called bool }

func (p *mcpNoRequest) RoundTrip(*http.Request) (*http.Response, error) {
	p.called = true
	return nil, errors.New("unexpected HTTP request")
}

func TestMCPStoredShortHostStopsBeforeDispatch(t *testing.T) {
	for _, op := range []string{"discover", "call"} {
		t.Run(op, func(t *testing.T) {
			h := mcpHarness(t)
			target := [2]string{"docs", "https://intranet:8443/mcp"}
			probe := &mcpNoRequest{}
			h.exec.mcpHTTP = &http.Client{Transport: probe}
			if op == "discover" {
				h.declareMCPServers(t, target)
			} else {
				h.declareListedMCPServers(t, target)
				h.appendMCPToolUse(t, "docs", "search", `{}`)
			}
			h.enqueueMCP(t)
			h.stepOnce(t)
			if probe.called || h.liveOf(t, queue.MCPExec) != 0 {
				t.Fatal("invalid stored endpoint was retried or dialed")
			}
			if op == "discover" {
				row := h.catalog(t)["docs"]
				if row.status != "failed" || !strings.Contains(row.reason, "fully qualified") {
					t.Errorf("discovery: %+v", row)
				}
			} else {
				results := h.mcpResults(t)
				if len(results) != 1 || results[0]["is_error"] != true {
					t.Errorf("call: %v", results)
				}
			}
		})
	}
}
