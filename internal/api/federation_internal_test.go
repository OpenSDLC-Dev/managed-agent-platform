package api

import (
	"encoding/json"
	"maps"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func TestWorkloadGrantEnvelope(t *testing.T) {
	parse := func(body string) (url.Values, error) {
		req := httptest.NewRequest("POST", cliTokenPath, strings.NewReader(body))
		return oauthJSON(httptest.NewRecorder(), req)
	}
	encode := func(fields map[string]string) string {
		t.Helper()
		b, err := json.Marshal(fields)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	base := map[string]string{
		"grant_type": jwtBearerGrant, "federation_rule_id": "fdrl_01aaaaaaaaaaaaaaaaaaaaaaaa",
		"organization_id": clioauth.OrganizationID, "assertion": strings.Repeat("a", maxWorkloadAssertion),
	}
	for _, tc := range []struct{ space, want, account string }{
		{"", "", ""}, {"default", workspace.DefaultPublicID, "svac_01aaaaaaaaaaaaaaaaaaaaaaaa"},
		{workspace.DefaultPublicID, workspace.DefaultPublicID, ""},
		{"wrkspc_IO234567ABCDEFGHIJKLMNOPQR", "wrkspc_IO234567ABCDEFGHIJKLMNOPQR", ""},
	} {
		fields := maps.Clone(base)
		if tc.space != "" {
			fields["workspace_id"] = tc.space
		}
		if tc.account != "" {
			fields["service_account_id"] = tc.account
		}
		q, err := parse(encode(fields))
		if err != nil {
			t.Fatal(err)
		}
		in, err := parseWorkloadGrant(q)
		if err != nil || in.WorkspaceID != tc.want || in.OrganizationID != clioauth.OrganizationID || in.RuleID != fields["federation_rule_id"] || in.Assertion != base["assertion"] || in.ServiceAccountID != tc.account {
			t.Fatalf("grant mismatch: %v", err)
		}
	}
	for _, missing := range []string{"assertion", "grant_type", "organization_id", "federation_rule_id"} {
		fields := maps.Clone(base)
		delete(fields, missing)
		q, err := parse(encode(fields))
		if err != nil {
			continue
		}
		if _, err = parseWorkloadGrant(q); err == nil {
			t.Fatal("accepted missing", missing)
		}
	}
	for _, tc := range []struct{ key, value string }{
		{"assertion", base["assertion"] + "a"}, {"assertion", ""}, {"assertion", "a\x00b"},
		{"service_account_id", ""}, {"service_account_id", "user_123"}, {"federation_rule_id", "fdrl_"},
		{"workspace_id", ""}, {"workspace_id", "unsupported"}, {"workspace_id", "wrkspc_a"}, {"workspace_id", "wrkspc_0000000000000000000000000@"}, {"organization_id", "default"},
		{"organization_id", "00000000-0000-4000-8000-00000000000Z"}, {"scope", "org:admin"},
		{"client_id", clioauth.ClientID}, {"refresh_token", "a"}, {"grant_type", "refresh_token"},
	} {
		fields := maps.Clone(base)
		fields[tc.key] = tc.value
		q, err := parse(encode(fields))
		if err != nil {
			continue
		}
		if _, err = parseWorkloadGrant(q); err == nil {
			t.Fatal("accepted", tc.key)
		}
	}
	const refresh = `{"grant_type":"refresh_token","client_id":"native"}`
	for _, tc := range []struct {
		body  string
		valid bool
	}{
		{refresh + strings.Repeat(" ", maxOAuthInput-len(refresh)), true},
		{refresh + strings.Repeat(" ", maxOAuthInput+1-len(refresh)), false},
		{encode(base) + strings.Repeat(" ", maxOAuthInput), false},
		{encode(base) + `{}`, false},
		{`{"assertion":"a","assert\u0069on":"b"}`, false},
		{`{"assertion":null}`, false},
		{`{"grant_type":["refresh_token"]}`, false},
	} {
		if _, err := parse(tc.body); (err == nil) != tc.valid {
			t.Fatalf("JSON shape or byte bound len=%d, err=%v", len(tc.body), err)
		}
	}
}
