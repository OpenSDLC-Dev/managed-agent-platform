// Package federation verifies workload assertions for service accounts.
// A workload never inherits identity or grants from the browser login provider.
package federation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/egress"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
	josejson "github.com/go-jose/go-jose/v4/json"
)

var (
	ErrDenied        = errors.New("workload assertion not authorized")
	ErrInvalidIssuer = errors.New("invalid federation issuer configuration")
)

const maxDocument = 128 << 10

type JWKS struct {
	Type          string          `json:"type"`
	URL           string          `json:"url,omitempty"`
	DiscoveryBase string          `json:"discovery_base,omitempty"`
	CA            string          `json:"ca_cert_pem,omitempty"`
	Keys          json.RawMessage `json:"keys,omitempty"`
}

type Issuer struct {
	URL         string `json:"issuer_url"`
	Source      JWKS   `json:"jwks"`
	CheckJTI    bool   `json:"check_jti"`
	MaxLifetime int    `json:"max_jwt_lifetime_seconds"`
}

func (i *Issuer) discoveryURL() string {
	base := i.Source.DiscoveryBase
	if base == "" {
		base = i.URL
	}
	return strings.TrimSuffix(base, "/") + "/.well-known/openid-configuration"
}

func (j JWKS) keySet() []byte {
	return append(append([]byte(`{"keys":`), j.Keys...), '}')
}

// Normalize validates the fields belonging to the chosen JWKS mode.
// An issuer string that is only compared to iss never selects a fetch URL.
func (i *Issuer) Normalize() error {
	u, err := url.Parse(i.URL)
	if err != nil || len(i.URL) > 2048 || u.Scheme != "https" || u.Hostname() == "" || u.User != nil || strings.ContainsAny(i.URL, "?# \r\n\t") ||
		i.MaxLifetime < 1 || i.MaxLifetime > 176400 {
		return ErrInvalidIssuer
	}
	s := &i.Source
	switch s.Type {
	case "inline":
		if s.URL != "" || s.DiscoveryBase != "" || s.CA != "" || len(s.Keys) == 0 {
			return ErrInvalidIssuer
		}
		canonical, err := identity.InlineWorkloadKeys(s.keySet())
		if err != nil {
			return ErrInvalidIssuer
		}
		var body struct {
			Keys json.RawMessage `json:"keys"`
		}
		if json.Unmarshal(canonical, &body) != nil || len(body.Keys) == 0 {
			return ErrInvalidIssuer
		}
		s.Keys = body.Keys
		return nil
	case "discovery":
		if len(s.Keys) > 0 || s.URL != "" || strings.Contains(s.DiscoveryBase, "?") || !egress.ValidPublicHTTPSURL(i.discoveryURL()) {
			return ErrInvalidIssuer
		}
	case "explicit_url":
		if len(s.Keys) > 0 || s.DiscoveryBase != "" || !egress.ValidPublicHTTPSURL(s.URL) {
			return ErrInvalidIssuer
		}
	default:
		return ErrInvalidIssuer
	}
	if s.CA != "" {
		if len(s.CA) > 8192 {
			return ErrInvalidIssuer
		}
		// AppendCertsFromPEM accepts a file with other content alongside
		// one valid certificate. Never store or echo the other content.
		remaining := bytes.TrimSpace([]byte(s.CA))
		var certs bytes.Buffer
		for len(remaining) > 0 {
			block, rest := pem.Decode(remaining)
			if block == nil || block.Type != "CERTIFICATE" || len(block.Headers) != 0 ||
				!bytes.HasPrefix(remaining, []byte("-----BEGIN CERTIFICATE-----")) ||
				bytes.Count(remaining[:len(remaining)-len(rest)], []byte("-----BEGIN ")) != 1 {
				return ErrInvalidIssuer
			}
			if _, err := x509.ParseCertificate(block.Bytes); err != nil {
				return ErrInvalidIssuer
			}
			if err := pem.Encode(&certs, block); err != nil {
				return ErrInvalidIssuer
			}
			remaining = bytes.TrimSpace(rest)
		}
		if certs.Len() == 0 || certs.Len() > 8192 {
			return ErrInvalidIssuer
		}
		s.CA = certs.String()
	}
	return nil
}

