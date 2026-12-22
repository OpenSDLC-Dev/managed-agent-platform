package executor

import (
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

type mcpNoRequest struct{ called bool }

func (p *mcpNoRequest) RoundTrip(*http.Request) (*http.Response, error) {
	p.called = true
	return nil, errors.New("unexpected HTTP request")
}

func TestMCPStoredInvalidHostStopsBeforeDispatch(t *testing.T) {
	for _, host := range []string{"intranet", "K.example"} {
		for _, op := range []string{"discover", "call"} {
			t.Run(host+"/"+op, func(t *testing.T) {
				h := mcpHarness(t)
				h.setNetworking(t, domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{"k.example"}})
				target := [2]string{"docs", "https://" + host + ":8443/mcp"}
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
}

func TestMCPEncodedHostAtDispatch(t *testing.T) {
	const spelling = "%E2%84%AA.example"
	target := [2]string{"docs", "https://" + spelling + ":8443/mcp"}
	for _, op := range []string{"discover", "call"} {
		for _, allowed := range []string{"k.example", "*.example", "flag"} {
			t.Run(op+"/"+allowed, func(t *testing.T) {
				h := mcpHarness(t)
				net := domain.Networking{Type: domain.NetLimited, AllowedHosts: []string{allowed}}
				if allowed == "flag" {
					net.AllowedHosts = nil
					net.AllowMCPServers = true
				}
				h.setNetworking(t, net)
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
				if probe.called != (allowed != "k.example") {
					t.Fatalf("dispatched = %t", probe.called)
				}
				if probe.called {
					return
				}
				if h.liveOf(t, queue.MCPExec) != 0 {
					t.Fatal("a blocked server was retried")
				}
				if op == "discover" {
					if row := h.catalog(t)["docs"]; row.status != "failed" || !strings.Contains(row.reason, spelling) {
						t.Errorf("discovery: %+v", row)
					}
				} else {
					results := h.mcpResults(t)
					if len(results) != 1 || results[0]["is_error"] != true {
						t.Fatalf("call: %v", results)
					}
					blocks := blocksOf(t, results[0])
					if len(blocks) != 1 || !strings.Contains(blocks[0]["text"].(string), spelling) {
						t.Errorf("message: %v", blocks)
					}
				}
			})
		}
	}
}
