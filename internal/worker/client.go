package worker

import (
	"encoding/base64"
	"encoding/json"
	"strings"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/platformclient"
)

// NewClient authenticates only to this worker's control plane. The API
// chooses the environment-key lane by the Bearer header alone.
func NewClient(baseURL, envKey string) *platformclient.Client {
	return platformclient.New(baseURL, envKey, nil)
}

// sessionsTokenFromSecret decodes a work item's secret — base64url, padding
// optional, of JSON {"sessions_token": …}: the envelope the control plane
// renders (internal/worktoken.Secret) and the reference worker decodes
// (checked against anthropic-sdk-go v1.66.0 — worker.go
// sessionsTokenFromSecret) — to the token, or "" for no secret or one it
// cannot read. Never logged: the caller logs that it was unreadable, not
// what it held.
func sessionsTokenFromSecret(secret string) string {
	if secret == "" {
		return ""
	}
	raw, err := base64.RawURLEncoding.DecodeString(strings.TrimRight(secret, "="))
	if err != nil {
		return ""
	}
	var payload struct {
		SessionsToken string `json:"sessions_token"`
	}
	if json.Unmarshal(raw, &payload) != nil {
		return ""
	}
	return payload.SessionsToken
}
