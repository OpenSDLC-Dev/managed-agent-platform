// Package webhook delivers signed outcome notifications to Console subscribers.
package webhook

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/clioauth"
	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/dialguard"
	wh "github.com/standard-webhooks/standard-webhooks/libraries/go"
)

const OutcomeEnded = "session.outcome_evaluation_ended"

const (
	redirectReason  = "auto-disabled: endpoint URL returned a redirect (3xx)"
	addressReason   = "auto-disabled: endpoint URL resolved to an invalid address"
	sustainedReason = "auto-disabled after sustained delivery failures"
)

type notification struct {
	Type      string  `json:"type"`
	ID        string  `json:"id"`
	CreatedAt string  `json:"created_at"`
	Data      outcome `json:"data"`
}

type outcome struct {
	Type         string `json:"type"`
	ID           string `json:"id"`
	Organization string `json:"organization_id"`
	Workspace    string `json:"workspace_id"`
}

type result struct {
	success bool
	disable string
}

func transport() *http.Transport {
	return &http.Transport{
		DialContext:            dialguard.PublicDialContext,
		DisableKeepAlives:      true,
		DisableCompression:     true,
		MaxResponseHeaderBytes: 64 << 10,
		TLSHandshakeTimeout:    5 * time.Second,
	}
}

func (j *job) request(ctx context.Context, secret []byte, now time.Time) (*http.Request, error) {
	raw, ok := strings.CutPrefix(string(secret), "whsec_")
	k, err := base64.StdEncoding.DecodeString(raw)
	if !ok || err != nil || len(k) != 32 {
		return nil, errors.New("invalid webhook signing key")
	}
	defer clear(k)
	signer, err := wh.NewWebhookRaw(k)
	if err != nil {
		return nil, err
	}
	body, err := json.Marshal(notification{
		Type: "event", ID: j.event, CreatedAt: j.created.UTC().Format("2006-01-02T15:04:05.000000Z"),
		Data: outcome{Type: OutcomeEnded, ID: j.session, Organization: clioauth.OrganizationID, Workspace: j.publicWorkspace},
	})
	if err != nil {
		return nil, err
	}
	signature, err := signer.Sign(j.event, now, body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Claude-Platform")
	req.Header.Set("webhook-id", j.event)
	req.Header.Set("webhook-timestamp", strconv.FormatInt(now.Unix(), 10))
	req.Header.Set("webhook-signature", signature)
	return req, nil
}

// RoundTrip makes one POST, without following or even parsing Location.
// No URL, response body or transport error goes into the endpoint status.
func post(rt http.RoundTripper, req *http.Request) result {
	resp, err := rt.RoundTrip(req)
	if err != nil {
		if errors.Is(err, dialguard.ErrRefused) {
			return result{disable: addressReason}
		}
		return result{}
	}
	resp.Body.Close()
	switch resp.StatusCode / 100 {
	case 2:
		return result{success: true}
	case 3:
		return result{disable: redirectReason}
	}
	return result{}
}
