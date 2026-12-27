package docker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/sandbox"
)

// fakeDaemonWithRevoker is fakeDaemon plus a provider-level gate-token revoker —
// the seam Reap revokes through (a reap has no Spec to carry one).
func fakeDaemonWithRevoker(t *testing.T, revoker sandbox.GateTokenRevoker, handler http.HandlerFunc) *Provider {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)
	p, err := New(Config{Host: "tcp://" + strings.TrimPrefix(srv.URL, "http://"), GateTokenRevoker: revoker})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	return p
}

// summaryJSON renders a /containers/json row for an owned container.
func summaryJSON(id, name string, sid domain.ID) string {
	return fmt.Sprintf(`{"Id":%q,"Names":[%q],"Labels":{%q:%q}}`, id, "/"+name, sessionLabel, string(sid))
}

func TestCheckEmptyIncludesAllPlatformHoldings(t *testing.T) {
	const empty = `{"Volumes":[],"Warnings":null}`
	for _, tc := range []struct {
		name, containers, volumes string
		ok                        bool
	}{
		{"empty", "[]", empty, true},
		{"stopped", "[" + summaryJSON("c", "map-sesn_old", "sesn_old") + "]", empty, false},
		{"orphan gate", "[" + summaryJSON("g", "map-gate", "") + "]", empty, false},
		{"guard", "[]", `{"Volumes":[{"Name":"guard"}]}`, false},
		{"partial", "[]", `{"Volumes":[],"Warnings":["driver down"]}`, false},
		{"missing volumes", "[]", `{}`, false},
		{"missing containers", "null", empty, false},
		{"list error", "[]", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
				var filter map[string][]string
				if r.Method != http.MethodGet || json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filter) != nil || len(filter) != 1 {
					t.Errorf("unexpected inventory request: %s %s", r.Method, r.URL)
				}
				switch r.URL.Path {
				case "/containers/json":
					if r.URL.Query().Get("all") != "1" || !slices.Equal(filter["label"], []string{sessionLabel}) {
						t.Errorf("containers filter: %s", r.URL)
					}
					io.WriteString(w, tc.containers)
				case "/volumes":
					if !slices.Equal(filter["label"], []string{guardSessionLabel}) {
						t.Errorf("volume filter: %s", r.URL)
					}
					if tc.volumes == "" {
						w.WriteHeader(http.StatusInternalServerError)
						return
					}
					io.WriteString(w, tc.volumes)
				default:
					t.Errorf("unexpected inventory path: %s", r.URL)
				}
			})
			if err := p.CheckEmpty(t.Context()); (err == nil) != tc.ok {
				t.Fatalf("empty=%t: %v", tc.ok, err)
			}
		})
	}
}

func TestReapRetriesAnOrphanedGuardAfterBothContainersDisappear(t *testing.T) {
	sid := domain.ID("sesn_oldguard")
	exists, deletes := true, 0
	wantLabel := guardSessionLabel
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/containers/json":
			io.WriteString(w, `[]`)
		case "/volumes":
			var filters map[string][]string
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
				t.Error(err)
			}
			if !slices.Equal(filters["label"], []string{wantLabel}) ||
				!slices.Equal(filters["dangling"], []string{"true"}) {
				t.Errorf("unexpected guard volume filters: %v", filters)
			}
			if exists {
				fmt.Fprintf(w, `{"Volumes":[{"Name":"orphan","Labels":{%q:%q}}]}`, guardSessionLabel, sid)
			} else {
				io.WriteString(w, `{"Volumes":[]}`)
			}
		case "/volumes/orphan":
			if r.Method == http.MethodGet {
				fmt.Fprintf(w, `{"Labels":{%q:%q}}`, guardSessionLabel, sid)
				return
			}
			if r.Method != http.MethodDelete || r.URL.Query().Has("force") {
				t.Errorf("unexpected guard deletion: %s %s", r.Method, r.URL)
			}
			deletes++
			switch deletes {
			case 1:
				http.Error(w, "transient volume failure", http.StatusInternalServerError)
			case 2:
				// A borrower attached between the dangling list and the delete.
				http.Error(w, "volume is in use", http.StatusConflict)
			default:
				exists = false
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	ctx := context.Background()
	for attempt := 1; attempt <= 3; attempt++ {
		wantLabel = guardSessionLabel
		owned, err := p.Owned(ctx)
		if err != nil || !slices.Equal(owned, []domain.ID{sid}) {
			t.Fatalf("pass %d: owned %v, %v", attempt, owned, err)
		}
		wantLabel = guardSessionLabel + "=" + string(sid)
		err = p.Reap(ctx, sid)
		if (err != nil) != (attempt == 1) {
			t.Fatalf("pass %d: reap error %v", attempt, err)
		}
	}
	wantLabel = guardSessionLabel
	if owned, err := p.Owned(ctx); err != nil || len(owned) != 0 || deletes != 3 {
		t.Fatalf("after release: owned %v, %v, deletes %d", owned, err, deletes)
	}
}

