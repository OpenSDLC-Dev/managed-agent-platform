package federation

import (
	"context"
	"crypto/sha256"
	"math"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/identity"
)

const assertionSkew = 30 * time.Second

// Match carries the effective audience, after resolving the rule configuration.
type Match struct {
	Audience      string            `json:"audience"`
	SubjectPrefix string            `json:"subject_prefix,omitempty"`
	Claims        map[string]string `json:"claims,omitempty"`
}

// Keep only the information needed for the transaction. Do not persist the
// provider's JWT, its subject or its arbitrary claims in an access token.
type assertion struct {
	from, until time.Time
	replay      []byte
}

// Validity also needs checking against the database clock after acquiring
// the grant locks. Key discovery and the locked transaction are separate.
func (a assertion) validAt(now time.Time) bool {
	return !now.Before(a.from) && now.Before(a.until)
}

func (r *Resolver) verify(ctx context.Context, i Issuer, m Match, raw string) (assertion, error) {
	token, err := identity.ParseWorkloadAssertion(raw)
	if err != nil {
		return assertion{}, ErrDenied
	}
	keys, err := r.resolve(ctx, i)
	if err != nil {
		return assertion{}, ErrDenied
	}
	claims, err := keys.Claims(token)
	if err != nil || claims["iss"] != i.URL || !m.matches(claims) {
		return assertion{}, ErrDenied
	}

	issued, ok1 := numericDate(claims["iat"])
	expires, ok2 := numericDate(claims["exp"])
	if !ok1 || !ok2 || !expires.After(issued) || expires.Sub(issued) > time.Duration(i.MaxLifetime)*time.Second {
		return assertion{}, ErrDenied
	}
	start := issued
	if raw, provided := claims["nbf"]; provided {
		nbf, ok := numericDate(raw)
		if !ok || !nbf.Before(expires) {
			return assertion{}, ErrDenied
		}
		if nbf.After(start) {
			start = nbf
		}
	}
	a := assertion{from: start.Add(-assertionSkew), until: expires.Add(assertionSkew)}
	if !a.validAt(r.now()) {
		return assertion{}, ErrDenied
	}
	if v, provided := claims["jti"]; provided {
		id, ok := v.(string)
		if !ok || id == "" || strings.ContainsRune(id, 0) {
			return assertion{}, ErrDenied
		}
		if i.CheckJTI {
			sum := sha256.Sum256([]byte(id))
			a.replay = sum[:]
		}
	}
	return a, nil
}

// NumericDate allows fractional seconds. Reject out-of-range dates before
// converting to Unix seconds or binding a PostgreSQL timestamp.
func numericDate(value any) (time.Time, bool) {
	seconds, ok := value.(float64)
	if !ok || !(seconds >= 0 && seconds < 253402300800) {
		return time.Time{}, false
	}
	sec, frac := math.Modf(seconds)
	return time.Unix(int64(sec), int64(frac*1e9)).UTC(), true
}

func (m Match) matches(claims map[string]any) bool {
	sub, ok := claims["sub"].(string)
	if !ok || sub == "" || strings.ContainsRune(sub, 0) || !hasAudience(claims["aud"], m.Audience) {
		return false
	}
	if m.SubjectPrefix != "" {
		if prefix, star := strings.CutSuffix(m.SubjectPrefix, "*"); star {
			if !strings.HasPrefix(sub, prefix) {
				return false
			}
		} else if sub != m.SubjectPrefix {
			return false
		}
	}
	for k, want := range m.Claims {
		got, ok := claims[k].(string)
		if !ok || got != want {
			return false
		}
	}
	return m.SubjectPrefix != "" || len(m.Claims) > 0
}

func hasAudience(value any, want string) bool {
	if want == "" {
		return false
	}
	switch v := value.(type) {
	case string:
		return v == want
	case []any:
		found := false
		for _, item := range v {
			aud, ok := item.(string)
			if !ok || aud == "" {
				return false
			}
			found = found || aud == want
		}
		return found
	}
	return false
}
