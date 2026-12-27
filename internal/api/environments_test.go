package api_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/queue"
)

// environmentRequiredFields is the BetaEnvironment wire surface (all
// api:"required"). Note: no "state" field — lifecycle is archived_at only.
var environmentRequiredFields = []string{
	"id", "type", "name", "description", "config", "metadata",
	"created_at", "updated_at", "archived_at",
}

func createEnvironment(t *testing.T, s *tserver, body map[string]any) map[string]any {
	t.Helper()
	status, res := s.do(http.MethodPost, "/v1/environments", body)
	if status != http.StatusOK {
		t.Fatalf("create environment: status %d, body %v", status, res)
	}
	return res
}

var emptyPackages = map[string]any{
	"type": "packages",
	"apt":  []any{}, "cargo": []any{}, "gem": []any{},
	"go": []any{}, "npm": []any{}, "pip": []any{},
}

func TestEnvironmentCreateMinimalDefaultsToCloud(t *testing.T) {
	s := newTestServer(t)
	res := createEnvironment(t, s, map[string]any{"name": "dev"})

	wantFields(t, res, environmentRequiredFields...)
	id, _ := res["id"].(string)
	if len(id) < 4 || id[:4] != "env_" {
		t.Errorf("id = %q, want env_ prefix", id)
	}
	if res["type"] != "environment" {
		t.Errorf(`type = %v, want "environment"`, res["type"])
	}
	if _, hasState := res["state"]; hasState {
		t.Errorf(`response leaks non-wire "state" field: %v`, res)
	}
	if res["scope"] != "organization" {
		t.Errorf(`scope = %v, want "organization" (single-tenant v1)`, res["scope"])
	}
	cfg, _ := res["config"].(map[string]any)
	if cfg["type"] != "cloud" {
		t.Fatalf("default config = %v, want cloud", res["config"])
	}
	if nw, _ := cfg["networking"].(map[string]any); nw["type"] != "unrestricted" {
		t.Errorf("default networking = %v, want unrestricted", cfg["networking"])
	}
	if !reflect.DeepEqual(cfg["packages"], emptyPackages) {
		t.Errorf("default packages = %v, want all six empty lists", cfg["packages"])
	}
	if res["archived_at"] != nil {
		t.Errorf("archived_at = %v, want null", res["archived_at"])
	}
	for _, k := range []string{"created_at", "updated_at"} {
		ts, _ := res[k].(string)
		if _, err := time.Parse(time.RFC3339, ts); err != nil {
			t.Errorf("%s = %q not RFC3339: %v", k, ts, err)
		}
		if !strings.HasSuffix(ts, "Z") {
			t.Errorf("%s = %q must be UTC (Z suffix), not a local offset", k, ts)
		}
	}
}

func TestEnvironmentCreateSelfHostedAndLimitedCloud(t *testing.T) {
	s := newTestServer(t)

	sh := createEnvironment(t, s, map[string]any{
		"name":   "byoc",
		"config": map[string]any{"type": "self_hosted"},
	})
	if cfg, _ := sh["config"].(map[string]any); !reflect.DeepEqual(cfg, map[string]any{"type": "self_hosted"}) {
		t.Errorf("self_hosted config = %v", sh["config"])
	}

	lim := createEnvironment(t, s, map[string]any{
		"name":        "locked",
		"description": "restricted egress",
		"config": map[string]any{
			"type": "cloud",
			"networking": map[string]any{
				"type":          "limited",
				"allowed_hosts": []any{"api.example.com", "*.internal.example.com"},
				// Packages under limited networking need this flag, on the
				// reference and here alike (plan 40 decision 9); without it
				// this create is a 400, which is its own test below.
				"allow_package_managers": true,
			},
			"packages": map[string]any{"pip": []any{"requests==2.32.0"}},
		},
		"metadata": map[string]any{"env": "prod"},
	})
	cfg, _ := lim["config"].(map[string]any)
	nw, _ := cfg["networking"].(map[string]any)
	if nw["type"] != "limited" {
		t.Fatalf("networking = %v", cfg["networking"])
	}
	// Required wire fields of a limited network are always present.
	wantFields(t, nw, "allowed_hosts", "allow_mcp_servers", "allow_package_managers")
	if nw["allow_mcp_servers"] != false {
		t.Errorf("allow_mcp_servers default = %v, want false", nw["allow_mcp_servers"])
	}
	if nw["allow_package_managers"] != true {
		t.Errorf("allow_package_managers = %v, want true (as sent)", nw["allow_package_managers"])
	}
	pkgs, _ := cfg["packages"].(map[string]any)
	wantFields(t, pkgs, "type", "apt", "cargo", "gem", "go", "npm", "pip")
	if pkgs["type"] != "packages" {
		t.Errorf("packages type = %v, want %q", pkgs["type"], "packages")
	}
	if pip, _ := pkgs["pip"].([]any); len(pip) != 1 || pip[0] != "requests==2.32.0" {
		t.Errorf("pip packages = %v", pkgs["pip"])
	}
	if lim["description"] != "restricted egress" {
		t.Errorf("description = %v", lim["description"])
	}
}

// TestEnvironmentPackagesTypeKeyAccepted covers #382: the reference SDK types
// packages.type as a discriminator sibling to the six manager lists ("packages"
// is the only value, checked against anthropic-sdk-go v1.70.1 —
// betaenvironment.go BetaPackagesParams.Type and BetaPackages.Type), not a
// package manager, so a cookbook body carrying it must not 400, and every
// response packages object echoes it back regardless of whether the request
// supplied it.
func TestEnvironmentPackagesTypeKeyAccepted(t *testing.T) {
	s := newTestServer(t)

	// The issue's exact repro body (research-desk / production-ready-agent
	// cwc-workshops both send this shape).
	withType := createEnvironment(t, s, map[string]any{
		"name": "with-type",
		"config": map[string]any{
			"type": "cloud",
			"packages": map[string]any{
				"type": "packages",
				"pip":  []any{"edgartools", "pandas"},
			},
		},
	})
	cfg, _ := withType["config"].(map[string]any)
	pkgs, _ := cfg["packages"].(map[string]any)
	if pkgs["type"] != "packages" {
		t.Errorf("packages type = %v, want %q", pkgs["type"], "packages")
	}
	if pip, _ := pkgs["pip"].([]any); len(pip) != 2 || pip[0] != "edgartools" || pip[1] != "pandas" {
		t.Errorf("pip = %v, want [edgartools pandas]", pkgs["pip"])
	}

	// A packages object without "type" still works, and the response still
	// echoes "type":"packages" — there is no other valid discriminator value.
	noType := createEnvironment(t, s, map[string]any{
		"name": "no-type",
		"config": map[string]any{
			"type":     "cloud",
			"packages": map[string]any{"pip": []any{"requests"}},
		},
	})
	cfg2, _ := noType["config"].(map[string]any)
	pkgs2, _ := cfg2["packages"].(map[string]any)
	if pkgs2["type"] != "packages" {
		t.Errorf("packages type (no type key in request) = %v, want %q", pkgs2["type"], "packages")
	}
}

