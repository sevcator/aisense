package proxy

import (
	"encoding/json"
	"net/http"
	"strings"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

// Learn only an explicit provider request to replace the legacy token limit.
// Generic validation errors, output already committed, and local conversion
// failures must retain their normal handling.
func completionTokensRetry(fr *forwardResult, body []byte) bool {
	if fr == nil || fr.committed || fr.localFailure || fr.status != http.StatusBadRequest {
		return false
	}
	evidence := fr.evidence()
	if len(evidence) == 0 || len(evidence) > 64<<10 {
		return false
	}
	text := strings.ToLower(upstreamerror.ErrorText(evidence))
	text = strings.NewReplacer("'", "", "\"", "", "`", "").Replace(text)
	if !strings.Contains(text, "max_completion_tokens") {
		return false
	}
	rejected := false
	for _, marker := range []string{"unsupported parameter: max_tokens", "max_tokens is not supported", "max_tokens not supported", "max_tokens is unsupported"} {
		if strings.Contains(text, marker) {
			rejected = true
			break
		}
	}
	if !rejected {
		return false
	}
	_, changed := completionTokensBody(body)
	return changed
}

// CompletionTokensCompatibilityBody lets availability probes use the same
// narrowly scoped wire correction as live inference, without learning health
// or mutating configuration. The explicit token allowance is preserved.
func CompletionTokensCompatibilityBody(status int, evidence, body []byte) ([]byte, bool) {
	if !completionTokensRetry(&forwardResult{status: status, body: evidence}, body) {
		return body, false
	}
	return completionTokensBody(body)
}

func completionTokensBody(body []byte) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body, false
	}
	limit, present := doc["max_tokens"]
	if !present || doc["messages"] == nil {
		return body, false
	}
	if _, exists := doc["max_completion_tokens"]; !exists {
		doc["max_completion_tokens"] = limit
	}
	delete(doc, "max_tokens")
	result, err := json.Marshal(doc)
	if err != nil {
		return body, false
	}
	return result, true
}

// Adapt at the wire format boundary. An Anthropic client still needs
// max_tokens during conversion; only the resulting OpenAI chat payload changes.
func (p *Proxy) prepareCompletionTokens(up *config.Upstream, typ string, body []byte) []byte {
	if typ != "openai" {
		return body
	}
	if _, required := p.completionTokensRequired.Load(tierEffortKey(up, modelFromBody(body))); !required {
		return body
	}
	fixed, _ := completionTokensBody(body)
	return fixed
}
