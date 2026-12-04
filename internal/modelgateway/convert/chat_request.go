package convert

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
)

// chatFields keeps conversion from silently discarding an option in a nested object.
func chatFields(obj map[string]json.RawMessage, path string, allowed ...string) error {
	for _, key := range slices.Sorted(maps.Keys(obj)) {
		if !null(obj[key]) && !slices.Contains(allowed, key) {
			return fmt.Errorf("%s.%s: has no supported Messages counterpart", path, key)
		}
	}
	return nil
}

// ChatRequest translates one Chat Completions request for Messages-capable
// attempts. A native OpenAI attempt still receives the original request.
func ChatRequest(top map[string]json.RawMessage, defaultLimit int64) (map[string]json.RawMessage, error) {
	out := map[string]json.RawMessage{"max_tokens": encode(defaultLimit)}
	var choice map[string]any
	parallel := true
	config := map[string]any{}
	for _, k := range slices.Sorted(maps.Keys(top)) {
		v := top[k]
		if null(v) {
			continue
		}
		switch k {
		case "temperature":
			var temperature float64
			if json.Unmarshal(v, &temperature) != nil || temperature < 0 || temperature > 1 {
				return nil, fmt.Errorf("temperature: Messages accepts values from 0 to 1")
			}
			out[k] = v
		case "model", "top_p", "stream":
			out[k] = v
		case "messages": // converted below, including when missing
		case "max_tokens", "max_completion_tokens":
			var n int64
			if json.Unmarshal(v, &n) != nil || n < 1 {
				return nil, fmt.Errorf("%s: must be a positive integer", k)
			}
			if k == "max_tokens" && !null(top["max_completion_tokens"]) {
				return nil, fmt.Errorf("max_tokens: specify only one token limit")
			}
			out["max_tokens"] = v
		case "stop":
			var stops []json.RawMessage
			if _, ok := text(top, k); ok {
				stops = []json.RawMessage{v}
			} else if json.Unmarshal(v, &stops) != nil {
				return nil, fmt.Errorf("stop: expected a string or an array of strings")
			}
			for _, stop := range stops {
				if len(stop) == 0 || stop[0] != '"' {
					return nil, fmt.Errorf("stop: expected strings")
				}
			}
			out["stop_sequences"] = encode(stops)
		case "tools":
			var defs []map[string]json.RawMessage
			if json.Unmarshal(v, &defs) != nil {
				return nil, fmt.Errorf("tools: expected an array of functions")
			}
			var tools []map[string]any
			for i, t := range defs {
				if err := chatFields(t, fmt.Sprintf("tools[%d]", i), "type", "function"); err != nil {
					return nil, err
				}
				typ, _ := text(t, "type")
				if typ != "function" {
					return nil, fmt.Errorf("tools[%d].type: only function tools can be converted", i)
				}
				var fn map[string]json.RawMessage
				_ = json.Unmarshal(t["function"], &fn)
				tool, err := functionDefinition(fn, fmt.Sprintf("tools[%d].function", i))
				if err != nil {
					return nil, err
				}
				tools = append(tools, tool)
			}
			if len(tools) > 0 {
				out[k] = encode(tools)
			}
		case "tool_choice":
			if _, ok := text(top, k); ok {
				c, err := responsesToolChoice(v)
				if err != nil {
					return nil, fmt.Errorf("tool_choice%w", err)
				}
				choice = c
				break
			}
			var obj, fn map[string]json.RawMessage
			_ = json.Unmarshal(v, &obj)
			_ = json.Unmarshal(obj["function"], &fn)
			if err := chatFields(obj, "tool_choice", "type", "function"); err != nil {
				return nil, err
			}
			if err := chatFields(fn, "tool_choice.function", "name"); err != nil {
				return nil, err
			}
			typ, _ := text(obj, "type")
			name, _ := text(fn, "name")
			if typ != "function" || name == "" {
				return nil, fmt.Errorf("tool_choice: expected a named function")
			}
			choice = map[string]any{"type": "tool", "name": name}
		case "parallel_tool_calls":
			if json.Unmarshal(v, &parallel) != nil {
				return nil, fmt.Errorf("parallel_tool_calls: expected a boolean")
			}
		case "stream_options":
			var opts map[string]json.RawMessage
			if json.Unmarshal(v, &opts) != nil {
				return nil, fmt.Errorf("stream_options: expected an object")
			}
			for _, field := range slices.Sorted(maps.Keys(opts)) {
				if null(opts[field]) {
					continue
				}
				if field == "include_obfuscation" && string(opts[field]) == "false" {
					continue
				}
				var flag bool
				if field != "include_usage" || json.Unmarshal(opts[field], &flag) != nil {
					return nil, fmt.Errorf("stream_options.%s: only a boolean include_usage can be converted", field)
				}
			}
		case "reasoning_effort":
			effort, _ := text(top, k)
			switch effort {
			case "none":
				out["thinking"] = encode(map[string]string{"type": "disabled"})
			case "minimal", "low", "medium", "high", "xhigh", "max":
				if effort == "minimal" {
					effort = "low"
				}
				out["thinking"] = encode(map[string]string{"type": "adaptive"})
				config["effort"] = effort
			default:
				return nil, fmt.Errorf("reasoning_effort: unsupported value")
			}
		case "response_format":
			var format, schema map[string]json.RawMessage
			_ = json.Unmarshal(v, &format)
			if err := chatFields(format, "response_format", "type", "json_schema"); err != nil {
				return nil, err
			}
			typ, _ := text(format, "type")
			if typ == "text" {
				break
			}
			_ = json.Unmarshal(format["json_schema"], &schema)
			if err := chatFields(schema, "response_format.json_schema", "schema", "name", "strict"); err != nil {
				return nil, err
			}
			if typ != "json_schema" || null(schema["schema"]) {
				return nil, fmt.Errorf("response_format: expected text or json_schema with a schema")
			}
			if string(schema["strict"]) != "true" {
				return nil, fmt.Errorf("response_format.json_schema.strict: Messages enforces the schema; only true can be converted")
			}
			config["format"] = map[string]any{"type": "json_schema", "schema": schema["schema"]}
		case "n":
			if string(v) != "1" {
				return nil, fmt.Errorf("n: Messages produces one choice")
			}
		case "logprobs", "store":
			if string(v) != "false" {
				return nil, fmt.Errorf("%s: Messages cannot honor this option", k)
			}
		default:
			return nil, fmt.Errorf("%s: has no supported Messages counterpart", k)
		}
	}
	if len(config) > 0 {
		out["output_config"] = encode(config)
	}
	setToolChoice(out, choice, parallel)
	system, turns, err := chatTurns(top["messages"])
	if err != nil {
		return nil, err
	}
	if len(system) > 0 {
		out["system"] = encode(strings.Join(system, "\n\n"))
	}
	// Chat clients cannot replay signed thinking in a tool continuation.
	// Disable thinking from the first tool call, including when the
	// client omits tools on the final tool-result request.
	offersTools := out["tools"] != nil && choice["type"] != "none"
	if offersTools || turns[len(turns)-1].results > 0 {
		if effort, _ := text(top, "reasoning_effort"); effort != "" && effort != "none" {
			return nil, fmt.Errorf("reasoning_effort: Messages tool calls require signed thinking in their continuation; use none or a native OpenAI endpoint")
		}
		out["thinking"] = encode(map[string]string{"type": "disabled"})
	}
	out["messages"] = encode(turns)
	return out, nil
}

