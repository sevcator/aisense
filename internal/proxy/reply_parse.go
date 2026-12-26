package proxy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
)

const turnTextLimit = 100 << 10

type turnToolCall struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments,omitempty"`
}

type turnReply struct {
	text, reasoning, model, err string
	finish                      string
	calls                       []turnToolCall
}

// contentText flattens message content to text: images become [image] and
// other attachments a short tag.
func contentText(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case []any:
		parts := make([]string, 0, len(t))
		for _, part := range t {
			if s := contentText(part); s != "" {
				parts = append(parts, s)
			}
		}
		return strings.Join(parts, "\n")
	case map[string]any:
		if _, image := imagePart(t); image {
			return "[image]"
		}
		kind, _ := t["type"].(string)
		switch kind {
		case "tool_result":
			return "[tool result] " + contentText(t["content"])
		case "tool_use":
			return "[tool use " + stringOf(t["name"]) + "]"
		}
		if text, ok := t["text"].(string); ok {
			return text
		}
		if kind != "" {
			return "[" + kind + "]"
		}
	}
	return ""
}

// turnReplyFrom reads what the client received: a JSON answer, a stream of
// chunks or events, or an error.
func turnReplyFrom(contentType string, raw []byte, status int) turnReply {
	var r turnReply
	if status >= 400 {
		r.err = clip(errorMessage(raw))
		return r
	}
	trimmed := bytes.TrimSpace(raw)
	if strings.Contains(contentType, "event-stream") || bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
		r = streamReply(raw)
	} else {
		r = jsonReply(trimmed)
	}
	r.text, r.reasoning = clip(r.text), clip(r.reasoning)
	for i := range r.calls {
		r.calls[i].Arguments = clip(r.calls[i].Arguments)
	}
	return r
}