// TestEnvironmentPackagesTypeEchoedForPreEchoStoredConfig pins the invariant
// packagesTypeEcho exists for: "type" is never persisted (added only at
// render time, in renderEnvironment), so the echo cannot depend on how a
// row's config got written. This bypasses normalizeEnvConfig entirely — an
// UPDATE straight through the pool — to simulate a row stored before this
// echo existed (or by any future writer that doesn't stamp it), then asserts
// GET and list still carry "type":"packages".
func TestEnvironmentPackagesTypeEchoedForPreEchoStoredConfig(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{
		"name": "legacy-shaped",
		"config": map[string]any{
			"type":     "cloud",
			"packages": map[string]any{"pip": []any{"requests"}},
		},
	})
	id := env["id"].(string)

	preEchoConfig := `{"type":"cloud","networking":{"type":"unrestricted"},` +
		`"packages":{"apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":["requests"]}}`
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE environments SET config = $2 WHERE id = $1`, id, preEchoConfig); err != nil {
		t.Fatal(err)
	}

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get: %d %v", status, got)
	}
	gotCfg, _ := got["config"].(map[string]any)
	if pkgs, _ := gotCfg["packages"].(map[string]any); pkgs["type"] != "packages" {
		t.Errorf("get on a pre-echo stored config: packages type = %v, want %q", pkgs["type"], "packages")
	}

	status, list := s.do(http.MethodGet, "/v1/environments", nil)
	if status != http.StatusOK {
		t.Fatalf("list: %d %v", status, list)
	}
	var found bool
	for _, e := range listData(t, list) {
		if e["id"] != id {
			continue
		}
		found = true
		cfg, _ := e["config"].(map[string]any)
		if pkgs, _ := cfg["packages"].(map[string]any); pkgs["type"] != "packages" {
			t.Errorf("list on a pre-echo stored config: packages type = %v, want %q", pkgs["type"], "packages")
		}
	}
	if !found {
		t.Fatalf("environment %s not found in list", id)
	}
}

// TestEnvironmentPackagesTypeNeverPersisted pins the storage-side half of the
// echo design: reading environments.config directly through the pool,
// bypassing every render path, so a regression that started persisting the
// key again would be caught here even if every response still looked right.
// Neither a create that supplies "type" nor a later update touching packages
// may write it into the stored config.
func TestEnvironmentPackagesTypeNeverPersisted(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{
		"name": "stored-shape",
		"config": map[string]any{
			"type":     "cloud",
			"packages": map[string]any{"type": "packages", "pip": []any{"requests"}},
		},
	})
	id := env["id"].(string)

	assertNoStoredType := func(step string) {
		t.Helper()
		var raw []byte
		if err := s.pool.QueryRow(context.Background(),
			"SELECT config FROM environments WHERE id = $1", id).Scan(&raw); err != nil {
			t.Fatalf("%s: select config: %v", step, err)
		}
		var stored map[string]any
		if err := json.Unmarshal(raw, &stored); err != nil {
			t.Fatalf("%s: stored config is not valid JSON: %v (%s)", step, err, raw)
		}
		pkgs, _ := stored["packages"].(map[string]any)
		if _, hasType := pkgs["type"]; hasType {
			t.Errorf("%s: stored config carries a packages.type key: %s", step, raw)
		}
	}
	assertNoStoredType("after create")

	status, _ := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{
			"type":     "cloud",
			"packages": map[string]any{"type": "packages", "pip": []any{"requests", "pandas"}},
		},
	})
	if status != http.StatusOK {
		t.Fatalf("update: %d", status)
	}
	assertNoStoredType("after update")
}

// TestEnvironmentPackagesTypeEchoSkipsACorruptRow guards packagesTypeEcho's
// no-op fallback. environments_kind_config_agree keeps config->>'type' equal
// to kind even through a direct SQL write, so a genuinely malformed "type"
// can't reach a "cloud" row that way — but "packages" carries no such
// constraint, so a row can still fail to decode into cloudConfigJSON. GET
// must not panic or 500, and must render the stored value unchanged rather
// than guessing at it. This test passes unchanged on main (packagesTypeEcho
// didn't exist there, so a GET always rendered row.config verbatim) — it
// pins the fallback packagesTypeEcho now has to reproduce, not the fix.
func TestEnvironmentPackagesTypeEchoSkipsACorruptRow(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{"name": "corrupt-me"})
	id := env["id"].(string)

	corrupt := []byte(`{"type":"cloud","networking":{"type":"unrestricted"},"packages":"not-an-object"}`)
	if _, err := s.pool.Exec(context.Background(),
		"UPDATE environments SET config = $2 WHERE id = $1", id, corrupt); err != nil {
		t.Fatal(err)
	}

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get on a corrupt row: %d %v", status, got)
	}
	cfg, _ := got["config"].(map[string]any)
	if cfg["packages"] != "not-an-object" {
		t.Errorf("config.packages = %v, want the corrupt value unchanged (packagesTypeEcho's no-op fallback)", cfg["packages"])
	}
	// The networking sibling must render too — proving the fallback returned
	// row.config whole, not just left "packages" alone while reconstructing
	// the rest.
	networking, _ := cfg["networking"].(map[string]any)
	if networking["type"] != "unrestricted" {
		t.Errorf("networking = %v, want the sibling field to survive the fallback too", cfg["networking"])
	}
}

// TestEnvironmentPackagesTypeEchoPreservesUnknownFields guards a second
// regression in packagesTypeEcho: decoding the stored config through the
// typed cloudConfigJSON/packagesJSON structs and re-marshaling silently drops
// any field the current normalizer doesn't know about (a future top-level
// key, a future package manager) — before this test's fix, reads returned the
// stored config verbatim, so this is a real loss of fields no client sent
// this platform to lose. A direct-SQL row carrying both must keep both
// through a GET and a list render, alongside the echoed type.
func TestEnvironmentPackagesTypeEchoPreservesUnknownFields(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{"name": "unknown-fields"})
	id := env["id"].(string)

	withUnknown := []byte(`{"type":"cloud","future_field":"kept",` +
		`"networking":{"type":"unrestricted"},` +
		`"packages":{"apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":[],"future_manager":["x"]}}`)
	if _, err := s.pool.Exec(context.Background(),
		"UPDATE environments SET config = $2 WHERE id = $1", id, withUnknown); err != nil {
		t.Fatal(err)
	}

	checkPreserved := func(t *testing.T, cfg map[string]any) {
		t.Helper()
		if cfg["future_field"] != "kept" {
			t.Errorf("dropped an unknown top-level field: %v", cfg)
		}
		pkgs, _ := cfg["packages"].(map[string]any)
		if pkgs["type"] != "packages" {
			t.Errorf("packages type = %v, want %q", pkgs["type"], "packages")
		}
		if fm, _ := pkgs["future_manager"].([]any); len(fm) != 1 || fm[0] != "x" {
			t.Errorf("dropped an unknown packages field: %v", pkgs)
		}
	}

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get: %d %v", status, got)
	}
	cfg, _ := got["config"].(map[string]any)
	checkPreserved(t, cfg)

	status, list := s.do(http.MethodGet, "/v1/environments", nil)
	if status != http.StatusOK {
		t.Fatalf("list: %d %v", status, list)
	}
	var found bool
	for _, e := range listData(t, list) {
		if e["id"] != id {
			continue
		}
		found = true
		cfg, _ := e["config"].(map[string]any)
		checkPreserved(t, cfg)
	}
	if !found {
		t.Fatalf("environment %s not found in list", id)
	}
}

// TestEnvironmentPackagesTypeEchoLeavesNullPackagesAlone is the other half of
// the same regression: unmarshaling JSON null into a Go struct field is a
// silent no-op (no error, zero value), so decoding through the typed structs
// could not tell "packages": null apart from an absent-but-populated object
// — it rewrote null into {"apt":null,...,"type":"packages"}. This test
// passes unchanged on main (packagesTypeEcho didn't exist there, so a GET or
// list always rendered row.config verbatim) — it pins the fallback
// packagesTypeEcho now has to reproduce, not the fix: "packages": null must
// render unchanged through both a GET and a list.
func TestEnvironmentPackagesTypeEchoLeavesNullPackagesAlone(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{"name": "null-packages"})
	id := env["id"].(string)

	nullPackages := []byte(`{"type":"cloud","networking":{"type":"unrestricted"},"packages":null}`)
	if _, err := s.pool.Exec(context.Background(),
		"UPDATE environments SET config = $2 WHERE id = $1", id, nullPackages); err != nil {
		t.Fatal(err)
	}

	checkNull := func(t *testing.T, cfg map[string]any) {
		t.Helper()
		if _, present := cfg["packages"]; !present {
			t.Fatalf("packages key missing entirely: %v", cfg)
		}
		if cfg["packages"] != nil {
			t.Errorf("packages = %v, want null unchanged", cfg["packages"])
		}
	}

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get: %d %v", status, got)
	}
	cfg, _ := got["config"].(map[string]any)
	checkNull(t, cfg)

	status, list := s.do(http.MethodGet, "/v1/environments", nil)
	if status != http.StatusOK {
		t.Fatalf("list: %d %v", status, list)
	}
	var found bool
	for _, e := range listData(t, list) {
		if e["id"] != id {
			continue
		}
		found = true
		cfg, _ := e["config"].(map[string]any)
		checkNull(t, cfg)
	}
	if !found {
		t.Fatalf("environment %s not found in list", id)
	}
}

// TestEnvironmentPackagesTypeRejectsBadValues makes the 400 discriminating.
// Against parsePackages before #382, ANY non-list "type" value already 400s
// (it tries to decode the value into []string), so a bare status/error-type
// check cannot tell "the new type validation fired" from "the old generic
// list-decode failure fired". This asserts the exact message the new "type"
// branch produces. "" and null are present-but-wrong values, not absence —
// only a "type" key missing from the packages object entirely is OK; present
// with any value other than the JSON string "packages" 400s, "" and null
// included.
func TestEnvironmentPackagesTypeRejectsBadValues(t *testing.T) {
	s := newTestServer(t)
	for _, badType := range []any{"something-else", 5, "", nil} {
		status, body := s.do(http.MethodPost, "/v1/environments", map[string]any{
			"name":   "x",
			"config": map[string]any{"type": "cloud", "packages": map[string]any{"type": badType}},
		})
		if status != http.StatusBadRequest {
			t.Fatalf("type=%v: status %d, want 400 (%v)", badType, status, body)
		}
		errObj, _ := body["error"].(map[string]any)
		msg, _ := errObj["message"].(string)
		if want := `packages.type must be "packages"`; msg != want {
			t.Errorf("type=%v: message = %q, want %q", badType, msg, want)
		}
	}
}

// packagesNeedTheFlag is the refusal decision 9 names, verbatim — the tests
// assert the whole string, because a client reads it to learn which of the two
// remedies (set the flag, clear the lists) it has.
const packagesNeedTheFlag = "packages require networking.allow_package_managers to be true under limited networking"

// wantPackagesRefusal asserts the 400 and its exact message.
func wantPackagesRefusal(t *testing.T, what string, status int, body map[string]any) {
	t.Helper()
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg := errMessage(body); msg != packagesNeedTheFlag {
		t.Errorf("%s: message = %q, want %q", what, msg, packagesNeedTheFlag)
	}
}

// legacyLimitedPackagesEnv writes a row of the shape stored before this rule
// existed: limited networking, no allow_package_managers, a non-empty pip
// list. It goes straight through the pool because no request can produce one
// any more — which is exactly what makes the row worth testing.
func legacyLimitedPackagesEnv(t *testing.T, s *tserver, name string) string {
	t.Helper()
	id := createEnvironment(t, s, map[string]any{"name": name})["id"].(string)
	const config = `{"type":"cloud","networking":{"type":"limited","allowed_hosts":["internal.corp"],` +
		`"allow_mcp_servers":false,"allow_package_managers":false},` +
		`"packages":{"apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":["requests"]}}`
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE environments SET config = $2 WHERE id = $1`, id, config); err != nil {
		t.Fatal(err)
	}
	return id
}

