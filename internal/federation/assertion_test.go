package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity/identitytest"
)

func TestWorkloadAssertion(t *testing.T) {
	p := identitytest.NewIdP(t)
	var src JWKS
	if err := json.Unmarshal(readKeys(t, p), &src); err != nil {
		t.Fatal(err)
	}
	src.Type = "inline"
	i := Issuer{URL: "https://issuer.example.com/team", Source: src, MaxLifetime: 3600, CheckJTI: true}
	if err := i.Normalize(); err != nil {
		t.Fatal(err)
	}
	r := NewResolver()
	const now = 1780000000
	r.now = func() time.Time { return time.Unix(now, 0) }
	m := Match{Audience: "target", SubjectPrefix: "repo:owned/*", Claims: map[string]string{"ref": "main", "org.id": "one"}}
	good := map[string]any{"iss": i.URL, "sub": "repo:owned/service", "ref": "main", "org.id": "one", "aud": []string{"extra", "target"}, "iat": now - 120, "exp": now + 3480, "jti": "signed replay nonce"}
	verify := func(t *testing.T, match Match, fields map[string]any, ok bool) assertion {
		t.Helper()
		a, err := r.verify(t.Context(), i, match, p.Mint(t, fields))
		if ok && err != nil {
			t.Fatal(err)
		}
		if !ok && (!errors.Is(err, ErrDenied) || a.replay != nil || !a.until.IsZero()) {
			t.Fatal("invalid assertion admitted or retained")
		}
		return a
	}
	a := verify(t, m, good, true)
	digest := sha256.Sum256([]byte("signed replay nonce"))
	if !bytes.Equal(a.replay, digest[:]) || !a.from.Equal(time.Unix(now-150, 0)) || !a.until.Equal(time.Unix(now+3510, 0)) || a.validAt(a.from.Add(-1)) || !a.validAt(a.from) || a.validAt(a.until) || !a.validAt(a.until.Add(-1)) {
		t.Fatal("incorrect transaction validity or replay binding")
	}
	for _, field := range []string{"iss", "sub", "ref", "org.id", "aud", "iat", "exp"} {
		t.Run("missing-"+field, func(t *testing.T) { in := maps.Clone(good); delete(in, field); verify(t, m, in, false) })
	}
	for _, tc := range []struct {
		name  string
		patch map[string]any
		ok    bool
	}{
		{"issuer-slash", map[string]any{"iss": i.URL + "/"}, false},
		{"issuer-array", map[string]any{"iss": []string{i.URL}}, false},
		{"subject-type", map[string]any{"sub": 123}, false},
		{"subject-nul", map[string]any{"sub": "repo:owned/service\u0000"}, false},
		{"subject-case", map[string]any{"sub": "repo:Owned/service"}, false},
		{"subject-empty", map[string]any{"sub": ""}, false},
		{"partial-audience", map[string]any{"aud": "target/other"}, false},
		{"typed-audience", map[string]any{"aud": []any{"target", 42}}, false},
		{"single-audience", map[string]any{"aud": "target"}, true},
		{"matching-array", map[string]any{"ref": []string{"main"}}, false},
		{"nested-claim", map[string]any{"org.id": nil, "org": map[string]string{"id": "one"}}, false},
		{"empty-id", map[string]any{"jti": ""}, false},
		{"numeric-id", map[string]any{"jti": 123}, false},
		{"null-id", map[string]any{"jti": nil}, false},
		{"long-life", map[string]any{"iat": now - 121}, false},
		{"empty-life", map[string]any{"iat": now, "exp": now}, false},
		{"float-life", map[string]any{"iat": now - 120.25}, false},
		{"future-iat", map[string]any{"iat": now + 31}, false},
		{"issued-boundary", map[string]any{"iat": now + 30}, true},
		{"future-nbf", map[string]any{"nbf": now + 31}, false},
		{"early-boundary", map[string]any{"nbf": now + 30}, true},
		{"expired", map[string]any{"exp": now - 30}, false},
		{"nearly-expired", map[string]any{"exp": now - 29.5}, true},
		{"bad-epoch", map[string]any{"exp": 1e40}, false},
		{"null-nbf", map[string]any{"nbf": nil}, false},
		{"string-iat", map[string]any{"iat": "1780000000"}, false},
		{"null-exp", map[string]any{"exp": nil}, false},
	} {
		t.Run(tc.name, func(t *testing.T) { in := maps.Clone(good); maps.Copy(in, tc.patch); verify(t, m, in, tc.ok) })
	}
	verify(t, Match{Audience: "target", SubjectPrefix: "repo:owned/service"}, good, true)
	verify(t, Match{Audience: "target", SubjectPrefix: "repo:owned/"}, good, false)
	verify(t, Match{Audience: "target", Claims: map[string]string{"org.id": "one"}}, good, true)
	verify(t, Match{Audience: "target", Claims: map[string]string{"org.id": "two"}}, good, false)
	verify(t, Match{Audience: "target"}, good, false)
	verify(t, Match{SubjectPrefix: "repo:owned/*"}, good, false)
	i.CheckJTI = false
	if verify(t, m, good, true).replay != nil {
		t.Fatal("disabled replay check captured JTI")
	}
	i.CheckJTI = true
	delete(good, "jti")
	if verify(t, m, good, true).replay != nil {
		t.Fatal("unidentified assertion captured JTI")
	}
	p.Rotate(t)
	verify(t, m, good, false)
}

func TestMalformedWorkloadSkipsDiscovery(t *testing.T) {
	r := NewResolver()
	r.transport = func(*tls.Config) http.RoundTripper { panic("malformed input fetched discovery") }
	i := Issuer{URL: "https://issuer.example.com", Source: JWKS{Type: "discovery"}, MaxLifetime: 3600}
	for _, v := range []string{"", "not-a-jwt", strings.Repeat("a", 16385)} {
		if _, err := r.verify(context.Background(), i, Match{}, v); !errors.Is(err, ErrDenied) {
			t.Fatalf("unexpected error: %v", err)
		}
	}
}