func errorMessage(raw []byte) string {
	var e struct {
		Error   any    `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &e) == nil {
		if m, ok := e.Error.(map[string]any); ok {
			if msg := stringOf(m["message"]); msg != "" {
				return msg
			}
		}
		if s, ok := e.Error.(string); ok && s != "" {
			return s
		}
		if e.Message != "" {
			return e.Message
		}
	}
	return strings.TrimSpace(string(raw))
}

func jsonReply(raw []byte) turnReply {
	var r turnReply
	var obj map[string]any
	if json.Unmarshal(raw, &obj) != nil {
		r.text = string(raw)
		return r
	}
	r.model = stringOf(obj["model"])
	r.finish = stringOf(obj["stop_reason"]) + responsesFinish(obj)
	if choices, ok := obj["choices"].([]any); ok && len(choices) > 0 {
		choice, _ := choices[0].(map[string]any)
		r.finish = stringOf(choice["finish_reason"])
		if text, ok := choice["text"].(string); ok {
			r.text = text
		}
		if msg, ok := choice["message"].(map[string]any); ok {
			r.text = contentText(msg["content"])
			r.reasoning = stringOf(msg["reasoning_content"]) + stringOf(msg["reasoning"])
			for _, call := range asSlice(msg["tool_calls"]) {
				fn, _ := asMap(call)["function"].(map[string]any)
				r.calls = append(r.calls, turnToolCall{Name: stringOf(fn["name"]), Arguments: stringOf(fn["arguments"])})
			}
		}
		return r
	}
	if blocks, ok := obj["content"].([]any); ok {
		var text []string
		for _, block := range blocks {
			b := asMap(block)
			switch b["type"] {
			case "text":
				text = append(text, stringOf(b["text"]))
			case "thinking":
				r.reasoning += stringOf(b["thinking"])
			case "tool_use":
				args, _ := json.Marshal(b["input"])
				r.calls = append(r.calls, turnToolCall{Name: stringOf(b["name"]), Arguments: string(args)})
			}
		}
		r.text = strings.Join(text, "\n")
		return r
	}
	for _, item := range asSlice(obj["output"]) {
		it := asMap(item)
		switch it["type"] {
		case "message":
			r.text += contentText(it["content"])
		case "function_call":
			r.calls = append(r.calls, turnToolCall{Name: stringOf(it["name"]), Arguments: stringOf(it["arguments"])})
		}
	}
	return r
}

// streamReply assembles a streamed answer from OpenAI chunks, Anthropic events
// or Responses events.
func streamReply(raw []byte) turnReply {
	var r turnReply
	var text, reasoning strings.Builder
	chatCalls := map[int]*turnToolCall{}
	var chatOrder []int
	var blockCall *turnToolCall
	for _, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		var ev map[string]any
		if payload == "" || payload == "[DONE]" || json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if model := stringOf(ev["model"]); model != "" {
			r.model = model
		}
		if choices, ok := ev["choices"].([]any); ok {
			if len(choices) == 0 {
				continue
			}
			if finish := stringOf(asMap(choices[0])["finish_reason"]); finish != "" {
				r.finish = finish
			}
			delta := asMap(asMap(choices[0])["delta"])
			text.WriteString(stringOf(delta["content"]))
			reasoning.WriteString(stringOf(delta["reasoning_content"]) + stringOf(delta["reasoning"]))
			for _, call := range asSlice(delta["tool_calls"]) {
				c := asMap(call)
				index := 0
				if n, ok := c["index"].(float64); ok {
					index = int(n)
				}
				tc := chatCalls[index]
				if tc == nil {
					tc = &turnToolCall{}
					chatCalls[index] = tc
					chatOrder = append(chatOrder, index)
				}
				fn := asMap(c["function"])
				tc.Name += stringOf(fn["name"])
				tc.Arguments += stringOf(fn["arguments"])
			}
			continue
		}
		switch ev["type"] {
		case "message_start":
			if model := stringOf(asMap(ev["message"])["model"]); model != "" {
				r.model = model
			}
		case "content_block_start":
			if block := asMap(ev["content_block"]); block["type"] == "tool_use" {
				r.calls = append(r.calls, turnToolCall{Name: stringOf(block["name"])})
				blockCall = &r.calls[len(r.calls)-1]
			} else {
				blockCall = nil
				text.WriteString(stringOf(block["text"]))
				reasoning.WriteString(stringOf(block["thinking"]))
			}
		case "content_block_delta":
			delta := asMap(ev["delta"])
			switch delta["type"] {
			case "text_delta":
				text.WriteString(stringOf(delta["text"]))
			case "thinking_delta":
				reasoning.WriteString(stringOf(delta["thinking"]))
			case "input_json_delta":
				if blockCall != nil {
					blockCall.Arguments += stringOf(delta["partial_json"])
				}
			}
		case "message_delta":
			if stop := stringOf(asMap(ev["delta"])["stop_reason"]); stop != "" {
				r.finish = stop
			}
		case "response.output_text.delta":
			text.WriteString(stringOf(ev["delta"]))
		case "response.completed", "response.incomplete", "response.failed":
			r.finish = responsesFinish(asMap(ev["response"]))
		}
	}
	for _, index := range chatOrder {
		r.calls = append(r.calls, *chatCalls[index])
	}
	r.text, r.reasoning = text.String(), reasoning.String()
	return r
}

func responsesFinish(response map[string]any) string {
	if reason := stringOf(asMap(response["incomplete_details"])["reason"]); reason != "" {
		return reason
	}
	if _, ok := response["output"]; !ok {
		return ""
	}
	return stringOf(response["status"])
}

func clip(s string) string {
	if len(s) <= turnTextLimit {
		return s
	}
	return s[:turnTextLimit] + fmt.Sprintf("…[%d more bytes]", len(s)-turnTextLimit)
}

func stringOf(v any) string {
	s, _ := v.(string)
	return s
}

func asMap(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

func asSlice(v any) []any {
	s, _ := v.([]any)
	return s
}
