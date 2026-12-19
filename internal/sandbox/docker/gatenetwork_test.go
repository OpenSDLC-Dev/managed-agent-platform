package docker

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestResolveGateNetwork(t *testing.T) {
	id, owner := strings.Repeat("a", 64), strings.Repeat("b", 64)
	for _, tc := range []struct{ name, ref, expected, member, want string }{
		{"compose", "project_default", "", owner[:12], ""},
		{"standalone", "project_default", "", "", ""},
		{"pinned", "project_default", id, "", ""},
		{"network ID", id, "", owner, ""},
		{"other project", "project_default", "", strings.Repeat("c", 12), "attached"},
		{"truncated member", "project_default", "", owner[:3], "attached"},
		{"wrong pin", "project_default", strings.Repeat("d", 64), "", "SANDBOX_DOCKER_GATE_NETWORK_ID"},
		{"short pin", "project_default", id[:12], "", "SANDBOX_DOCKER_GATE_NETWORK_ID"},
		{"missing", "gone", "", "", "404"},
		{"incomplete", "incomplete", "", "", "incomplete"},
		{"different name", "elsewhere", "", "", "daemon returned"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != "GET" || r.URL.Path != "/networks/"+tc.ref || r.URL.RawQuery != "" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					w.WriteHeader(500)
					return
				}
				switch tc.ref {
				case "gone":
					http.Error(w, `{"message":"network gone not found"}`, 404)
				case "incomplete":
					_, _ = w.Write([]byte("{}"))
				default:
					_ = json.NewEncoder(w).Encode(map[string]any{"Id": id, "Name": "project_default", "Driver": "bridge", "Scope": "local", "Containers": map[string]any{owner: map[string]string{"Name": "project-executor-1"}}})
				}
			})
			p.gateNetwork = tc.ref
			err := p.ResolveGateNetwork(t.Context(), tc.expected, tc.member)
			if tc.want == "" {
				if err != nil || p.gateNetwork != id {
					t.Fatalf("gate network %q, error %v", p.gateNetwork, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), tc.ref) || p.gateNetwork != tc.ref {
				t.Errorf("gate network %q, error %v, want %q", p.gateNetwork, err, tc.want)
			}
		})
	}
}

func TestGateNetworkUsability(t *testing.T) {
	for _, tc := range []struct {
		name, driver, scope                  string
		internal, configOnly, attachable, ok bool
	}{
		{"default bridge", "bridge", "local", false, false, false, true},
		{"ordinary macvlan", "macvlan", "local", false, false, false, true},
		{"private network", "bridge", "local", true, false, false, false},
		{"config only", "bridge", "local", false, true, false, false},
		{"no network", "null", "local", false, false, false, false},
		{"host namespace", "host", "local", false, false, false, false},
		{"services only", "overlay", "swarm", false, false, false, false},
		{"attachable", "overlay", "swarm", false, false, true, true},
	} {
		n := gateNetworkInfo{Name: "test", ID: strings.Repeat("5", 64), Driver: tc.driver, Scope: tc.scope, Internal: tc.internal, ConfigOnly: tc.configOnly, Attachable: tc.attachable}
		if tc.scope == "swarm" {
			n.ID = "fsf1dmx3i9q75an49z36jycxd"
		}
		if err := n.check("test", n.ID, ""); (err == nil) != tc.ok {
			t.Errorf("%s: %v", tc.name, err)
		}
	}
}

func TestGateNetworkStartupCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		cancel()
		<-r.Context().Done()
	})
	p.gateNetwork = "bridge"
	if err := p.ResolveGateNetwork(ctx, "", ""); !errors.Is(err, context.Canceled) || !strings.Contains(err.Error(), "bridge") {
		t.Fatalf("startup error %v", err)
	}
}