// TestEnvironmentPackagesUnderLimitedNetworking covers the create half of
// decision 9 (#576): the refusal, the flag that lifts it, and the two shapes
// the rule was never about — limited with every list empty, and packages under
// unrestricted networking.
func TestEnvironmentPackagesUnderLimitedNetworking(t *testing.T) {
	s := newTestServer(t)
	for name, tc := range map[string]struct {
		config  map[string]any
		refused bool
	}{
		"limited with pip and no flag": {map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited"},
			"packages":   map[string]any{"pip": []any{"requests"}},
		}, true},
		// Every manager triggers it, not pip alone.
		"limited with apt and no flag": {map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allowed_hosts": []any{"internal.corp"}},
			"packages":   map[string]any{"apt": []any{"jq"}},
		}, true},
		"limited with the flag explicitly off": {map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allow_package_managers": false},
			"packages":   map[string]any{"npm": []any{"left-pad"}},
		}, true},
		"limited with the flag": {map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited", "allow_package_managers": true},
			"packages":   map[string]any{"pip": []any{"requests"}},
		}, false},
		// The non-empty reading (decision 9): every stored cloud config carries
		// all six lists, so mere presence cannot be what "specifies packages"
		// means.
		"limited with empty lists": {map[string]any{
			"type":       "cloud",
			"networking": map[string]any{"type": "limited"},
			"packages":   map[string]any{"pip": []any{}, "apt": nil},
		}, false},
		"unrestricted with packages": {map[string]any{
			"type":     "cloud",
			"packages": map[string]any{"apt": []any{"jq"}},
		}, false},
	} {
		status, body := s.do(http.MethodPost, "/v1/environments",
			map[string]any{"name": name, "config": tc.config})
		if !tc.refused {
			if status != http.StatusOK {
				t.Errorf("%s: status %d, want 200 (%v)", name, status, body)
			}
			continue
		}
		wantPackagesRefusal(t, name, status, body)
	}
}

// TestEnvironmentPackagesFlagCheckedOnTheMergedUpdate: the check runs on the
// merged config, so each half arriving alone is refused — packages added to a
// limited environment, and a packaged environment switched to limited.
func TestEnvironmentPackagesFlagCheckedOnTheMergedUpdate(t *testing.T) {
	s := newTestServer(t)

	limited := createEnvironment(t, s, map[string]any{
		"name":   "limited-no-packages",
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})["id"].(string)
	status, body := s.do(http.MethodPost, "/v1/environments/"+limited, map[string]any{
		"config": map[string]any{"type": "cloud", "packages": map[string]any{"pip": []any{"requests"}}},
	})
	wantPackagesRefusal(t, "packages added to a limited environment", status, body)

	packaged := createEnvironment(t, s, map[string]any{
		"name":   "unrestricted-with-packages",
		"config": map[string]any{"type": "cloud", "packages": map[string]any{"pip": []any{"requests"}}},
	})["id"].(string)
	status, body = s.do(http.MethodPost, "/v1/environments/"+packaged, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited"}},
	})
	wantPackagesRefusal(t, "packaged environment switched to limited", status, body)

	// The same switch carrying the flag goes through.
	status, updated := s.do(http.MethodPost, "/v1/environments/"+packaged, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allow_package_managers": true}},
	})
	if status != http.StatusOK {
		t.Fatalf("switch to limited with the flag: %d %v", status, updated)
	}
	cfg, _ := updated["config"].(map[string]any)
	if nw, _ := cfg["networking"].(map[string]any); nw["allow_package_managers"] != true {
		t.Errorf("allow_package_managers = %v, want true", cfg["networking"])
	}
}

// TestEnvironmentLegacyLimitedPackagesRow: a row stored before this rule still
// reads, and every config patch on it is refused — including one that never
// mentions packages — until the operator takes one of the two remedies the
// message names.
func TestEnvironmentLegacyLimitedPackagesRow(t *testing.T) {
	s := newTestServer(t)
	id := legacyLimitedPackagesEnv(t, s, "legacy")

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get on a legacy row: %d %v", status, got)
	}

	status, body := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allowed_hosts": []any{"other.corp"}}},
	})
	wantPackagesRefusal(t, "allowed_hosts-only patch on a legacy row", status, body)

	// A patch that carries no config at all never reaches the check: the row is
	// awkward, not bricked.
	status, renamed := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{"name": "legacy-renamed"})
	if status != http.StatusOK || renamed["name"] != "legacy-renamed" {
		t.Fatalf("rename of a legacy row: %d %v", status, renamed)
	}

	// Remedy one: set the flag. The stored list survives it.
	status, fixed := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allow_package_managers": true}},
	})
	if status != http.StatusOK {
		t.Fatalf("setting the flag on a legacy row: %d %v", status, fixed)
	}
	cfg, _ := fixed["config"].(map[string]any)
	pkgs, _ := cfg["packages"].(map[string]any)
	if pip, _ := pkgs["pip"].([]any); len(pip) != 1 || pip[0] != "requests" {
		t.Errorf("pip lost by the remedy: %v", pkgs["pip"])
	}

	// Remedy two: clear the lists, on a second row of the same shape.
	other := legacyLimitedPackagesEnv(t, s, "legacy-cleared")
	status, cleared := s.do(http.MethodPost, "/v1/environments/"+other, map[string]any{
		"config": map[string]any{"type": "cloud", "packages": map[string]any{"pip": []any{}}},
	})
	if status != http.StatusOK {
		t.Fatalf("clearing the list on a legacy row: %d %v", status, cleared)
	}
	cfg, _ = cleared["config"].(map[string]any)
	pkgs, _ = cfg["packages"].(map[string]any)
	if pip, _ := pkgs["pip"].([]any); len(pip) != 0 {
		t.Errorf("pip not cleared: %v", pkgs["pip"])
	}
}

