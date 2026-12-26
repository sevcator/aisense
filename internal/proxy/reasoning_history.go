package proxy

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"

	"aisense/internal/config"
)

const reasoningHistoryMaxEntries = 256

// A rolling, content-addressed prefix distinguishes clients, conversation
// branches and repeated assistant answers. No prompt is retained in the key.
// Model names are intentionally excluded: auto-best/auto-cheap and provider failover can
// change the model while continuing the same conversation.
func reasoningHistoryRoot(key *config.APIKey) [32]byte {
	id := ""
	if key != nil {
		id = key.ID + "|" + config.KeyFingerprint(key.Key)
	}
	return sha256.Sum256([]byte("reasoning-history\x00" + id))
}

func reasoningMessageStep(prefix [32]byte, message map[string]any) [32]byte {
	normal := map[string]any{"role": message["role"], "content": message["content"]}
	if normal["content"] == nil {
		normal["content"] = ""
	}
	for _, field := range []string{"name", "tool_call_id", "function_call"} {
		if value := message[field]; value != nil {
			normal[field] = value
		}
	}
	if calls := asSlice(message["tool_calls"]); len(calls) > 0 {
		tools := make([]any, 0, len(calls))
		for _, value := range calls {
			call := asMap(value)
			fn := asMap(call["function"])
			tools = append(tools, map[string]any{"id": call["id"], "type": "function", "function": map[string]any{"name": fn["name"], "arguments": fn["arguments"]}})
		}
		normal["tool_calls"] = tools
	}
	encoded, _ := json.Marshal(normal)
	return sha256.Sum256(append(prefix[:], encoded...))
}

func reasoningHistorySlot(prefix [32]byte) string { return "history|" + hex.EncodeToString(prefix[:]) }

func (p *Proxy) saveReasoningHistory(prefix [32]byte, reasoning string) {
	// A truncated chain of thought is not valid replay evidence. Do not clip it
	// or invent a substitute; native client-supplied fields remain untouched.
	if strings.TrimSpace(reasoning) == "" || len(reasoning) > reasoningCacheMaxLen {
		return
	}
	p.reasoningMu.Lock()
	defer p.reasoningMu.Unlock()
	if p.reasoningCache == nil {
		p.reasoningCache = map[string]reasoningCacheEntry{}
	}
	now := time.Now()
	oldest, oldestAt := "", now
	for slot, entry := range p.reasoningCache {
		if now.Sub(entry.at) > reasoningCacheTTL {
			delete(p.reasoningCache, slot)
			continue
		}
		if oldest == "" || entry.at.Before(oldestAt) {
			oldest, oldestAt = slot, entry.at
		}
	}
	slot := reasoningHistorySlot(prefix)
	if prior, exists := p.reasoningCache[slot]; exists && prior.value != reasoning {
		// Identical visible histories can still belong to independent calls.
		// Conflicting reasoning makes this entry ambiguous until it expires;
		// never silently pick one conversation's hidden fields for the other.
		reasoning = ""
	}
	if _, exists := p.reasoningCache[slot]; !exists && len(p.reasoningCache) >= reasoningHistoryMaxEntries {
		delete(p.reasoningCache, oldest)
	}
	p.reasoningCache[slot] = reasoningCacheEntry{value: reasoning, at: now}
}

func (p *Proxy) hasReasoningHistory() bool {
	p.reasoningMu.Lock()
	n := len(p.reasoningCache)
	p.reasoningMu.Unlock()
	return n > 0
}

func (p *Proxy) reasoningHistoryValue(prefix [32]byte) string {
	p.reasoningMu.Lock()
	defer p.reasoningMu.Unlock()
	slot := reasoningHistorySlot(prefix)
	entry, ok := p.reasoningCache[slot]
	if !ok {
		return ""
	}
	if time.Since(entry.at) > reasoningCacheTTL {
		delete(p.reasoningCache, slot)
		return ""
	}
	return entry.value
}

