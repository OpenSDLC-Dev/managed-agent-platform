package api_test

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/login"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
)

func TestConsoleSessionDirectory(t *testing.T) {
	s := newNativeServer(t, login.ModeOIDC)
	admin := seedMember(t, s, "Ada", "admin", "console")
	dev := seedMember(t, s, "Sam", "developer", "console")
	headers := func(id string) http.Header {
		cookie, session := s.issue(id)
		return nativeHeaders(cookie, session.CSRFToken)
	}
	adminHeaders, devHeaders := headers(admin), headers(dev)
	viewerHeaders := headers(seedMember(t, s, "viewer", "user", "console"))
	limited := seedOrganizationMember(t, s, "limited", "developer", "console")
	grantFixture(t, s.pool, limited, "limited_developer")
	limitedHeaders := headers(limited)
	expectManagement(t, s, "GET", "/api/organizations/default/proxy/v1/agents", "", limitedHeaders, 200)
	s.key, _ = issueOwnedHTTP(t, s, adminHeaders, "directory fixture", nil)
	const base = "/api/console/organizations/default/workspaces/default"
	for _, path := range []string{base + "/sessions", base + "/session_creators"} {
		expectManagement(t, s, "GET", path, "", http.Header{"X-Api-Key": {s.key}}, 401)
		expectManagement(t, s, "GET", path, "", viewerHeaders, 403)
		expectManagement(t, s, "GET", path, "", limitedHeaders, 403)
		expectManagement(t, s, "GET", path, "", nil, 401)
		expectManagement(t, s, "POST", path, "{}", devHeaders, 405)
		expectManagement(t, s, "GET", strings.Replace(path, "workspaces/default", "workspaces/missing", 1), "", devHeaders, 404)
	}
	agent, env := fixture(t, s.tserver)
	input := map[string]any{"agent": agent, "environment_id": env}
	first := createSession(t, s.tserver, input)["id"].(string)
	body, _ := json.Marshal(input)
	var browser struct{ ID string }
	if err := json.Unmarshal(expectManagement(t, s, "POST", "/api/organizations/default/proxy/v1/sessions", string(body), devHeaders, 200), &browser); err != nil {
		t.Fatal(err)
	}
	last := createSession(t, s.tserver, input)["id"].(string)
	unknown := createSession(t, s.tserver, input)["id"].(string)
	if _, err := s.pool.Exec(t.Context(), "UPDATE sessions SET created_by=NULL WHERE id=$1", unknown); err != nil {
		t.Fatal(err)
	}
	if _, err := s.pool.Exec(t.Context(), "UPDATE sessions SET archived_at=now() WHERE id=$1", last); err != nil {
		t.Fatal(err)
	}
	other := secondWorkspace(t, s.tserver)
	oa, oe := fixture(t, other)
	outsider := seedOrganizationMember(t, s, "Research author", "developer", "console")
	if _, err := s.pool.Exec(t.Context(), `INSERT INTO workspace_memberships(workspace_id,principal_id,role) VALUES('research',$1,'developer')`, outsider); err != nil {
		t.Fatal(err)
	}
	foreignHeaders := headers(outsider)
	foreignHeaders.Set("x-workspace-id", "wrkspc_00000000000000000000000002")
	foreignBody, _ := json.Marshal(map[string]any{"agent": oa, "environment_id": oe})
	var foreign struct{ ID string }
	if err := json.Unmarshal(expectManagement(t, s, "POST", "/api/organizations/default/proxy/v1/sessions", string(foreignBody), foreignHeaders, 200), &foreign); err != nil {
		t.Fatal(err)
	}
	type creator struct{ ID, Name, Type string }
	type row struct {
		ID, Status string
		CreatedBy  *creator `json:"created_by"`
	}
	read := func(q string) (out struct {
		Data []row
		Next string `json:"next_page"`
		Prev string `json:"prev_page"`
	}) {
		t.Helper()
		if err := json.Unmarshal(expectManagement(t, s, "GET", base+"/sessions?"+q, "", devHeaders, 200), &out); err != nil {
			t.Fatal(err)
		}
		return
	}
	owner := principal.PublicID(admin, "user")
	q := "order=asc&include_archived=true&limit=1&creator=" + owner
	a := read(q)
	if len(a.Data) != 1 || a.Data[0].ID != first || a.Next == "" || a.Data[0].CreatedBy == nil || a.Data[0].CreatedBy.ID != owner || a.Data[0].CreatedBy.Name != "Ada" {
		t.Fatalf("first page %+v", a)
	}
	b := read(q + "&page=" + url.QueryEscape(a.Next))
	if len(b.Data) != 1 || b.Data[0].ID != last || b.Data[0].Status != "terminated" || b.Prev == "" || b.Next != "" {
		t.Fatalf("second page %+v", b)
	}
	if prev := read(q + "&page=" + url.QueryEscape(b.Prev)); len(prev.Data) != 1 || prev.Data[0].ID != first {
		t.Fatalf("previous page %+v", prev)
	}
	me := read("creator=" + principal.PublicID(dev, "user"))
	if len(me.Data) != 1 || me.Data[0].ID != browser.ID || me.Data[0].CreatedBy == nil || me.Data[0].CreatedBy.Type != "user" {
		t.Fatalf("browser creator %+v", me)
	}
	if got := read("id=" + unknown); len(got.Data) != 1 || got.Data[0].CreatedBy != nil {
		t.Fatalf("unknown creator %+v", got)
	}
	if got := read("id=" + foreign.ID); len(got.Data) != 0 {
		t.Fatalf("foreign session %+v", got)
	}
	if got := read("creator=" + principal.PublicID(outsider, "user")); len(got.Data) != 0 {
		t.Fatalf("foreign creator %+v", got)
	}
	var choices struct{ Data []creator }
	if err := json.Unmarshal(expectManagement(t, s, "GET", base+"/session_creators", "", devHeaders, 200), &choices); err != nil {
		t.Fatal(err)
	}
	if len(choices.Data) != 2 || choices.Data[0].Name != "Ada" || choices.Data[1].Name != "Sam" {
		t.Fatalf("choices %+v", choices)
	}
	researchCreators := strings.Replace(base, "workspaces/default", "workspaces/wrkspc_00000000000000000000000002", 1) + "/session_creators"
	if err := json.Unmarshal(expectManagement(t, s, "GET", researchCreators, "", foreignHeaders, 200), &choices); err != nil || len(choices.Data) != 1 || choices.Data[0].ID != principal.PublicID(outsider, "user") {
		t.Fatalf("research choices %+v, err=%v", choices, err)
	}
	// An automatic run can borrow a principal's authority without being
	// attributed to that person. This survives changing the deployment owner.
	depl := createDeployment(t, s.tserver, deploymentBody(agent, env))["id"].(string)
	if _, err := s.pool.Exec(t.Context(), "UPDATE sessions SET deployment_id=$2 WHERE id=$1", unknown, depl); err != nil {
		t.Fatal(err)
	}
	if got := read("creator=" + depl); len(got.Data) != 1 || got.Data[0].CreatedBy == nil || got.Data[0].CreatedBy.Type != "deployment" || got.Data[0].CreatedBy.Name != "Daily order report" {
		t.Fatalf("scheduled creator %+v", got)
	}
	var service struct{ ID string }
	if err := json.Unmarshal(expectManagement(t, s, "POST", serviceAccountsPath, `{"name":"worker","default_workspace_role":"developer"}`, adminHeaders, 200), &service); err != nil {
		t.Fatal(err)
	}
	s.key, _ = issueOwnedHTTP(t, s, adminHeaders, "Worker token", &service.ID)
	serviceSession := createSession(t, s.tserver, input)["id"].(string)
	if got := read("creator=" + service.ID); len(got.Data) != 1 || got.Data[0].ID != serviceSession || got.Data[0].CreatedBy == nil || got.Data[0].CreatedBy.Name != "worker" {
		t.Fatalf("service account %+v", got)
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET usage=usage||'{"list_cost":{"amount":"187","currency":"CNY"}}'::jsonb,budget_minor='250' WHERE id=$1`, first); err != nil {
		t.Fatal(err)
	}
	var costs struct {
		Data []struct {
			Budget *struct {
				Cap struct{ Amount string } `json:"max_list_cost"`
			} `json:"budget"`
			Usage struct {
				Cost *struct{ Amount, Currency string } `json:"list_cost"`
			} `json:"usage"`
		}
	}
	if err := json.Unmarshal(expectManagement(t, s, "GET", base+"/sessions?creator="+owner+"&include_archived=true&order=asc", "", devHeaders, 200), &costs); err != nil || len(costs.Data) != 2 || costs.Data[0].Usage.Cost == nil || costs.Data[0].Usage.Cost.Amount != "187" || costs.Data[1].Usage.Cost != nil {
		t.Fatalf("stored vs unavailable cost %+v, err=%v", costs, err)
	}
	if costs.Data[0].Budget == nil || costs.Data[0].Budget.Cap.Amount != "250" || costs.Data[1].Budget != nil {
		t.Fatalf("directory budgets %+v", costs.Data)
	}
	expectManagement(t, s, "GET", base+"/sessions?creator=%00", "", devHeaders, 400)
	if status, public := s.do("GET", "/v1/sessions/"+first, nil); status != 200 || public["created_by"] != nil {
		t.Fatalf("public session response contains private directory data, status %d", status)
	}
	status, publicList := s.do("GET", "/v1/sessions?include_archived=true", nil)
	if status != http.StatusOK {
		t.Fatalf("public list status %d", status)
	}
	foundPriced := false
	for _, session := range listData(t, publicList) {
		usage, hasUsage := session["usage"].(map[string]any)
		_, hasCost := usage["list_cost"]
		_, hasCreator := session["created_by"]
		if !hasUsage || hasCost != (session["id"] == first) || hasCreator {
			t.Fatalf("public list row %v: usage object=%t, list_cost=%t, created_by=%t", session["id"], hasUsage, hasCost, hasCreator)
		}
		if session["id"] == first {
			foundPriced = true
		}
	}
	if !foundPriced {
		t.Fatal("public list did not include the session with a stored cost")
	}
	if got := read("creator=" + strings.Replace(owner, "user_", "svac_", 1)); len(got.Data) != 0 {
		t.Fatalf("wrong creator kind matched %+v", got)
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE principals SET status='deactivated',email='',display_name='' WHERE id=$1`, dev); err != nil {
		t.Fatal(err)
	}
	scrubbed := principal.PublicID(dev, "user")
	var historical struct{ Data []row }
	if err := json.Unmarshal(expectManagement(t, s, "GET", base+"/sessions?creator="+scrubbed, "", adminHeaders, 200), &historical); err != nil || len(historical.Data) != 1 || historical.Data[0].ID != browser.ID || historical.Data[0].CreatedBy == nil || historical.Data[0].CreatedBy.Name != scrubbed {
		t.Fatalf("scrubbed creator %+v, err=%v", historical, err)
	}
}
