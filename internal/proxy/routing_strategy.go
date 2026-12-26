package proxy

import (
	"context"
	"sort"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/routehealth"
)

type routePair struct {
	family, upstream string
}

type successfulRoutes map[routePair]CachedUpstreamEntry

func (p *Proxy) invalidateSuccessfulRoute(up *config.Upstream, typ, model string, before time.Time, fingerprints ...string) error {
	p.cachedUpstreamMu.Lock()
	defer p.cachedUpstreamMu.Unlock()
	key := upstreamCacheKey(typ, model)
	if entry := p.cachedUpstreams[key]; entry != nil && entry.UpstreamID == up.ID && entry.Identity == up.RoutingIdentity() && (len(fingerprints) == 0 || entry.KeyFingerprint == fingerprints[0] && (entry.UpstreamModel == "" || entry.UpstreamModel == model)) {
		if entry.CachedAt.After(before) {
			// Preserve the newer in-memory success; other credentials may still
			// have old persisted evidence to invalidate.
		} else {
			delete(p.cachedUpstreams, key)
		}
	}
	return p.Cfg.ForgetCachedRoute(up, typ, model, before, fingerprints...)
}

func pairFor(model string, up *config.Upstream) routePair {
	return routePair{modelalias.FamilyKey(model), up.ID}
}

// The routing cache includes persisted successes, not only this process's last
// winner. Verify the current endpoint/auth identity and credential membership
// before treating history as evidence; health/readiness is checked separately.
func (p *Proxy) successfulRoutes(typ, model string) successfulRoutes {
	out := successfulRoutes{}
	owners := map[string]*config.Upstream{}
	for _, up := range p.Cfg.Get().Upstreams {
		if up != nil {
			owners[up.ID] = up
		}
	}
	for _, entry := range p.successfulRouteEntries(typ, model) {
		up := owners[entry.UpstreamID]
		if up == nil {
			continue
		}
		pair := pairFor(entry.Model, up)
		old, found := out[pair]
		ready := p.cachedEntryReady(up, entry)
		oldReady := found && p.cachedEntryReady(up, old)
		if !found || ready && !oldReady || ready == oldReady && entry.CachedAt.After(old.CachedAt) {
			out[pair] = entry
		}
	}
	return out
}

func (p *Proxy) cachedEntryReady(up *config.Upstream, entry CachedUpstreamEntry) bool {
	if entry.UpstreamModel == "" {
		return p.routeReady(up, entry.Model, nil, entry.KeyFingerprint)
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" || len(keys) == 0 {
		keys = []string{""}
	}
	for _, key := range keys {
		if config.KeyFingerprint(key) == entry.KeyFingerprint && p.keyReady(up, key, entry.UpstreamModel) {
			return true
		}
	}
	return false
}

// Availability is a dashboard view, not deletion of historical proof. A busy
// credential remains visible; failed or resting credentials do not.
func (p *Proxy) cachedEntryAvailable(up *config.Upstream, entry CachedUpstreamEntry) bool {
	model := entry.UpstreamModel
	if model == "" {
		model = entry.Model
	}
	if !up.ModelVisible(model) || up.HiddenInvalid {
		return false
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" || len(keys) == 0 {
		keys = []string{""}
	}
	for _, key := range keys {
		fingerprint := config.KeyFingerprint(key)
		if entry.KeyFingerprint != "" && fingerprint != entry.KeyFingerprint || up.KeyModelBlocked(key, model) {
			continue
		}
		if p.Health != nil {
			score := p.Health.KeyHitchance(up, model, fingerprint)
			if score.RestrictedKeys > 0 || score.FailedKeys > 0 {
				continue
			}
		}
		p.upstreamKeyMu.Lock()
		state, resting := p.upstreamKeys[up.ID], false
		if state != nil && state.identity == keyPoolIdentity(up) {
			now := time.Now()
			resting = state.cooldown[key].After(now) || modelCredentialRest(state, up, key, model).After(now) || rateRestFor(state, model, key).until.After(now) || state.retiredModels[rateModelKey(model, "").model].After(now)
		}
		p.upstreamKeyMu.Unlock()
		if !resting {
			return true
		}
	}
	return false
}

