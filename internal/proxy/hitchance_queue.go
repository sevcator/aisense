package proxy

import (
	"context"
	"net/http"
	"sort"
	"strconv"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/routehealth"
)

// The queue contains credentials, not whole endpoint pools. One key's failures
// or latency cannot pin the next key to that endpoint's old timer.
func (p *Proxy) providerVisits(typ, model string, candidates []*config.Upstream, boost []string, summary *attemptSummary) []providerVisit {
	return p.providerVisitsWithContext(context.Background(), typ, model, candidates, boost, summary)
}

func (p *Proxy) providerVisitsWithContext(ctx context.Context, typ, model string, candidates []*config.Upstream, boost []string, summary *attemptSummary) []providerVisit {
	if summary != nil {
		if summary.searchHistory == nil {
			summary.searchHistory = map[requestCredential]routeHistory{}
		}
		if summary.lastResort == nil {
			summary.lastResort = &searchWaitBudget{}
		}
		if summary.recoveryWait == nil {
			summary.recoveryWait = &searchWaitBudget{}
		}
	}
	proofs := map[requestCredential]bool{}
	for _, entry := range p.successfulRouteEntries(typ, model) {
		proofs[requestCredential{requestEndpoint{entry.UpstreamID, entry.Identity}, entry.UpstreamModel, entry.KeyFingerprint}] = true
	}
	accounts := p.successfulAccounts(typ)
	vplan := automaticVariantPlanFromContext(ctx)
	variantOwned := vplan != nil && vplan.ownsAttempt(model)
	strictVariant := variantOwned || p.Cfg.Get().Models.FastMode || len(boost) > 0 || len(modelalias.ForcedCandidates(model)) > 0
	type ranked struct {
		visit                                   providerVisit
		ready, proof, measured, account, failed bool
		legacyLatency                           time.Duration
		variant, stem, round, endpoint          int
	}
	var rows []ranked
	for endpointIndex, up := range candidates {
		routes := p.requestCombinedModelRoutes(ctx, up, model, boost)
		configuredStem := p.upstreamConfiguredStemRank(up, model)
		stats := map[string]map[string]routehealth.Hitchance{}
		legacy := map[string]routehealth.StartTiming{}
		healthy := map[string]bool{}
		endpoint := requestEndpoint{up.ID, up.RoutingIdentity()}
		for _, raw := range routes {
			if p.Health != nil {
				stats[raw] = p.Health.KeyHitchances(up, raw)
				legacy[raw] = p.Health.StartTiming(up, raw)
				healthy[raw] = p.Health.FailureRank(up, raw) == 0
			}
		}
		for keyIndex, key := range upstreamCredentials(up) {
			fingerprint := config.KeyFingerprint(key)
			visit := providerVisit{up: up, pinned: true, key: key, fingerprint: fingerprint, keyIndex: keyIndex, proofs: proofs, pass: &credentialPass{selected: map[string]string{}}}
			varRank := p.variantPreference(up, model, true, boost)
			if variantOwned {
				varRank = vplan.upstreamVariantRank(up, model)
			}
			rank := ranked{visit: visit, variant: varRank, round: keyIndex, endpoint: endpointIndex}
			rank.visit.variantRank = rank.variant
			ordered := orderKeyModelRoutes(routes, model, func(raw string) routehealth.Hitchance { return stats[raw][fingerprint] })
			for _, raw := range ordered {
				if !credentialAllowed(up, key, raw) || summary.credentialExhausted(up, raw, key) || summary.credentialRetriesExhausted(up, raw, key) {
					continue
				}
				var target *targetQueueRequest
				if summary != nil {
					target = summary.targetRequest
				}
				ready := p.keyReady(up, key, raw, target)
				rank.ready = ready
				rank.visit.chance = stats[raw][fingerprint]
				rank.visit.rawModel = raw
				if variantOwned {
					rank.stem = modelalias.SpellingStemRank(raw, model)
				} else {
					rank.stem = configuredStem
				}
				rank.visit.stemRank = rank.stem
				rank.failed = summary != nil && summary.failedCredentials[credentialAttempt(up, raw, key)] > 0
				if p.Health != nil {
					proof := proofs[requestCredential{endpoint, raw, fingerprint}] || proofs[requestCredential{endpoint, "", fingerprint}] || proofs[requestCredential{endpoint, "", ""}]
					rank.proof = proof
					timing := legacy[raw]
					rank.measured = (rank.proof || keyIndex == 0) && timing.Samples > 0 && healthy[raw]
					rank.legacyLatency = timing.Latency
				}
				rank.visit.stage = allCredentials
				if rank.proof || rank.visit.chance.SuccessfulSamples > 0 {
					rank.visit.stage = verifiedCredentials
				}
				identity := credentialAttempt(up, raw, key)
				history := routeHistory(chanceClass(rank.visit) + 1)
				if summary != nil {
					if initial := summary.searchHistory[identity]; initial != 0 && history != historyWorking {
						history = initial
					}
					summary.searchHistory[identity] = history
				}
				rank.visit.history = history
				break
			}
			if rank.visit.rawModel == "" {
				continue
			}
			rank.account = accounts[endpoint][fingerprint]
			rows = append(rows, rank)
		}
	}
	sort.SliceStable(rows, func(i, j int) bool {
		a, b := rows[i], rows[j]
		if strictVariant && a.variant != b.variant {
			return a.variant < b.variant
		}
		ca, cb := chanceClass(a.visit), chanceClass(b.visit)
		if ca != cb {
			return ca < cb
		}
		if a.variant != b.variant {
			return a.variant < b.variant
		}
		if a.stem != b.stem {
			return a.stem < b.stem
		}
		if a.ready != b.ready {
			return a.ready
		}
		if ca == 0 {
			if a.failed != b.failed {
				return !a.failed
			}
			if keyChancePercent(a.visit) != keyChancePercent(b.visit) {
				return keyChancePercent(a.visit) > keyChancePercent(b.visit)
			}
			if a.visit.chance.AverageMS != nil && b.visit.chance.AverageMS != nil && *a.visit.chance.AverageMS != *b.visit.chance.AverageMS {
				return *a.visit.chance.AverageMS < *b.visit.chance.AverageMS
			}
		}
		if ca == 1 {
			if a.proof != b.proof {
				return a.proof
			}
			if a.measured != b.measured {
				return a.measured
			}
			if a.measured && a.legacyLatency != b.legacyLatency {
				return a.legacyLatency < b.legacyLatency
			}
			if a.account != b.account {
				return a.account
			}
			if a.round != b.round {
				return a.round < b.round
			}
		}
		if ca == 2 {
			if !a.visit.chance.LastAttemptAt.Equal(b.visit.chance.LastAttemptAt) {
				return a.visit.chance.LastAttemptAt.Before(b.visit.chance.LastAttemptAt)
			}
			if a.round != b.round {
				return a.round < b.round
			}
		}
		return a.endpoint < b.endpoint
	})
	out := make([]providerVisit, 0, len(rows))
	for _, row := range rows {
		row.visit.ready = row.ready
		out = append(out, row.visit)
	}
	return out
}

