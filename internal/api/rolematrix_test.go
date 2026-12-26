package api_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"strconv"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
)

// The completeness test. Every route this platform serves is registered in one
// place — NewHandler in server.go — and every route the identity lane can reach
// must declare a minimum role beside its path. Nothing at runtime can prove that:
// http.ServeMux does not expose its patterns, so a request-driven test can only
// check the routes someone remembered to list. This reads the registrations from
// the source instead, which is why a route added tomorrow without a role fails
// here rather than silently inheriting slice 2's deny-everyone floor.
//
// The machine lanes are held to the opposite rule: worker-only routes and the
// gate-config route must stay at RoleNone. Not because a role there would be
// harmless clutter, but because it would be wrong — RoleNone is what those
// registrations rely on to stay closed.
//
// It would be comfortable to say identity can never reach them, and that is what
// an earlier draft of this comment said. It is not true. dispatchAuth classifies
// r.URL.EscapedPath(), while ServeMux unescapes each segment before matching, so
// a request for /v1/environments/{id}/%77ork misses isWorkPath, takes management
// lane for an owned key, and then matches the work registration once ServeMux
// decodes it. Nothing is open — requireRole(RoleNone) refuses the owned caller —
// but that is the point: RoleNone is load-bearing on those routes, not
// decorative, and TestAnEncodedPathCannotSlipPastTheWorkLane pins it.

// routeReg is one mux.HandleFunc registration as it appears in the source.
type routeReg struct {
	line    int
	pattern string // rendered: "GET /v1/agents", or `"POST "+consoleTokensPath`
	role    string // "RoleUser" … ; empty when the handler declares none
	isFunc  bool   // the handler is a bare closure, not one of the adapters
}

func TestEveryIdentityReachableRouteDeclaresARole(t *testing.T) {
	regs := parseRoutes(t, "server.go")
	if len(regs) < 60 {
		t.Fatalf("parsed %d registrations from server.go; the route table is far larger — the parser is broken, not the table", len(regs))
	}

	var annotated int
	for _, reg := range regs {
		lane := laneOf(reg.pattern)

		switch lane {
		case laneFallback:
			// Not a route: the 404/405 closures. They answer for themselves and
			// never reach a handler, so a role would be meaningless — but a
			// TYPED handler landing here means laneOf failed to classify a real
			// route, which would silently exempt it from the rule above.
			if !reg.isFunc {
				t.Errorf("server.go:%d: %s is served by an adapter but classified as a fallback closure; laneOf does not recognise this path",
					reg.line, reg.pattern)
			}
		case laneWork, laneGate:
			// RoleNone exactly — not "anything that isn't a real role". A typed
			// handler registered bare, with no adapter and so no role at all,
			// would otherwise pass here, and that is the one shape with no
			// requireRole call anywhere in its chain: reachable on the human lane
			// through the encoded spelling above, with nothing to refuse it.
			if !reg.isFunc && reg.role != "RoleNone" {
				t.Errorf("server.go:%d: %s is on the %s lane and declares %q; it must declare RoleNone, which is what refuses a human who arrives by an encoded path",
					reg.line, reg.pattern, lane, reg.role)
			}
		case laneAuth:
			// These six named routes are covered by the native login/session
			// contracts. This is not an exemption for private resource routes.
			if reg.role != "RoleUser" {
				t.Errorf("server.go:%d: %s must allow an authenticated user, got %q", reg.line, reg.pattern, reg.role)
			}
		case laneFleet:
			// TestFleetCredentialLifecycle exercises the more restrictive
			// rule and environment binding on this machine-only route.
			if reg.isFunc || reg.role != "RoleAdmin" {
				t.Errorf("%s must require a fleet administrator", reg.pattern)
			}
		case laneCLIOAuth:
			// Consent and grant exchange verify protocol credentials inside
			// their handlers. The organization reads require an OAuth admin.
			want := ""
			if strings.HasPrefix(reg.pattern, "GET /v1/organizations/") {
				want = "RoleAdmin"
			}
			if reg.isFunc || reg.role != want {
				t.Errorf("server.go:%d: %s declares %q, want %q on the CLI OAuth lane",
					reg.line, reg.pattern, reg.role, want)
			}
		case laneManagement, laneConsole:
			switch reg.role {
			case "":
				t.Errorf("server.go:%d: %s declares no minimum role; every identity-reachable route must state one beside its path",
					reg.line, reg.pattern)
			case "RoleNone":
				t.Errorf("server.go:%d: %s is still at RoleNone, which denies every human; slice 3 annotates it per the plan's matrix",
					reg.line, reg.pattern)
			default:
				if _, real := identity.ParseRole(roleValue(reg.role)); !real {
					t.Errorf("server.go:%d: %s declares %s, which is not one of the three roles", reg.line, reg.pattern, reg.role)
					continue
				}
				annotated++
			}
		}
	}

	if annotated == 0 {
		t.Error("no route carries a real role; the matrix is not applied at all")
	}
}