// TestEnvironmentPackageEntriesValidated covers decision 6: an entry that is
// empty or reads as an option is refused at create and at update, naming its
// manager; everything else is the manager's own syntax and passes verbatim.
func TestEnvironmentPackageEntriesValidated(t *testing.T) {
	s := newTestServer(t)
	id := createEnvironment(t, s, map[string]any{"name": "entries"})["id"].(string)

	for _, manager := range []string{"apt", "cargo", "gem", "go", "npm", "pip"} {
		for _, bad := range []string{"", "-e"} {
			want := fmt.Sprintf(`packages.%s entries must be non-empty and must not begin with "-"`, manager)
			config := map[string]any{"type": "cloud", "packages": map[string]any{manager: []any{bad}}}

			status, body := s.do(http.MethodPost, "/v1/environments",
				map[string]any{"name": "bad-entry", "config": config})
			wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
			if msg := errMessage(body); msg != want {
				t.Errorf("create %s=%q: message = %q, want %q", manager, bad, msg, want)
			}

			status, body = s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{"config": config})
			wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
			if msg := errMessage(body); msg != want {
				t.Errorf("update %s=%q: message = %q, want %q", manager, bad, msg, want)
			}
		}
	}

	// A NUL entry is refused too — but by the request-wide rejectNULBody guard
	// (wire.go), not this predicate, so it is a clean 400 naming the path rather
	// than a 500 at the jsonb store. Pinned here so a future change to either
	// guard cannot let a NUL through to Postgres.
	nulConfig := map[string]any{"type": "cloud", "packages": map[string]any{"pip": []any{"pkg\x00"}}}
	status, body := s.do(http.MethodPost, "/v1/environments",
		map[string]any{"name": "nul-entry", "config": nulConfig})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg := errMessage(body); !strings.Contains(msg, "U+0000") {
		t.Errorf("create with a NUL entry: message = %q, want it to name U+0000", msg)
	}

	// The reference's own pin examples, plus an entry whose '-' is not leading:
	// the executor quotes each entry whole, so it is one argument either way.
	good := map[string]any{
		"type":  "packages",
		"pip":   []any{"sqlalchemy==2.0.30"},
		"cargo": []any{"hyperfine@1.18.0"},
		"gem":   []any{"rails:7.1.0"},
		"go":    []any{"golang.org/x/tools/cmd/goimports@latest"},
		"apt":   []any{"pkg -e"},
	}
	env := createEnvironment(t, s, map[string]any{"name": "good-entries",
		"config": map[string]any{"type": "cloud", "packages": good}})
	cfg, _ := env["config"].(map[string]any)
	pkgs, _ := cfg["packages"].(map[string]any)
	for manager, want := range good {
		if manager == "type" {
			continue
		}
		if !reflect.DeepEqual(pkgs[manager], want) {
			t.Errorf("packages.%s = %v, want %v", manager, pkgs[manager], want)
		}
	}
}

// TestEnvironmentPackagesManagerTooLarge covers the size cap: the executor hands
// one manager's whole list to a single bash -c argument, which Linux caps near
// 128 KiB, so an over-large list is refused at create rather than faulting the
// install at exec startup and reclaim-looping the item.
func TestEnvironmentPackagesManagerTooLarge(t *testing.T) {
	s := newTestServer(t)
	big := strings.Repeat("a", 20000) // one valid entry past the 16 KiB per-manager cap
	config := map[string]any{"type": "cloud", "packages": map[string]any{"pip": []any{big}}}

	status, body := s.do(http.MethodPost, "/v1/environments",
		map[string]any{"name": "big-pkgs", "config": config})
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg := errMessage(body); !strings.Contains(msg, "packages.pip is too large") {
		t.Errorf("message = %q, want it to name packages.pip as too large", msg)
	}
}

func TestEnvironmentCreateValidation(t *testing.T) {
	s := newTestServer(t)
	cases := []struct {
		name string
		body any
	}{
		{"missing name", map[string]any{}},
		{"bad config type", map[string]any{"name": "x", "config": map[string]any{"type": "orbital"}}},
		{"bad networking type", map[string]any{"name": "x", "config": map[string]any{"type": "cloud", "networking": map[string]any{"type": "mesh"}}}},
		{"unknown package manager", map[string]any{"name": "x", "config": map[string]any{"type": "cloud", "packages": map[string]any{"brew": []any{"jq"}}}}},
		{"account scope unsupported", map[string]any{"name": "x", "scope": "account"}},
		{"malformed json", `{`},
	}
	for _, tc := range cases {
		status, body := s.do(http.MethodPost, "/v1/environments", tc.body)
		if status != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400 (%v)", tc.name, status, body)
			continue
		}
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	}

	// Several unknown keys name the same one, the least in byte order, on
	// every request.
	for range 20 {
		status, body := s.do(http.MethodPost, "/v1/environments",
			map[string]any{"name": "x", "zeta": 1, "kind": "cloud"})
		wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "kind: Extra inputs are not permitted")
		status, body = s.do(http.MethodPost, "/v1/environments",
			map[string]any{"name": "x", "config": map[string]any{"type": "cloud", "zeta": 1, "alpha": 1}})
		wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", `unknown cloud config field "alpha"`)
		status, body = s.do(http.MethodPost, "/v1/environments", map[string]any{"name": "x", "config": map[string]any{
			"type": "cloud", "networking": map[string]any{"type": "limited", "zeta": 1, "alpha": 1}}})
		wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", `unknown limited networking field "alpha"`)
	}

	// Three of those refusals in the reference's words, its environment
	// validator being pydantic's (#540): 2026-09-03 batch1 idx 3
	// `env.create.bogus-probe` ({}), idx 0 `env.create.cloud` (a `kind` key) and
	// 2026-09-05 batch8 idx 25 `probe.env.kind-enum` (config.type "bogus").
	for _, tc := range []struct {
		body any
		want string
	}{
		{map[string]any{}, "name: Field required"},
		{map[string]any{"name": "rec79-cloud", "kind": "cloud"}, "kind: Extra inputs are not permitted"},
		{map[string]any{"name": "x", "config": map[string]any{"type": "bogus"}},
			"config: Input tag 'bogus' found using 'type' does not match any of the expected tags: 'cloud', 'self_hosted'"},
	} {
		status, body := s.do(http.MethodPost, "/v1/environments", tc.body)
		wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", tc.want)
	}
}

func TestEnvironmentGetUpdate(t *testing.T) {
	s := newTestServer(t)
	created := createEnvironment(t, s, map[string]any{
		"name": "u", "description": "before",
		"metadata": map[string]any{"keep": "1", "drop": "2"},
	})
	id := created["id"].(string)

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK || got["id"] != id {
		t.Fatalf("get: %d %v", status, got)
	}
	gotCfg, _ := got["config"].(map[string]any)
	if pkgs, _ := gotCfg["packages"].(map[string]any); pkgs["type"] != "packages" {
		t.Errorf("get packages type = %v, want %q", pkgs["type"], "packages")
	}
	status, body := s.do(http.MethodGet, "/v1/environments/env_missing", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")

	// Update: no optimistic version; patch name/description/config/metadata.
	// The config update stays within the environment's kind (cloud) — kind is
	// immutable after creation (see TestEnvironmentKindIsImmutable).
	status, updated := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"name":        "renamed",
		"description": "after",
		"config":      map[string]any{"type": "cloud", "networking": map[string]any{"type": "limited", "allowed_hosts": []any{"internal.corp"}}},
		"metadata":    map[string]any{"drop": nil, "new": "3"},
	})
	if status != http.StatusOK {
		t.Fatalf("update: %d %v", status, updated)
	}
	if updated["name"] != "renamed" || updated["description"] != "after" {
		t.Errorf("name/description = %v/%v", updated["name"], updated["description"])
	}
	cfg, _ := updated["config"].(map[string]any)
	if cfg["type"] != "cloud" {
		t.Errorf("config = %v", updated["config"])
	}
	if net, _ := cfg["networking"].(map[string]any); net["type"] != "limited" {
		t.Errorf("config networking not updated: %v", updated["config"])
	}
	// The update's config patch didn't touch "packages" at all; the echoed
	// type must still survive rather than reverting to empty.
	if pkgs, _ := cfg["packages"].(map[string]any); pkgs["type"] != "packages" {
		t.Errorf("update packages type = %v, want %q", pkgs["type"], "packages")
	}
	if md, _ := updated["metadata"].(map[string]any); !reflect.DeepEqual(md, map[string]any{"keep": "1", "new": "3"}) {
		t.Errorf("metadata = %v", updated["metadata"])
	}

	// Environments alone also delete on empty string (the SDK's
	// map[string]string metadata cannot express null).
	status, updated = s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"metadata": map[string]any{"keep": ""},
	})
	if status != http.StatusOK {
		t.Fatalf("empty-string delete: %d", status)
	}
	if md, _ := updated["metadata"].(map[string]any); !reflect.DeepEqual(md, map[string]any{"new": "3"}) {
		t.Errorf(`metadata after empty-string delete = %v, want {"new":"3"}`, updated["metadata"])
	}

	status, body = s.do(http.MethodPost, "/v1/environments/env_missing", map[string]any{"name": "x"})
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