// Retain every verified credential and raw model; grouping by upstream is only
// a routing view and must not overwrite other working combinations.
func (p *Proxy) successfulRouteEntries(typ, model string) []CachedUpstreamEntry {
	cfg := p.Cfg.Get()
	owners := make(map[string]*config.Upstream, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		if up != nil && up.Enabled {
			owners[up.ID] = up
		}
	}
	family := modelalias.FamilyKey(model)
	out := map[string]CachedUpstreamEntry{}
	visible := map[string]bool{}
	add := func(entry CachedUpstreamEntry) {
		if entry.Type != typ || model != "" && modelalias.FamilyKey(entry.Model) != family {
			return
		}
		up := owners[entry.UpstreamID]
		if up == nil || entry.Identity != up.RoutingIdentity() {
			return
		}
		vkey := entry.UpstreamID + "\x00" + entry.Model
		ok, seen := visible[vkey]
		if !seen {
			ok = up.ModelVisible(entry.Model)
			visible[vkey] = ok
		}
		if !ok || !cachedCredentialPresent(up, entry.KeyFingerprint) {
			return
		}
		id := (config.CachedRoute{Type: entry.Type, Model: entry.Model, UpstreamModel: entry.UpstreamModel, UpstreamID: entry.UpstreamID, KeyFingerprint: entry.KeyFingerprint}).CacheKey()
		if old, found := out[id]; !found || entry.CachedAt.After(old.CachedAt) {
			out[id] = entry
		}
	}
	for _, saved := range cfg.CachedRoutes {
		add(CachedUpstreamEntry{Type: saved.Type, Model: saved.Model, UpstreamModel: saved.UpstreamModel, UpstreamID: saved.UpstreamID, Identity: saved.Identity, KeyFingerprint: saved.KeyFingerprint, CachedAt: saved.CachedAt, StartTiming: saved.StartTiming})
	}
	p.cachedUpstreamMu.RLock()
	for _, entry := range p.cachedUpstreams {
		add(*entry)
	}
	p.cachedUpstreamMu.RUnlock()
	entries := make([]CachedUpstreamEntry, 0, len(out))
	for _, entry := range out {
		entries = append(entries, entry)
	}
	return entries
}

func cachedCredentialPresent(up *config.Upstream, fingerprint string) bool {
	return config.CachedCredentialPresent(up, fingerprint)
}

// Another model's success proves an account recently answered, not that this
// model is available or equally fast. It is a cold-search tie breaker only.
func (p *Proxy) successfulAccounts(typ string) map[requestEndpoint]map[string]bool {
	accounts := map[requestEndpoint]map[string]bool{}
	for _, entry := range p.successfulRouteEntries(typ, "") {
		if entry.KeyFingerprint == "" {
			continue
		}
		endpoint := requestEndpoint{entry.UpstreamID, entry.Identity}
		if accounts[endpoint] == nil {
			accounts[endpoint] = map[string]bool{}
		}
		accounts[endpoint][entry.KeyFingerprint] = true
	}
	return accounts
}

func (p *Proxy) routeReady(up *config.Upstream, model string, boost []string, fingerprint string) bool {
	return p.routeReadyWithContext(context.Background(), up, model, boost, fingerprint)
}

func (p *Proxy) routeReadyWithContext(ctx context.Context, up *config.Upstream, model string, boost []string, fingerprint string) bool {
	if p.Health != nil && p.Health.FailureRank(up, model) > 0 {
		return false
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" || len(keys) == 0 {
		keys = []string{""}
	}
	for _, raw := range p.requestCombinedModelRoutes(ctx, up, model, boost) {
		for _, key := range keys {
			if fingerprint != "" && config.KeyFingerprint(key) != fingerprint {
				continue
			}
			if p.keyReady(up, key, raw) {
				return true
			}
		}
	}
	return false
}

