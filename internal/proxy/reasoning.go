package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"aisense/internal/config"
)

// Thinking-mode providers (MiniMax M2/M3 and similar relays) reject multi-turn
// requests whose assistant history lacks the reasoning_content their earlier
// answers carried. Clients may strip it from history, so aisense restores
// captured fields by exact client/message/history identity (reasoning_history.go).
// Every missing assistant turn is considered, not just the last one. Unknown
// history is never filled with unrelated reasoning or a fabricated placeholder.

const (
	reasoningCacheTTL    = 2 * time.Hour
	reasoningCacheMaxLen = 64 << 10
)

type reasoningCacheEntry struct {
	value string
	at    time.Time
}

// reasoningBackfillNeeded reports whether an upstream error asks for the
// reasoning_content of earlier assistant messages to be passed back.
func reasoningBackfillNeeded(body []byte) bool {
	if len(body) == 0 || len(body) > 64<<10 {
		return false
	}
	if !bytes.Contains(bytes.ToLower(body), []byte("reasoning_content")) {
		return false
	}
	lower := bytes.ToLower(body)
	return bytes.Contains(lower, []byte("passed back")) ||
		bytes.Contains(lower, []byte("missing")) && bytes.Contains(lower, []byte("assistant")) ||
		bytes.Contains(lower, []byte("required")) && bytes.Contains(lower, []byte("assistant"))
}

// extractReasoningContent pulls the assistant reasoning text out of an
// upstream response — a plain JSON completion or an SSE stream of deltas.
func extractReasoningContent(buf []byte) string {
	if len(buf) == 0 || len(buf) > 8<<20 {
		return ""
	}
	if buf[0] == '{' {
		return reasoningFromJSON(buf)
	}
	var out strings.Builder
	lines := bytes.Split(buf, []byte("\n"))
	for _, ln := range lines {
		ln = bytes.TrimSpace(ln)
		if !bytes.HasPrefix(ln, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(ln, []byte("data:")))
		if len(payload) == 0 || payload[0] == '[' {
			continue
		}
		out.WriteString(reasoningFromJSON(payload))
	}
	return out.String()
}

func reasoningFromJSON(b []byte) string {
	var envelope struct {
		Choices []struct {
			Message struct {
				ReasoningContent string `json:"reasoning_content"`
			} `json:"message"`
			Delta struct {
				ReasoningContent string `json:"reasoning_content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if json.Unmarshal(b, &envelope) != nil {
		return ""
	}
	for _, choice := range envelope.Choices {
		if choice.Delta.ReasoningContent != "" {
			return choice.Delta.ReasoningContent
		}
		if choice.Message.ReasoningContent != "" {
			return choice.Message.ReasoningContent
		}
	}
	return ""
}

// lastAssistantHasReasoning reports whether the request body's final
// assistant message already carries a non-empty reasoning_content.
func lastAssistantHasReasoning(body []byte) bool {
	messages, ok := decodeMessages(body)
	if !ok {
		return true // unfamiliar shape: never rewrite it
	}
	for i := len(messages) - 1; i >= 0; i-- {
		msg, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); strings.EqualFold(role, "assistant") {
			rc, _ := msg["reasoning_content"].(string)
			return strings.TrimSpace(rc) != ""
		}
	}
	return true // no assistant message to backfill
}

// injectReasoningContent returns a copy of the request body with
// reasoning_content set on its last assistant message, or nil when the body
// is not a chat-completions payload.
func injectReasoningContent(body []byte, rc string) []byte {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	messages, ok := doc["messages"].([]any)
	if !ok {
		return nil
	}
	for i := len(messages) - 1; i >= 0; i-- {
		msg, ok := messages[i].(map[string]any)
		if !ok {
			continue
		}
		if role, _ := msg["role"].(string); strings.EqualFold(role, "assistant") {
			msg["reasoning_content"] = rc
			out, err := json.Marshal(doc)
			if err != nil {
				return nil
			}
			return out
		}
	}
	return nil
}

func decodeMessages(body []byte) ([]any, bool) {
	root, ok := decodeJSONValue(body)
	if !ok {
		return nil, false
	}
	doc, ok := root.(map[string]any)
	if !ok {
		return nil, false
	}
	messages, ok := doc["messages"].([]any)
	return messages, ok
}

// reasoningSlot tracks a learned compatibility demand, not cached reasoning.
// Actual reasoning values use exact history identities in reasoning_history.go.
func (p *Proxy) reasoningSlot(model string, key *config.APIKey) string {
	keyID := ""
	if key != nil {
		keyID = key.ID
	}
	return model + "|" + keyID
}

func (p *Proxy) markReasoningDemand(model string, key *config.APIKey) {
	p.reasoningMu.Lock()
	defer p.reasoningMu.Unlock()
	if p.reasoningDemand == nil {
		p.reasoningDemand = map[string]time.Time{}
	}
	p.reasoningDemand[p.reasoningSlot(model, key)] = time.Now()
}

// Compatibility demands expire; route behavior can change after an update.
func (p *Proxy) reasoningDemanded(model string, key *config.APIKey) bool {
	p.reasoningMu.Lock()
	defer p.reasoningMu.Unlock()
	slot := p.reasoningSlot(model, key)
	at, ok := p.reasoningDemand[slot]
	if ok && time.Since(at) > reasoningCacheTTL {
		delete(p.reasoningDemand, slot)
		return false
	}
	return ok
}

// Restore only the reasoning captured for the exact assistant message and its
// history prefix. A model/client-wide "last reasoning" value is not evidence
// about an earlier turn and must never be replayed in another conversation.
func (p *Proxy) prepareReasoningBody(model string, key *config.APIKey, body []byte) []byte {
	if !p.reasoningDemanded(model, key) {
		return body
	}
	if fixed := p.restoreReasoningHistory(key, body); fixed != nil {
		return fixed
	}
	return body
}

// retryWithReasoningBackfill re-sends a request rejected for missing
// reasoning_content with exact captured history fields restored. The forward
// closure re-applies the model rewrite and resets the capture buffer. It
// reports the replacement result, or the originals when no retry applies;
// the caller captures the reasoning_content of a successful retry.
func (p *Proxy) retryWithReasoningBackfill(forward func([]byte) (*forwardResult, error), model string, key *config.APIKey, body []byte, fr *forwardResult, err error) (*forwardResult, error, bool) {
	if err != nil || fr == nil || fr.committed || fr.status != http.StatusBadRequest && fr.status != http.StatusUnprocessableEntity || !reasoningBackfillNeeded(fr.evidence()) {
		return fr, err, false
	}
	p.markReasoningDemand(model, key)
	fixed := p.restoreReasoningHistory(key, body)
	if fixed == nil {
		return fr, err, false
	}
	retryFr, retryErr := forward(fixed)
	if retryErr != nil || retryFr == nil || !(retryFr.committed || (retryFr.status >= 200 && retryFr.status < 300)) {
		return fr, err, true // keep the original 400 for the client
	}
	return retryFr, retryErr, true
}