func TestEnvironmentListPaginationAndArchive(t *testing.T) {
	s := newTestServer(t)
	e1 := createEnvironment(t, s, map[string]any{"name": "e1"})
	e2 := createEnvironment(t, s, map[string]any{"name": "e2"})
	e3 := createEnvironment(t, s, map[string]any{"name": "e3"})
	stampCreatedAt(t, s, "environments", e1["id"].(string), e2["id"].(string), e3["id"].(string))

	status, page1 := s.do(http.MethodGet, "/v1/environments?limit=2", nil)
	if status != http.StatusOK {
		t.Fatalf("list: %d", status)
	}
	d1 := listData(t, page1)
	if len(d1) != 2 || d1[0]["id"] != e3["id"] || d1[1]["id"] != e2["id"] {
		t.Errorf("page 1 = %v, want e3,e2", d1)
	}
	cfg1, _ := d1[0]["config"].(map[string]any)
	if pkgs, _ := cfg1["packages"].(map[string]any); pkgs["type"] != "packages" {
		t.Errorf("list packages type = %v, want %q", pkgs["type"], "packages")
	}
	status, page2 := s.do(http.MethodGet, "/v1/environments?limit=2&page="+wantCursor(t, page1), nil)
	if status != http.StatusOK {
		t.Fatalf("page 2: %d", status)
	}
	if d2 := listData(t, page2); len(d2) != 1 || d2[0]["id"] != e1["id"] {
		t.Errorf("page 2 = %v, want e1", d2)
	}

	id := e2["id"].(string)
	status, archived := s.do(http.MethodPost, "/v1/environments/"+id+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive: %d", status)
	}
	if ts, _ := archived["archived_at"].(string); ts == "" {
		t.Fatalf("archived_at = %v", archived["archived_at"])
	}
	archivedCfg, _ := archived["config"].(map[string]any)
	if pkgs, _ := archivedCfg["packages"].(map[string]any); pkgs["type"] != "packages" {
		t.Errorf("archive packages type = %v, want %q", pkgs["type"], "packages")
	}
	_, list := s.do(http.MethodGet, "/v1/environments", nil)
	if entries := listData(t, list); len(entries) != 2 {
		t.Errorf("default list = %d entries, want 2 (archived hidden)", len(entries))
	}
	_, list = s.do(http.MethodGet, "/v1/environments?include_archived=true", nil)
	if entries := listData(t, list); len(entries) != 3 {
		t.Errorf("include_archived = %d entries, want 3", len(entries))
	}
	// The reference's 404 for an environment it does not hold (2026-09-02
	// batch2 idx 463 `env.archive.with-deployment`; #540), for a malformed id
	// too.
	status, body := s.do(http.MethodPost, "/v1/environments/env_missing/archive", nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Environment env_missing not found.")
	status, body = s.do(http.MethodPost, "/v1/environments/env_UPPER/archive", nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Environment env_UPPER not found.")
}

func TestEnvironmentDelete(t *testing.T) {
	s := newTestServer(t)
	env := createEnvironment(t, s, map[string]any{"name": "gone"})
	id := env["id"].(string)

	status, res := s.do(http.MethodDelete, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("delete: %d %v", status, res)
	}
	if res["id"] != id || res["environment_id"] != id || res["type"] != "environment_deleted" {
		t.Errorf("delete response = %v", res)
	}
	// The reference's words for a deleted environment (2026-09-05 batch1
	// idx 56 `rec82.env.delete.environments-beta`; #540).
	status, body := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Environment "+id+" not found.")
	status, body = s.do(http.MethodDelete, "/v1/environments/"+id, nil)
	wantErrMsg(t, status, body, http.StatusNotFound, "not_found_error", "Environment "+id+" not found.")
	status, body = s.do(http.MethodDelete, "/v1/environments/env_missing", nil)
	wantErr(t, status, body, http.StatusNotFound, "not_found_error")
}

func TestEnvironmentDeleteBlockedBySessions(t *testing.T) {
	s := newTestServer(t)
	agent := createAgent(t, s, map[string]any{"name": "a", "model": "m"})
	env := createEnvironment(t, s, map[string]any{"name": "busy"})
	envID := env["id"].(string)
	var sessions []string
	for range 2 {
		status, sess := s.do(http.MethodPost, "/v1/sessions", map[string]any{
			"agent": agent["id"], "environment_id": envID,
		})
		if status != http.StatusOK {
			t.Fatalf("create session: %d %v", status, sess)
		}
		sessions = append(sessions, sess["id"].(string))
	}
	// An archived session still holds the environment, and is counted.
	if status, body := s.do(http.MethodPost, "/v1/sessions/"+sessions[1]+"/archive", nil); status != http.StatusOK {
		t.Fatalf("archive session: %d %v", status, body)
	}

	// The reference's refusal, words, count and header included (2026-09-03
	// batch2 #250 `sweep2.del.environments.pWX3jb`, #841). It counted four
	// sessions already deleted through its API on a self_hosted environment;
	// here a deleted session is gone, and every session that is not — archived
	// ones included, on either kind of environment — is counted. Its
	// `x-should-retry: false` keeps the SDK from retrying the 409 twice.
	del := func(path string) (int, map[string]any) {
		t.Helper()
		res := s.doRaw(http.MethodDelete, path, nil, map[string]string{"x-api-key": testKey})
		if got := res.Header.Get("x-should-retry"); got != "false" {
			t.Errorf("DELETE %s: x-should-retry = %q, want %q", path, got, "false")
		}
		return readJSON(t, res)
	}
	status, body := del("/v1/environments/" + envID)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error",
		"Environment has 2 active sessions. Use force=true to delete anyway.")

	// The count is the recorded template's: one session reads "1 active
	// sessions" (INFERRED).
	if status, body := s.do(http.MethodDelete, "/v1/sessions/"+sessions[1], nil); status != http.StatusOK {
		t.Fatalf("delete session: %d %v", status, body)
	}
	status, body = del("/v1/environments/" + envID)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error",
		"Environment has 1 active sessions. Use force=true to delete anyway.")

	// force=true deletes no session here (#546), so the forced delete is
	// refused by the same sessions: the same 409 and header, in this platform's
	// words, since the reference grants that request and its sentence's advice
	// is the force just sent.
	status, body = del("/v1/environments/" + envID + "?force=true")
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error",
		"environment "+envID+" still has sessions; delete them first")

	// Still there.
	status, _ = s.do(http.MethodGet, "/v1/environments/"+envID, nil)
	if status != http.StatusOK {
		t.Fatalf("environment vanished after failed delete: %d", status)
	}
}