// Keep requested variant preferences, then prefer verified pairs over explicit
// catalog matches, and explicit matches over speculative wildcard providers.
// Stable sorting retains health/load balancing among equivalent cached routes.
func (p *Proxy) preferSuccessfulRoutesWithContext(ctx context.Context, typ, model string, candidates []*config.Upstream, preferThinking bool, boost []string) []*config.Upstream {
	if len(candidates) < 2 {
		return candidates
	}
	known := p.successfulRoutes(typ, model)
	accounts := p.successfulAccounts(typ)
	type rank struct {
		ready, measured, cached, wildcard bool
		account                           bool
		variant, stem                     int
		latency                           time.Duration
	}
	vplan := automaticVariantPlanFromContext(ctx)
	variantOwned := vplan != nil && vplan.ownsAttempt(model)
	ranks := make(map[string]rank, len(candidates))
	for _, up := range candidates {
		entry, found := known[pairFor(model, up)]
		r := rank{ready: p.routeReadyWithContext(ctx, up, model, boost, ""), variant: len(boost), wildcard: routehealth.WildcardOnly(up, model)}
		r.cached = found && p.cachedEntryReady(up, entry)
		routes := p.requestCombinedModelRoutes(ctx, up, model, boost)
		if variantOwned {
			r.stem = modelalias.BestSpellingStemRank(routes, model)
		} else {
			r.stem = p.upstreamConfiguredStemRank(up, model)
		}
		for _, raw := range routes {
			for _, key := range upstreamCredentials(up) {
				if accounts[requestEndpoint{up.ID, up.RoutingIdentity()}][config.KeyFingerprint(key)] && p.keyReady(up, key, raw) {
					r.account = true
				}
			}
		}
		if variantOwned {
			r.variant = vplan.upstreamVariantRank(up, model)
		} else {
			r.variant = p.variantPreference(up, model, preferThinking, boost)
		}
		if p.Health != nil {
			// Only measurements of routes that can serve this exact request
			// may rank this provider; a fast unrelated model contributes nothing.
			for _, raw := range routes {
				if !p.rawRouteReady(up, raw) {
					continue
				}
				if t := p.Health.StartTiming(up, raw); t.Samples > 0 {
					r.measured, r.latency = true, t.Latency
				}
				// Rank the raw model that will actually be attempted first.
				break
			}
		}
		ranks[up.ID] = r
	}
	sort.SliceStable(candidates, func(i, j int) bool {
		a, b := ranks[candidates[i].ID], ranks[candidates[j].ID]
		if a.ready != b.ready {
			return a.ready
		}
		if a.variant != b.variant {
			return a.variant < b.variant
		}
		if !a.wildcard && !b.wildcard && a.stem != b.stem {
			return a.stem < b.stem
		}
		if a.measured != b.measured {
			return a.measured
		}
		if a.measured && a.latency != b.latency {
			return a.latency < b.latency
		}
		if a.cached != b.cached {
			return a.cached
		}
		if a.wildcard != b.wildcard {
			return !a.wildcard
		}
		if a.account != b.account {
			return a.account
		}
		return false
	})
	return candidates
}

// The successful cache identifies a credential as well as a provider. Honor
// that evidence before round-robin keys whose credit may already be spent.
// Only keys admitted by the normal readiness checks can be reordered here.
func (p *Proxy) preferSuccessfulCredential(typ, model string, up *config.Upstream, keys []string) []string {
	if len(keys) < 2 {
		return keys
	}
	proof := map[string]time.Time{}
	accounts := p.successfulAccounts(typ)[requestEndpoint{up.ID, up.RoutingIdentity()}]
	load := map[string]int{}
	p.upstreamKeyMu.Lock()
	if state := p.upstreamKeys[up.ID]; state != nil && state.identity == keyPoolIdentity(up) {
		for _, key := range keys {
			if activity := state.activity[rateModelKey(model, key)]; activity != nil {
				load[key] = activity.inFlight
			}
		}
	}
	p.upstreamKeyMu.Unlock()
	for _, entry := range p.successfulRouteEntries(typ, model) {
		if entry.UpstreamID == up.ID && entry.Identity == up.RoutingIdentity() && (entry.UpstreamModel == "" || entry.UpstreamModel == model) {
			if entry.CachedAt.After(proof[entry.KeyFingerprint]) {
				proof[entry.KeyFingerprint] = entry.CachedAt
			}
		}
	}
	sort.SliceStable(keys, func(i, j int) bool {
		a, b := !proof[config.KeyFingerprint(keys[i])].IsZero(), !proof[config.KeyFingerprint(keys[j])].IsZero()
		if a != b {
			return a
		}
		if accounts[config.KeyFingerprint(keys[i])] != accounts[config.KeyFingerprint(keys[j])] {
			return accounts[config.KeyFingerprint(keys[i])]
		}
		if load[keys[i]] != load[keys[j]] {
			return load[keys[i]] < load[keys[j]]
		}
		return proof[config.KeyFingerprint(keys[i])].After(proof[config.KeyFingerprint(keys[j])])
	})
	return keys
}

