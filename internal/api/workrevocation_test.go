package api_test

import (
	"net/http"
	"slices"
	"testing"
)

// The October 31 cleanup recordings list work in two archived environments.
// Two others poll after revocation. Only the lists carry the header.
// Exercise the same route before archival and keep unrelated 401s unchanged.
func TestRevokedKeyWorkListRetryHeader(t *testing.T) {
	s := newTestServer(t)
	for _, state := range []string{"active", "archived"} {
		t.Run(state, func(t *testing.T) {
			env := selfHostedEnv(t, s, "revoked-"+state)
			key := issueViaConsole(t, s, env, state)
			root := "/v1/environments/" + env
			path := root + "/work"
			live := s.doRaw(http.MethodGet, path, nil, asBearer(key))
			status, _ := s.decode(live)
			if status != http.StatusOK || len(live.Header.Values("X-Should-Retry")) != 0 {
				t.Fatalf("live list: %d retry=%q", status, live.Header.Values("X-Should-Retry"))
			}
			if state == "archived" {
				if code, _ := s.do(http.MethodPost, root+"/archive", nil); code != http.StatusOK {
					t.Fatalf("archive status %d", code)
				}
			}
			revokeViaConsole(t, s, env, state)
			for _, tc := range []struct {
				label, method, path string
				retry               bool
			}{
				{"list", http.MethodGet, path + "?beta=true", true},
				{"plain", http.MethodGet, path, true},
				{"poll", http.MethodGet, path + "/poll?beta=true", false},
				{"stats", http.MethodGet, path + "/stats", false},
				{"detail", http.MethodGet, path + "/work", false},
				{"models", http.MethodGet, "/v1/models", false},
				{"other_method", http.MethodPost, path, false},
				{"head", http.MethodHead, path, false},
				{"trailing_slash", http.MethodGet, path + "/", false},
				{"encoded_list", http.MethodGet, root + "/%77ork", true},
				{"cleaned", http.MethodGet, root + "/work/../work", false},
				{"empty_segment", http.MethodGet, "/v1/environments//work", false},
				{"encoded_poll", http.MethodGet, path + "/%70oll", false},
				{"same_tail", http.MethodGet, "/v1/sessions/" + env + "/work", false},
				{"escaped_path", http.MethodGet, root + "%2Fwork", false},
			} {
				t.Run(tc.label, func(t *testing.T) {
					res := s.doRaw(tc.method, tc.path, nil, asBearer(key))
					code, b := s.decode(res)
					if tc.method == http.MethodHead {
						if code != http.StatusUnauthorized || len(b) != 0 {
							t.Fatalf("expected bodyless revoked HEAD, got %d", code)
						}
					} else {
						wantErrMsg(t, code, b, http.StatusUnauthorized, "authentication_error", revokedKeyMessage)
						if id := res.Header.Get("request-id"); id == "" || id != b["request_id"] {
							t.Error("wrong request ID")
						}
					}
					var want []string
					if tc.retry {
						want = []string{"false"}
					}
					if got := res.Header.Values("X-Should-Retry"); !slices.Equal(got, want) {
						t.Errorf("x-should-retry = %q, want %q", got, want)
					}
				})
			}
		})
	}
}
