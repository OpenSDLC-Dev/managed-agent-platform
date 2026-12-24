package provider

import (
	"encoding/json"
	"net/http"
)

// SpendRefusalHeader is private to the delegated gateway hop. The gateway
// never forwards this header from an upstream. Its value identifies the
// claimed inference generation when the durable refusal could not be saved.
const SpendRefusalHeader = "X-MAP-Spend-Refusal"

type SpendRefusal struct {
	CallID  string
	Message string
}

func (e *SpendRefusal) Error() string { return e.Message }

func ReadSpendRefusal(delegated bool, resp *http.Response, body []byte, redact Redactor) *SpendRefusal {
	if !delegated || resp == nil || resp.StatusCode != http.StatusBadRequest {
		return nil
	}
	id := resp.Header.Get(SpendRefusalHeader)
	if id == "" || resp.Header.Get("X-Should-Retry") != "false" {
		return nil
	}
	var v struct {
		Error struct{ Message string } `json:"error"`
	}
	if json.Unmarshal(body, &v) != nil || v.Error.Message == "" {
		return nil
	}
	return &SpendRefusal{CallID: id, Message: redact.String(v.Error.Message)}
}
