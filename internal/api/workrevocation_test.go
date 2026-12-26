package api_test

import (
	"net/http"
	"slices"
	"testing"
)

// The October 31 cleanup recordings list work in two archived environments.
// Two others poll after revocation. All four responses carry no-store.
// Only the lists carry the retry header.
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
			if status != http.StatusOK || len(live.Header.Values("X-Should-Retry")) != 0 || len(live.Header.Values("Cache-Control")) != 0 {
				t.Fatalf("live list: %d retry=%q cache=%q", status, live.Header.Values("X-Should-Retry"), live.Header.Values("Cache-Control"))
			}
			for _, route := range []string{path, path + "/poll"} {
				unknown := s.doRaw(http.MethodGet, route, nil, asBearer(key+"-unknown"))
				code, _ := s.decode(unknown)
				if code != http.StatusUnauthorized || len(unknown.Header.Values("Cache-Control")) != 0 {
					t.Fatalf("unknown key on %s returned %d cache=%q", route, code, unknown.Header.Values("Cache-Control"))
				}
			}
			if state == "archived" {
				if code, _ := s.do(http.MethodPost, root+"/archive", nil); code != http.StatusOK {
					t.Fatalf("archive status %d", code)
				}
			}
			revokeViaConsole(t, s, env, state)
			for _, tc := range []struct {
				label, method, path string
				retry, noStore      bool
			}{
				{"list", http.MethodGet, path + "?beta=true", true, true},
				{"plain", http.MethodGet, path, true, true},
				{"poll", http.MethodGet, path + "/poll?beta=true", false, true},
				{"stats", http.MethodGet, path + "/stats", false, false},
				{"detail", http.MethodGet, path + "/work", false, false},
				{"models", http.MethodGet, "/v1/models", false, false},
				{"other_method", http.MethodPost, path, false, false},
				{"head", http.MethodHead, path, false, false},
				{"head_poll", http.MethodHead, path + "/poll", false, false},
				{"trailing_poll", http.MethodGet, path + "/poll/", false, false},
				{"trailing_slash", http.MethodGet, path + "/", false, false},
				{"encoded_list", http.MethodGet, root + "/%77ork", true, true},
				{"cleaned", http.MethodGet, root + "/work/../work", false, false},
				{"empty_segment", http.MethodGet, "/v1/environments//work", false, false},
				{"encoded_poll", http.MethodGet, path + "/%70oll", false, true},
				{"same_tail", http.MethodGet, "/v1/sessions/" + env + "/work", false, false},
				{"escaped_path", http.MethodGet, root + "%2Fwork", false, false},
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
					var cache []string
					if tc.noStore {
						cache = []string{"no-store"}
					}
					if got := res.Header.Values("Cache-Control"); !slices.Equal(got, cache) {
						t.Errorf("Cache-Control=%q, want %q", got, cache)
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
