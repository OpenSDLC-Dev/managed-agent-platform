package api_test

import (
	"net/http"
	"slices"
	"strings"
	"testing"
)

// Oct 31 rescheduling lease, rows 10 and 13. The failing Bearer was
// redacted. Test the undigested poll secret and both credential families.
func TestHeartbeatBearerRefusal(t *testing.T) {
	s := newTestServer(t)
	_, env, _, _, key := storeWorker(t, s, "heartbeat-auth")
	work, secret, token := pollItem(t, s, env, key)
	bundle, ok := secret.(string)
	if !ok || token == "" || bundle == "" {
		t.Fatal("empty poll credentials")
	}
	path := "/v1/environments/" + env + "/work/" + work
	if st := status(t, s, http.MethodPost, path+"/ack", nil, asBearer(key)); st != 200 {
		t.Fatalf("ack = %d", st)
	}
	beat := path + "/heartbeat"
	recorded := beat + "?beta=true&desired_ttl_seconds=10&expected_last_heartbeat=NO_HEARTBEAT"
	expired := issueKey(t, s.pool, env, "expired")
	if tag, err := s.pool.Exec(t.Context(), `UPDATE environment_keys SET expires_at=clock_timestamp()-interval '1 second' WHERE environment_id=$1 AND name='expired'`, env); err != nil || tag.RowsAffected() != 1 {
		t.Fatalf("expire: %v", err)
	}
	revoked := issueViaConsole(t, s, env, "revoked")
	revokeViaConsole(t, s, env, "revoked")
	refuse := func(t *testing.T, method, url, bearer, message string, retry, noStore bool) {
		t.Helper()
		res, body, raw := s.workReq(t, method, url, bearer, nil)
		if bearer != "" && strings.Contains(raw, bearer) {
			t.Fatal("echoed a credential")
		}
		wantErrMsg(t, res.StatusCode, body, 401, "authentication_error", message)
		if id := res.Header.Get("Request-Id"); id == "" || body["request_id"] != id {
			t.Error("wrong request ID")
		}
		var cc, hint []string
		if retry {
			hint = []string{"false"}
		}
		if noStore {
			cc = []string{"no-store"}
		}
		if !slices.Equal(res.Header.Values("Cache-Control"), cc) || !slices.Equal(res.Header.Values("X-Should-Retry"), hint) {
			t.Errorf("cache=%q retry=%q", res.Header.Values("Cache-Control"), res.Header.Values("X-Should-Retry"))
		}
	}
	const invalid = "Invalid bearer token"
	for _, tc := range []struct {
		label, method, url, bearer, message string
		retry, uncached                     bool
	}{
		{"poll-envelope", "POST", recorded, bundle, invalid, true, true},
		{"unknown", "POST", beat, "not-issued", invalid, true, true},
		{"expired", "POST", beat, expired, invalid, true, true},
		{"escaped", "POST", path + "/%68eartbeat", "not-issued", invalid, true, true},
		{"sessions", "POST", recorded, "wtk_unknown", invalid, false, true},
		{"revoked", "POST", recorded, revoked, revokedKeyMessage, false, false},
		{"empty", "POST", beat, "", "missing Authorization: Bearer environment key", false, false},
		{"ack", "POST", path + "/ack", expired, deadKeyMessage, true, false},
		{"stop", "POST", path + "/stop", "wtk_unknown", "invalid sessions token", false, false},
		{"GET", "GET", beat, expired, deadKeyMessage, true, false},
		{"redirect", "POST", path + "/xx/../heartbeat", expired, deadKeyMessage, true, false},
		{"encoded-slash", "POST", path + "%2Fheartbeat", expired, deadKeyMessage, true, false},
		{"extra", "POST", beat + "/extra", expired, deadKeyMessage, true, false},
	} {
		t.Run(tc.label, func(t *testing.T) { refuse(t, tc.method, tc.url, tc.bearer, tc.message, tc.retry, tc.uncached) })
	}
	// A refused request must not advance the lease. The decoded token still
	// succeeds with NO_HEARTBEAT and the same requested TTL.
	res, body, _ := s.workReq(t, "POST", recorded, token, nil)
	if res.StatusCode != 200 || body["lease_extended"] != true || body["state"] != "active" || body["ttl_seconds"] != float64(10) {
		t.Fatalf("heartbeat HTTP %d state %v extended %v TTL %v", res.StatusCode, body["state"], body["lease_extended"], body["ttl_seconds"])
	}
	workerLease{s: s, id: work}.expire(t)
	t.Run("expired-sessions", func(t *testing.T) { refuse(t, "POST", beat, token, invalid, false, true) })
}
