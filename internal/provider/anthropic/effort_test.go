package anthropic_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modeltest"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
)

func TestGenerateEffort(t *testing.T) {
	for _, effort := range []domain.ModelEffort{"", "low", "medium", "high", "xhigh", "max"} {
		t.Run(string(effort), func(t *testing.T) {
			f := &fakeServer{sse: []string{
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
				`{"type":"message_stop"}`,
			}}
			p := start(t, f)
			s, err := p.Generate(context.Background(), provider.Request{Effort: effort, Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}}})
			if err != nil {
				t.Fatal(err)
			}
			collect(t, s)
			if _, ok := f.gotBody["thinking"]; ok {
				t.Fatal("sent thinking without opting in")
			}
			if effort == "" {
				if _, ok := f.gotBody["output_config"]; ok {
					t.Fatalf("omitted effort sent output_config: %v", f.gotBody)
				}
			} else {
				config, _ := f.gotBody["output_config"].(map[string]any)
				if config["effort"] != string(effort) {
					t.Fatalf("output_config = %v", config)
				}
			}
		})
	}
}

func TestLiveModelDefaultsOnWire(t *testing.T) {
	for _, tc := range []struct {
		name, thinking, defaultEffort string
		agentEffort                   domain.ModelEffort
		wantEffort                    any
	}{
		{"default", "adaptive", "high", "", "high"},
		{"agent override", "adaptive", "high", "low", "low"},
		{"thinking only", "adaptive", "", "", nil},
		{"effort only", "", "high", "", "high"},
		{"unset", "", "", "", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeServer{t: t, sse: []string{
				`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":1}}`,
				`{"type":"message_stop"}`,
			}}
			srv := httptest.NewServer(http.HandlerFunc(f.handler))
			defer srv.Close()
			t.Setenv(modeltest.LiveEnv, "1")
			t.Setenv("MODEL_PROTOCOL", "anthropic")
			t.Setenv("MODEL_ID", "upstream-model")
			t.Setenv("MODEL_API_KEY", testAPIKey)
			t.Setenv("MODEL_BASE_URL", srv.URL)
			t.Setenv("MODEL_THINKING", tc.thinking)
			t.Setenv("MODEL_EFFORT", tc.defaultEffort)
			cfg := modeltest.Endpoint(t, modeltest.LiveEnv, "anthropic")
			p, err := cfg.Registry(t).Provider("agent-model")
			if err != nil {
				t.Fatal(err)
			}
			s, err := p.Generate(t.Context(), provider.Request{
				Effort: tc.agentEffort, Messages: []provider.Message{{Role: "user", Content: json.RawMessage(`"hi"`)}},
			})
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			collect(t, s)
			thinking, _ := f.gotBody["thinking"].(map[string]any)
			config, _ := f.gotBody["output_config"].(map[string]any)
			if got := f.gotBody["model"]; got != "upstream-model" {
				t.Errorf("model = %v, want upstream-model", got)
			}
			if (tc.thinking == "" && thinking != nil) || (tc.thinking != "" && thinking["type"] != tc.thinking) {
				t.Errorf("thinking = %v, want %q", thinking, tc.thinking)
			}
			if config["effort"] != tc.wantEffort || (tc.wantEffort == nil && config != nil) {
				t.Errorf("output_config = %v, want effort %v", config, tc.wantEffort)
			}
		})
	}
}
