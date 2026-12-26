package upstreamerror

import (
	"encoding/json"
	"regexp"
	"strings"
)

var requestDiagnostic = regexp.MustCompile(`(?i)((unknown|unrecognized|unrecognised|unsupported|unexpected|not supported|not allowed|extra|invalid)[^\n]{0,80}\b(parameter|argument|field|propert|keyword)|\b(parameter|argument|field|propert|keyword)[^\n]{0,256}(unknown|unrecognized|unrecognised|unsupported|unexpected|not supported|not allowed|isn't supported|isn't allowed|not permitted)|additional properties|extra inputs are not permitted)`)

// HasErrorEnvelope recognizes bounded JSON or complete SSE error events.
// It shares parsing with ErrorText, so forwarding and diagnostic probes agree
// about multiline data, malformed JSON, or request/completion echoes.
func HasErrorEnvelope(body []byte) bool {
	return HasErrorEnvelopeWithLimit(body, 64<<10)
}

func HasErrorEnvelopeWithLimit(body []byte, limit int) bool {
	if len(body) > limit {
		return false
	}
	if payloads, sse := sseErrorPayloads(body, limit); sse {
		return len(payloads) > 0
	}
	return jsonErrorEnvelope(body)
}

func jsonErrorEnvelope(body []byte) bool {
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || obj == nil {
		return false
	}
	var typ string
	_ = json.Unmarshal(obj["type"], &typ)
	e := strings.TrimSpace(string(obj["error"]))
	return e != "" && e != "null" || strings.EqualFold(typ, "error") || failedEnvelope(obj)
}

// failedEnvelope recognises the {"code":…,"msg":…,"success":false} answer that
// Zhipu-style APIs send with HTTP 200: a failure message and no completion.
func failedEnvelope(obj map[string]json.RawMessage) bool {
	var success *bool
	if json.Unmarshal(obj["success"], &success) != nil || success == nil || *success {
		return false
	}
	for _, completion := range []string{"choices", "content", "output", "candidates"} {
		if _, ok := obj[completion]; ok {
			return false
		}
	}
	_, msg := obj["msg"]
	_, message := obj["message"]
	return msg || message
}

// An event must have a blank-line terminator. Do not promote a valid JSON
// fragment in an unfinished SSE event into a complete upstream error.
func sseErrorPayloads(body []byte, limit int) ([][]byte, bool) {
	if len(body) > limit {
		return nil, true
	}
	var data []string
	var out [][]byte
	sse := false
	lines := strings.Split(string(body), "\n")
	for i, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			if i < len(lines)-1 {
				payload := []byte(strings.Join(data, "\n"))
				if jsonErrorEnvelope(payload) {
					out = append(out, payload)
				}
				data = nil
			}
			continue
		}
		if strings.HasPrefix(line, "data:") {
			sse = true
			data = append(data, strings.TrimPrefix(line[5:], " "))
		} else if strings.HasPrefix(line, "event:") || strings.HasPrefix(line, "id:") || strings.HasPrefix(line, "retry:") || strings.HasPrefix(line, ":") {
			sse = true
		}
	}
	return out, sse
}

// strictValidationEvidence is the same reading for statuses that speak about
// the account (401, 402, 403, 429). There a bare "invalid_request_error" is how
// several providers spell "this key is rejected", so only a real diagnostic —
// a named field in the text, or a validation-specific code — still counts.
func strictValidationEvidence(body []byte, text string) bool {
	return validationEvidence(body, text, true)
}

// NamesTheMistake reports whether an error body names what the request got
// wrong — a field, a parameter or a validation code. Such an answer is the
// client's mistake wherever it is sent; a bare "invalid request" may be one
// provider's own limitation.
func NamesTheMistake(body []byte) bool {
	return strictValidationEvidence(body, ErrorText(body))
}

func validationEvidence(body []byte, text string, strict bool) bool {
	if text == "" {
		return false
	}
	if requestDiagnostic.MatchString(text) {
		return true
	}
	if len(body) > 64<<10 {
		return false
	}
	if payloads, sse := sseErrorPayloads(body, 64<<10); sse {
		for _, payload := range payloads {
			if validationEvidence(payload, ErrorText(payload), strict) {
				return true
			}
		}
		return false
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil {
		return false
	}
	if raw, ok := obj["error"]; ok {
		if json.Unmarshal(raw, &obj) != nil {
			return false
		}
	}
	var code string
	_ = json.Unmarshal(obj["code"], &code)
	// Generic request types are wrappers, not concrete validation evidence.
	// Explicit credential, billing and model-route codes still pass through the
	// upstream error handling: "this model is not served here" is about the
	// upstream, and other upstreams may well serve it.
	explicitCode := false
	switch strings.ToLower(code) {
	case "invalid_api_key", "authentication_error", "insufficient_quota", "insufficient_credits",
		"model_not_found", "model_unavailable", "model_not_available":
		explicitCode = true
	}
	for _, field := range []string{"code", "type"} {
		var tag string
		_ = json.Unmarshal(obj[field], &tag)
		switch strings.ToLower(tag) {
		case "invalid_request_error", "invalid_request":
			if strict {
				continue // a rejected key is often spelled this way
			}
			if field != "type" || !explicitCode {
				return true
			}
		case "validation_error", "request_validation_error", "invalid_argument", "unknown_parameter", "unsupported_parameter", "unknown_field", "unsupported_field", "extra_forbidden":
			return true
		}
	}
	return false
}
