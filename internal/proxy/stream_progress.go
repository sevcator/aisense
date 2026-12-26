package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
)

var errStreamOpeningTooLarge = errors.New("upstream stream opening exceeds the bounded frame/metadata limit without an answer")

// Large single-frame text/custom responses are valid (e.g. a buffered answer
// served as SSE). Bound incomplete frames separately from metadata flooding.
const streamFrameLimit = 8 << 20

// Observe complete SSE frames, not socket reads. Roles, pings, usage and empty
// deltas are not an answer; their arrival must not turn off the startup timer.
// Keep at most one bounded, incomplete frame, regardless of stream duration.
type streamProgress struct {
	pending     []byte
	answer      bool
	terminal    bool
	complete    bool // Transport terminator, after any trailing usage or metadata.
	actionOnly  bool
	models      []string // A parallel attempt rejects explicit model substitutions before commitment.
	strictModel bool     // Require exact model family matches (e.g. X-Aisense-Routing: exact).
	continuous  bool     // Continue inspecting useful output and terminal frames after startup.
	activity    uint64
}

func (s *streamProgress) feed(chunk []byte) error {
	if s.answer && !s.continuous {
		return nil
	}
	s.pending = append(s.pending, chunk...)
	for {
		end, delimiter := bytes.Index(s.pending, []byte("\n\n")), 2
		if crlf := bytes.Index(s.pending, []byte("\r\n\r\n")); crlf >= 0 && (end < 0 || crlf < end) {
			end, delimiter = crlf, 4
		}
		if end < 0 {
			if len(s.pending) > streamFrameLimit {
				return errStreamOpeningTooLarge
			}
			return nil
		}
		if len(s.models) > 0 && !frameModelMatchesMode(s.pending[:end], s.models, s.strictModel) {
			return errUnexpectedResponseModel
		}
		if s.continuous {
			s.complete = s.complete || streamEndFrame(s.pending[:end])
		}
		answer, terminal := frameProgress(s.pending[:end])
		if s.actionOnly {
			answer, terminal = frameActionProgress(s.pending[:end])
		}
		s.answer, s.terminal = s.answer || answer, s.terminal || terminal
		if answer {
			s.activity++
		}
		s.pending = s.pending[end+delimiter:]
		if s.answer && !s.continuous {
			s.pending = nil
			return nil
		}
	}
}

// A finish_reason ends one choice, not the SSE transport. OpenAI can send
// usage-only frames before [DONE]; Anthropic ends with message_stop.
func streamEndFrame(frame []byte) bool {
	var data []string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	payload := strings.TrimSpace(strings.Join(data, "\n"))
	if payload == "[DONE]" {
		return true
	}
	var event struct {
		Type string `json:"type"`
	}
	if json.Unmarshal([]byte(payload), &event) != nil {
		return false
	}
	switch event.Type {
	case "message_stop", "response.completed", "response.failed", "response.incomplete", "error":
		return true
	}
	return false
}

// Reuse native frame semantics with reasoning-only deltas removed. This
// measures time to actionable text/tool output without rewriting client bytes.
func frameActionProgress(frame []byte) (bool, bool) {
	var data []string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	var ev map[string]any
	if json.Unmarshal([]byte(strings.Join(data, "\n")), &ev) != nil {
		return frameProgress(frame)
	}
	kind := stringOf(ev["type"])
	if strings.Contains(kind, "reasoning") {
		return false, false
	}
	if choices, ok := ev["choices"].([]any); ok {
		for _, c := range choices {
			choice := asMap(c)
			for _, k := range []string{"delta", "message"} {
				d := asMap(choice[k])
				delete(d, "reasoning")
				delete(d, "reasoning_content")
			}
		}
	}
	for _, k := range []string{"content_block", "delta"} {
		b := asMap(ev[k])
		delete(b, "thinking")
		delete(b, "reasoning")
		delete(b, "reasoning_content")
	}
	if kind == "message_start" {
		message := asMap(ev["message"])
		var blocks []any
		for _, v := range asSlice(message["content"]) {
			b := asMap(v)
			if b["type"] != "thinking" && b["type"] != "redacted_thinking" {
				blocks = append(blocks, v)
			}
		}
		message["content"] = blocks
	}
	b, err := json.Marshal(ev)
	if err != nil {
		return false, false
	}
	return frameProgress(append(append([]byte("data: "), b...), []byte("\n\n")...))
}

