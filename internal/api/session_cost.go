package api

import (
	"encoding/json"
	"regexp"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

type monetaryAmount struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

type sessionBudget struct {
	Type        string         `json:"type"`
	MaxListCost monetaryAmount `json:"max_list_cost"`
}

// A reported cost belongs to the usage snapshot that contains it. The read
// path never reprices historical observations at the gateway's current rates.
type usageJSON struct {
	domain.Usage
	ListCost *monetaryAmount `json:"list_cost,omitempty"`
}

type sessionUsageJSON struct {
	domain.SessionUsage
	ListCost *monetaryAmount `json:"list_cost,omitempty"`
}

var wholeCents = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func readUsage(raw []byte) (usageJSON, error) {
	var stored struct {
		domain.Usage
		ListCost json.RawMessage `json:"list_cost"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return usageJSON{}, err
	}
	usage := usageJSON{Usage: stored.Usage}
	var cost monetaryAmount
	if len(stored.ListCost) > 0 && json.Unmarshal(stored.ListCost, &cost) == nil &&
		cost.Currency == "USD" && wholeCents.MatchString(cost.Amount) {
		usage.ListCost = &cost
	}
	return usage, nil
}
