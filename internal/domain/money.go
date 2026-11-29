package domain

// Monetary amounts on the Managed Agents wire are strings in minor units.
type MonetaryAmount struct {
	Amount   string `json:"amount"`
	Currency string `json:"currency"`
}

type SessionBudget struct {
	Type        string         `json:"type"`
	MaxListCost MonetaryAmount `json:"max_list_cost"`
}

type ServerToolUse struct {
	WebSearchRequests int64 `json:"web_search_requests"`
	WebFetchRequests  int64 `json:"web_fetch_requests"`
}

// SessionCurrency is the denomination for new self-hosted sessions and budgets.
const SessionCurrency = "CNY"

func BudgetLimit(amount *string, currency string) *SessionBudget {
	if amount == nil {
		return nil
	}
	return &SessionBudget{Type: "limit", MaxListCost: MonetaryAmount{Amount: *amount, Currency: currency}}
}
