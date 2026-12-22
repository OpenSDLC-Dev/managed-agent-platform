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
	ListCost      *monetaryAmount      `json:"list_cost,omitempty"`
	ServerToolUse domain.ServerToolUse `json:"server_tool_use"`
}

type sessionUsageJSON struct {
	domain.SessionUsage
	ListCost      *monetaryAmount      `json:"list_cost,omitempty"`
	ServerToolUse domain.ServerToolUse `json:"server_tool_use"`
}

var wholeCents = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func readUsage(raw []byte) (usageJSON, error) {
	var stored struct {
		domain.Usage
		ListCost      json.RawMessage      `json:"list_cost"`
		ServerToolUse domain.ServerToolUse `json:"server_tool_use"`
	}
	if err := json.Unmarshal(raw, &stored); err != nil {
		return usageJSON{}, err
	}
	// Earlier versions stored the internal count in the public snapshot.
	stored.ServerToolUse.WebFetchRequests = 0
	usage := usageJSON{Usage: stored.Usage, ServerToolUse: stored.ServerToolUse}
	var cost monetaryAmount
	if len(stored.ListCost) > 0 && json.Unmarshal(stored.ListCost, &cost) == nil &&
		(cost.Currency == domain.SessionCurrency || cost.Currency == "USD") && wholeCents.MatchString(cost.Amount) {
		usage.ListCost = &cost
	}
	return usage, nil
}

// Usage events are append-only. Project the same zero as session and
// thread reads without changing stored observations or other fields.
func publicUsageEvent(payload map[string]json.RawMessage) error {
	raw := payload["usage"]
	if len(raw) == 0 {
		return nil
	}
	var usage, tools map[string]json.RawMessage
	if err := json.Unmarshal(raw, &usage); err != nil {
		return err
	}
	if usage == nil {
		return nil
	}
	if raw := usage["server_tool_use"]; len(raw) > 0 {
		if err := json.Unmarshal(raw, &tools); err != nil {
			return err
		}
	}
	if tools == nil {
		tools = map[string]json.RawMessage{}
	}
	if _, present := tools["web_search_requests"]; !present {
		tools["web_search_requests"] = json.RawMessage("0")
	} else if string(tools["web_fetch_requests"]) == "0" {
		return nil
	}
	tools["web_fetch_requests"] = json.RawMessage("0")
	usage["server_tool_use"], _ = json.Marshal(tools)
	payload["usage"], _ = json.Marshal(usage)
	return nil
}
