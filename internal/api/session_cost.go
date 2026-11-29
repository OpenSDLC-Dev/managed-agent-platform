package api

import (
	"encoding/json"
	"regexp"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

type monetaryAmount = domain.MonetaryAmount
type sessionBudget = domain.SessionBudget

// A reported cost belongs to the usage snapshot that contains it. The read
// path never reprices historical observations at the gateway's current rates.
type usageJSON struct {
	domain.Usage
	ListCost      *monetaryAmount       `json:"list_cost,omitempty"`
	ServerToolUse *domain.ServerToolUse `json:"server_tool_use,omitempty"`
}

type sessionUsageJSON struct {
	domain.SessionUsage
	ListCost      *monetaryAmount       `json:"list_cost,omitempty"`
	ServerToolUse *domain.ServerToolUse `json:"server_tool_use,omitempty"`
}

var wholeCents = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func readUsage(raw []byte) (usageJSON, error) {
	var stored struct {
		domain.Usage
		ListCost      json.RawMessage       `json:"list_cost"`
		ServerToolUse *domain.ServerToolUse `json:"server_tool_use"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return usageJSON{}, err
	}
	usage := usageJSON{Usage: stored.Usage, ServerToolUse: stored.ServerToolUse}
	var cost monetaryAmount
	if len(stored.ListCost) > 0 && json.Unmarshal(stored.ListCost, &cost) == nil &&
		(cost.Currency == domain.SessionCurrency || cost.Currency == "USD") && wholeCents.MatchString(cost.Amount) {
		usage.ListCost = &cost
	}
	return usage, nil
}
