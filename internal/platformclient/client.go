// Package platformclient implements the worker's control-plane HTTP contract.
// Only resource reads retry here. The worker owns lease recovery and
// write reconciliation, including a response lost after a commit.
package platformclient

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const (
	agentsBeta = "managed-agents-2026-04-01"
	memoryBeta = "agent-memory-2026-07-22"
)

// Client is safe to share between concurrent leases.
type Client struct {
	base string
	key  string
	http *http.Client
}

// New takes only explicit credentials. A nil transport uses the shared Go pool.
func New(baseURL, environmentKey string, transport http.RoundTripper) *Client {
	return &Client{base: strings.TrimRight(baseURL, "/"), key: environmentKey, http: &http.Client{
		Transport: transport,
		// Never forward a credential or repeat a write at a different URL.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}}
}

// Error retains the status even if cancellation interrupts reading the body.
// Do not log arbitrary server text or headers. Memory reconciliation uses
// Message to distinguish an archived store from a rejected path. Only a
// complete, bounded error envelope supplies a message.
type Error struct {
	StatusCode int
	Header     http.Header
	Message    string
}

func (e *Error) Error() string {
	return fmt.Sprintf("control plane: HTTP %d %s", e.StatusCode, http.StatusText(e.StatusCode))
}

type request struct {
	method         string
	path           string
	beta           string
	query          url.Values
	header         http.Header
	body           any
	allowNoContent bool
	retryRead      bool
}

// segment keeps a wire identifier within one path component. Reject empty and
// relative path components before an intermediary can clean the request path.
func segment(id string) string {
	if id == "." || id == ".." || id == "" {
		return ""
	}
	return url.PathEscape(id)
}

func (c *Client) send(ctx context.Context, r request) (*http.Response, error) {
	// Poll reserves work and stop-status resolves a disputed start. Even
	// though both use GET, neither is an ordinary resource read.
	for attempt := 1; ; attempt++ {
		res, err := c.sendOnce(ctx, r)
		if err == nil || !r.retryRead || !retryableRead(err) {
			return res, err
		}
		wait, ok := RetryDelay(err, attempt, time.Second)
		if !ok {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(wait):
		}
	}
}

func (c *Client) sendOnce(ctx context.Context, r request) (*http.Response, error) {
	if c.key == "" {
		return nil, errors.New("missing control plane credential")
	}
	if strings.Contains(r.path, "//") || strings.HasSuffix(r.path, "/") {
		return nil, errors.New("missing or invalid control plane identifier")
	}
	var body io.Reader
	if r.body != nil {
		data, err := json.Marshal(r.body)
		if err != nil {
			return nil, err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, r.method, c.base+"/v1/"+r.path, body)
	if err != nil || req.URL.Host == "" || req.URL.User != nil ||
		req.URL.RawQuery != "" || req.URL.Fragment != "" ||
		(req.URL.Scheme != "http" && req.URL.Scheme != "https") {
		return nil, errors.New("invalid control plane URL")
	}
	if r.beta != "" {
		if r.query == nil {
			r.query = url.Values{}
		}
		r.query.Set("beta", "true")
		req.Header.Set("Anthropic-Beta", r.beta)
	}
	req.URL.RawQuery = r.query.Encode()
	req.Header.Set("Anthropic-Version", "2023-06-01")
	req.Header.Set("Authorization", "Bearer "+c.key)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	for k, values := range r.header {
		for _, v := range values {
			req.Header.Add(k, v)
		}
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	res, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if res.StatusCode == http.StatusOK || (r.allowNoContent && res.StatusCode == http.StatusNoContent) {
		return res, nil
	}
	// A close error must not replace the HTTP status.
	defer func() { _ = res.Body.Close() }()
	var envelope struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	status := &Error{StatusCode: res.StatusCode, Header: res.Header}
	const limit = 64 << 10
	data, readErr := io.ReadAll(io.LimitReader(res.Body, limit+1))
	if readErr == nil && len(data) <= limit && json.Unmarshal(data, &envelope) == nil {
		status.Message = envelope.Error.Message
	}
	return nil, status
}

// read consumes the whole response for connection reuse and detects truncated
// or trailing data. Stop also accepts a legacy 204 without a response body.
func (c *Client) read(ctx context.Context, r request, dst any) (http.Header, error) {
	res, err := c.send(ctx, r)
	if err != nil {
		return nil, err
	}
	// Closing the body cannot undo a confirmed write or supersede a read error.
	defer func() { _ = res.Body.Close() }()
	if dst == nil {
		_, err = io.Copy(io.Discard, res.Body)
		return res.Header, err
	}
	dec := json.NewDecoder(res.Body)
	if err := dec.Decode(dst); err != nil {
		return nil, fmt.Errorf("decode control plane response: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("incomplete or trailing control plane response")
	}
	return res.Header, nil
}

// readID requires a committed object or tombstone for the expected ID.
// Create requests get the new identifier from the server.
func (c *Client) readID(ctx context.Context, r request, expected string) error {
	var receipt struct {
		ID string `json:"id"`
	}
	if _, err := c.read(ctx, r, &receipt); err != nil {
		return err
	}
	if receipt.ID == "" || (expected != "" && receipt.ID != expected) {
		return errors.New("missing or mismatched control plane receipt")
	}
	return nil
}

// pages only requests another page if the consumer advances. A broken cursor
// must not turn a finite scan into an endless stream of apparent progress.
func pages[T any](ctx context.Context, c *Client, first request) iter.Seq2[T, error] {
	return func(yield func(T, error) bool) {
		r := first
		r.retryRead = true
		r.query = maps.Clone(first.query)
		seen := make(map[string]bool)
		var zero T
		for {
			var page struct {
				Data []T    `json:"data"`
				Next string `json:"next_page"`
			}
			if _, err := c.read(ctx, r, &page); err != nil {
				yield(zero, err)
				return
			}
			if page.Data == nil || seen[page.Next] {
				yield(zero, errors.New("invalid control plane page or repeated cursor"))
				return
			}
			for _, item := range page.Data {
				if !yield(item, nil) {
					return
				}
			}
			if page.Next == "" {
				return
			}
			seen[page.Next] = true
			r.query.Set("page", page.Next)
		}
	}
}
