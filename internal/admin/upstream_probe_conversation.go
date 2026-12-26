package admin

import (
	"encoding/json"
	"errors"
	"strings"

	"aisense/internal/protocol"
)

// Native histories preserve provider-specific reasoning fields and signed
// thinking blocks. No cross-protocol conversion occurs after the first turn.
func (p modelTestProbe) continueAgent(op string, requestBody, responseBody []byte) ([]byte, error) {
	var response struct {
		Type, Role, Object string
		Error              json.RawMessage
		StopReason         string `json:"stop_reason"`
		Content            json.RawMessage
		Choices            []struct {
			FinishReason string `json:"finish_reason"`
			Message      json.RawMessage
		}
	}
	if json.Unmarshal(responseBody, &response) != nil || len(response.Error) > 0 && string(response.Error) != "null" {
		return nil, nil
	}
	type call struct {
		id, name string
		args     []byte
	}
	var calls []call
	var assistant json.RawMessage
	var text string
	thinking := false
	stop := response.StopReason
	if op == protocol.Messages {
		if response.Type != "message" || response.Role != "" && response.Role != "assistant" {
			return nil, nil
		}
		var blocks []struct {
			Type, Text, ID, Name string
			Input                json.RawMessage
		}
		if json.Unmarshal(response.Content, &blocks) != nil || len(blocks) == 0 {
			return nil, nil
		}
		for _, block := range blocks {
			switch block.Type {
			case "text":
				text += block.Text
			case "thinking", "redacted_thinking":
				thinking = true
			case "tool_use":
				calls = append(calls, call{block.ID, block.Name, block.Input})
			default:
				return nil, nil
			}
		}
		assistant, _ = json.Marshal(map[string]any{"role": "assistant", "content": response.Content})
	} else {
		if response.Object != "" && response.Object != "chat.completion" || len(response.Choices) != 1 {
			return nil, nil
		}
		stop = response.Choices[0].FinishReason
		var message map[string]json.RawMessage
		if json.Unmarshal(response.Choices[0].Message, &message) != nil || message == nil {
			return nil, nil
		}
		var role string
		_ = json.Unmarshal(message["role"], &role)
		if role != "" && role != "assistant" || len(message["refusal"]) > 0 && string(message["refusal"]) != "null" && string(message["refusal"]) != `""` {
			return nil, nil
		}
		if content := message["content"]; len(content) > 0 && string(content) != "null" {
			if json.Unmarshal(content, &text) != nil {
				var blocks []struct{ Type, Text string }
				if json.Unmarshal(content, &blocks) != nil {
					return nil, nil
				}
				for _, block := range blocks {
					switch block.Type {
					case "text":
						text += block.Text
					case "thinking", "reasoning", "redacted_thinking":
						thinking = true
					default:
						return nil, nil
					}
				}
			}
		}
		for _, field := range []string{"reasoning", "reasoning_content", "reasoning_details"} {
			value := string(message[field])
			thinking = thinking || value != "" && value != "null" && value != `""` && value != "[]"
		}
		var wireCalls []struct {
			ID, Type string
			Function struct {
				Name      string
				Arguments string
			}
		}
		if raw := message["tool_calls"]; len(raw) > 0 && json.Unmarshal(raw, &wireCalls) != nil {
			return nil, nil
		}
		for _, c := range wireCalls {
			if c.Type != "function" {
				return nil, nil
			}
			calls = append(calls, call{c.ID, c.Function.Name, []byte(c.Function.Arguments)})
		}
		message["role"] = json.RawMessage(`"assistant"`)
		for field := range message {
			switch field {
			case "role", "content", "tool_calls", "reasoning", "reasoning_content", "reasoning_details":
			default:
				delete(message, field)
			}
		}
		assistant, _ = json.Marshal(message)
	}
	if stop != "stop" && stop != "tool_calls" && stop != "end_turn" && stop != "stop_sequence" && stop != "tool_use" && stop != "pause_turn" {
		return nil, nil
	}
	if len(calls) == 0 && (!thinking && strings.TrimSpace(text) == "" || cannedGatewayResponse([]byte(text))) {
		return nil, nil
	}
	if len(calls) > 4 {
		return nil, errors.New("preparatory tool limit exceeded")
	}
	results := []json.RawMessage{}
	messageResults := []map[string]any{}
	seen := map[string]bool{}
	for _, c := range calls {
		if c.name != "glob" && c.name != "read" || strings.TrimSpace(c.id) == "" || seen[c.id] {
			return nil, nil
		}
		seen[c.id] = true
		output, isError, err := p.prepareTool(c.name, c.args)
		if err != nil {
			return nil, nil
		}
		if op == protocol.Messages {
			messageResults = append(messageResults, map[string]any{"type": "tool_result", "tool_use_id": c.id, "content": output, "is_error": isError})
		} else {
			result, _ := json.Marshal(map[string]string{"role": "tool", "tool_call_id": c.id, "content": output})
			results = append(results, result)
		}
	}
	var request map[string]json.RawMessage
	var history []json.RawMessage
	if json.Unmarshal(requestBody, &request) != nil || json.Unmarshal(request["messages"], &history) != nil {
		return nil, errors.New("invalid agent history")
	}
	history = append(history, assistant)
	if op == protocol.Messages && len(messageResults) > 0 {
		result, _ := json.Marshal(map[string]any{"role": "user", "content": messageResults})
		history = append(history, result)
	} else if len(results) > 0 {
		history = append(history, results...)
	} else if stop != "pause_turn" {
		next, _ := json.Marshal(map[string]string{"role": "user", "content": "Continue the same task. Use the available tools to perform the requested action, not just describe or claim it."})
		history = append(history, next)
	}
	request["messages"], _ = json.Marshal(history)
	next, err := json.Marshal(request)
	if err != nil || len(next) > 1<<20 {
		return nil, errors.New("agent history exceeds the evidence limit")
	}
	return next, nil
}
