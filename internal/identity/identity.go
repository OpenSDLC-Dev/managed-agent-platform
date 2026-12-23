// Package identity is the platform's human-authentication boundary: it verifies
// the credential a human operator presents and reduces it to a principal holding
// a stored organization role. Machine credentials never come here — the management
// x-api-key and the BYOC environment key keep exactly the semantics they have
// always had, which is what keeps every documented CLI and SDK flow unchanged
// (docs/plan/31_console-sso-rbac.md).
//
// # Dependency
//
// The verifier is built directly on github.com/go-jose/go-jose/v4. Two other
// routes were evaluated and declined:
//
//   - github.com/coreos/go-oidc. Its oidc.NewRemoteKeySet caches until an unknown
//     kid forces a refetch and offers no TTL, so a key the IdP has REMOVED keeps
//     verifying forever — which the plan's own Architecture text forbids. And
//     oidc.Config carries a single ClientID, so multi-audience plus azp needs
//     SkipClientIDCheck and a hand-written audience policy anyway. Adopting it
//     would mean writing the security core regardless, plus a new module.
//   - A hand-rolled compact-JWS and JWK parser. go-jose is already linked into
//     cmd/controlplane (go list -deps prints it, and its /cipher package, through
//     internal/blob/gcs → cloud.google.com/go/storage → grpc/xds → go-spiffe), so
//     hand-rolling removes nothing from the binary and adds ~250 statements of
//     security-critical parsing.
//
// go-jose earns its place structurally rather than conveniently: the signature
// allowlist is a REQUIRED parameter of jwt.ParseSigned, so alg:none and HS256 die
// inside the parser before any key lookup — stronger than a table we could forget
// to consult.
//
// What go-jose does not do, and this package therefore does:
//
//   - require exp — ValidateWithLeeway skips it when absent (checked against
//     go-jose v4.1.4 — jwt/validation.go Claims.ValidateWithLeeway);
//   - require a non-empty sub;
//   - anything about azp;
//   - refuse b64, by either route. go-jose lists b64 in its own
//     supportedCritical set (checked against go-jose v4.1.4 — shared.go
//     supportedCritical), so a crit naming it passes; and computeAuthData
//     (checked against go-jose v4.1.4 — jws.go
//     JSONWebSignature.computeAuthData) honours a bare b64 with no reference to
//     crit, verifying over the raw payload. RFC 7797 §7 says a JWT MUST NOT use
//     b64 at all. Verify refuses any crit and any b64, before the key lookup;
//   - fetch, cache, or bound the lifetime of a key set, and OIDC discovery;
//   - bound an RSA modulus, require an odd exponent, reject an even modulus, or
//     bound the exponent above (rsaPublicKey builds a bare rsa.PublicKey, and
//     decodes e as int(big.Int.Int64()), which silently truncates; checked
//     against go-jose v4.1.4 — jwk.go rawJSONWebKey.rsaPublicKey);
//   - parse key_ops at all (rawJSONWebKey has no such field);
//   - enforce a JWK's declared alg against the JWS header;
//   - decode a JWK Set per entry: jose.JSONWebKeySet has no set-level
//     UnmarshalJSON and JSONWebKey.UnmarshalJSON fails on any kty it cannot
//     build, so one unusable entry the IdP is entitled to publish would fail the
//     whole set. See parseKeySet.
//
// Do NOT add a len(tok.Headers) != 1 guard: compact parsing makes multi-signature
// unreachable, so the branch is dead code the coverage gate would then carry.
//
// # Uniform rejection
//
// Verify returns exactly one error type, whose Error() is a constant string. The
// detail lives behind Reason(), which the caller logs beside a request id and
// never renders. An oracle distinguishing expired from bad-signature from
// wrong-audience must take deliberate code rather than be one careless wrap away.
//
// One timing side channel is accepted and stated rather than missed: an unknown
// kid within the refresh cooldown answers fast, and past it costs a network round
// trip, so the two are distinguishable. What leaks is whether a kid is in the
// current key set — and the key set is a public document. Signature verification
// uses constant-time stdlib primitives, and every claim comparison is against a
// public configured value.
//
// # Logs and errors
//
// No log line and no error carries a token byte, and no URL reaches either
// without going through redactURL first — a key-set URL may be a signed URL
// whose query string IS the credential. That covers the userinfo, the query, the
// fragment and the opaque form; the scheme, host and path survive on purpose,
// because which endpoint failed is the diagnostic. An error from the transport
// or from url.Parse is reduced to its CAUSE rather than wrapped, since both
// quote the URL verbatim in their own message.
//
// The one attacker-supplied value logged on purpose is the kid, truncated, at
// Debug: it answers which key a provider rotated to, and it is not a credential.
// TestLogsCarryNoCredentials reads the actual output.
//
// # kid is required
//
// A token with no kid, and a JWK with no kid, are both refused. Key selection is
// this package's, never go-jose's, and it is indexed by kid; every provider in
// the compatibility set (Casdoor, Keycloak, Entra ID, Cognito, accounts.google.com
// and Google Cloud IAP) emits one. An OP that does not is a GitHub issue, not a
// silent fallback whose behaviour would change with the size of the key set.
package identity

import (
	"errors"
	"strings"
)

// Role is a platform authority level for an authenticated human.
//
// Deliberately not in internal/domain: that package holds Anthropic-native types
// matching the wire schema (AGENTS.md principle 1). Organization grants are
// resolved by the platform.
type Role string