// Preserve requested variant/thinking classes and forced routes while choosing
// equivalent raw aliases using the selected key's own measurements.
func orderKeyModelRoutes(routes []string, requested string, score func(string) routehealth.Hitchance) []string {
	if len(routes) < 2 || len(modelalias.ForcedCandidates(requested)) > 0 {
		return routes
	}
	out := append([]string(nil), routes...)
	groups := map[string][]int{}
	for i, raw := range routes {
		group := modelalias.FamilyKey(raw) + "|" + strconv.Itoa(modelalias.SpellingStemRank(raw, requested))
		if modelalias.IsThinking(raw) {
			group += "|thinking"
		}
		groups[group] = append(groups[group], i)
	}
	for _, indexes := range groups {
		if len(indexes) < 2 {
			continue
		}
		values := make([]providerVisit, 0, len(indexes))
		for _, i := range indexes {
			values = append(values, providerVisit{rawModel: routes[i], chance: score(routes[i])})
		}
		sort.SliceStable(values, func(i, j int) bool {
			a, b := chanceClass(values[i]) == 0, chanceClass(values[j]) == 0
			if a != b {
				return a
			}
			// Unknown synthetic spellings do not bypass a refusal/cooldown or
			// manufacture another alias retry after an ordinary server error.
			return a && chanceLess(values[i], values[j])
		})
		for i, position := range indexes {
			out[position] = values[i].rawModel
		}
	}
	return out
}

func chanceClass(v providerVisit) int {
	if v.stage == verifiedCredentials || v.chance.SuccessfulSamples > 0 || v.chance.Percent != nil && *v.chance.Percent > 0 {
		return 0
	}
	if v.history != 0 {
		return int(v.history) - 1
	}
	if v.chance.Percent == nil {
		return 1
	}
	if *v.chance.Percent > 0 {
		return 0
	}
	return 2
}

func keyChancePercent(v providerVisit) float64 {
	if v.chance.Percent == nil {
		return 0
	}
	return *v.chance.Percent
}

