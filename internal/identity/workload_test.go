package identity_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	jose "github.com/go-jose/go-jose/v4"
)

func TestWorkloadAssertionAlgorithms(t *testing.T) {
	k := verifierXNewKeyed(t, "")
	payload := k.claims()
	tokens := map[string]string{}
	for _, alg := range []jose.SignatureAlgorithm{jose.RS256, jose.RS384, jose.RS512, jose.PS256, jose.PS384, jose.PS512} {
		tokens[string(alg)] = k.signClaims(t, alg, payload, nil)
	}
	idp, clock := verifierXIdP(t)
	for _, alg := range []string{"ES256", "ES384", "ES512"} {
		tokens[alg] = idp.MintWith(t, idp.AddKey(t, alg), verifierXClaims(idp, clock))
	}
	rsa := verifierXJSON(t, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &k.priv.PublicKey, KeyID: k.kid}}})
	resp, err := idp.Client().Get(idp.JWKSURL())
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	ec, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	for alg, token := range tokens {
		t.Run(alg, func(t *testing.T) {
			src := rsa
			if strings.HasPrefix(alg, "ES") {
				src = ec
			}
			canonical, err := identity.InlineWorkloadKeys(src)
			if err != nil {
				t.Fatal(err)
			}
			a, err := identity.ParseWorkloadAssertion(token)
			if err != nil {
				t.Fatal(err)
			}
			for _, set := range [][]byte{src, canonical} {
				keys, err := identity.ParseWorkloadKeys(set)
				if err != nil || !keys.HasKey(a) {
					t.Fatalf("key missing: %v", err)
				}
				claims, err := keys.Claims(a)
				if err != nil || claims["sub"] == nil {
					t.Fatalf("claims: %v", err)
				}
			}
		})
	}
	v := k.verifier(t)
	if _, err := v.Verify(context.Background(), tokens["PS256"]); err == nil {
		t.Fatal("human verifier inherited the federation allowlist")
	}
}

func TestWorkloadAssertionChecks(t *testing.T) {
	k := verifierXNewKeyed(t, "RS256")
	raw := func(id string, alg string) []byte {
		return verifierXJSON(t, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: &k.priv.PublicKey, KeyID: id, Algorithm: alg}}})
	}
	claims := k.claims()
	valid := k.signClaims(t, jose.RS256, claims, nil)
	for _, token := range []string{"", "malformed", strings.Repeat("a", 16385), k.signClaims(t, jose.RS256, claims, map[jose.HeaderKey]any{"b64": true}), k.signClaims(t, jose.RS256, claims, map[jose.HeaderKey]any{"crit": []string{"b64"}})} {
		if _, err := identity.ParseWorkloadAssertion(token); err == nil {
			t.Fatal("accepted an invalid assertion header")
		}
	}
	keySet := func(keyID, alg string) *identity.WorkloadKeys {
		t.Helper()
		set, err := identity.ParseWorkloadKeys(raw(keyID, alg))
		if err != nil {
			t.Fatal(err)
		}
		return set
	}
	keys := keySet(k.kid, "RS256")
	for _, tc := range []struct {
		name      string
		set       *identity.WorkloadKeys
		assertion string
	}{
		{"no keys", nil, valid},
		{"different key ID", keySet("retired", "RS256"), valid},
		{"different declared algorithm", keySet(k.kid, "RS384"), valid},
		{"duplicate", keys, k.sign(t, jose.RS256, []byte(`{"sub":"one","sub":"two"}`), nil)},
		{"null", keys, k.sign(t, jose.RS256, []byte("null"), nil)},
		{"list", keys, k.sign(t, jose.RS256, []byte("[]"), nil)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, err := identity.ParseWorkloadAssertion(tc.assertion)
			if err != nil {
				t.Fatal(err)
			}
			if got, err := tc.set.Claims(a); err == nil || got != nil {
				t.Fatal("accepted invalid signed claims")
			}
		})
	}
	key := jose.JSONWebKey{Key: &k.priv.PublicKey, KeyID: k.kid}
	for _, bad := range [][]byte{nil, bytes.Repeat([]byte(" "), 128<<10+1), []byte(`{}`),
		[]byte(`{"keys":[],"keys":[]}`),
		verifierXJSON(t, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key, key}}),
		verifierXJSON(t, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{{Key: k.priv, KeyID: "private"}}}),
		verifierXJSON(t, jose.JSONWebKeySet{Keys: []jose.JSONWebKey{key, {Key: []byte("local test only"), KeyID: "shared"}}}),
		bytes.Replace(raw(k.kid, "RS256"), []byte(`"kid":`), []byte(`"k":"extraneous","kid":`), 1),
	} {
		if body, err := identity.InlineWorkloadKeys(bad); err == nil || body != nil {
			t.Error("accepted invalid inline key material")
		}
	}
}