// Cache one bounded fetch per issuer configuration. A changed URL or trust
// root has its own cache entry. A failed refresh never extends a key's life.
type Resolver struct {
	mu        sync.Mutex
	entries   map[[32]byte]*entry
	now       func() time.Time
	transport func(*tls.Config) http.RoundTripper
}

type entry struct {
	ready   chan struct{}
	expires time.Time
	keys    *identity.WorkloadKeys
}

func NewResolver() *Resolver {
	return &Resolver{entries: make(map[[32]byte]*entry), now: time.Now, transport: func(config *tls.Config) http.RoundTripper {
		return dialguard.NewPublicTransport(config)
	}}
}

func (r *Resolver) resolve(ctx context.Context, i Issuer) (*identity.WorkloadKeys, error) {
	if i.Source.Type == "inline" {
		return identity.ParseWorkloadKeys(i.Source.keySet())
	}
	raw, err := json.Marshal(i)
	if err != nil {
		return nil, ErrDenied
	}
	id := sha256.Sum256(raw)
	r.mu.Lock()
	now := r.now()
	for k, e := range r.entries {
		if !e.expires.IsZero() && !now.Before(e.expires) {
			delete(r.entries, k)
		}
	}
	e := r.entries[id]
	if e == nil {
		if len(r.entries) >= 256 {
			// Only an administrator can add an issuer. Evict a completed entry
			// rather than growing without bound or starting duplicate flights.
			for k, old := range r.entries {
				if !old.expires.IsZero() {
					delete(r.entries, k)
					break
				}
			}
			if len(r.entries) >= 256 {
				r.mu.Unlock()
				return nil, ErrDenied
			}
		}
		e = &entry{ready: make(chan struct{})}
		r.entries[id] = e
		go r.refresh(context.WithoutCancel(ctx), i, e)
	}
	r.mu.Unlock()
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-e.ready:
		if e.keys == nil {
			return nil, ErrDenied
		}
		return e.keys, nil
	}
}

func (r *Resolver) refresh(parent context.Context, i Issuer, e *entry) {
	ctx, cancel := context.WithTimeout(parent, 5*time.Second)
	defer cancel()
	keys := r.fetch(ctx, i)
	r.mu.Lock()
	defer r.mu.Unlock()
	lifetime := time.Minute
	if keys == nil {
		lifetime = 5 * time.Second
	}
	e.keys = keys
	e.expires = r.now().Add(lifetime)
	close(e.ready)
}

func (r *Resolver) fetch(ctx context.Context, i Issuer) *identity.WorkloadKeys {
	cfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if i.Source.CA != "" {
		cfg.RootCAs = x509.NewCertPool()
		if !cfg.RootCAs.AppendCertsFromPEM([]byte(i.Source.CA)) {
			return nil
		}
	}
	rt := r.transport(cfg)
	target := i.Source.URL
	if i.Source.Type == "discovery" {
		doc := publicDocument(ctx, rt, i.discoveryURL())
		var discovery map[string]any
		if josejson.Unmarshal(doc, &discovery) != nil || discovery["issuer"] != i.URL {
			return nil
		}
		target, _ = discovery["jwks_uri"].(string)
	}
	keys, err := identity.ParseWorkloadKeys(publicDocument(ctx, rt, target))
	if err != nil {
		return nil
	}
	return keys
}

// Fetch one document, without redirects, proxy credentials, browser headers
// or any other state from the token exchange.
func publicDocument(ctx context.Context, rt http.RoundTripper, target string) []byte {
	if !egress.ValidPublicHTTPSURL(target) {
		return nil
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil
	}
	req.Header.Set("Accept", "application/json, application/jwk-set+json")
	res, err := rt.RoundTrip(req)
	if err != nil {
		return nil
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return nil
	}
	body, err := io.ReadAll(io.LimitReader(res.Body, maxDocument+1))
	if err != nil || len(body) > maxDocument || !json.Valid(body) {
		return nil
	}
	return bytes.TrimSpace(body)
}
