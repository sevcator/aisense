package proxy

import (
	"net/http"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

func (p *Proxy) removeInvalidCredential(r *http.Request, up *config.Upstream, key string, fr *forwardResult) bool {
	if !p.Cfg.Get().Routing.RemoveInvalidKeys || authMode(up) != "swap" || key == "" || fr == nil ||
		fr.localFailure || fr.cooling || fr.committed || fr.credentialIssue != issueUnknown || r.Context().Err() != nil ||
		upstreamerror.NamesTheMistake(fr.evidence()) || !upstreamerror.InvalidCredentialEvidence(fr.status, upstreamerror.ErrorText(fr.evidence())) {
		return false
	}
	removed, err := p.Cfg.RemoveInvalidUpstreamKey(up, key)
	if err != nil {
		p.trace(r, "credential.remove_error", map[string]any{"upstream_id": up.ID})
		return false
	}
	if removed {
		p.trace(r, "credential.removed", map[string]any{"upstream_id": up.ID, "key_fingerprint": config.KeyFingerprint(key)})
	}
	return removed
}
