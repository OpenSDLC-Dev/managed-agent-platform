package api

import (
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/federation"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

const (
	jwtBearerGrant       = "urn:ietf:params:oauth:grant-type:jwt-bearer"
	maxWorkloadAssertion = 16 << 10
)

// Workspace IDs use standard Base32, including I and O. The default
// workspace also uses digits outside that alphabet (migration 0071).
var workloadWorkspaceID = regexp.MustCompile(`^wrkspc_[A-Za-z0-9]{26}$`)

func parseWorkloadGrant(params url.Values) (federation.ExchangeRequest, error) {
	var in federation.ExchangeRequest
	for k, values := range params {
		switch k {
		case "grant_type", "assertion", "organization_id", "federation_rule_id", "workspace_id", "service_account_id":
		default:
			return in, errInvalid("unsupported workload identity parameter")
		}
		if len(values) != 1 || values[0] == "" || strings.ContainsRune(values[0], 0) {
			return in, errInvalid("invalid workload identity parameter")
		}
	}
	if params.Get("grant_type") != jwtBearerGrant {
		return in, errInvalid("expected a JWT bearer grant")
	}
	if raw := params.Get("assertion"); raw == "" || len(raw) > maxWorkloadAssertion {
		return in, errInvalid("assertion must be present and at most 16 KiB")
	}
	org := params.Get("organization_id")
	if len(org) != 36 || !isUUID(org) {
		return in, errInvalid("organization_id must be a UUID")
	}
	rule := params.Get("federation_rule_id")
	if !domain.WellFormedID(rule, "fdrl") {
		return in, errInvalid("federation_rule_id must be a fdrl_... ID")
	}
	service := params.Get("service_account_id")
	if service != "" && !domain.WellFormedID(service, "svac") {
		return in, errInvalid("service_account_id must be a svac_... ID")
	}
	space := params.Get("workspace_id")
	if space == workspace.Default {
		space = workspace.DefaultPublicID
	}
	if space != "" && !workloadWorkspaceID.MatchString(space) {
		return in, errInvalid("workspace_id must be a wrkspc_... ID or default")
	}
	return federation.ExchangeRequest{RuleID: rule, OrganizationID: org, WorkspaceID: space, ServiceAccountID: service, Assertion: params.Get("assertion")}, nil
}

func (s *server) exchangeWorkload(w http.ResponseWriter, r *http.Request, params url.Values) {
	in, err := parseWorkloadGrant(params)
	if err != nil {
		writeError(w, r, err)
		return
	}
	token, err := s.workloads.Exchange(r.Context(), s.pool, in)
	if errors.Is(err, federation.ErrDenied) {
		err = errAuth("workload identity was not authorized")
	}
	if err != nil {
		writeError(w, r, err)
		return
	}
	markVerified(r.Context())
	writeJSON(w, http.StatusOK, token)
}
