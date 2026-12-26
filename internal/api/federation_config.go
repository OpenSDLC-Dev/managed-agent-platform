package api

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/principal"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
	josejson "github.com/go-jose/go-jose/v4/json"
)

type federationMetadata struct {
	ID        string    `json:"id"`
	Type      string    `json:"type"`
	Name      string    `json:"name"`
	Enabled   bool      `json:"enabled"`
	CreatedAt time.Time `json:"created_at"`
	UpdatedAt time.Time `json:"updated_at"`
}

type issuerConfig struct {
	federationMetadata
	federation.Issuer
}

type serviceTarget struct {
	Type      string `json:"type"`
	AccountID string `json:"service_account_id"`
}

type ruleConfig struct {
	federationMetadata
	IssuerID     string           `json:"issuer_id"`
	WorkspaceID  string           `json:"workspace_id"`
	Target       serviceTarget    `json:"target"`
	Scope        federation.Scope `json:"oauth_scope"`
	Match        federation.Match `json:"match"`
	Environments []string         `json:"environment_ids"`
	Lifetime     int              `json:"token_lifetime_seconds"`
}

// Configuration grants privileges. Refuse duplicate keys (including within
// match.claims), misspelled fields, nulls and case-insensitive aliases before
// encoding/json can merge them into an existing configuration.
type federationEdit struct {
	raw    json.RawMessage
	object map[string]json.RawMessage
	fields map[string]any
}

func readFederationEdit(r *http.Request, allowed ...string) (federationEdit, error) {
	if _, err := requireHumanAdmin(r); err != nil {
		return federationEdit{}, err
	}
	return federationBody(r, allowed...)
}

func federationBody(r *http.Request, allowed ...string) (federationEdit, error) {
	var edit federationEdit
	if err := loginJSON(r); err != nil {
		return edit, err
	}
	raw, err := readBody(r)
	if err != nil {
		return edit, err
	}
	if edit.object, err = decodeBodyObject(raw); err != nil {
		return edit, err
	}
	if josejson.Unmarshal(raw, &edit.fields) != nil || !validFederationFields(edit.fields, allowed...) {
		return edit, errInvalid("invalid or unsupported federation fields")
	}
	edit.raw = raw
	return edit, nil
}

func validFederationFields(fields map[string]any, names ...string) bool {
	for name, value := range fields {
		if value == nil || !slices.Contains(names, name) {
			return false
		}
	}
	return len(fields) > 0
}

func (c *issuerConfig) apply(edit federationEdit) error {
	if v, ok := edit.fields["jwks"]; ok {
		m, _ := v.(map[string]any)
		if !validFederationFields(m, "type", "url", "keys", "discovery_base", "ca_cert_pem") {
			return errInvalid("unsupported jwks fields")
		}
		c.Source = federation.JWKS{}
	}
	if json.Unmarshal(edit.raw, c) != nil || !serviceAccountName.MatchString(c.Name) || c.Normalize() != nil {
		return errInvalid("invalid issuer name, issuer_url, lifetime or jwks")
	}
	return nil
}

func (c *ruleConfig) apply(edit federationEdit) error {
	if v, ok := edit.fields["target"]; ok {
		m, _ := v.(map[string]any)
		if !validFederationFields(m, "type", "service_account_id") {
			return errInvalid("invalid service account target")
		}
		c.Target = serviceTarget{}
	}
	if v, ok := edit.fields["match"]; ok {
		m, _ := v.(map[string]any)
		if !validFederationFields(m, "audience", "subject_prefix", "claims") {
			return errInvalid("match supports audience, subject_prefix and string claims")
		}
		if val, ok := m["claims"]; ok {
			claims, _ := val.(map[string]any)
			if len(claims) == 0 {
				return errInvalid("claims must contain at least one string match")
			}
			for key, value := range claims {
				if _, ok := value.(string); !ok || key == "" {
					return errInvalid("claims must be top-level string matches")
				}
			}
		}
		c.Match = federation.Match{}
	}
	if json.Unmarshal(edit.raw, c) != nil || !serviceAccountName.MatchString(c.Name) || !domain.WellFormedID(c.IssuerID, "fdis") ||
		c.Target.Type != "service_account" || c.Lifetime < 60 || c.Lifetime > 86400 {
		return errInvalid("invalid rule name, issuer_id, target or token lifetime")
	}
	if _, kind, ok := principal.ParsePublicID(c.Target.AccountID); !ok || kind != "service_account" {
		return errInvalid("expected a service account")
	}
	if c.WorkspaceID == workspace.Default {
		c.WorkspaceID = workspace.DefaultPublicID
	}
	if !workloadWorkspaceID.MatchString(c.WorkspaceID) {
		return errInvalid("workspace_id must select one workspace")
	}
	switch c.Scope {
	case federation.Developer, federation.Inference:
		if len(c.Environments) != 0 {
			return errInvalid("environment_ids requires org:admin")
		}
	case federation.OrgAdmin:
	default:
		return errInvalid("unsupported oauth_scope")
	}
	seen := map[string]bool{}
	for _, id := range c.Environments {
		if !domain.WellFormedID(id, domain.PrefixEnvironment) || seen[id] {
			return errInvalid("invalid or duplicate environment ID")
		}
		seen[id] = true
	}
	prefix := strings.TrimSuffix(c.Match.SubjectPrefix, "*")
	if strings.TrimSpace(c.Match.Audience) == "" || strings.Contains(prefix, "*") ||
		(c.Match.SubjectPrefix != "" && strings.TrimSpace(prefix) == "") || (prefix == "" && len(c.Match.Claims) == 0) {
		return errInvalid("match requires an audience and a subject or string claims")
	}
	return nil
}