func addHitchanceTrace(fields map[string]any, visit providerVisit) {
	if !visit.pinned {
		return
	}
	fields["key_index"] = visit.keyIndex
	fields["route_stage"] = []string{"working", "untested", "last_resort"}[chanceClass(visit)]
	if visit.chance.Percent != nil {
		fields["hitchance_percent"] = *visit.chance.Percent
	}
	if visit.chance.AverageMS != nil {
		fields["key_average_ms"] = *visit.chance.AverageMS
	}
}

func chanceLess(a, b providerVisit) bool {
	ca, cb := chanceClass(a), chanceClass(b)
	if ca != cb {
		return ca < cb
	}
	if a.ready != b.ready {
		return a.ready
	}
	if ca == 0 {
		if keyChancePercent(a) != keyChancePercent(b) {
			return keyChancePercent(a) > keyChancePercent(b)
		}
		if a.chance.AverageMS != nil && b.chance.AverageMS != nil && *a.chance.AverageMS != *b.chance.AverageMS {
			return *a.chance.AverageMS < *b.chance.AverageMS
		}
	}
	if ca == 2 && a.recovering != b.recovering {
		return a.recovering
	}
	return ca == 2 && !a.chance.LastAttemptAt.Equal(b.chance.LastAttemptAt) && a.chance.LastAttemptAt.Before(b.chance.LastAttemptAt)
}

// Refresh only already-planned keys. Concurrent failures can change the next
// endpoint without rescanning or rotating the complete model catalog.
func (p *Proxy) refreshKeyChances(visits []providerVisit) {
	if p.Health == nil {
		return
	}
	cache := map[string]map[string]routehealth.Hitchance{}
	for i := range visits {
		v := &visits[i]
		if !v.pinned || v.rawModel == "" {
			continue
		}
		v.ready = p.keyReady(v.up, v.key, v.rawModel)
		id := v.up.ID + "\x00" + v.up.RoutingIdentity() + "\x00" + v.rawModel
		values, ok := cache[id]
		if !ok {
			values = p.Health.KeyHitchances(v.up, v.rawModel)
			cache[id] = values
		}
		v.chance = values[v.fingerprint]
	}
}

func (p *Proxy) rerankRemainingKeys(visits []providerVisit) {
	if len(visits) < 2 || !visits[0].pinned {
		return
	}
	end := 1
	for end < len(visits) && visits[end].pinned && visits[end].variantRank == visits[0].variantRank && visits[end].stemRank == visits[0].stemRank {
		end++
	}
	p.refreshKeyChances(visits[:end])
	sort.SliceStable(visits[:end], func(i, j int) bool { return chanceLess(visits[i], visits[j]) })
}

func (p *Proxy) pendingKeyJob(jobs []parallelJob, group int, busy map[string]bool, current int) int {
	if current < 0 || !jobs[current].visit.pinned {
		return current
	}
	var visits []providerVisit
	var indexes []int
	for i, job := range jobs {
		if job.runnable(time.Now()) && job.group == group && job.visit.pinned && !busy[visitBusyKey(job.visit)] {
			visits = append(visits, job.visit)
			indexes = append(indexes, i)
		}
	}
	p.refreshKeyChances(visits)
	for i, v := range visits {
		jobs[indexes[i]].visit.chance = v.chance
		jobs[indexes[i]].visit.ready = v.ready
		if chanceLess(v, jobs[current].visit) {
			current = indexes[i]
		}
	}
	return current
}

func visitAllowanceKey(v providerVisit) requestEndpoint {
	identity := v.up.RoutingIdentity()
	if v.pinned {
		identity += "\x00key:" + v.fingerprint
	}
	return requestEndpoint{v.up.ID, identity}
}

func visitBusyKey(v providerVisit) string {
	identity := v.up.RoutingIdentity()
	if v.pinned {
		identity += "\x00key:" + v.fingerprint
	}
	return identity
}

func (p *Proxy) keyStartTiming(r *http.Request, up *config.Upstream, model string) routehealth.StartTiming {
	visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit)
	if !ok {
		visit, ok = r.Context().Value(parallelVisitKey{}).(providerVisit)
	}
	if ok && visit.pinned {
		s := p.Health.KeyHitchance(up, model, visit.fingerprint)
		if s.Percent != nil {
			if s.AverageMS != nil && (s.AliveKeys > 0 || visit.recovering && s.Samples > 0) {
				return routehealth.StartTiming{Latency: time.Duration(*s.AverageMS * float64(time.Millisecond)), RecentMax: time.Duration(s.RecentMaxMS * float64(time.Millisecond)), Samples: s.Samples}
			}
			return routehealth.StartTiming{}
		}
		if len(upstreamCredentials(up)) > 1 {
			return routehealth.StartTiming{}
		}
	}
	return p.Health.StartTiming(up, model)
}