func (p *Proxy) upstreamConfiguredStemRank(up *config.Upstream, requested string) int {
	stems := modelalias.VariantSpellingStems(requested)
	if len(stems) == 0 {
		return 0
	}
	if routehealth.WildcardOnly(up, requested) {
		return len(stems) + 1
	}
	best := len(stems)
	for _, raw := range collectUnfilteredRawModels(up) {
		if upstreamModelBlocked(up, raw) {
			continue
		}
		if modelalias.Matches(raw, requested) || modelalias.FamilyKey(raw) == modelalias.FamilyKey(requested) {
			if r := modelalias.SpellingStemRank(raw, requested); r < best {
				best = r
			}
		}
	}
	return best
}

func (p *Proxy) variantPreference(up *config.Upstream, model string, preferThinking bool, boost []string) int {
	rank := len(boost)
	for _, raw := range modelalias.BoostedVariantCandidates(up.Models, up.ModelAliases, model, preferThinking, boost) {
		if upstreamModelBlocked(up, raw) {
			continue
		}
		for i, suffix := range boost {
			if i < rank && modelalias.Matches(raw, model+"-"+suffix) {
				rank = i
			}
		}
	}
	return rank
}

type tierSearchKey struct{}
type tierSearchPhase struct {
	cached bool
	routes successfulRoutes
}

func (p *Proxy) tierCachedRoutes(typ string, models []string, key *config.APIKey, body []byte) successfulRoutes {
	known, out := p.successfulRoutes(typ, ""), successfulRoutes{}
	byFamily := make(map[string]string, len(models))
	for _, model := range models {
		if allowedModel(key, model) {
			byFamily[modelalias.FamilyKey(model)] = model
		}
	}
	owners := make(map[string]*config.Upstream)
	for _, up := range p.Cfg.Get().Upstreams {
		if up != nil && up.Enabled {
			owners[up.ID] = up
		}
	}
	// Inspect only cached pairs, not every model crossed with every upstream.
	for pair, entry := range known {
		model, listed := byFamily[pair.family]
		up := owners[pair.upstream]
		if !listed || up == nil || entry.Identity != up.RoutingIdentity() {
			continue
		}
		boost := p.routingBoost(model, key, body)
		if p.routeReady(up, model, boost, entry.KeyFingerprint) {
			out[pair] = entry
		}
	}
	return out
}

// Freeze the two phases for a round: a cached failure is not immediately retried
// during catalog search, and an endpoint edited in-flight loses cache status.
func filterTierSearch(ctx context.Context, model string, candidates []*config.Upstream) []*config.Upstream {
	phase, ok := ctx.Value(tierSearchKey{}).(tierSearchPhase)
	if !ok {
		return candidates
	}
	return filterTierPhase(phase, model, candidates)
}

func filterTierPhase(phase tierSearchPhase, model string, candidates []*config.Upstream) []*config.Upstream {
	out := candidates[:0]
	for _, up := range candidates {
		entry, cached := phase.routes[pairFor(model, up)]
		cached = cached && entry.Identity == up.RoutingIdentity() && cachedCredentialPresent(up, entry.KeyFingerprint)
		if cached == phase.cached {
			out = append(out, up)
		}
	}
	return out
}

func (p *Proxy) routingBoost(model string, key *config.APIKey, body []byte) []string {
	boost := p.Cfg.Get().Models.VariantOptions().Suffixes(effortFromBody(body))
	permitted := boost[:0]
	for _, suffix := range boost {
		if allowedModel(key, model+"-"+suffix) {
			permitted = append(permitted, suffix)
		}
	}
	return permitted
}