// A live deployment blocks the delete, and the message has to name the remedy
// that works. It is not the one the sibling refusal trains an operator to
// reach for: archiving the deployment is what makes the environment
// permanently undeletable, while pointing it at another environment clears the
// reference outright. The test does not take the message's word for either —
// it follows the advice and asserts the delete then succeeds.
func TestEnvironmentDeleteBlockedByALiveDeploymentCanBeCleared(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deploymentID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)

	status, body := s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	msg, _ := body["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, deploymentID) {
		t.Errorf("message %q does not name the blocking deployment %s", msg, deploymentID)
	}
	if strings.Contains(msg, "session") {
		t.Errorf("message %q blames sessions for a deployment's foreign key", msg)
	}
	if !strings.Contains(msg, "point each at another environment") {
		t.Errorf("message %q does not name the remedy that works on a live deployment", msg)
	}
	// Archiving the environment is the irreversible answer and must not be
	// offered while the reversible one is available.
	if strings.Contains(msg, "archive it instead") {
		t.Errorf("message %q sends the operator to archive the environment when a repoint would do", msg)
	}

	// Follow the advice, and check it did what it said: a deployment deleted or
	// moved somewhere unexpected would clear the reference just as well, and
	// leave this asserting less than it reads as.
	other := createEnvironment(t, s, map[string]any{"name": "somewhere-else"})["id"].(string)
	status, moved := s.do(http.MethodPost, "/v1/deployments/"+deploymentID,
		map[string]any{"environment_id": other})
	if status != http.StatusOK {
		t.Fatalf("point the deployment at another environment: %d %v", status, moved)
	}
	if moved["environment_id"] != other {
		t.Errorf("the deployment reports environment_id %v, want %s", moved["environment_id"], other)
	}
	if status, res := s.do(http.MethodDelete, "/v1/environments/"+envID, nil); status != http.StatusOK {
		t.Fatalf("delete after the repoint the message advised: %d %v", status, res)
	}
}

// An archived deployment is the case where the reference really is permanent:
// every update is refused, so it can never be moved off the environment, and
// nothing deletes the row. Here the message must say so and offer the only
// thing left — and stop offering it once it has been done.
func TestEnvironmentDeleteBlockedByAnArchivedDeploymentIsPermanent(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deploymentID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)

	status, archived := s.do(http.MethodPost, "/v1/deployments/"+deploymentID+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive deployment: %d %v", status, archived)
	}
	// Not just a 200: archive is idempotent, so one that stopped stamping
	// would still answer 200 and leave this testing the live case again.
	if archived["archived_at"] == nil {
		t.Fatal("the deployment archived with a null archived_at")
	}
	// The repoint the live case relies on is genuinely gone.
	other := createEnvironment(t, s, map[string]any{"name": "somewhere-else"})["id"].(string)
	if status, _ := s.do(http.MethodPost, "/v1/deployments/"+deploymentID,
		map[string]any{"environment_id": other}); status == http.StatusOK {
		t.Fatal("an archived deployment accepted a repoint, which would make the message's premise false")
	}

	status, body := s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	msg, _ := body["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, deploymentID) || !strings.Contains(msg, "can no longer be deleted") {
		t.Errorf("message %q, want it to name the deployment and say the environment is stuck", msg)
	}
	if strings.Contains(msg, "point each at another environment") {
		t.Errorf("message %q advises a repoint an archived deployment refuses", msg)
	}
	// The advice has to be there before the check below can mean anything: a
	// message that never offered it would pass that one for free.
	if !strings.Contains(msg, "archive it instead") {
		t.Errorf("message %q offers no remedy at all", msg)
	}

	// Follow that advice too, and check it is not then repeated at someone who
	// has already taken it.
	status, archivedEnv := s.do(http.MethodPost, "/v1/environments/"+envID+"/archive", nil)
	if status != http.StatusOK {
		t.Fatalf("archive the environment, which is what the message advised: %d %v", status, archivedEnv)
	}
	if archivedEnv["archived_at"] == nil {
		t.Fatal("the environment archived with a null archived_at")
	}
	status, body = s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	if msg, _ := body["error"].(map[string]any)["message"].(string); strings.Contains(msg, "archive it instead") {
		t.Errorf("message %q tells an already-archived environment to archive itself", msg)
	}
}

// The counted and truncated arms, which the two cases above never reach.
func TestEnvironmentDeleteNamesTheDeploymentsUpToFive(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	var created []string
	for range 7 {
		created = append(created, createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string))
	}

	_, body := s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	msg, _ := body["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, "referenced by 7 deployments") || !strings.Contains(msg, "and 2 more") {
		t.Errorf("seven blocking deployments: %q", msg)
	}
	n := 0
	for _, id := range created {
		if strings.Contains(msg, id) {
			n++
		}
	}
	if n != 5 {
		t.Errorf("message %q names %d of the seven deployments, want the five the cap allows", msg, n)
	}
}

// Postgres reports one violated constraint, and with a session and a deployment
// both in the way it reports the older foreign key — sessions, from migration
// 0001. Reading the constraint's name would therefore have told the operator to
// delete the sessions, which they would do, only to find the delete still
// refused. The message is built from what is actually there instead — and has
// to name *both*, since clearing either alone leaves the delete refused. A
// message that named the deployment and promised the delete would then go
// through would be the first defect over again with the parties swapped.
func TestEnvironmentDeleteBlockedByBothNamesEachOfThem(t *testing.T) {
	s := newTestServer(t)
	agentID, envID := fixture(t, s)
	deploymentID := createDeployment(t, s, deploymentBody(agentID, envID))["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/sessions", map[string]any{
		"agent": agentID, "environment_id": envID,
	}); status != http.StatusOK {
		t.Fatalf("create session: %d %v", status, res)
	}

	status, body := s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
	msg, _ := body["error"].(map[string]any)["message"].(string)
	if !strings.Contains(msg, deploymentID) {
		t.Errorf("message %q names no deployment — it followed the constraint the error reported", msg)
	}
	if !strings.Contains(msg, "1 session") {
		t.Errorf("message %q counts no sessions, so the repoint it advises would not be enough", msg)
	}
	if !strings.Contains(msg, "delete the sessions") {
		t.Errorf("message %q advises a repoint alone, which leaves the delete refused", msg)
	}

	// Both remedies together clear it. Either alone does not, which is what the
	// message now says.
	other := createEnvironment(t, s, map[string]any{"name": "somewhere-else"})["id"].(string)
	if status, res := s.do(http.MethodPost, "/v1/deployments/"+deploymentID,
		map[string]any{"environment_id": other}); status != http.StatusOK {
		t.Fatalf("repoint: %d %v", status, res)
	}
	if status, _ := s.do(http.MethodDelete, "/v1/environments/"+envID, nil); status != http.StatusConflict {
		t.Errorf("delete after the repoint alone: %d, want it still refused by the session (409, #841)", status)
	}
}

// TestEnvironmentKindIsImmutable pins that an environment's cloud/self_hosted
// kind is fixed at creation: a config update that flips the kind is rejected.
// The queue routes work by kind (the executor claims cloud tool_exec, a BYOC
// worker polls self_hosted), so a mid-life switch could hand one item to both.
// Both flips carry the details the reference attaches to its own refusal of
// them (2026-09-12 batch1 `rec91.kind.cloud-to-self-hosted` and
// `rec91.kind.self-hosted-to-cloud`; #664).
func TestEnvironmentKindIsImmutable(t *testing.T) {
	s := newTestServer(t)
	recorded := map[string]any{"error_code": "invalid_config_type_change"}

	// Both refusals in the reference's words too (#540), which name the kinds
	// as its own console does: "Cloud" and "BYOC".
	cloud := createEnvironment(t, s, map[string]any{"name": "c", "config": map[string]any{"type": "cloud"}})
	status, body := s.do(http.MethodPost, "/v1/environments/"+cloud["id"].(string),
		map[string]any{"config": map[string]any{"type": "self_hosted"}})
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "Cannot change environment type from Cloud to BYOC")
	wantDetails(t, body, recorded)

	self := createEnvironment(t, s, map[string]any{"name": "s", "config": map[string]any{"type": "self_hosted"}})
	status, body = s.do(http.MethodPost, "/v1/environments/"+self["id"].(string),
		map[string]any{"config": map[string]any{"type": "cloud"}})
	wantErrMsg(t, status, body, http.StatusBadRequest, "invalid_request_error", "Cannot change environment type from BYOC to Cloud")
	wantDetails(t, body, recorded)

	// A same-kind config update still works (kind unchanged).
	status, _ = s.do(http.MethodPost, "/v1/environments/"+self["id"].(string),
		map[string]any{"config": map[string]any{"type": "self_hosted"}})
	if status != http.StatusOK {
		t.Errorf("same-kind config update rejected: status %d", status)
	}
}

