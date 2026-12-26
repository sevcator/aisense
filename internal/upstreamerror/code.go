package upstreamerror

import (
	"encoding/json"
	"strings"
)

// ErrorCode reads only bounded error envelopes, including numeric vendor codes.
// Completion text, echoed messages and incomplete SSE cannot supply a code.
func ErrorCode(body []byte) string {
	if len(body) > 64<<10 {
		return ""
	}
	if payloads, sse := sseErrorPayloads(body, 64<<10); sse {
		for _, payload := range payloads {
			if code := ErrorCode(payload); code != "" {
				return code
			}
		}
		return ""
	}
	if !jsonErrorEnvelope(body) {
		return ""
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return ""
	}
	if nested := obj["error"]; len(nested) > 0 && string(nested) != "null" {
		if json.Unmarshal(nested, &obj) != nil {
			return ""
		}
	}
	var code string
	if json.Unmarshal(obj["code"], &code) == nil {
		return strings.ToLower(strings.TrimSpace(code))
	}
	var number json.Number
	if json.Unmarshal(obj["code"], &number) == nil {
		return number.String()
	}
	return ""
}
