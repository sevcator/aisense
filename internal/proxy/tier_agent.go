package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"

	"aisense/internal/config"
)

func (p *Proxy) tierToolRouteRejected(up *config.Upstream, model string) bool {
	_, rejected := p.tierToolsRejected.Load(tierEffortKey(up, model))
	return rejected
}

// Learn only an explicit, route-scoped tool-use incompatibility. Plain-text
// summaries, auth/quota errors and validation of optional tool modes do not
// establish model quality. No probes, key deletion or prompt rewrites.
func (p *Proxy) rememberTierToolRejection(up *config.Upstream, model string, body []byte, fr *forwardResult, err error) bool {
	if err != nil || fr == nil || fr.committed || fr.status != http.StatusBadRequest && fr.status != http.StatusUnprocessableEntity {
		return false
	}
	var request struct {
		Tools []json.RawMessage `json:"tools"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.Tools) == 0 {
		return false
	}
	evidence := bytes.ToLower(fr.evidence())
	for _, field := range [][]byte{[]byte("tool_choice"), []byte("tool choice"), []byte("parallel_tool"), []byte("parallel tool"), []byte("tool type"), []byte("tool_type"), []byte("json_schema"), []byte("json schema")} {
		if bytes.Contains(evidence, field) {
			return false
		}
	}
	if !toolsUnsupportedError(evidence) {
		return false
	}
	p.tierToolsRejected.Store(tierEffortKey(up, model), true)
	return true
}
