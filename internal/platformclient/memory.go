package platformclient

import (
	"context"
	"errors"
	"iter"
	"net/http"
	"net/url"
	"strconv"
)

// MemoryClient holds the lease's sessions token, never the environment key.
// A missing token must not fall back to the worker credential.
type MemoryClient struct{ client *Client }

func (c *Client) Memories(token string) MemoryClient {
	return MemoryClient{&Client{base: c.base, key: token, http: c.http}}
}

type Memory struct {
	ID, Type, Path, Content, ContentSHA256 string
}

type memoryRow struct {
	ID            string  `json:"id"`
	Type          string  `json:"type"`
	Path          string  `json:"path"`
	Content       *string `json:"content"`
	ContentSHA256 string  `json:"content_sha256"`
}

// Basic rows omit the content. A full row needs bytes, even for an empty file.
func (row memoryRow) memory(full bool) (Memory, error) {
	if row.ID == "" || row.Type != "memory" || row.Path == "" || row.ContentSHA256 == "" || (full && row.Content == nil) {
		return Memory{}, errors.New("incomplete memory response")
	}
	mem := Memory{ID: row.ID, Type: row.Type, Path: row.Path, ContentSHA256: row.ContentSHA256}
	if row.Content != nil {
		mem.Content = *row.Content
	}
	return mem, nil
}

func memories(store string) string { return "memory_stores/" + segment(store) + "/memories" }

func (m MemoryClient) List(ctx context.Context, store, view string, limit int) iter.Seq2[Memory, error] {
	rows := pages[memoryRow](ctx, m.client, request{
		path: memories(store), beta: memoryBeta,
		query: url.Values{"view": {view}, "limit": {strconv.Itoa(limit)}},
	})
	return func(yield func(Memory, error) bool) {
		for row, err := range rows {
			if err != nil {
				yield(Memory{}, err)
				return
			}
			if row.Type == "memory_prefix" {
				if !yield(Memory{Type: row.Type, Path: row.Path}, nil) {
					return
				}
				continue
			}
			mem, err := row.memory(view == "full")
			if !yield(mem, err) || err != nil {
				return
			}
		}
	}
}

func (m MemoryClient) Get(ctx context.Context, store, id string) (Memory, error) {
	var row memoryRow
	_, err := m.client.read(ctx, request{
		path: memories(store) + "/" + segment(id), beta: memoryBeta,
		query: url.Values{"view": {"full"}}, retryRead: true,
	}, &row)
	if err != nil {
		return Memory{}, err
	}
	if row.ID != id {
		return Memory{}, errors.New("mismatched memory response")
	}
	return row.memory(true)
}

func (m MemoryClient) Create(ctx context.Context, store, path, content string) error {
	return m.client.readID(ctx, request{
		method: http.MethodPost, path: memories(store), beta: memoryBeta,
		body: map[string]string{"path": path, "content": content},
	}, "")
}

func (m MemoryClient) Update(ctx context.Context, store, id, content, sha string) error {
	return m.client.readID(ctx, request{
		method: http.MethodPost, path: memories(store) + "/" + segment(id), beta: memoryBeta,
		body: map[string]any{
			"content":      content,
			"precondition": map[string]string{"type": "content_sha256", "content_sha256": sha},
		},
	}, id)
}

func (m MemoryClient) Delete(ctx context.Context, store, id, sha string) error {
	return m.client.readID(ctx, request{
		method: http.MethodDelete, path: memories(store) + "/" + segment(id), beta: memoryBeta,
		query: url.Values{"expected_content_sha256": {sha}},
	}, id)
}
