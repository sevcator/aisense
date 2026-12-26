package proxy

import (
	"net/http"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/upstreamerror"
)

const retiredModelRest = 15 * time.Minute

// Only an explicit HTTP 410 retirement is endpoint/model evidence. Ordinary
// name, plan and account refusals still allow another configured credential.
func retiredModel(fr *forwardResult) bool {
	if fr == nil || fr.committed || fr.localFailure || fr.status != http.StatusGone || modelAccessDenied(fr) || upstreamerror.NamesTheMistake(fr.evidence()) {
		return false
	}
	text := upstreamerror.ErrorText(fr.evidence())
	if !strings.Contains(text, "model") || strings.Contains(text, "account") || upstreamerror.AuthenticationEvidence(fr.status, text) || upstreamerror.QuotaEvidence(fr.status, text) {
		return false
	}
	for _, phrase := range []string{"end of life", "decommissioned", "no longer available", "has been retired", "is retired", "has been deprecated"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	return false
}

func (p *Proxy) restRetiredModel(up *config.Upstream, model string) {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.keyStateLocked(up)
	if state == nil {
		return
	}
	if state.retiredModels == nil {
		state.retiredModels = map[string]time.Time{}
	}
	now := time.Now()
	for model, until := range state.retiredModels {
		if !until.After(now) {
			delete(state.retiredModels, model)
		}
	}
	if len(state.retiredModels) < 512 {
		state.retiredModels[modelalias.FamilyKey(model)] = now.Add(retiredModelRest)
	}
}
