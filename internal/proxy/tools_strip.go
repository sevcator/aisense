package proxy

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
)

// Models that do not support tool use reject requests containing "tools" with
// HTTP 400, e.g. "Tool use has not been enabled, because it is unsupported by
// nvidia/llama-3.1-nemoguard-8b-content-safety."
//
// aisense bridges this: once a model has rejected tool use, every follow-up
// request that includes tools gets them stripped before forwarding; a request
// that trips the error is retried once without tools before the 400 reaches
// the client.

func toolsUnsupportedError(body []byte) bool {
	if len(body) == 0 || len(body) > 64<<10 {
		return false
	}
	lower := bytes.ToLower(body)
	hasNeg := bytes.Contains(lower, []byte("not supported")) ||
		bytes.Contains(lower, []byte("unsupported")) ||
		bytes.Contains(lower, []byte("not enabled")) ||
		bytes.Contains(lower, []byte("not been enabled")) ||
		bytes.Contains(lower, []byte("not available")) ||
		bytes.Contains(lower, []byte("is disabled")) ||
		bytes.Contains(lower, []byte("does not support")) ||
		bytes.Contains(lower, []byte("doesn't support"))
	if !hasNeg {
		return false
	}
	if bytes.Contains(lower, []byte("tool")) {
		return true
	}
	if bytes.Contains(lower, []byte("function")) && bytes.Contains(lower, []byte("call")) {
		return true
	}
	return false
}

func stripTools(body []byte) []byte {
	var doc map[string]any
	if json.Unmarshal(body, &doc) != nil {
		return nil
	}
	if _, has := doc["tools"]; !has {
		return nil
	}
	delete(doc, "tools")
	delete(doc, "tool_choice")
	delete(doc, "parallel_tool_use")
	out, err := json.Marshal(doc)
	if err != nil {
		return nil
	}
	return out
}

func bodyHasTools(body []byte) bool {
	return bytes.Contains(body, []byte(`"tools"`))
}

// toolsRejectedMu and toolsRejected live on the Proxy struct.

func (p *Proxy) markToolsRejected(model string) {
	p.toolsRejectedMu.Lock()
	defer p.toolsRejectedMu.Unlock()
	if p.toolsRejected == nil {
		p.toolsRejected = map[string]bool{}
	}
	p.toolsRejected[model] = true
}

func (p *Proxy) toolsRejectedFor(model string) bool {
	p.toolsRejectedMu.Lock()
	defer p.toolsRejectedMu.Unlock()
	return p.toolsRejected[model]
}

func (p *Proxy) prepareToolsBody(model string, body []byte) []byte {
	if !p.toolsRejectedFor(model) {
		return body
	}
	if !bodyHasTools(body) {
		return body
	}
	if fixed := stripTools(body); fixed != nil {
		return fixed
	}
	return body
}

func (p *Proxy) retryWithoutTools(forward func([]byte) (*forwardResult, error), model string, body []byte, fr *forwardResult, err error) (*forwardResult, error, bool) {
	if err != nil || fr == nil || fr.committed || fr.status != http.StatusBadRequest {
		return fr, err, false
	}
	if !toolsUnsupportedError(fr.evidence()) {
		return fr, err, false
	}
	if !bodyHasTools(body) {
		return fr, err, false
	}
	fixed := stripTools(body)
	if fixed == nil {
		return fr, err, false
	}
	p.markToolsRejected(model)
	log.Printf("[aisense] %s: upstream does not support tool use; retrying without tools", sanitizeLogField(model))
	retryFr, retryErr := forward(fixed)
	if retryErr != nil || retryFr == nil || !(retryFr.committed || (retryFr.status >= 200 && retryFr.status < 300)) {
		return fr, err, true
	}
	return retryFr, retryErr, true
}
