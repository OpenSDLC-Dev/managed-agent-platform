package admin

import (
	"net/http"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/workspace"
)

func (h *handler) getSpendLimit(r *http.Request) (any, error) {
	return h.cfg.Store.SpendLimit(r.Context(), workspace.Default)
}

func (h *handler) setSpendLimit(r *http.Request) (any, error) {
	if cookie, _ := r.Context().Value(cookieKey{}).(bool); !cookie {
		return nil, forbidden("organization spending limits require a console cookie")
	}
	body, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var minor *int64
	if err := decodeBillingFields(body, map[string]any{"limit_minor": &minor}); err != nil {
		return nil, err
	}
	return h.cfg.Store.SetSpendLimit(r.Context(), minor, h.organizationAdminFence(r))
}
