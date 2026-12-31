package platformclient

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"github.com/OpenSDLC-Dev/managed-agent-platform/internal/domain"
)

// Session projects only the fields needed for liveness and materialization.
type Session struct {
	Status     domain.SessionStatus `json:"status"`
	ArchivedAt *time.Time           `json:"archived_at"`
	Resources  []Resource           `json:"resources"`
	Agent      struct {
		Skills     []SkillRef `json:"skills"`
		Multiagent struct {
			Agents []struct {
				Skills []SkillRef `json:"skills"`
			} `json:"agents"`
		} `json:"multiagent"`
	} `json:"agent"`
}

type Resource struct {
	Type          string `json:"type"`
	FileID        string `json:"file_id"`
	MemoryStoreID string `json:"memory_store_id"`
	Access        string `json:"access"`
	MountPath     string `json:"mount_path"`
}

type SkillRef struct {
	SkillID string `json:"skill_id"`
	Version string `json:"version"`
}

type SkillVersion struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

func (c *Client) Session(ctx context.Context, id string) (*Session, error) {
	var session *Session
	_, err := c.read(ctx, request{path: "sessions/" + segment(id), beta: agentsBeta, retryRead: true}, &session)
	if err == nil && session == nil {
		return nil, errors.New("empty session response")
	}
	return session, err
}

type Event struct {
	ID                  string           `json:"id"`
	Type                domain.EventType `json:"type"`
	Name                string           `json:"name"`
	Input               json.RawMessage  `json:"input"`
	ToolUseID           string           `json:"tool_use_id"`
	EvaluatedPermission string           `json:"evaluated_permission"`
	Result              string           `json:"result"`
}

func (c *Client) Events(ctx context.Context, session string, limit int64, types ...domain.EventType) iter.Seq2[Event, error] {
	q := url.Values{"order": {"desc"}, "limit": {strconv.FormatInt(limit, 10)}}
	for _, t := range types {
		q.Add("types[]", string(t))
	}
	return pages[Event](ctx, c, request{path: "sessions/" + segment(session) + "/events", beta: agentsBeta, query: q})
}

func (c *Client) ToolResult(ctx context.Context, session string, useID domain.ID, text string, isError bool) error {
	event := map[string]any{"type": domain.EventUserToolResult, "tool_use_id": useID, "is_error": isError,
		"content": []map[string]string{{"type": "text", "text": text}}}
	// An already committed result is acknowledged with an empty data array.
	var receipt struct {
		Data []Event `json:"data"`
	}
	_, err := c.read(ctx, request{
		method: http.MethodPost, path: "sessions/" + segment(session) + "/events", beta: agentsBeta,
		body: map[string]any{"events": []any{event}},
	}, &receipt)
	if err != nil {
		return err
	}
	if receipt.Data == nil || len(receipt.Data) > 1 {
		return errors.New("invalid tool result receipt")
	}
	if len(receipt.Data) == 1 {
		echo := receipt.Data[0]
		if echo.ID == "" || echo.Type != domain.EventUserToolResult || echo.ToolUseID != useID.String() {
			return errors.New("mismatched tool result receipt")
		}
	}
	return nil
}

func (c *Client) File(ctx context.Context, id string) (*http.Response, error) {
	return c.download(ctx, "files/"+segment(id)+"/content")
}

func (c *Client) download(ctx context.Context, path string) (*http.Response, error) {
	return c.send(ctx, request{path: path, query: url.Values{"beta": {"true"}},
		header: http.Header{"Accept": {"application/binary"}}, retryRead: true})
}

func skillPath(id, version string) string {
	return "skills/" + segment(id) + "/versions/" + segment(version)
}

func (c *Client) Skill(ctx context.Context, id, version string) (SkillVersion, error) {
	var v SkillVersion
	_, err := c.read(ctx, request{path: skillPath(id, version), query: url.Values{"beta": {"true"}}, retryRead: true}, &v)
	return v, err
}

func (c *Client) SkillContent(ctx context.Context, id, version string) (*http.Response, error) {
	return c.download(ctx, skillPath(id, version)+"/content")
}
