package protocol

import "encoding/json"

// Synthesize turns a complete answer into the stream a client asked for. Some
// upstreams ignore "stream": true and send one JSON document; a client reading
// server-sent events finds no event in it and reports an empty stream.
// format is the answer's own format, "openai" (a chat completion) or
// "anthropic" (a Messages response), and the stream keeps it.
func Synthesize(b []byte, format string) ([]byte, error) {
	var m object
	if err := decode(b, &m); err != nil {
		return nil, err
	}
	if format == "anthropic" {
		return synthesizeMessages(m)
	}
	return synthesizeChat(m)
}

func synthesizeChat(m object) ([]byte, error) {
	choices := arr(m["choices"])
	if len(choices) == 0 || m["object"] != nil && str(m["object"]) != "chat.completion" {
		return nil, unsupported("not a chat completion")
	}
	created := m["created"]
	if created == nil {
		created = 0
	}
	chunk := func(choice object, usage any) []byte {
		c := object{"id": m["id"], "object": "chat.completion.chunk", "created": created, "model": m["model"], "choices": []any{choice}}
		if usage != nil {
			c["usage"] = usage
		}
		return event("", c)
	}
	var out []byte
	for i, v := range choices {
		c := obj(v)
		index := c["index"]
		if index == nil {
			index = i
		}
		// The message's fields are the delta's fields; a streamed tool call also
		// names its position.
		delta := object{"role": "assistant"}
		for k, v := range obj(c["message"]) {
			if k == "role" || v == nil {
				continue
			}
			if k == "tool_calls" {
				calls := make([]any, 0, len(arr(v)))
				for j, call := range arr(v) {
					tc := object{"index": j}
					for kk, vv := range obj(call) {
						tc[kk] = vv
					}
					calls = append(calls, tc)
				}
				v = calls
			}
			delta[k] = v
		}
		out = append(out, chunk(object{"index": index, "delta": delta, "finish_reason": nil}, nil)...)
		finish := c["finish_reason"]
		if finish == nil {
			finish = "stop"
		}
		var usage any
		if i == len(choices)-1 {
			usage = m["usage"]
		}
		out = append(out, chunk(object{"index": index, "delta": object{}, "finish_reason": finish}, usage)...)
	}
	return append(out, "data: [DONE]\n\n"...), nil
}

func synthesizeMessages(m object) ([]byte, error) {
	if str(m["type"]) != "message" {
		return nil, unsupported("not a Messages response")
	}
	start := object{}
	for k, v := range m {
		start[k] = v
	}
	start["content"], start["stop_reason"], start["stop_sequence"] = []any{}, nil, nil
	if usage := obj(m["usage"]); usage != nil {
		opening := object{}
		for k, v := range usage {
			opening[k] = v
		}
		opening["output_tokens"] = 0
		start["usage"] = opening
	}
	out := event("message_start", object{"type": "message_start", "message": start})
	for i, v := range arr(m["content"]) {
		block := obj(v)
		opening := object{}
		for k, v := range block {
			opening[k] = v
		}
		var deltas []object
		switch str(block["type"]) {
		case "text":
			opening["text"] = ""
			deltas = append(deltas, object{"type": "text_delta", "text": block["text"]})
		case "thinking":
			opening["thinking"] = ""
			delete(opening, "signature")
			deltas = append(deltas, object{"type": "thinking_delta", "thinking": block["thinking"]})
			if block["signature"] != nil {
				deltas = append(deltas, object{"type": "signature_delta", "signature": block["signature"]})
			}
		case "tool_use", "server_tool_use":
			opening["input"] = object{}
			input, err := json.Marshal(block["input"])
			if err != nil {
				return nil, err
			}
			if block["input"] == nil {
				input = []byte("{}")
			}
			deltas = append(deltas, object{"type": "input_json_delta", "partial_json": string(input)})
		}
		out = append(out, event("content_block_start", object{"type": "content_block_start", "index": i, "content_block": opening})...)
		for _, d := range deltas {
			out = append(out, event("content_block_delta", object{"type": "content_block_delta", "index": i, "delta": d})...)
		}
		out = append(out, event("content_block_stop", object{"type": "content_block_stop", "index": i})...)
	}
	reason := m["stop_reason"]
	if reason == nil {
		reason = "end_turn"
	}
	final := object{"type": "message_delta", "delta": object{"stop_reason": reason, "stop_sequence": m["stop_sequence"]}}
	if m["usage"] != nil {
		final["usage"] = m["usage"]
	}
	out = append(out, event("message_delta", final)...)
	return append(out, event("message_stop", object{"type": "message_stop"})...), nil
}