// TestReapRemovesGatePairAndRevokesTokenFirst: a gated session's reap revokes
// the persisted token before any removal (revoke-before-teardown keeps a
// partial failure retryable, #197), then removes the sandbox before the gate —
// the sandbox lives in the gate's netns — even though the daemon listed the
// gate first.
func TestReapRemovesGatePairAndRevokesTokenFirst(t *testing.T) {
	sid := domain.NewID("sesn")
	var removed []string
	var removedAtRevoke []int
	revoker := revokerFunc(func(_ context.Context, got domain.ID) error {
		if got != sid {
			t.Errorf("revoked %s, want %s", got, sid)
		}
		removedAtRevoke = append(removedAtRevoke, len(removed))
		return nil
	})
	p := fakeDaemonWithRevoker(t, revoker, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			io.WriteString(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			if r.URL.Query().Get("all") != "1" {
				t.Errorf("list query all = %q, want 1 (a stopped container is still owned)", r.URL.Query().Get("all"))
			}
			var filters map[string][]string
			if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
				t.Errorf("list filters do not parse: %v", err)
			}
			if want := []string{sessionLabel + "=" + string(sid)}; !slices.Equal(filters["label"], want) {
				t.Errorf("list label filters = %v, want %v", filters["label"], want)
			}
			// The gate deliberately listed first: Reap must reorder.
			io := "[" + summaryJSON("gate1", gateName(sid), sid) + "," + summaryJSON("sb1", containerName(sid), sid) + "]"
			w.Write([]byte(io))
		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/containers/")
			if r.URL.Query().Get("v") != "1" {
				t.Errorf("remove %s without v=1; anonymous volumes would leak", id)
			}
			removed = append(removed, id)
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})

	if err := p.Reap(context.Background(), sid); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if !slices.Equal(removedAtRevoke, []int{0}) {
		t.Errorf("revokes landed after %v removals, want exactly one revoke before any", removedAtRevoke)
	}
	if !slices.Equal(removed, []string{"sb1", "gate1"}) {
		t.Errorf("removed = %v, want [sb1 gate1] (sandbox before its netns owner)", removed)
	}
}

// TestReapRevokeFailureStopsBeforeRemoval: a failed revoke aborts the reap with
// nothing removed — the containers stay owned, so the next pass retries both
// halves instead of losing the trigger.
func TestReapRevokeFailureStopsBeforeRemoval(t *testing.T) {
	revoker := revokerFunc(func(context.Context, domain.ID) error { return errors.New("db down") })
	p := fakeDaemonWithRevoker(t, revoker, func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("daemon reached (%s %s) after a failed revoke", r.Method, r.URL.Path)
	})
	if err := p.Reap(context.Background(), domain.NewID("sesn")); err == nil {
		t.Fatal("reap succeeded despite a failed revoke")
	}
}

// TestReapNothingOwnedStillRevokes: a session owning no containers is a
// removal no-op, but the revoke still lands — the token is platform state, not
// daemon state, and may outlive the containers (an operator's manual docker rm).
func TestReapNothingOwnedStillRevokes(t *testing.T) {
	revoked := 0
	revoker := revokerFunc(func(context.Context, domain.ID) error { revoked++; return nil })
	p := fakeDaemonWithRevoker(t, revoker, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/volumes" {
			io.WriteString(w, `{"Volumes":[]}`)
			return
		}
		if r.URL.Path == "/containers/json" {
			w.Write([]byte(`[]`))
			return
		}
		t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
	})
	if err := p.Reap(context.Background(), domain.NewID("sesn")); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if revoked != 1 {
		t.Errorf("revoked %d times, want 1", revoked)
	}
}