func chatTurns(raw json.RawMessage) ([]string, []turn, error) {
	var msgs []map[string]json.RawMessage
	if json.Unmarshal(raw, &msgs) != nil || len(msgs) == 0 {
		return nil, nil, fmt.Errorf("messages: expected a nonempty array")
	}
	var system []string
	var turns []turn
	for i, msg := range msgs {
		role, _ := text(msg, "role")
		path := fmt.Sprintf("messages[%d]", i)
		allowed := []string{"role", "content"}
		switch role {
		case "system", "developer", "user":
		case "assistant":
			allowed = append(allowed, "tool_calls", "refusal", "reasoning_content")
		case "tool":
			allowed = append(allowed, "tool_call_id")
		default:
			return nil, nil, fmt.Errorf("%s.role: unsupported role %q", path, role)
		}
		if err := chatFields(msg, path, allowed...); err != nil {
			return nil, nil, err
		}
		blocks, err := chatParts(msg, role, path)
		if err != nil {
			return nil, nil, err
		}
		switch role {
		case "system", "developer":
			if len(turns) > 0 {
				return nil, nil, fmt.Errorf("%s.role: Messages requires instructions before conversation turns", path)
			}
			var t strings.Builder
			for _, b := range blocks {
				t.WriteString(b.(map[string]any)["text"].(string))
			}
			system = append(system, t.String())
			continue
		case "assistant":
			if !null(msg["refusal"]) {
				t, ok := text(msg, "refusal")
				if !ok {
					return nil, nil, fmt.Errorf("%s.refusal: expected text", path)
				}
				if t != "" {
					blocks = append(blocks, textBlock(t))
				}
			}
			calls, err := chatToolCalls(msg["tool_calls"], path)
			if err != nil {
				return nil, nil, err
			}
			if len(calls) > 0 && !null(msg["reasoning_content"]) && string(msg["reasoning_content"]) != `""` {
				return nil, nil, fmt.Errorf("%s.reasoning_content: a Messages tool continuation requires the original signed thinking block", path)
			}
			blocks = append(blocks, calls...)
		case "tool":
			id, _ := text(msg, "tool_call_id")
			if id == "" {
				return nil, nil, fmt.Errorf("%s.tool_call_id: required", path)
			}
			result := map[string]any{"type": "tool_result", "tool_use_id": id, "content": blocks}
			// Parallel calls have consecutive tool results in one user turn.
			if i > 0 {
				if prev, _ := text(msgs[i-1], "role"); prev == "tool" {
					turns[len(turns)-1].Content = append(turns[len(turns)-1].Content, result)
					turns[len(turns)-1].results++
					continue
				}
			}
			turns = append(turns, turn{Role: "user", Content: []any{result}, results: 1})
			continue
		}
		if len(blocks) == 0 {
			return nil, nil, fmt.Errorf("%s.content: expected text, an image or a tool call", path)
		}
		turns = append(turns, turn{Role: role, Content: blocks})
	}
	if len(turns) == 0 {
		return nil, nil, fmt.Errorf("messages: expected a conversation after the instructions")
	}
	if turns[len(turns)-1].Role == "assistant" {
		return nil, nil, fmt.Errorf("messages[%d].role: Messages would continue the final assistant turn as a prefill", len(msgs)-1)
	}
	return system, turns, nil
}