// Organization roles, plus the absence of one.
const (
	RoleNone      Role = "" // authenticated, nothing mapped — satisfies nothing
	RoleUser      Role = "user"
	RoleDeveloper Role = "developer"
	RoleAdmin     Role = "admin"
	RoleBilling   Role = "billing" // aggregate usage only; outside the resource role ordering
)

// claimPriority selects a single organization role when several IdP groups match.
var claimPriority = map[Role]int{RoleUser: 1, RoleBilling: 2, RoleDeveloper: 3, RoleAdmin: 4}

// AtLeast reports whether r satisfies a route's minimum role, on the fixed order
// admin > developer > user.
//
// Fail-closed at both ends: RoleNone satisfies nothing, and a minimum that is not
// one of the three — including "" — is satisfied by nothing, so a typo in a route
// annotation denies rather than admits.
func (r Role) AtLeast(min Role) bool {
	want, ok := claimPriority[min]
	if !ok || min == RoleBilling || r == RoleBilling {
		return false
	}
	return claimPriority[r] >= want
}

// CanReadOrganizationUsage covers the organization total without a workspace selector.
func (r Role) CanReadOrganizationUsage() bool { return r == RoleAdmin || r == RoleBilling }

// ParseRole accepts organization roles, plus "viewer" as the old name
// of RoleUser. The alias keeps an IDENTITY_ROLE_MAP written before plan 69 from
// failing startup; the person it maps now reads nothing, because user reaches
// only the playground.
func ParseRole(s string) (Role, bool) {
	if s == "viewer" {
		return RoleUser, true
	}
	r := Role(s)
	if _, ok := claimPriority[r]; !ok {
		return RoleNone, false
	}
	return r, true
}

// Identity is one verified human principal.
//
// The four strings are exactly the principals-table columns principal.Resolve
// writes from it (internal/principal). Role is what the IdP's mapping asserts
// for this token, and RoleNone when it asserts nothing. Resolve derives the
// principal's stored role from it at each sign-in, and the stored role, not
// this field, is what authorizes a request. A field that is not here cannot be
// persisted or logged by accident: no raw claims, no token, no expiry.
type Identity struct {
	Issuer      string // the verified iss, equal to the configured issuer
	Subject     string // the verified sub, guaranteed non-empty
	Email       string // "" when the claim is absent or not a string
	DisplayName string // "" likewise
	Role        Role   // RoleNone when no claim value mapped
}

// Mode is the deployment's identity mode.
type Mode string

// ModeDisabled is the default: no human lane exists. ModePassword is parsed
// for native-login startup but has no JWT verifier; internal/login handles it.
const (
	ModeDisabled     Mode = "disabled"
	ModePassword     Mode = "password"
	ModeOIDC         Mode = "oidc"
	ModeTrustedProxy Mode = "trusted_proxy"
)

// ProxyPreset names a shipped trusted-proxy configuration.
type ProxyPreset string

// The shipped presets. An aws-alb preset is deliberately absent: ALB's assertion
// is not JWKS-shaped (a per-kid PEM endpoint, signer and issuer in the JWS
// header, and a mandatory expected-signer check), so it needs its own key source
// rather than a table entry.
const (
	PresetGCPIAP ProxyPreset = "gcp-iap"
	PresetCustom ProxyPreset = "custom"
)

// ErrUnauthenticated classes every rejection Verify produces. There is no other
// error path out of Verify, so nothing this package returns from it could render
// as anything but a 401.
var ErrUnauthenticated = errors.New("identity: authentication failed")

// Error is the only error Verify returns.
//
// Error() is a constant string on purpose; the detail is reachable only through
// Reason(), and the caller logs it beside a request id rather than rendering it.
type Error struct{ reason string }

func (e *Error) Error() string  { return "authentication failed" }
func (e *Error) Unwrap() error  { return ErrUnauthenticated }
func (e *Error) Reason() string { return e.reason }

// reject builds the one error type.
//
// It takes a plain string rather than a format and arguments so that
// interpolating a claim value, a token segment, or a kid into a reason is not
// something a caller can do by accident. The reason vocabulary is closed; see the
// package doc.
func reject(reason string) *Error { return &Error{reason: reason} }

// LooksLikeJWT reports the compact-JWS silhouette: exactly three non-empty
// segments separated by two dots, every byte in the base64url alphabet.
//
// This is routing, never security. It is what keeps an sk-map-env01- environment
// key on the worker lane and off this one; everything past it is fully verified.
// It lives here so that "what a JWT looks like" has one definition the API layer's
// lane discrimination inherits instead of re-deriving.
//
// It deliberately does not read an *http.Request: which header a mode owns is
// Mode and AssertionHeader, and header extraction belongs beside the API layer's
// existing bearer-token parsing.
func LooksLikeJWT(s string) bool {
	first := strings.IndexByte(s, '.')
	if first < 1 {
		return false
	}
	rest := s[first+1:]
	second := strings.IndexByte(rest, '.')
	if second < 1 {
		return false
	}
	third := rest[second+1:]
	if third == "" || strings.IndexByte(third, '.') >= 0 {
		return false
	}
	return isBase64URL(s[:first]) && isBase64URL(rest[:second]) && isBase64URL(third)
}

// isBase64URL reports whether every byte is in the unpadded base64url alphabet.
func isBase64URL(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c >= 'A' && c <= 'Z', c >= 'a' && c <= 'z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}
