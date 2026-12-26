package proxy

import (
	"aisense/internal/config"
	"aisense/internal/modelalias"
	"net/http"
	"time"
)

func (p *Proxy) observeUpstreamHealth(up *config.Upstream, r *http.Request, success bool) {
	if err := p.Cfg.ObserveUpstreamHealth(up, success); err != nil {
		p.trace(r, "health.persist_error", map[string]any{"upstream_id": up.ID})
	}
}
func keyPoolIdentity(up *config.Upstream) string { return up.BaseURL + "|" + up.RoutingIdentity() }
func (p *Proxy) keyPoolSnapshotCurrent(up *config.Upstream) bool {
	if up == nil {
		return false
	}
	if p.Cfg == nil {
		return true
	}
	for _, current := range p.Cfg.Get().Upstreams {
		if current.ID == up.ID {
			return keyPoolIdentity(current) == keyPoolIdentity(up)
		}
	}
	return false
}
func (p *Proxy) currentUpstream(snapshot *config.Upstream) *config.Upstream {
	for _, up := range p.Cfg.Get().Upstreams {
		if up.ID == snapshot.ID && up.Enabled && keyPoolIdentity(up) == keyPoolIdentity(snapshot) {
			return up
		}
	}
	return nil
}
func (p *Proxy) ResetUpstreamKeys(snapshot *config.Upstream) {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if !p.keyPoolSnapshotCurrent(snapshot) {
		return
	}
	delete(p.upstreamKeys, snapshot.ID)
}

func credentialAllowed(up *config.Upstream, key, model string) bool {
	if up == nil || upstreamModelBlocked(up, model) || up.KeyModelBlocked(key, model) {
		return false
	}
	if authMode(up) == "swap" {
		present := false
		for _, current := range up.APIKeys {
			if key == current {
				present = true
				break
			}
		}
		if !present {
			return false
		}
	} else if key != "" {
		return false
	}
	return true
}

// Distinct advertised aliases retain their own access checks. Synthetic
// punctuation/prefix guesses cannot bypass a refusal of the same model family.
// Callers hold upstreamKeyMu.
func modelCredentialRest(state *upstreamKeyPoolState, up *config.Upstream, key, model string) time.Time {
	until := state.models[modelCredential{model, key}]
	if len(state.models) == 0 {
		return until
	}
	for _, raw := range up.Models {
		if raw == model {
			return until
		}
	}
	for _, raw := range up.ModelAliases[modelalias.BaseName(model)] {
		if raw == model {
			return until
		}
	}
	family := modelalias.FamilyKey(model)
	for credential, rest := range state.models {
		if credential.key == key && modelalias.FamilyKey(credential.model) == family {
			until = maxTime(until, rest)
		}
	}
	return until
}

func (p *Proxy) keyReady(up *config.Upstream, key, model string, targets ...*targetQueueRequest) bool {
	if !credentialAllowed(up, key, model) {
		return false
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.upstreamKeys[up.ID]
	if state != nil && state.identity == keyPoolIdentity(up) {
		now := time.Now()
		if state.cooldown[key].After(now) || modelCredentialRest(state, up, key, model).After(now) {
			return false
		}
		if rateRestFor(state, model, key).until.After(now) {
			return false
		}
		if state.retiredModels[rateModelKey(model, "").model].After(now) {
			return false
		}
		ownedTurn := false
		if len(targets) > 0 && targets[0] != nil {
			if q := state.targetQueues[key]; q != nil && q.head != nil && q.head.request == targets[0] {
				ownedTurn = true
			}
		}
		if ownedTurn && credentialPhysicalWake(state, model, key, now) != nil || !ownedTurn && credentialGateBusy(state, model, key, now) {
			return false
		}
	}
	return true
}

func (p *Proxy) markModelCredentialFailure(up *config.Upstream, key, model string) {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if !p.keyPoolSnapshotCurrent(up) {
		return
	}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		state = &upstreamKeyPoolState{identity: keyPoolIdentity(up), cooldown: map[string]time.Time{}}
		p.upstreamKeys[up.ID] = state
	}
	if state.models == nil {
		state.models = map[modelCredential]time.Time{}
	}
	now := time.Now()
	for entry, until := range state.models {
		if !until.After(now) {
			delete(state.models, entry)
		}
	}
	if len(state.models) < 512 {
		state.models[modelCredential{model, key}] = now.Add(time.Minute)
	}
}

// UpstreamKeyCooldowns exposes positions and timestamps, never raw credentials.
func (p *Proxy) UpstreamKeyCooldowns(up *config.Upstream) map[int]time.Time {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	out := map[int]time.Time{}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		return out
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" {
		keys = []string{""}
	}
	for index, key := range keys {
		if until := state.cooldown[key]; until.After(time.Now()) {
			out[index] = until
		}
	}
	return out
}
func (p *Proxy) rawRouteReady(up *config.Upstream, model string) bool {
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" {
		keys = []string{""}
	}
	for _, key := range keys {
		if p.keyReady(up, key, model) {
			return true
		}
	}
	return false
}
func (p *Proxy) allCredentialsCooling(up *config.Upstream) bool {
	if up == nil {
		return false
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" {
		keys = []string{""}
	}
	if len(keys) == 0 {
		return false
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		return false
	}
	for _, key := range keys {
		if !state.cooldown[key].After(time.Now()) {
			return false
		}
	}
	return true
}

// Find the earliest permitted credential without clearing any cooldown or
// reviving removed/blocked keys. Runtime model-access rests remain respected.
func (p *Proxy) nextCredentialReady(up *config.Upstream, model string) time.Time {
	when, _ := p.nextCredentialReadiness(up, model)
	return when
}

func (p *Proxy) nextCredentialReadiness(up *config.Upstream, model string) (time.Time, bool) {
	return p.nextCredentialReadinessFor(up, model, nil)
}

func (p *Proxy) nextCredentialReadinessFor(up *config.Upstream, model string, accept func(string) bool) (time.Time, bool) {
	up = p.currentUpstream(up)
	if up == nil || upstreamModelBlocked(up, model) {
		return time.Time{}, false
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" {
		keys = []string{""}
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.upstreamKeys[up.ID]
	if state != nil && state.identity == keyPoolIdentity(up) && state.retiredModels[rateModelKey(model, "").model].After(time.Now()) {
		return time.Time{}, false
	}
	var earliest time.Time
	rateLimited := false
	for _, key := range keys {
		if up.KeyModelBlocked(key, model) || accept != nil && !accept(key) {
			continue
		}
		when := time.Now()
		rateUntil := time.Time{}
		if state != nil && state.identity == keyPoolIdentity(up) {
			if credentialGateBusy(state, model, key, time.Now()) {
				continue
			}
			when = maxTime(when, state.cooldown[key], modelCredentialRest(state, up, key, model))
			rateUntil = rateRestFor(state, model, key).until
			when = maxTime(when, rateUntil)
		}
		if earliest.IsZero() || when.Before(earliest) {
			earliest = when
			rateLimited = when.Equal(rateUntil)
		}
	}
	return earliest, rateLimited
}

func maxTime(values ...time.Time) time.Time {
	var latest time.Time
	for _, value := range values {
		if value.After(latest) {
			latest = value
		}
	}
	return latest
}
