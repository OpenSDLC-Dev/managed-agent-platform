package convert

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

// ChatMeta identifies the completion and every chunk of the same stream.
type ChatMeta struct {
	ID      string
	Model   string
	Created int64
}

func (m ChatMeta) completion(object string, choices []any, usage any) map[string]any {
	out := map[string]any{"id": m.ID, "created": m.Created, "model": m.Model, "object": object, "choices": choices}
	if usage != nil {
		out["usage"] = usage
	}
	return out
}

func chatUsage(u map[string]int64) any {
	if len(u) == 0 {
		return nil
	}
	prompt := u["input_tokens"] + u["cache_creation_input_tokens"] + u["cache_read_input_tokens"]
	return map[string]any{"prompt_tokens": prompt, "completion_tokens": u["output_tokens"], "total_tokens": prompt + u["output_tokens"],
		"prompt_tokens_details":     map[string]int64{"cached_tokens": u["cache_read_input_tokens"], "cache_write_tokens": u["cache_creation_input_tokens"]},
		"completion_tokens_details": map[string]int64{"reasoning_tokens": u["thinking_tokens"]}}
}

func chatFinish(stop string) (string, error) {
	switch stop {
	case "end_turn", "stop_sequence":
		return "stop", nil
	case "max_tokens", "model_context_window_exceeded":
		return "length", nil
	case "tool_use":
		return "tool_calls", nil
	case "refusal":
		return "content_filter", nil
	default:
		return "", fmt.Errorf("unsupported Messages stop_reason %q", stop)
	}
}

// A Messages refusal may end without generating any text. Preserve its
// explanation in the field Chat clients use to distinguish it from content.
func chatRefusal(details json.RawMessage) string {
	var d map[string]json.RawMessage
	_ = json.Unmarshal(details, &d)
	if explanation, ok := text(d, "explanation"); ok && explanation != "" {
		return explanation
	}
	return "The model declined the request."
}

func chatCall(block map[string]json.RawMessage) (ToolCall, error) {
	id, _ := text(block, "id")
	name, _ := text(block, "name")
	in := bytes.TrimSpace(block["input"])
	if id == "" || name == "" || len(in) == 0 || in[0] != '{' {
		return ToolCall{}, fmt.Errorf("tool_use requires an id, name and object input")
	}
	args, err := arguments(in)
	return ToolCall{ID: id, Type: "function", Function: Function{Name: name, Arguments: args}}, err
}

// ChatAnswer converts a whole Messages answer. Reasoning text can be
// displayed by clients that understand reasoning_content. Signatures and
// redacted thinking have no representation on this surface.
func ChatAnswer(b []byte, m ChatMeta) ([]byte, error) {
	var msg map[string]json.RawMessage
	var blocks []map[string]json.RawMessage
	if json.Unmarshal(b, &msg) != nil || json.Unmarshal(msg["content"], &blocks) != nil || blocks == nil {
		return nil, fmt.Errorf("expected a Messages content array")
	}
	out := map[string]any{"role": "assistant", "content": nil, "refusal": nil}
	var content, reasoning strings.Builder
	var calls []ToolCall
	thought := false
	for i, blk := range blocks {
		typ, _ := text(blk, "type")
		switch typ {
		case "text", "thinking":
			thought = thought || typ == "thinking"
			s, ok := text(blk, typ)
			if !ok {
				return nil, fmt.Errorf("content[%d].%s: expected text", i, typ)
			}
			if typ == "text" {
				content.WriteString(s)
			} else {
				reasoning.WriteString(s)
			}
		case "redacted_thinking":
			thought = true
		case "tool_use":
			c, err := chatCall(blk)
			if err != nil {
				return nil, fmt.Errorf("content[%d]: %w", i, err)
			}
			calls = append(calls, c)
		default:
			return nil, fmt.Errorf("content[%d]: unsupported Messages block %q", i, typ)
		}
	}
	if content.Len() > 0 || len(calls) == 0 {
		out["content"] = content.String()
	}
	if reasoning.Len() > 0 {
		out["reasoning_content"] = reasoning.String()
	}
	if len(calls) > 0 {
		if thought {
			return nil, fmt.Errorf("Messages returned thinking with a tool call; its continuation requires signed blocks")
		}
		out["tool_calls"] = calls
	}
	stop, _ := text(msg, "stop_reason")
	if stop == "refusal" {
		out["refusal"] = chatRefusal(msg["stop_details"])
	}
	finish, err := chatFinish(stop)
	if err != nil {
		return nil, err
	}
	counts := map[string]int64{}
	usageCounts(counts, msg["usage"])
	return encode(m.completion("chat.completion", []any{map[string]any{"index": 0, "message": out, "finish_reason": finish, "logprobs": nil}}, chatUsage(counts))), nil
}
