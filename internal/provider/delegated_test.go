package provider_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/anthropic"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/provider/openai"
)

func TestDelegatedRouteUsesOnlyTheCurrentClaim(t *testing.T) {
	routes, err := provider.LoadRoutes(writeConfig(t, `[
	  {"model":"gateway","protocol":"anthropic","base_url":"http://gateway","delegated_inference":true},
	  {"model":"vendor","protocol":"openai","base_url":"https://vendor.example","api_key":"vendor-key"}
	]`))
	if err != nil {
		t.Fatal(err)
	}
	reg, err := provider.NewRegistry(routes, factories)
	if err != nil {
		t.Fatal(err)
	}
	descriptor, _ := reg.Describe("gateway")
	for _, token := range []string{"itk_first", "itk_second"} {
		for model, want := range map[string]string{"gateway": token, "vendor": "vendor-key"} {
			p, err := reg.ProviderForClaim(model, token)
			if err != nil {
				t.Fatal(err)
			}
			if p.(*fakeProvider).cfg.APIKey != want {
				t.Errorf("%s: wrong credential", model)
			}
		}
		if got, _ := reg.Describe("gateway"); got != descriptor {
			t.Error("claim changed the route's thinking identity")
		}
	}
	if _, err := reg.Provider("gateway"); err == nil {
		t.Error("delegated route accepted a call without a claim")
	}
	if _, err := reg.ProviderForClaim("gateway", ""); err == nil {
		t.Error("delegated route accepted an empty claim")
	}
	if _, err := reg.ProviderForClaim("missing", "itk_private"); err == nil || strings.Contains(err.Error(), "itk_private") {
		t.Error("missing route must fail without exposing the token")
	}
}

func TestDelegatedRouteRefusesStaticCredentials(t *testing.T) {
	t.Setenv("DELEGATED_TEST_KEY", "static")
	for _, fields := range []string{
		`"api_key":"static"`,
		`"api_key_env":"DELEGATED_TEST_KEY"`,
	} {
		if _, err := provider.LoadRoutes(writeConfig(t, `[{"model":"*","protocol":"anthropic","base_url":"http://gateway","delegated_inference":true,`+fields+`}]`)); err == nil || !strings.Contains(err.Error(), "delegated_inference excludes api_key and api_key_env") {
			t.Errorf("competing credential %s returned the wrong error: %v", fields, err)
		}
	}
	for _, cfg := range []provider.Config{
		{APIKey: "static"},
		{Headers: map[string]string{"Authorization": "Bearer static"}},
		{Headers: map[string]string{"X-Api-Key": "static"}},
	} {
		cfg.Protocol, cfg.BaseURL, cfg.DelegatedInference = "anthropic", "http://gateway", true
		if _, err := provider.NewRegistry([]provider.Route{{Model: "*", Config: cfg}}, factories); err == nil {
			t.Error("accepted a delegated route with static auth")
		}
	}
}

func TestSpendRefusalRequiresDelegatedGateway(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("X-Should-Retry", "false")
		w.Header().Set(provider.SpendRefusalHeader, "work/7")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"limit for private-token"}}`))
	}))
	t.Cleanup(srv.Close)
	for protocol, newProvider := range map[string]provider.Factory{"anthropic": anthropic.New, "openai": openai.New} {
		t.Run(protocol, func(t *testing.T) {
			for _, delegated := range []bool{false, true} {
				p, err := newProvider(provider.Config{Protocol: protocol, Model: "meter", APIKey: "private-token", BaseURL: srv.URL, DelegatedInference: delegated})
				if err != nil {
					t.Fatal(err)
				}
				_, err = p.Generate(t.Context(), provider.Request{Messages: []provider.Message{{Role: "user", Content: []byte(`"hello"`)}}})
				var refusal *provider.SpendRefusal
				if err == nil || errors.As(err, &refusal) != delegated || strings.Contains(err.Error(), "private-token") {
					t.Fatalf("delegated=%v unexpected response: %v", delegated, err)
				}
				if delegated && (refusal.CallID != "work/7" || !strings.HasPrefix(refusal.Message, "limit for ")) {
					t.Fatalf("unexpected refusal %+v", refusal)
				}
			}
		})
	}
}
