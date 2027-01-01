package platformclient

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strconv"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

type Work struct {
	ID     string   `json:"id"`
	Data   WorkData `json:"data"`
	Secret string   `json:"secret"`
}

type WorkData struct {
	ID string `json:"id"`
}

type Heartbeat struct {
	LastHeartbeat string
	State         string
	TTLSeconds    int64
	LeaseExtended bool
}

func workPath(env, id string) string { return "environments/" + segment(env) + "/work/" + segment(id) }

func (c *Client) Poll(ctx context.Context, env, worker string, blockMS int) (*Work, http.Header, error) {
	q := url.Values{}
	if blockMS != 0 {
		q.Set("block_ms", strconv.Itoa(blockMS))
	}
	var item *Work
	header, err := c.read(ctx, request{path: workPath(env, "poll"), beta: agentsBeta,
		query: q, header: http.Header{"Anthropic-Worker-ID": {worker}}}, &item)
	if err != nil {
		return nil, nil, err
	}
	if item != nil && (item.ID == "" || item.Data.ID == "") {
		return nil, nil, errors.New("incomplete work item")
	}
	return item, header, nil
}

func (c *Client) Ack(ctx context.Context, env, id string, reportsDispatch bool) error {
	r := request{method: http.MethodPost, path: workPath(env, id) + "/ack", beta: agentsBeta}
	if reportsDispatch {
		r.header = http.Header{domain.WorkDispatchHeader: {domain.WorkDispatchVersion}}
	}
	return c.readID(ctx, r, id)
}

func (c *Client) Heartbeat(ctx context.Context, env, id, last string) (Heartbeat, error) {
	// An explicit false can force-stop the item. Missing or null must
	// leave the decision to the worker's transient-error and TTL policy.
	var beat struct {
		LastHeartbeat string `json:"last_heartbeat"`
		State         string `json:"state"`
		TTLSeconds    int64  `json:"ttl_seconds"`
		LeaseExtended *bool  `json:"lease_extended"`
	}
	_, err := c.read(ctx, request{
		method: http.MethodPost, path: workPath(env, id) + "/heartbeat", beta: agentsBeta,
		query: url.Values{"expected_last_heartbeat": {last}},
	}, &beat)
	if err != nil {
		return Heartbeat{}, err
	}
	if beat.State == "" || beat.LeaseExtended == nil || (*beat.LeaseExtended && beat.LastHeartbeat == "") {
		return Heartbeat{}, errors.New("incomplete heartbeat response")
	}
	return Heartbeat{LastHeartbeat: beat.LastHeartbeat, State: beat.State,
		TTLSeconds: beat.TTLSeconds, LeaseExtended: *beat.LeaseExtended}, nil
}

func (c *Client) Stop(ctx context.Context, env, id string) error {
	_, err := c.read(ctx, request{
		method: http.MethodPost, path: workPath(env, id) + "/stop", beta: agentsBeta,
		body: map[string]bool{"force": true}, allowNoContent: true,
	}, nil)
	return err
}

func (c *Client) ToolStart(ctx context.Context, env, id string, use domain.ID) (domain.WorkToolStart, error) {
	var receipt domain.WorkToolStart
	_, err := c.read(ctx, request{
		method: http.MethodPost, path: workPath(env, id) + "/tool-start",
		body: domain.WorkToolStart{ToolUseID: use},
	}, &receipt)
	return receipt, err
}

func (c *Client) StopStatus(ctx context.Context, env, id, session string) (domain.WorkStopStatus, error) {
	var status domain.WorkStopStatus
	_, err := c.read(ctx, request{path: workPath(env, id) + "/stop-status", query: url.Values{"session_id": {session}}}, &status)
	return status, err
}