// TestReapTreats404AsRemoved: a container that vanished between the list and
// the remove (a racing reaper on another executor) is the outcome asked for.
func TestReapTreats404AsRemoved(t *testing.T) {
	sid := domain.NewID("sesn")
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			io.WriteString(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			w.Write([]byte("[" + summaryJSON("sb1", containerName(sid), sid) + "]"))
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"No such container: sb1"}`, http.StatusNotFound)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if err := p.Reap(context.Background(), sid); err != nil {
		t.Fatalf("reap: %v", err)
	}
}

// TestReapRemovalFailuresSurfaceAndContinue: one stuck container does not
// strand the rest — every removal is attempted and every failure surfaces.
func TestReapRemovalFailuresSurfaceAndContinue(t *testing.T) {
	sid := domain.NewID("sesn")
	var attempted []string
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			io.WriteString(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			w.Write([]byte("[" + summaryJSON("sb1", containerName(sid), sid) + "," +
				summaryJSON("gate1", gateName(sid), sid) + "]"))
		case r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/containers/")
			attempted = append(attempted, id)
			if id == "sb1" {
				http.Error(w, `{"message":"sandbox removal stuck"}`, http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	err := p.Reap(context.Background(), sid)
	if err == nil || !strings.Contains(err.Error(), "sandbox removal stuck") {
		t.Fatalf("reap error = %v, want the stuck sandbox surfaced", err)
	}
	if !slices.Equal(attempted, []string{"sb1", "gate1"}) {
		t.Errorf("attempted = %v, want both halves tried", attempted)
	}
}

// TestOwnedListsDistinctSessions: Owned collapses a session's pair to one id,
// keeps sessions apart, and asks the daemon for stopped containers too.
func TestOwnedListsDistinctSessions(t *testing.T) {
	sidA, sidB := domain.NewID("sesn"), domain.NewID("sesn")
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/volumes" {
			// A detached volume can coexist with a newer container for its session.
			fmt.Fprintf(w, `{"Volumes":[{"Name":"old","Labels":{%q:%q}}]}`, guardSessionLabel, sidA)
			return
		}
		if r.URL.Path != "/containers/json" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
			return
		}
		if r.URL.Query().Get("all") != "1" {
			t.Errorf("list query all = %q, want 1", r.URL.Query().Get("all"))
		}
		var filters map[string][]string
		if err := json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters); err != nil {
			t.Errorf("list filters do not parse: %v", err)
		}
		if want := []string{sessionLabel}; !slices.Equal(filters["label"], want) {
			t.Errorf("list label filters = %v, want presence filter %v", filters["label"], want)
		}
		w.Write([]byte("[" + summaryJSON("sb1", containerName(sidA), sidA) + "," +
			summaryJSON("gate1", gateName(sidA), sidA) + "," +
			summaryJSON("sb2", containerName(sidB), sidB) + "," +
			summaryJSON("odd1", "oddball", domain.ID("")) + "]"))
	})
	owned, err := p.Owned(context.Background())
	if err != nil {
		t.Fatalf("owned: %v", err)
	}
	slices.Sort(owned)
	want := []domain.ID{sidA, sidB}
	slices.Sort(want)
	if !slices.Equal(owned, want) {
		t.Errorf("owned = %v, want %v — an empty label value is nobody's session", owned, want)
	}
}

// TestOwnedSurfacesListFailure and TestReapSurfacesListFailure: a daemon that
// cannot answer the list is an error, never an empty answer — Owned reporting
// nothing owned would read as "all reaped", and Reap would revoke and report
// success over containers it never saw.
func TestOwnedSurfacesListFailure(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"daemon on fire"}`, http.StatusInternalServerError)
	})
	if _, err := p.Owned(context.Background()); err == nil {
		t.Fatal("owned = nil error on a failing list")
	}
}