// The reference refuses to delete a self_hosted environment whose work queue
// still holds items, in a sentence this platform now repeats (recorded
// 2026-09-02, #546). It is a refusal we already made in the wrong words: the
// items' sessions hold the environment through a foreign key, so the delete
// was refused for having sessions, and clearing those is what cascades the
// queue away — the loss the reference refuses in order to prevent. force=true
// lifts the queue refusal and only that, so a delete forced past it lands on
// the sessions' refusal instead of succeeding as it does on the reference. The
// test follows force there rather than stopping at the 409, and checks the
// queue survived both.
func TestEnvironmentDeleteRefusesASelfHostedQueueUnlessForced(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, _ := selfHostedWorker(t, s, "ek-delete")
	enqueueOn(t, s, envID, sessionID)

	status, body := s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErr(t, status, body, http.StatusConflict, "invalid_request_error")
	const want = "Cannot delete self-hosted environment with work in the queue. " +
		"Either archive the environment first to allow the queue to drain, or use force=true to delete immediately."
	if msg, _ := body["error"].(map[string]any)["message"].(string); msg != want {
		t.Errorf("refusal = %q, want the reference's sentence", msg)
	}

	status, body = s.do(http.MethodDelete, "/v1/environments/"+envID+"?force=true", nil)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error",
		"environment "+envID+" still has sessions; delete them first")

	var queued int
	if err := s.pool.QueryRow(context.Background(),
		`SELECT count(*) FROM work_items WHERE environment_id = $1 AND kind = 'tool_exec' AND state = 'queued'`,
		envID).Scan(&queued); err != nil {
		t.Fatal(err)
	}
	if queued != 1 {
		t.Errorf("queued tool_exec items after two refused deletes = %d, want 1", queued)
	}
}

func TestEnvironmentDeleteQueueBeforeDeployment(t *testing.T) {
	s := newTestServer(t)
	envID, sessionID, _ := selfHostedWorker(t, s, "queue-and-deployment")
	deploymentID := createDeployment(t, s, deploymentBody(member(t, s, "scheduled"), envID))["id"].(string)
	enqueueOn(t, s, envID, sessionID)
	path := "/v1/environments/" + envID

	check := func() {
		t.Helper()
		status, body := s.do(http.MethodDelete, path, nil)
		wantErr(t, status, body, http.StatusConflict, "invalid_request_error")
		if msg := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "work in the queue") {
			t.Errorf("expected the queue refusal first, got %q", msg)
		}

		status, body = s.do(http.MethodDelete, path+"?force=true", nil)
		wantErr(t, status, body, http.StatusBadRequest, "invalid_request_error")
		msg := body["error"].(map[string]any)["message"].(string)
		if !strings.Contains(msg, deploymentID) || !strings.Contains(msg, "1 session") {
			t.Errorf("forced delete should identify both references, got %q", msg)
		}
		var queued int
		err := s.pool.QueryRow(t.Context(),
			`SELECT count(*) FROM work_items WHERE environment_id=$1 AND session_id=$2 AND kind='tool_exec' AND state='queued'`,
			envID, sessionID).Scan(&queued)
		if err != nil || queued != 1 {
			t.Fatalf("queued work after refused deletes: %d, err %v", queued, err)
		}
	}

	check()
	status, res := s.do(http.MethodPost, "/v1/deployments/"+deploymentID+"/archive", nil)
	if status != http.StatusOK || res["archived_at"] == nil {
		t.Fatalf("archive deployment: %d %v", status, res)
	}
	check()
}

// The refusal reaches exactly what the reference's sentence names, and each of
// the three predicates that decide it gets its own arm — a narrowed one would
// otherwise pass on the case above, which enqueues a queued tool_exec on a
// self_hosted environment and so satisfies all three at once.
//
//   - kind self_hosted: a cloud environment's tool_exec is the platform
//     executor's queue, not a worker's, and the sentence does not speak for it.
//   - kind tool_exec: the four platform-executed kinds never reach the wire
//     (queue's workAPIScope), so a self_hosted environment holding only a
//     model_turn holds nothing a worker could drain.
//   - state: an item is drained once stopped, so a stopped one does not refuse
//     and an active one — mid-flight, and the costliest to lose — does.
//
// The three that must not refuse fall through to the delete, which the
// sessions then refuse in the reference's sessions sentence (#841) — the
// drained self_hosted one is the very case recorded (2026-09-03 batch2 #250).
func TestEnvironmentDeleteQueueRefusalIsSelfHostedAndUndrainedOnly(t *testing.T) {
	s := newTestServer(t)
	const queueSentence = "work in the queue"
	const sessionsSentence = "Environment has 1 active sessions. Use force=true to delete anyway."

	// A cloud environment's queued tool_exec.
	agentID, cloudEnv := fixture(t, s)
	enqueueToolExec(t, s, agentID, cloudEnv)
	status, body := s.do(http.MethodDelete, "/v1/environments/"+cloudEnv, nil)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error", sessionsSentence)

	// A self_hosted environment whose only item is the brain's own model_turn.
	turnEnv, turnSession, _ := selfHostedWorker(t, s, "ek-modelturn")
	if _, err := queue.New(s.pool).Enqueue(context.Background(), s.pool,
		domain.ID(turnEnv), domain.ID(turnSession), queue.ModelTurn); err != nil {
		t.Fatal(err)
	}
	status, body = s.do(http.MethodDelete, "/v1/environments/"+turnEnv, nil)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error", sessionsSentence)

	// A self_hosted tool_exec that has drained.
	envID, sessionID, _ := selfHostedWorker(t, s, "ek-drained")
	enqueueOn(t, s, envID, sessionID)
	setWorkState(t, s, envID, "stopped")
	status, body = s.do(http.MethodDelete, "/v1/environments/"+envID, nil)
	wantErrMsg(t, status, body, http.StatusConflict, "invalid_request_error", sessionsSentence)

	// A self_hosted tool_exec a worker is running right now. Nothing is queued
	// here, so a refusal that only counted 'queued' rows would let this delete
	// through — and it is the item whose loss costs most.
	liveEnv, liveSession, _ := selfHostedWorker(t, s, "ek-active")
	enqueueOn(t, s, liveEnv, liveSession)
	setWorkState(t, s, liveEnv, "active")
	status, body = s.do(http.MethodDelete, "/v1/environments/"+liveEnv, nil)
	wantErr(t, status, body, http.StatusConflict, "invalid_request_error")
	if msg, _ := body["error"].(map[string]any)["message"].(string); !strings.Contains(msg, queueSentence) {
		t.Errorf("an active item did not draw the refusal: %q", msg)
	}
}

