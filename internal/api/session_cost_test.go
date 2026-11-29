package api_test

import "testing"

func TestReportedSessionAndThreadMoney(t *testing.T) {
	s := newTestServer(t)
	sid := eventsFixture(t, s)
	path := "/v1/sessions/" + sid
	get := func(path string) map[string]any {
		t.Helper()
		status, body := s.do("GET", path, nil)
		if status != 200 {
			t.Fatalf("GET %s: %d %v", path, status, body)
		}
		return body
	}
	checkCost := func(record map[string]any, want string) {
		t.Helper()
		usage, _ := record["usage"].(map[string]any)
		cost, _ := usage["list_cost"].(map[string]any)
		if want == "" {
			if usage["list_cost"] != nil {
				t.Fatalf("%v expected an unavailable cost, got %v", record["id"], usage["list_cost"])
			}
			return
		}
		if cost["amount"] != want || cost["currency"] != "USD" {
			t.Fatalf("%v cost = %v, want %q USD", record["id"], usage["list_cost"], want)
		}
	}
	before := get(path)
	checkCost(before, "")
	if budget, exists := before["budget"]; !exists || budget != nil {
		t.Fatalf("fresh budget = %v, present = %t", budget, exists)
	}
	child := insertChild(t, s, sid, "idle")
	if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET usage=usage||'{"list_cost":{"amount":"14","currency":"USD"}}'::jsonb WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	checkCost(get(path), "14")
	if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET budget_usd_cents='30' WHERE id=$1`, sid); err != nil {
		t.Fatal(err)
	}
	for _, session := range []map[string]any{get(path), listData(t, get("/v1/sessions"))[0]} {
		checkCost(session, "14")
		budget, _ := session["budget"].(map[string]any)
		cap, _ := budget["max_list_cost"].(map[string]any)
		if budget["type"] != "limit" || cap["amount"] != "30" || cap["currency"] != "USD" {
			t.Fatalf("session budget = %v", budget)
		}
	}
	if _, err := s.pool.Exec(t.Context(), `UPDATE session_threads SET usage=usage||'{"list_cost":{"amount":"0","currency":"USD"}}'::jsonb WHERE id=$1`, child); err != nil {
		t.Fatal(err)
	}
	checkCost(get(path+"/threads/"+child), "0")
	for _, row := range listThreads(t, s, sid) {
		want := ""
		if row["id"] == child {
			want = "0"
		}
		checkCost(row, want)
		if _, ok := row["budget"]; ok {
			t.Fatal("thread exposes a separate cap")
		}
	}
	other := secondWorkspace(t, s)
	for _, url := range []string{path, path + "/threads", path + "/threads/" + child} {
		if status, _ := other.do("GET", url, nil); status != 404 {
			t.Fatalf("foreign GET %s returned %d", url, status)
		}
	}
	for _, bad := range []string{"0", "-1", "01", "1.02", ""} {
		if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET budget_usd_cents=$2 WHERE id=$1`, sid, bad); err == nil {
			t.Fatalf("stored invalid cap %q", bad)
		}
	}
	for _, bad := range []string{`{"amount":"0","currency":"EUR"}`, `{"amount":14,"currency":"USD"}`, `{"amount":"0.5","currency":"USD"}`, `null`} {
		if _, err := s.pool.Exec(t.Context(), `UPDATE sessions SET usage=jsonb_set(usage,'{list_cost}',$2::jsonb) WHERE id=$1`, sid, bad); err != nil {
			t.Fatal(err)
		}
		checkCost(get(path), "")
	}
}
