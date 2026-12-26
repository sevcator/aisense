package proxy

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
)

// Models that always engage in thinking (BigModel/ZhipuAI glm-5.3-flash,
// glm-5.3-flashx, and similar) reject requests without reasoning_effort
// with HTTP 400: "This model always engages in thinking and cannot be
// disabled; please use low, high, or max."
//
// aisense bridges this: once a provider has demanded reasoning_effort for a
// model, every follow-up request that omits it gets "low" injected before
// forwarding; a request that trips the error is retried once with "low"
// before the 400 reaches the client.

const defaultEffort = "low"

// effortRequiredError detects an upstream 400 indicating the model always
// requires reasoning_effort to be set.
func effortRequiredError(body []byte) bool {
	if len(body) == 0 || len(body) > 64<<10 {
		return false
	}
	lower := bytes.ToLower(body)
	if bytes.Contains(lower, []byte("thinking")) && bytes.Contains(lower, []byte("cannot be disabled")) {
		return true
	}
	if bytes.Contains(lower, []byte("reasoning_effort")) && (bytes.Contains(lower, []byte("required")) || bytes.Contains(lower, []byte("must be"))) {
		return true
	}
	return false
}

// injectReasoningEffort returns a copy of body with reasoning_effort set,
// or nil when the body is not a chat-completions payload or already carries
// an effort value.
func injectReasoningEffort(body []byte, effort string) []byte {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	if existing, _ := doc["reasoning_effort"].(string); existing != "" {
		return nil
	}
	doc["reasoning_effort"] = effort
	out, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return out
}

// effortDemandMu and effortDemand live on the Proxy struct (see proxy.go).

func (p *Proxy) markEffortDemand(model string) {
	p.effortDemandMu.Lock()
	defer p.effortDemandMu.Unlock()
	if p.effortDemand == nil {
		p.effortDemand = map[string]bool{}
	}
	p.effortDemand[model] = true
}

func (p *Proxy) effortDemanded(model string) bool {
	p.effortDemandMu.Lock()
	defer p.effortDemandMu.Unlock()
	return p.effortDemand[model]
}

// prepareEffortBody injects a default reasoning_effort for models known to
// always require thinking. Called alongside prepareReasoningBody before the
// request is forwarded.
func (p *Proxy) prepareEffortBody(model string, body []byte) []byte {
	if !p.effortDemanded(model) {
		return body
	}
	if effortFromBody(body) != "" {
		return body
	}
	if fixed := injectReasoningEffort(body, defaultEffort); fixed != nil {
		return fixed
	}
	return body
}

// retryWithDefaultEffort re-sends a request rejected for missing
// reasoning_effort with "low" injected. Returns the replacement result, or
// the originals when no retry applies.
func (p *Proxy) retryWithDefaultEffort(forward func([]byte) (*forwardResult, error), model string, body []byte, fr *forwardResult, err error) (*forwardResult, error, bool) {
	if err != nil || fr == nil || fr.committed || fr.status != http.StatusBadRequest {
		return fr, err, false
	}
	if !effortRequiredError(fr.evidence()) {
		return fr, err, false
	}
	if effortFromBody(body) != "" {
		return fr, err, false
	}
	fixed := injectReasoningEffort(body, defaultEffort)
	if fixed == nil {
		return fr, err, false
	}
	p.markEffortDemand(model)
	log.Printf("[aisense] %s: upstream requires reasoning_effort; retrying with %q", sanitizeLogField(model), defaultEffort)
	retryFr, retryErr := forward(fixed)
	if retryErr != nil || retryFr == nil || !(retryFr.committed || (retryFr.status >= 200 && retryFr.status < 300)) {
		return fr, err, true
	}
	return retryFr, retryErr, true
}