func frameProgress(frame []byte) (bool, bool) {
	var data []string
	var event string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
		if strings.HasPrefix(line, "event:") {
			event = strings.TrimSpace(strings.TrimPrefix(line, "event:"))
		}
	}
	if event == "ping" || event == "heartbeat" || event == "keepalive" {
		return false, false
	}
	payload := strings.TrimSpace(strings.Join(data, "\n"))
	if payload == "" {
		return false, false
	}
	if payload == "[DONE]" {
		return false, true
	}
	var ev map[string]any
	if json.Unmarshal([]byte(payload), &ev) != nil {
		// Native custom SSE endpoints remain byte-for-byte compatible.
		return true, false
	}
	if ev["error"] != nil || stringOf(ev["type"]) == "error" {
		return false, true
	}
	nonempty := func(v any) bool { return strings.TrimSpace(stringOf(v)) != "" }
	call := func(v any) bool {
		c := asMap(v)
		fn := asMap(c["function"])
		return nonempty(c["id"]) || nonempty(c["name"]) || nonempty(c["arguments"]) || nonempty(fn["name"]) || nonempty(fn["arguments"])
	}
	if choices, known := ev["choices"].([]any); known {
		terminal := false
		for _, value := range choices {
			choice := asMap(value)
			delta := asMap(choice["delta"])
			if delta == nil {
				delta = asMap(choice["message"])
			}
			if nonempty(delta["content"]) || nonempty(choice["text"]) || nonempty(delta["reasoning_content"]) || nonempty(delta["reasoning"]) || call(delta["function_call"]) {
				return true, false
			}
			for _, tool := range asSlice(delta["tool_calls"]) {
				if call(tool) {
					return true, false
				}
			}
			terminal = terminal || nonempty(choice["finish_reason"])
		}
		return false, terminal
	}
	kind := stringOf(ev["type"])
	switch kind {
	case "message_start":
		message, _ := json.Marshal(ev["message"])
		reply := jsonReply(message)
		return strings.TrimSpace(reply.text+reply.reasoning) != "" || len(reply.calls) > 0, false
	case "content_block_start":
		block := asMap(ev["content_block"])
		return nonempty(block["text"]) || nonempty(block["thinking"]) || block["type"] == "tool_use" && call(block), false
	case "content_block_delta":
		delta := asMap(ev["delta"])
		return nonempty(delta["text"]) || nonempty(delta["thinking"]) || nonempty(delta["partial_json"]), false
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta", "response.function_call_arguments.delta", "response.audio.delta":
		return nonempty(ev["delta"]), false
	case "response.output_text.done", "response.reasoning_text.done", "response.reasoning_summary_text.done":
		return nonempty(ev["text"]), false
	case "response.function_call_arguments.done":
		return nonempty(ev["arguments"]), false
	case "response.output_item.added", "response.output_item.done":
		item := asMap(ev["item"])
		return item["type"] == "function_call" && call(item), false
	case "response.completed", "response.incomplete":
		response, _ := json.Marshal(ev["response"])
		reply := jsonReply(response)
		return strings.TrimSpace(reply.text+reply.reasoning) != "" || len(reply.calls) > 0, true
	case "message_stop", "response.failed":
		return false, true
	}
	if kind != "" || ev["usage"] != nil || len(ev) == 0 || strings.HasPrefix(stringOf(ev["object"]), "chat.completion") || nonempty(ev["role"]) {
		return false, false
	}
	return true, false // untyped custom SSE payload
}
