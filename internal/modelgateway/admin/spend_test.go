package admin_test

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/modelgateway/store"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

const spendPath = "/admin/v1/spend-limit"

func TestSpendLimitAdmin(t *testing.T) {
	e, m := newCookieAdmin(t, login.ModePassword, cookieOrigin, false)
	ctx := t.Context()
	request := func(headers http.Header, method, body string, status int, contains ...string) {
		t.Helper()
		got, _, raw := cookieAdminRequest(t, e, method, spendPath, body, headers)
		if got != status {
			t.Fatalf("%s %s got %d %s, want %d", method, body, got, raw, status)
		}
		for _, s := range contains {
			if !strings.Contains(raw, s) {
				t.Fatalf("missing %s in %s", s, raw)
			}
		}
	}
	cookies := map[string]http.Header{}
	for _, role := range []string{"admin", "billing", "developer", "user"} {
		id := domain.NewID(domain.PrefixPrincipal).String()
		_, err := e.pool.Exec(ctx, `INSERT INTO principals (id,issuer,subject,kind,role) VALUES ($1,'monthly',$2,'user',$2)`, id, role)
		if err != nil {
			t.Fatal(err)
		}
		s, err := m.Issue(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		cookies[role] = cookieAdminHeaders(s)
	}
	admin := cookies["admin"]
	request(admin, "GET", "", 200, `"currency":"CNY"`, `"limit_minor":null`, `"settled_cny":"0"`, `"reached":false`, `"resets_at":`)
	request(admin, "PUT", `{"limit_minor":0}`, 200, `"reached":true`)
	request(admin, "PUT", `{"limit_minor":1}`, 200, `"limit_minor":1`, `"reached":false`)
	for _, bad := range []string{`{}`, `null`, `{"LIMIT_MINOR":0}`, `{"limit_minor":-1}`, `{"limit_minor":2.1}`, `{"limit_minor":"1"}`, `{"limit_minor":9223372036854775808}`, `{"limit_minor":null,"limit_minor":2}`, `{"limit_minor":null,"currency":"USD"}`, `{"limit_minor":null}{}`} {
		request(admin, "PUT", bad, 400)
	}
	for _, role := range []string{"billing", "developer", "user"} {
		request(cookies[role], "GET", "", 403)
	}
	for _, role := range []string{"billing", "developer", "user"} {
		request(cookies[role], "PUT", `{"limit_minor":null}`, 403)
	}
	request(http.Header{"X-Api-Key": {bootstrap}}, "PUT", `{"limit_minor":null}`, 401)
	request(admin, "GET", "", 200, `"limit_minor":1`)
	request(admin, "PUT", `{"limit_minor":null}`, 200, `"limit_minor":null`)
}

func TestSpendLimitMutationRechecksAuthority(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	f := newGrantFixture(t, ctx)
	body := newGrantBody(ctx)
	body.prefix = strings.NewReader(`{"limit_minor":2`)
	call := startGrantRequest(t, ctx, f.handler, "PUT", spendPath, body, cookieAdminHeaders(f.issued))
	call.await(t, body.entered, "spend limit request body")
	if _, err := f.e.pool.Exec(ctx, `UPDATE principals SET role='developer' WHERE id=$1`, f.caller); err != nil {
		t.Fatal(err)
	}
	body.unblock()
	if rr := call.result(t); rr.Code != http.StatusForbidden {
		t.Fatalf("demoted admin: %d %s", rr.Code, rr.Body.String())
	}
	v, err := f.e.store.SpendLimit(ctx, workspace.Default)
	if err != nil || v.LimitMinor != nil {
		t.Fatalf("changed limit: %+v %v", v, err)
	}
}

func TestUsageShowsSettledCurrency(t *testing.T) {
	e := newEnv(t, false)
	id := e.deployment(e.provider("deepseek", deepseekBoth), "chat")
	u := row("key", "meter", id, &store.Tokens{Input: 5})
	e.record(u)
	for _, currency := range []string{"CNY", "USD"} {
		e.ok(e.admin("POST", "/admin/v1/deployments/"+id, map[string]any{
			"price_currency": currency,
			"prices":         map[string]any{"input": 2000, "output": 0, "cache_read": 0, "cache_write": 0},
		}), "set price")
		e.record(u)
	}
	rows := (reply{body: e.ok(e.admin("GET", "/admin/v1/usage/requests", nil), "read usage")}).list()
	if len(rows) != 3 {
		t.Fatalf("got %d requests, want 3", len(rows))
	}
	for i, want := range []any{"USD", "CNY", nil} {
		if got, ok := rows[i]["cost_currency"]; !ok || got != want {
			t.Errorf("request %d currency = %v (present %v), want %v", i, got, ok, want)
		}
	}
}