// TestNoRouteAdmitsUserExceptRedemption holds the line the plan draws under the
// user role: this control plane admits it only for browser login and setup.
// The gateway owns the separate Playground admission check. A resource route
// registered at RoleUser would hand every first sign-in whatever that route
// serves. Setup redemption and the six named browser-auth routes are the only
// exceptions. They expose no resource operations.
//
// It reads the source for the same reason the completeness test does: no
// request-driven test can enumerate routes it was not told about. The
// exception is named by its registered pattern, so the route passes the day it
// is added and no other route does.
func TestNoRouteAdmitsUserExceptRedemption(t *testing.T) {
	// This is render's expression form of `"POST "+consoleSetupCodePath`,
	// not a URL path. TestConsoleSetupCodePath pins the constant's value.
	const redemption = "POST +consoleSetupCodePath"

	regs := parseRoutes(t, "server.go")
	if len(regs) < 60 {
		t.Fatalf("parsed %d registrations from server.go; the route table is far larger — the parser is broken, not the table", len(regs))
	}
	seen := map[string]bool{}
	for _, reg := range regs {
		if nativeAuthPatterns[reg.pattern] {
			seen[reg.pattern] = true
		}
		if reg.role == "RoleUser" && reg.pattern != redemption && !nativeAuthPatterns[reg.pattern] {
			t.Errorf("server.go:%d: %s is registered at RoleUser; only setup and the named browser-auth routes may admit a user",
				reg.line, reg.pattern)
		}
	}
	for pattern := range nativeAuthPatterns {
		if !seen[pattern] {
			t.Errorf("native HTTP contracts name %s but the route is absent", pattern)
		}
	}
}

// TestNativeLoginRouteMatrix plus the password, OIDC and IAP runtime tests cover
// each entry. A new auth-subtree resource is not silently added to this set.
var nativeAuthPatterns = map[string]bool{
	"GET /api/auth/config":     true,
	"GET /api/auth/login":      true,
	"POST /api/auth/login":     true,
	"GET /api/auth/callback":   true,
	"GET /api/auth/session":    true,
	"GET /api/auth/workspaces": true,
	"POST /api/auth/logout":    true,
}

// TestTheMatrixCoversEveryAnnotatedRoute joins the two halves of the guard.
// TestEveryIdentityReachableRouteDeclaresARole proves each route declares SOME
// valid role; TestRoleMatrixIsEnforcedOnEveryRoute proves the roles in its own
// table are enforced. Neither notices a route that exists in the source but not
// in that table — a new route that destroys history, annotated `developer`,
// would satisfy the first and never be requested by the second, and an admin
// surface would be open to developers with the suite green. This compares the
// two lists directly.
//
// Console routes are excluded: their patterns are built from constants rather
// than literals, and they need a real environment to address, so they are
// covered by TestIdentityLaneEnvironmentKeyRoutesRequireAdmin and
// TestAnAdminCanWorkTheEnvironmentKeySurfaceEndToEnd — and, for the
// management-key section, TestIdentityLaneAPIKeyRoutesRequireAdmin and
// TestAnAdminCanWorkTheAPIKeySurfaceEndToEnd — instead.
func TestTheMatrixCoversEveryAnnotatedRoute(t *testing.T) {
	inSource := map[string]bool{}
	for _, reg := range parseRoutes(t, "server.go") {
		if laneOf(reg.pattern) == laneManagement {
			inSource[reg.pattern] = true
		}
	}

	inTable := map[string]bool{}
	for _, route := range roleMatrix() {
		inTable[route.pattern()] = true
	}

	for pattern := range inSource {
		if !inTable[pattern] {
			t.Errorf("%s is registered in server.go but absent from roleMatrix(); no test ever asks who may call it", pattern)
		}
	}
	for pattern := range inTable {
		if !inSource[pattern] {
			t.Errorf("roleMatrix() lists %s, which no longer exists in server.go; the table is asserting against a route that is gone", pattern)
		}
	}
}

