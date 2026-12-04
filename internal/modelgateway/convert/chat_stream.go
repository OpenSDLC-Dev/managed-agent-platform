package convert

import (
	"encoding/json"
	"fmt"
)

// ChatStream emits Chat Completions data frames incrementally. Messages opens
// and closes one block at a time. Only function blocks advance the tool index.
type ChatStream struct {
	Meta         ChatMeta
	IncludeUsage bool
	counts       map[string]int64
	block        string
	nextBlock    int64
	tools        int
	hasArgs      bool
	initialArgs  bool
	thought      bool
	started      bool
	finish       string
}

func (s *ChatStream) chunk(delta map[string]any, finish any) []byte {
	choices := []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}
	return s.frame(choices, nil)
}

func (s *ChatStream) frame(choices []any, usage any) []byte {
	ch := s.Meta.completion("chat.completion.chunk", choices, usage)
	if s.IncludeUsage {
		ch["usage"] = usage
	}
	return []byte("data: " + string(encode(ch)) + "\n\n")
}

func (s *ChatStream) toolDelta(args string) []byte {
	t := map[string]any{"index": s.tools - 1, "function": map[string]string{"arguments": args}}
	return s.chunk(map[string]any{"tool_calls": []any{t}}, nil)
}

// Event accepts one Messages data event. The gateway handles upstream pings,
// errors, usage accounting and disconnects independently of the converter.
func (s *ChatStream) Event(name string, data []byte) ([]byte, error) {
	var e map[string]json.RawMessage
	if json.Unmarshal(data, &e) != nil || e == nil {
		return nil, fmt.Errorf("invalid %s event", name)
	}
	if !s.started && name != "message_start" {
		return nil, fmt.Errorf("%s before message_start", name)
	}
	switch name {
	case "message_start":
		var msg map[string]json.RawMessage
		if s.started || json.Unmarshal(e["message"], &msg) != nil || msg == nil {
			return nil, fmt.Errorf("invalid message_start")
		}
		if raw := msg["content"]; !null(raw) {
			var blocks []json.RawMessage
			if json.Unmarshal(raw, &blocks) != nil || len(blocks) != 0 {
				return nil, fmt.Errorf("message_start requires empty content")
			}
		}
		s.started = true
		s.counts = map[string]int64{}
		usageCounts(s.counts, msg["usage"])
		return s.chunk(map[string]any{"role": "assistant", "content": ""}, nil), nil
	case "content_block_start", "content_block_delta", "content_block_stop":
		index, ok := count(e["index"])
		if !ok || index != s.nextBlock || s.finish != "" {
			return nil, fmt.Errorf("%s has unexpected block index", name)
		}
		switch name {
		case "content_block_start":
			return s.start(e["content_block"])
		case "content_block_delta":
			return s.delta(e["delta"])
		default:
			if s.block == "" {
				return nil, fmt.Errorf("content_block_stop without a block")
			}
			empty := s.block == "tool_use" && !s.hasArgs
			s.block = ""
			s.nextBlock++
			if empty {
				return s.toolDelta("{}"), nil
			}
		}
	case "message_delta":
		if s.block != "" {
			return nil, fmt.Errorf("message_delta before content_block_stop")
		}
		usageCounts(s.counts, e["usage"])
		var delta map[string]json.RawMessage
		if json.Unmarshal(e["delta"], &delta) != nil {
			return nil, fmt.Errorf("invalid message_delta")
		}
		if stop, ok := text(delta, "stop_reason"); ok {
			finish, err := chatFinish(stop)
			if err != nil {
				return nil, err
			}
			if s.finish != "" {
				return nil, fmt.Errorf("duplicate stop_reason")
			}
			s.finish = finish
			if stop == "refusal" {
				return s.chunk(map[string]any{"refusal": chatRefusal(delta["stop_details"])}, nil), nil
			}
		}
	case "message_stop":
		if s.finish == "" || s.block != "" {
			return nil, fmt.Errorf("message_stop before the answer finished")
		}
		b := s.chunk(map[string]any{}, s.finish)
		if s.IncludeUsage && len(s.counts) > 0 {
			b = append(b, s.frame([]any{}, chatUsage(s.counts))...)
		}
		return append(b, []byte("data: [DONE]\n\n")...), nil
	}
	return nil, nil
}

func (s *ChatStream) start(raw json.RawMessage) ([]byte, error) {
	var b map[string]json.RawMessage
	if s.block != "" || json.Unmarshal(raw, &b) != nil {
		return nil, fmt.Errorf("invalid content_block_start")
	}
	s.block, _ = text(b, "type")
	if s.block == "thinking" || s.block == "redacted_thinking" {
		s.thought = true
	}
	if s.thought && (s.tools > 0 || s.block == "tool_use") {
		return nil, fmt.Errorf("Messages returned thinking with a tool call; its continuation requires signed blocks")
	}
	switch s.block {
	case "tool_use":
		c, err := chatCall(b)
		if err != nil {
			return nil, err
		}
		if c.Function.Arguments == "{}" {
			c.Function.Arguments = ""
		}
		s.hasArgs = c.Function.Arguments != ""
		s.initialArgs = s.hasArgs
		t := map[string]any{"index": s.tools, "type": c.Type, "id": c.ID, "function": c.Function}
		s.tools++
		return s.chunk(map[string]any{"tool_calls": []any{t}}, nil), nil
	case "text", "thinking":
		t, ok := text(b, s.block)
		if !ok {
			return nil, fmt.Errorf("%s block requires text", s.block)
		}
		if t != "" {
			return s.text(t), nil
		}
	case "redacted_thinking":
	default:
		return nil, fmt.Errorf("unsupported Messages block %q", s.block)
	}
	return nil, nil
}

func (s *ChatStream) text(t string) []byte {
	k := "content"
	if s.block == "thinking" {
		k = "reasoning_content"
	}
	return s.chunk(map[string]any{k: t}, nil)
}

func (s *ChatStream) delta(raw json.RawMessage) ([]byte, error) {
	var d map[string]json.RawMessage
	_ = json.Unmarshal(raw, &d)
	typ, _ := text(d, "type")
	switch {
	case s.block == "text" && typ == "text_delta", s.block == "thinking" && typ == "thinking_delta":
		if t, ok := text(d, s.block); ok {
			return s.text(t), nil
		}
	case s.block == "tool_use" && typ == "input_json_delta" && !s.initialArgs:
		if args, ok := text(d, "partial_json"); ok {
			s.hasArgs = s.hasArgs || args != ""
			return s.toolDelta(args), nil
		}
	case s.block == "thinking" && typ == "signature_delta":
		return nil, nil
	}
	return nil, fmt.Errorf("unsupported %q delta for %q block", typ, s.block)
}