func (p *Proxy) restoreReasoningHistory(key *config.APIKey, body []byte) []byte {
	if !p.hasReasoningHistory() {
		return nil
	}
	root, ok := decodeJSONValue(body)
	if !ok {
		return nil
	}
	doc, ok := root.(map[string]any)
	if !ok {
		return nil
	}
	messages, ok := doc["messages"].([]any)
	if !ok {
		return nil
	}
	prefix, changed := reasoningHistoryRoot(key), false
	for _, value := range messages {
		message := asMap(value)
		if message == nil {
			return nil
		}
		prefix = reasoningMessageStep(prefix, message)
		if message["role"] != "assistant" {
			continue
		}
		if rc, present := message["reasoning_content"]; present && rc != nil {
			continue
		}
		if reasoning := p.reasoningHistoryValue(prefix); reasoning != "" {
			message["reasoning_content"] = reasoning
			changed = true
		}
	}
	if !changed {
		return nil
	}
	fixed, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return fixed
}

// Capture client-provided reasoning too: a later client turn may drop it.
func (p *Proxy) rememberProvidedReasoning(key *config.APIKey, body []byte) {
	if !bytes.Contains(body, []byte(`"reasoning_content"`)) {
		return
	}
	messages, ok := decodeMessages(body)
	if !ok {
		return
	}
	prefix := reasoningHistoryRoot(key)
	for _, value := range messages {
		message := asMap(value)
		if message == nil {
			return
		}
		prefix = reasoningMessageStep(prefix, message)
		if message["role"] == "assistant" {
			p.saveReasoningHistory(prefix, stringOf(message["reasoning_content"]))
		}
	}
}

// Capture a complete first-choice Chat response, including fragmented tool IDs
// and arguments. This data belongs to one exact assistant message, not merely
// to a model or credential. Unsupported/truncated formats are not cached.
func reasoningAssistantMessage(response []byte) map[string]any {
	var envelope struct {
		Choices []struct {
			Message map[string]any `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(bytes.TrimSpace(response), &envelope) == nil && len(envelope.Choices) > 0 {
		message := envelope.Choices[0].Message
		if message != nil {
			message["role"] = "assistant"
		}
		return message
	}
	var text, reasoning strings.Builder
	tools := map[int]map[string]any{}
	complete := false
	for _, line := range bytes.Split(response, []byte("\n")) {
		line = bytes.TrimSpace(line)
		if !bytes.HasPrefix(line, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(line, []byte("data:")))
		if bytes.Equal(payload, []byte("[DONE]")) {
			complete = true
			continue
		}
		var chunk struct {
			Choices []struct {
				Index int            `json:"index"`
				Delta map[string]any `json:"delta"`
			} `json:"choices"`
		}
		if json.Unmarshal(payload, &chunk) != nil {
			continue
		}
		for _, choice := range chunk.Choices {
			if choice.Index != 0 {
				continue
			}
			delta := choice.Delta
			text.WriteString(stringOf(delta["content"]))
			reasoning.WriteString(stringOf(delta["reasoning_content"]))
			for _, value := range asSlice(delta["tool_calls"]) {
				part := asMap(value)
				index, _ := part["index"].(float64)
				call := tools[int(index)]
				if call == nil {
					call = map[string]any{"id": "", "type": "function", "function": map[string]any{"name": "", "arguments": ""}}
					tools[int(index)] = call
				}
				call["id"] = stringOf(call["id"]) + stringOf(part["id"])
				fn, fragment := asMap(call["function"]), asMap(part["function"])
				fn["name"] = stringOf(fn["name"]) + stringOf(fragment["name"])
				fn["arguments"] = stringOf(fn["arguments"]) + stringOf(fragment["arguments"])
			}
		}
	}
	if !complete || reasoning.Len() == 0 {
		return nil
	}
	message := map[string]any{"role": "assistant", "content": text.String(), "reasoning_content": reasoning.String()}
	var calls []any
	for i := 0; i < len(tools); i++ {
		if call := tools[i]; call != nil {
			calls = append(calls, call)
		} else {
			return nil
		}
	}
	if len(calls) > 0 {
		message["tool_calls"] = calls
	}
	return message
}

func (p *Proxy) rememberReasoningResponse(key *config.APIKey, requestBody, response []byte) {
	messages, ok := decodeMessages(requestBody)
	if !ok {
		return
	}
	assistant := reasoningAssistantMessage(response)
	if assistant == nil {
		return
	}
	prefix := reasoningHistoryRoot(key)
	for _, value := range messages {
		message := asMap(value)
		if message == nil {
			return
		}
		prefix = reasoningMessageStep(prefix, message)
	}
	p.saveReasoningHistory(reasoningMessageStep(prefix, assistant), stringOf(assistant["reasoning_content"]))
}
