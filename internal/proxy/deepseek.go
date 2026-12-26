package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

func deepseekHybridModel(model string) bool {
	name := strings.ToLower(modelalias.BaseName(model))
	return name == "deepseek-flash" || strings.HasPrefix(name, "deepseek-v4-") || strings.HasPrefix(name, "deepseek-v4.")
}

// DeepSeek defaults to thinking, which requires every earlier assistant turn's
// native reasoning when tools are present. An imported/compacted conversation
// cannot recreate that data. Keep its complete visible history and native tools,
// but use the supported non-thinking mode unless thinking was explicitly enabled.
// Always recover genuine reasoning first; never insert empty/fabricated values.
func (p *Proxy) prepareDeepSeekBody(r *http.Request, model string, key *config.APIKey, body []byte) []byte {
	if !deepseekHybridModel(model) {
		return body
	}
	if fixed := p.restoreReasoningHistory(key, body); fixed != nil {
		body = fixed
	}
	var rawDoc map[string]json.RawMessage
	if json.Unmarshal(body, &rawDoc) != nil {
		return body
	}
	if !rawArrayNonEmpty(rawDoc["tools"]) || len(rawDoc["messages"]) == 0 {
		return body
	}
	if thinking := bytes.TrimSpace(rawDoc["thinking"]); len(thinking) > 0 && !bytes.Equal(thinking, []byte("null")) {
		// Preserve explicit enabled/disabled and unfamiliar provider controls.
		return body
	}
	var rawMessages []json.RawMessage
	if json.Unmarshal(rawDoc["messages"], &rawMessages) != nil {
		return body
	}
	missing := 0
	for _, rawMsg := range rawMessages {
		trimmed := bytes.TrimSpace(rawMsg)
		if len(trimmed) == 0 || trimmed[0] != '{' {
			return body
		}
		var msg struct {
			Role             string          `json:"role"`
			ReasoningContent json.RawMessage `json:"reasoning_content"`
		}
		if json.Unmarshal(trimmed, &msg) != nil {
			return body
		}
		if msg.Role == "assistant" {
			rc := bytes.TrimSpace(msg.ReasoningContent)
			if len(rc) == 0 || bytes.Equal(rc, []byte("null")) {
				missing++
			}
		}
	}
	forcedTool := false
	if tc := bytes.TrimSpace(rawDoc["tool_choice"]); len(tc) > 0 {
		var s string
		if json.Unmarshal(tc, &s) == nil && s == "required" {
			forcedTool = true
		} else {
			var obj struct {
				Type string `json:"type"`
			}
			if json.Unmarshal(tc, &obj) == nil && obj.Type == "function" {
				forcedTool = true
			}
		}
	}
	if missing == 0 && !forcedTool {
		return body
	}
	rawDoc["thinking"] = json.RawMessage(`{"type":"disabled"}`)
	fixed, ok := marshalJSON(rawDoc)
	if !ok {
		return body
	}
	reason := "unrecoverable_reasoning_history"
	if missing == 0 {
		reason = "forced_tool_choice"
	}
	p.traceOnce(r, "deepseek.compatibility", reason, map[string]any{"model": model, "thinking": "disabled", "reason": reason, "missing_assistant_turns": missing})
	return fixed
}

func rawArrayNonEmpty(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return false
	}
	var items []json.RawMessage
	return json.Unmarshal(trimmed, &items) == nil && len(items) > 0
}
