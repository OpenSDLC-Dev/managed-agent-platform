package identity

import (
	"encoding/json"
	"errors"

	jose "github.com/go-jose/go-jose/v4"
	josejson "github.com/go-jose/go-jose/v4/json"
	"github.com/go-jose/go-jose/v4/jwt"
)

// The federation allowlist is independent of the human login provider.
var workloadAlgorithms = []jose.SignatureAlgorithm{
	jose.RS256, jose.RS384, jose.RS512,
	jose.PS256, jose.PS384, jose.PS512,
	jose.ES256, jose.ES384, jose.ES512,
}

type WorkloadAssertion struct{ token *jwt.JSONWebToken }

type WorkloadKeys struct{ keys map[string]verifyKey }

// ParseWorkloadAssertion accepts a compact, signed token before doing any
// provider I/O. Only an issuer chosen by the stored rule can supply keys.
func ParseWorkloadAssertion(token string) (WorkloadAssertion, error) {
	t, err := parseSigned(token, workloadAlgorithms)
	if err != nil {
		return WorkloadAssertion{}, err
	}
	return WorkloadAssertion{t}, nil
}

var errWorkloadKeys = errors.New("invalid federation key set")

// ParseWorkloadKeys permits an OIDC provider to publish unrelated keys next
// to its signing keys. The inline configuration path is stricter.
func ParseWorkloadKeys(body []byte) (*WorkloadKeys, error) {
	if len(body) > maxIdPBytes {
		return nil, errWorkloadKeys
	}
	allowed := make(map[string]bool, len(workloadAlgorithms))
	for _, a := range workloadAlgorithms {
		allowed[string(a)] = true
	}
	keys, err := parseKeySet(body, allowed, "federation")
	if err != nil {
		return nil, errWorkloadKeys
	}
	return &WorkloadKeys{keys}, nil
}

// InlineWorkloadKeys returns only canonical public signing keys for storage.
// Reject duplicate key IDs and unusable entries instead of storing a partial
// configuration. Never persist arbitrary input alongside the public keys.
func InlineWorkloadKeys(body []byte) ([]byte, error) {
	if len(body) > maxIdPBytes {
		return nil, errWorkloadKeys
	}
	var set map[string][]map[string]any
	if josejson.Unmarshal(body, &set) != nil || len(set) != 1 {
		return nil, errWorkloadKeys
	}
	keys, err := ParseWorkloadKeys(body)
	if err != nil || len(keys.keys) != len(set["keys"]) {
		return nil, errWorkloadKeys
	}
	var out jose.JSONWebKeySet
	for _, raw := range set["keys"] {
		for _, name := range []string{"k", "d", "p", "q", "dp", "dq", "qi", "oth"} {
			if _, present := raw[name]; present {
				return nil, errWorkloadKeys
			}
		}
		id, _ := raw["kid"].(string)
		key, ok := keys.keys[id]
		if !ok {
			return nil, errWorkloadKeys
		}
		out.Keys = append(out.Keys, jose.JSONWebKey{Key: key.pub, KeyID: id, Algorithm: key.alg, Use: "sig"})
	}
	return json.Marshal(out)
}

// HasKey lets a key cache request a bounded refresh on rotation. The key ID
// is an untrusted selector, never a URL or a grant.
func (keys *WorkloadKeys) HasKey(a WorkloadAssertion) bool {
	if keys == nil || a.token == nil {
		return false
	}
	_, ok := keys.keys[a.token.Headers[0].KeyID]
	return ok
}

// Claims returns signature-verified claims only. The rule must still check
// the issuer, audience, subject, lifetime and replay ID before granting access.
func (keys *WorkloadKeys) Claims(a WorkloadAssertion) (map[string]any, error) {
	if !keys.HasKey(a) {
		return nil, reject("unknown workload key")
	}
	header := a.token.Headers[0]
	key := keys.keys[header.KeyID]
	if key.alg != "" && key.alg != header.Algorithm {
		return nil, reject("key algorithm mismatch")
	}
	var claims map[string]any
	if a.token.Claims(key.pub, &claims) != nil || claims == nil {
		return nil, reject("invalid workload assertion")
	}
	return claims, nil
}