func chatParts(msg map[string]json.RawMessage, role, path string) ([]any, error) {
	if s, ok := text(msg, "content"); ok {
		if s == "" {
			return []any{}, nil
		}
		return []any{textBlock(s)}, nil
	}
	if role == "assistant" && null(msg["content"]) {
		return nil, nil
	}
	var parts []map[string]json.RawMessage
	if json.Unmarshal(msg["content"], &parts) != nil || parts == nil {
		return nil, fmt.Errorf("%s.content: expected a string or an array of parts", path)
	}
	out := []any{}
	for j, p := range parts {
		typ, _ := text(p, "type")
		partPath := fmt.Sprintf("%s.content[%d]", path, j)
		if err := chatFields(p, partPath, "type", typ); err != nil {
			return nil, err
		}
		switch {
		case typ == "text" || typ == "refusal" && role == "assistant":
			s, ok := text(p, typ)
			if !ok {
				return nil, fmt.Errorf("%s.content[%d].%s: expected text", path, j, typ)
			}
			if s != "" {
				out = append(out, textBlock(s))
			}
		case typ == "image_url" && role == "user":
			var ref map[string]json.RawMessage
			_ = json.Unmarshal(p["image_url"], &ref)
			if err := chatFields(ref, partPath+".image_url", "url", "detail"); err != nil {
				return nil, err
			}
			if detail, _ := text(ref, "detail"); !null(ref["detail"]) && detail != "auto" {
				return nil, fmt.Errorf("%s.content[%d].image_url.detail: only auto can be converted", path, j)
			}
			b, err := imageBlock(map[string]json.RawMessage{"image_url": ref["url"]})
			if err != nil {
				return nil, fmt.Errorf("%s.content[%d]%w", path, j, err)
			}
			out = append(out, b)
		default:
			return nil, fmt.Errorf("%s.content[%d].type: cannot convert %q for role %s", path, j, typ, role)
		}
	}
	return out, nil
}

func chatToolCalls(raw json.RawMessage, path string) ([]any, error) {
	if null(raw) {
		return nil, nil
	}
	var calls []map[string]json.RawMessage
	if json.Unmarshal(raw, &calls) != nil {
		return nil, fmt.Errorf("%s.tool_calls: expected an array", path)
	}
	var out []any
	for i, c := range calls {
		id, _ := text(c, "id")
		typ, _ := text(c, "type")
		var fn map[string]json.RawMessage
		_ = json.Unmarshal(c["function"], &fn)
		callPath := fmt.Sprintf("%s.tool_calls[%d]", path, i)
		if err := chatFields(c, callPath, "id", "type", "function"); err != nil {
			return nil, err
		}
		if err := chatFields(fn, callPath+".function", "name", "arguments"); err != nil {
			return nil, err
		}
		name, _ := text(fn, "name")
		args, ok := text(fn, "arguments")
		input, err := toolInput(args)
		if id == "" || typ != "function" || name == "" || !ok || err != nil {
			return nil, fmt.Errorf("%s.tool_calls[%d]: expected id, function name and JSON object arguments", path, i)
		}
		out = append(out, map[string]any{"type": "tool_use", "id": id, "name": name, "input": input})
	}
	return out, nil
}