// Encoded literals can miss machine dispatch but still match its ServeMux route.
// RoleNone must deny an owned admin on public work paths and a human admin on
// the off-/v1 gate path. The message distinguishes this guard from workScope's
// unrelated 403 for a missing environment.
func TestAnEncodedPathCannotSlipPastTheWorkLane(t *testing.T) {
	s := newLaneServer(t)
	envID := s.env()
	owner := ownedPrincipalFixture(t, s.pool, "user", "admin")
	owned, _ := ownedKeyFixture(t, s.pool, owner, owner)

	for _, path := range []string{
		"/v1/environments/" + envID + "/%77ork",
		"/v1/environments/" + envID + "/%77ork/poll",
	} {
		credential, refusal := owned, "this route is not available to principal-owned API keys"
		// Pin requireRole's refusal, not merely some authentication or scope denial.
		status, errType, body := laneRead(t, s.bearer(http.MethodGet, path, credential, nil))
		if status != http.StatusForbidden || errType != "permission_error" {
			t.Errorf("GET %s as an admin: status %d, error %q; want 403 permission_error — RoleNone must refuse the encoded spelling",
				path, status, errType)
			continue
		}
		if msg := laneMessage(t, body); msg != refusal {
			t.Errorf("GET %s as an admin: message %q; want requireRole's own refusal, not a downstream scope check",
				path, msg)
		}
	}
	// Off-public gate paths accept neither an owned key nor a direct IdP token.
	for _, credential := range []string{owned, s.token("platform-admins")} {
		assertOwnedResponse(t, s.bearer(http.MethodGet, "/internal/v1/gate/%63onfig", credential, nil), http.StatusUnauthorized)
	}
}

// roleValue turns the identifier "RoleUser" into the wire value "user" that
// identity.ParseRole accepts, so the test validates against the real parser
// rather than a second list of role names that could drift from it.
func roleValue(ident string) string {
	return strings.ToLower(strings.TrimPrefix(ident, "Role"))
}

type lane string

const (
	laneAuth       lane = "browser auth"
	laneCLIOAuth   lane = "CLI OAuth"
	laneFleet      lane = "workload fleet"
	laneManagement lane = "management"
	laneConsole    lane = "console"
	laneWork       lane = "work"
	laneGate       lane = "gate"
	laneFallback   lane = "fallback"
)

