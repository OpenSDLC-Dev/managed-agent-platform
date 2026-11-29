package admin

import (
	"net/http"
	"regexp"
)

var tariffDecimal = regexp.MustCompile(`^(0|[1-9][0-9]{0,19})(\.[0-9]{1,18})?$`)

func (h *handler) getSessionTariff(r *http.Request) (any, error) {
	return h.cfg.Store.SessionTariff(r.Context())
}
func (h *handler) setSessionTariff(r *http.Request) (any, error) {
	if cookie, _ := r.Context().Value(cookieKey{}).(bool); !cookie {
		return nil, forbidden("session tariffs require a console cookie")
	}
	body, err := readBody(r)
	if err != nil {
		return nil, err
	}
	var runtime, search *string
	if err := decodeBillingFields(body, map[string]any{"runtime_cny_per_hour": &runtime, "search_cny_per_request": &search}); err != nil {
		return nil, err
	}
	for _, value := range []*string{runtime, search} {
		if value != nil && !tariffDecimal.MatchString(*value) {
			return nil, invalid("tariffs must be nonnegative decimal strings or null")
		}
	}
	return h.cfg.Store.SetSessionTariff(r.Context(), runtime, search, h.organizationAdminFence(r))
}
