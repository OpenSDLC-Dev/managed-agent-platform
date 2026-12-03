// Package jina is the Jina Reader backend for the web_fetch built-in tool:
// one GET per call with the target URL as the request path, answered as
// markdown text. It passes webtooltest's Fetcher contract.
package jina

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/webtool"
	"go.yaml.in/yaml/v3"
)

// DefaultBaseURL is Jina Reader's public endpoint. A deployment may point the
// adapter elsewhere (a proxy, a self-hosted reader) — never hard-code the
// public host in a caller.
const DefaultBaseURL = "https://r.jina.ai"

// requestTimeout backstops a caller that arrives without a deadline; the
// executor's per-tool deadline, when shorter, wins through the context.
const requestTimeout = 60 * time.Second

// Client is a webtool.Fetcher backed by Jina Reader.
type Client struct {
	baseURL string
	key     string
	hc      *http.Client
}

// New returns a Client for baseURL (empty means DefaultBaseURL). An empty key
// sends no Authorization header — Jina's rate-limited free tier takes none.
func New(baseURL, key string) *Client {
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	return &Client{
		baseURL: strings.TrimRight(baseURL, "/"),
		key:     key,
		hc: &http.Client{Timeout: requestTimeout,
			// Never follow a redirect: this client talks only to the
			// operator-configured backend endpoint, so a 3xx means that
			// configuration is stale (point the base URL at the
			// post-redirect address). Chasing it would resend a request
			// carrying model-controlled data to a host nobody vetted;
			// refusing surfaces it as an HTTPError naming the drift.
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}
}

// Fetch reads one page through the reader. The target is model-supplied
// input, so it is validated before anything touches the network: absolute
// http(s) URLs only.
func (c *Client) Fetch(ctx context.Context, target string) (webtool.FetchResult, error) {
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return webtool.FetchResult{}, fmt.Errorf("web_fetch: not an http(s) URL: %q", target)
	}
	// Jina Reader's shape: the full target URL rides as the request path —
	// percent-encoded as one segment, because concatenated raw, everything
	// from the target's first '#' would parse as the OUTER URL's fragment and
	// silently never be sent. The reader accepts the encoded form and
	// receives the whole target (verified live); what its conversion then
	// does with a fragment is the reader's own business — this adapter's
	// contract is only that the model's URL reaches the wire intact.
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.baseURL+"/"+url.PathEscape(target), nil)
	if err != nil {
		return webtool.FetchResult{}, fmt.Errorf("jina fetch: %w", err)
	}
	if c.key != "" {
		req.Header.Set("Authorization", "Bearer "+c.key)
	}

	resp, err := c.hc.Do(req)
	if err != nil {
		return webtool.FetchResult{}, fmt.Errorf("jina fetch: %w", err)
	}
	defer resp.Body.Close()

	data, truncated, err := webtool.ReadCapped(resp.Body)
	if err != nil {
		return webtool.FetchResult{}, fmt.Errorf("jina fetch: reading response: %w", err)
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return webtool.FetchResult{}, webtool.HTTPError("jina fetch", resp.Status, data, c.key)
	}
	content := string(data)
	return webtool.FetchResult{Title: readerTitle(content), Content: content, Truncated: truncated}, nil
}

var frontmatterEnd = regexp.MustCompile(`(?m)^---\r?$`)

// readerTitle recognizes Reader's leading Title line or YAML frontmatter.
// Keep metadata parsing bounded even when the reader returns a very large page.
func readerTitle(content string) string {
	const maxMetadataBytes = 8 << 10
	if len(content) > maxMetadataBytes {
		end := strings.LastIndexByte(content[:maxMetadataBytes], '\n')
		if end < 0 {
			return ""
		}
		content = content[:end]
	}
	first, rest, _ := strings.Cut(strings.TrimPrefix(content, "\uFEFF"), "\n")
	if title, ok := strings.CutPrefix(first, "Title:"); ok {
		return strings.TrimSpace(title)
	}
	if strings.TrimSuffix(first, "\r") != "---" {
		return ""
	}
	end := frontmatterEnd.FindStringIndex(rest)
	if end == nil {
		return ""
	}
	var metadata struct {
		Title string `yaml:"title"`
	}
	if err := yaml.Unmarshal([]byte(rest[:end[0]]), &metadata); err != nil {
		return ""
	}
	return strings.TrimSpace(metadata.Title)
}