// laneOf classifies a rendered registration pattern the way dispatchAuth
// classifies a live request path. It deliberately mirrors isWorkPath's shape
// rather than matching "work" anywhere: /v1/environments/{id} and
// /v1/environments/{id}/archive are management routes.
func laneOf(pattern string) lane {
	if nativeAuthPatterns[pattern] {
		return laneAuth
	}
	switch pattern {
	case "POST /v1/organizations/environments/{id}/tokens":
		return laneFleet
	case "GET /v1/environments/{id}/work/stats", "GET /v1/environments/{id}/work/{work_id}", "POST /v1/environments/{id}/work/{work_id}":
		return laneManagement
	case "GET +cliAuthorizePath", "POST +cliAuthorizePath", "POST +cliTokenPath",
		"GET /v1/organizations/workspaces", "GET /v1/organizations/api_keys", "GET /v1/organizations/api_keys/{id}":
		return laneCLIOAuth
	}
	if strings.Contains(pattern, "gateconfig.Path") {
		return laneGate
	}
	// Every console-API route registers `"METHOD "+consoleSomethingPath`, which
	// render() spells `METHOD +consoleSomethingPath`. Matching on "+console" is
	// therefore a test for *a constant of that family*, not for the word: a bare
	// "console" anywhere would also claim a literal route like
	// `GET /v1/console_settings`, which dispatches through the management lane in
	// production and would then be excluded from the matrix join — free to declare
	// an over-permissive role with the suite green. The family form is still the
	// right shape rather than a list of the constants that exist today, because a
	// list would classify the next console route as a fallback closure, and
	// fallback is the one lane exempt from the declares-a-role rule.
	// The resource proxy's two method-less entry points are typed routes, not
	// the fallback closures used by the other method-less registrations.
	if strings.Contains(pattern, "+console") || pattern == "consoleProxyPath" || pattern == "consoleProxyRootPath" {
		return laneConsole
	}

	path := pattern
	if i := strings.IndexByte(path, ' '); i >= 0 {
		path = path[i+1:] // drop the method
	}
	if !strings.HasPrefix(path, "/v1/") {
		return laneFallback // a loop variable, "/", or another closure pattern
	}
	if rest, ok := strings.CutPrefix(path, "/v1/environments/"); ok {
		if _, after, found := strings.Cut(rest, "/"); found {
			if after == "work" || strings.HasPrefix(after, "work/") {
				return laneWork
			}
		}
	}
	if strings.HasSuffix(path, "/") {
		return laneFallback // a subtree fallback, not a route
	}
	return laneManagement
}

// parseRoutes reads every mux.HandleFunc registration out of the given file in
// the package directory, with the role each one declares.
func parseRoutes(t *testing.T, file string) []routeReg {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, file, nil, parser.SkipObjectResolution)
	if err != nil {
		t.Fatalf("parse %s: %v", file, err)
	}

	var regs []routeReg
	ast.Inspect(f, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		// Handle as well as HandleFunc: both register a route on the same mux,
		// and recognising only one would leave the other invisible to this test
		// and to TestTheMatrixCoversEveryAnnotatedRoute — a hole in exactly the
		// guard those two are here to provide.
		if !ok || (sel.Sel.Name != "HandleFunc" && sel.Sel.Name != "Handle") {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); !ok || x.Name != "mux" {
			return true
		}
		_, isFunc := call.Args[1].(*ast.FuncLit)
		regs = append(regs, routeReg{
			line:    fset.Position(call.Pos()).Line,
			pattern: render(call.Args[0]),
			role:    roleIn(call.Args[1]),
			isFunc:  isFunc,
		})
		return true
	})
	return regs
}

// render turns a pattern expression back into readable text: the string value
// for a literal, and the source spelling for anything built from constants, so
// the classifier and the failure message both name what the reader sees.
func render(e ast.Expr) string {
	switch v := e.(type) {
	case *ast.BasicLit:
		if v.Kind == token.STRING {
			// strconv.Unquote, not strings.Trim: Trim strips every leading and
			// trailing quote and leaves escapes in place, so a backtick-quoted
			// pattern would render with its backticks, lose its /v1/ prefix, and
			// be silently reclassified as a closure rather than a route.
			if s, err := strconv.Unquote(v.Value); err == nil {
				return s
			}
		}
	case *ast.BinaryExpr:
		return render(v.X) + "+" + render(v.Y)
	case *ast.Ident:
		return v.Name
	case *ast.SelectorExpr:
		return render(v.X) + "." + v.Sel.Name
	}
	return "?"
}

// roleIn finds the identity.RoleX a handler expression declares, looking through
// whatever wraps it (noStore, and the adapters themselves).
func roleIn(e ast.Expr) string {
	var found string
	ast.Inspect(e, func(n ast.Node) bool {
		// Stop at the FIRST role constant. Returning false below prunes only the
		// matched node's children — the walk still visits its siblings — so
		// without this guard a handler expression naming two roles would report
		// whichever came last, and the test could certify a route as admin while
		// requireRole enforces user.
		if found != "" {
			return false
		}
		sel, ok := n.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		if x, ok := sel.X.(*ast.Ident); ok && x.Name == "identity" && strings.HasPrefix(sel.Sel.Name, "Role") {
			found = sel.Sel.Name
			return false
		}
		return true
	})
	return found
}