// setWorkState drives the environment's work items to one state directly. The
// lifecycle that would reach it needs a worker's ack and heartbeat, which is a
// different subject than the delete's own predicate (the same seam
// worktoken_test.go uses to archive a session).
func setWorkState(t *testing.T, s *tserver, envID, state string) {
	t.Helper()
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE work_items SET state = $2,
		   stopped_at = CASE WHEN $2 = 'stopped' THEN now() ELSE stopped_at END
		 WHERE environment_id = $1`, envID, state); err != nil {
		t.Fatal(err)
	}
}

// An environment's allowed_hosts is held to the same entry grammar a
// credential's is (plan 43, #609). The list was unvalidated before. The
// reference refuses a Unicode entry and an A-label one (#614); its answer to the
// other shapes refused here is unrecorded, and DIVERGENCES carries both.
func TestEnvironmentAllowedHostsAreHeldToTheEntryGrammar(t *testing.T) {
	s := newTestServer(t)
	for name, tc := range map[string]struct {
		entry, stored string // stored == "" means the entry is refused
	}{
		"a scheme is not a hostname":           {"https://x.example.com", ""},
		"a port is not part of the name":       {"x.example.com:443", ""},
		"an inner wildcard is not a prefix":    {"a.*.example.com", ""},
		"a bare wildcard names nothing":        {"*", ""},
		"an IPv6 literal is not accepted":      {"::1", ""},
		"an underscore is not a hostname rune": {"_acme.example.com", ""},
		"a malformed IPv4 is neither":          {"999.999.999.999", ""},
		"a bare hostname is kept":              {"api.example.com", "api.example.com"},
		"case is not what makes a name":        {"API.example.com", "API.example.com"},
		"a wildcard keeps its prefix":          {"*.internal.example.com", "*.internal.example.com"},
		"an IPv4 literal is a host":            {"192.0.2.1", "192.0.2.1"},
		"a U-label is refused, not converted":  {"b\u00fccher.example", ""},
		"a wildcard U-label is refused too":    {"*.B\u00dcCHER.example", ""},
		"an A-label is kept as written":        {"xn--bcher-kva.example", "xn--bcher-kva.example"},
	} {
		t.Run(name, func(t *testing.T) {
			status, body := s.do(http.MethodPost, "/v1/environments", map[string]any{
				"name": name,
				"config": map[string]any{"type": "cloud", "networking": map[string]any{
					"type": "limited", "allowed_hosts": []any{tc.entry}}},
			})
			if tc.stored == "" {
				if status != http.StatusBadRequest {
					t.Fatalf("%q: status %d, want 400 (%v)", tc.entry, status, body)
				}
				return
			}
			if status != http.StatusOK {
				t.Fatalf("%q: status %d, want 200 (%v)", tc.entry, status, body)
			}
			if got := storedAllowedHosts(t, body); len(got) != 1 || got[0] != tc.stored {
				t.Errorf("%q stored as %v, want [%q]", tc.entry, got, tc.stored)
			}
		})
	}
}

// A Unicode entry is refused in the reference's words on create and on update,
// where plan 43 stored its A-label (managed-agents-wire-recordings
// 2026-11-07-empty-tools-followup/setup.json idx 20, and
// 2026-11-07-unicode-session-alternatives/setup.json idx 1 for update; #614).
// The A-label stays accepted, although the reference refuses it too (idx 24 and
// idx 3): refusing both would leave an internationalized name with no spelling an
// environment can hold.
func TestEnvironmentAllowedHostsRefuseAUnicodeName(t *testing.T) {
	s := newTestServer(t)
	const want = "`allowed_hosts` entries must be hostnames or wildcard patterns, " +
		"e.g. \"example.com\" or \"*.example.com\". Got \"b\u00fccher.example\"."
	limited := func(hosts ...any) map[string]any {
		return map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allowed_hosts": hosts}}
	}
	// The host validator is shared with credentials. The two environment
	// recordings lack the credential refusal's cache directive.
	checkPostRefusal(t, s, "/v1/environments", map[string]any{
		"name": "u-label", "config": limited("b\u00fccher.example")}, want, "")
	// A character %q would escape, such as a soft hyphen, is quoted as written too.
	status, res := s.do(http.MethodPost, "/v1/environments", map[string]any{
		"name": "soft-hyphen", "config": limited("soft\u00adhyphen.example")})
	wantErrMsg(t, status, res, http.StatusBadRequest, "invalid_request_error",
		"`allowed_hosts` entries must be hostnames or wildcard patterns, "+
			"e.g. \"example.com\" or \"*.example.com\". Got \"soft\u00adhyphen.example\".")

	env := createEnvironment(t, s, map[string]any{"name": "a-label", "config": limited("xn--bcher-kva.example")})
	id := env["id"].(string)
	checkPostRefusal(t, s, "/v1/environments/"+id, map[string]any{
		"config": limited("xn--bcher-kva.example", "b\u00fccher.example")}, want, "")
	_, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if hosts := storedAllowedHosts(t, got); len(hosts) != 1 || hosts[0] != "xn--bcher-kva.example" {
		t.Errorf("after the refused update the list = %v, want [\"xn--bcher-kva.example\"]", hosts)
	}
}

// storedAllowedHosts reads the list back out of an environment response.
func storedAllowedHosts(t *testing.T, body map[string]any) []string {
	t.Helper()
	cfg, _ := body["config"].(map[string]any)
	nw, _ := cfg["networking"].(map[string]any)
	raw, _ := nw["allowed_hosts"].([]any)
	got := make([]string, len(raw))
	for i, h := range raw {
		got[i], _ = h.(string)
	}
	return got
}

// The grammar runs on the entries a patch supplies, never on the merged list.
// Rows written before plan 43 are not migrated, so an update that leaves
// allowed_hosts alone must not be refused for what an earlier one stored —
// otherwise the check would take a working environment's egress away over a
// field nobody is touching.
func TestEnvironmentAllowedHostsCheckedOnThePatchNotTheStoredList(t *testing.T) {
	s := newTestServer(t)
	id := createEnvironment(t, s, map[string]any{"name": "pre-plan-43"})["id"].(string)
	const legacy = `{"type":"cloud","networking":{"type":"limited",` +
		`"allowed_hosts":["internal.corp:8080"],"allow_mcp_servers":false,` +
		`"allow_package_managers":false},` +
		`"packages":{"apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":[]}}`
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE environments SET config = $2 WHERE id = $1`, id, legacy); err != nil {
		t.Fatal(err)
	}

	// A patch that never mentions allowed_hosts goes through, and what the row
	// holds survives it.
	status, updated := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allow_mcp_servers": true}},
	})
	if status != http.StatusOK {
		t.Fatalf("a patch that leaves allowed_hosts alone: %d %v", status, updated)
	}
	if got := storedAllowedHosts(t, updated); len(got) != 1 || got[0] != "internal.corp:8080" {
		t.Errorf("the stored list became %v, want the row left as it was", got)
	}

	// A patch that does supply the list is held to the grammar...
	status, body := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allowed_hosts": []any{"still.bad.example:443"}}},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("a patch supplying a bad entry: %d %v", status, body)
	}
	// ...and a good one replaces the row's list.
	status, fixed := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allowed_hosts": []any{"xn--bcher-kva.example"}}},
	})
	if status != http.StatusOK {
		t.Fatalf("a patch supplying a good entry: %d %v", status, fixed)
	}
	if got := storedAllowedHosts(t, fixed); len(got) != 1 || got[0] != "xn--bcher-kva.example" {
		t.Errorf("the patched list = %v, want [\"xn--bcher-kva.example\"]", got)
	}
}

// The ordinary read-modify-write: a client GETs a config and POSTs it back. A
// row stored before plan 43 holds an entry today's grammar refuses, and echoing
// it must not be a 400 on a value this API handed the client one call earlier —
// decision 4 promises those rows keep working, and the promise is worth nothing
// if reading one back breaks it.
func TestEnvironmentAllowedHostsSurviveAReadModifyWrite(t *testing.T) {
	s := newTestServer(t)
	id := createEnvironment(t, s, map[string]any{"name": "round-trip"})["id"].(string)
	// The row also holds a U-label, which a row written before plan 43 could, and
	// which #614 refuses when a patch newly supplies one: the carry-through has to
	// run before that refusal.
	const legacy = `{"type":"cloud","networking":{"type":"limited",` +
		`"allowed_hosts":["internal.corp:8080","_acme.example.com","bücher.example"],"allow_mcp_servers":false,` +
		`"allow_package_managers":false},` +
		`"packages":{"apt":[],"cargo":[],"gem":[],"go":[],"npm":[],"pip":[]}}`
	if _, err := s.pool.Exec(context.Background(),
		`UPDATE environments SET config = $2 WHERE id = $1`, id, legacy); err != nil {
		t.Fatal(err)
	}

	status, got := s.do(http.MethodGet, "/v1/environments/"+id, nil)
	if status != http.StatusOK {
		t.Fatalf("get: %d %v", status, got)
	}
	status, echoed := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"description": "unchanged config, new description",
		"config":      got["config"],
	})
	if status != http.StatusOK {
		t.Fatalf("posting back the config this API just returned: %d %v", status, echoed)
	}
	if hosts := storedAllowedHosts(t, echoed); len(hosts) != 3 ||
		hosts[0] != "internal.corp:8080" || hosts[1] != "_acme.example.com" || hosts[2] != "b\u00fccher.example" {
		t.Errorf("the echoed list = %v, want the row's own entries carried through", hosts)
	}

	// An entry the row does not hold is still judged, in the same patch as one
	// it does — carrying the stored ones through is not a way to smuggle a new
	// one past the grammar.
	status, body := s.do(http.MethodPost, "/v1/environments/"+id, map[string]any{
		"config": map[string]any{"type": "cloud", "networking": map[string]any{
			"type": "limited", "allowed_hosts": []any{"internal.corp:8080", "brand.new:9090"}}},
	})
	if status != http.StatusBadRequest {
		t.Fatalf("a patch adding a new bad entry beside a stored one: %d %v", status, body)
	}
}