func TestReapSurfacesListFailure(t *testing.T) {
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"daemon on fire"}`, http.StatusInternalServerError)
	})
	if err := p.Reap(context.Background(), domain.NewID("sesn")); err == nil {
		t.Fatal("reap = nil error on a failing list")
	}
}

// TestReapWaitsOutInProgressRemoval: the daemon answers a DELETE for a
// container whose removal is already underway with 409 "removal ... is already
// in progress" — the window a racing reaper actually lands in. Reap waits for
// the container to be gone rather than surfacing the racer as an error, and
// rather than returning before the removal finished.
func TestReapWaitsOutInProgressRemoval(t *testing.T) {
	sid := domain.NewID("sesn")
	inspects := 0
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			io.WriteString(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			w.Write([]byte("[" + summaryJSON("sb1", containerName(sid), sid) + "]"))
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"removal of container sb1 is already in progress"}`, http.StatusConflict)
		case strings.HasSuffix(r.URL.Path, "/json"):
			inspects++
			if inspects < 3 { // still being removed
				io.WriteString(w, `{"Id":"sb1","State":{"Running":false}}`)
				return
			}
			http.Error(w, `{"message":"No such container: sb1"}`, http.StatusNotFound)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if err := p.Reap(context.Background(), sid); err != nil {
		t.Fatalf("reap during an in-progress removal: %v", err)
	}
	if inspects < 3 {
		t.Errorf("reap returned after %d inspects; it must wait for the removal to finish", inspects)
	}
}

// TestReapSurfacesForeignConflict: a 409 that is not the in-progress message
// (a genuine conflict) still surfaces — only the known race is waited out.
func TestReapSurfacesForeignConflict(t *testing.T) {
	sid := domain.NewID("sesn")
	p := fakeDaemon(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/volumes":
			io.WriteString(w, `{"Volumes":[]}`)
		case r.URL.Path == "/containers/json":
			w.Write([]byte("[" + summaryJSON("sb1", containerName(sid), sid) + "]"))
		case r.Method == http.MethodDelete:
			http.Error(w, `{"message":"conflict: unable to remove"}`, http.StatusConflict)
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	})
	if err := p.Reap(context.Background(), sid); err == nil {
		t.Fatal("reap = nil error on a non-removal 409")
	}
}

func TestReapLockedContainerSnapshot(t *testing.T) {
	for _, tc := range []string{"success", "lost lock", "replacement", "missing authority", "missing container ID"} {
		t.Run(tc, func(t *testing.T) {
			sid := domain.NewID("sesn")
			id := "prior"
			if tc == "replacement" {
				id = "successor"
			}
			if tc == "missing container ID" {
				id = ""
			}
			var order []string
			p := fakeDaemonWithRevoker(t, revokerFunc(func(context.Context, domain.ID) error {
				t.Error("used the standalone revoker")
				return nil
			}), func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/containers/json":
					order = append(order, "snapshot")
					fmt.Fprintf(w, "[%s,%s]", summaryJSON("sidecar", gateName(sid), sid), summaryJSON(id, containerName(sid), sid))
				case "/volumes":
					var filters map[string][]string
					if json.Unmarshal([]byte(r.URL.Query().Get("filters")), &filters) != nil || !slices.Equal(filters["label"], []string{guardSessionLabel + "=" + sid.String()}) || len(filters["dangling"]) > 0 {
						t.Error("expected all guards for this session")
					}
					order = append(order, "guards")
					io.WriteString(w, `{"Volumes":[]}`)
				case "/containers/prior", "/containers/sidecar":
					if r.Method != http.MethodDelete {
						t.Errorf("method %s", r.Method)
					}
					order = append(order, r.URL.Path)
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected request %s", r.URL.Path)
					w.WriteHeader(http.StatusBadRequest)
				}
			})
			g := sandbox.ReapGuard{InstanceID: "docker:prior", Retire: func(context.Context) error {
				order = append(order, "retire")
				if tc == "lost lock" {
					return errors.New("connection closed")
				}
				return nil
			}}
			if tc == "missing authority" {
				g.Retire = nil
			}
			err := p.ReapLocked(t.Context(), sid, g)
			expected := []string{"snapshot", "guards"}
			if tc == "success" || tc == "lost lock" {
				expected = append(expected, "retire")
			}
			if tc == "success" {
				expected = append(expected, "/containers/prior", "/containers/sidecar")
			}
			if (err == nil) != (tc == "success") || !slices.Equal(order, expected) {
				t.Fatalf("order=%v, want %v, err=%v", order, expected, err)
			}
		})
	}
}
