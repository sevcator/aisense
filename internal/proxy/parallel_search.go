package proxy

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

type parallelVisitKey struct{}
type parallelProgressKey struct{}

type parallelProgress struct {
	once   sync.Once
	notify func()
}

func (p *parallelProgress) ready() { p.once.Do(p.notify) }

const largeParallelRequestBytes = 256 << 10

// The gateway already bounds accepted request bodies. Reuse the buffered text
// history across attempts instead of disabling failover at a history-size
// threshold. Large uploads overlap at most two providers. Function calls are
// executed by the client only after one response wins; server actions stay serial.
func (p *Proxy) parallelSearchLimit(r *http.Request, typ, model string, body []byte, vision *visionRoute, fuzzy bool) int {
	if r.Context().Value(parallelVisitKey{}) != nil || typ != "openai" || r.Method != http.MethodPost || !strings.HasSuffix(r.URL.Path, "/chat/completions") || vision != nil || fuzzy || isTierRequest(r) {
		return 1
	}
	cfg := p.Cfg.Get()
	limit := cfg.Routing.ParallelUpstreams
	vplan := automaticVariantPlanFromContext(r.Context())
	bodyModel := modelFromBody(body)
	if limit < 2 || (!vplan.ownsAttempt(model) && !p.isComboAttempt(bodyModel, model) && modelalias.FamilyKey(bodyModel) != modelalias.FamilyKey(model)) {
		return 1
	}
	if len(body) > largeParallelRequestBytes {
		limit = min(limit, 2)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(body, &fields) != nil {
		return 1
	}
	// Unknown provider extensions may request server-side actions. Keep them
	// on one upstream, alongside explicit built-in tools and multimodal input.
	for field := range fields {
		switch field {
		case "model", "messages", "stream", "stream_options", "max_tokens", "max_completion_tokens", "temperature", "top_p", "n", "stop", "presence_penalty", "frequency_penalty", "logit_bias", "seed", "tools", "tool_choice", "parallel_tool_calls", "reasoning_effort", "response_format", "user", "metadata":
		default:
			return 1
		}
	}
	var request struct {
		Messages []struct {
			Role    string `json:"role"`
			Content any    `json:"content"`
		} `json:"messages"`
		Tools []struct {
			Type string `json:"type"`
		} `json:"tools"`
		Modalities []string `json:"modalities"`
	}
	if json.Unmarshal(body, &request) != nil || len(request.Messages) == 0 || len(request.Modalities) > 0 {
		return 1
	}
	for _, tool := range request.Tools {
		if tool.Type != "function" {
			return 1
		}
	}
	// Tool/output schemas may define image fields without carrying an image.
	// Check actual message parts instead of searching the whole JSON body for
	// image-looking names, which disabled failover for ordinary agent requests.
	hasUserText := false
	for _, message := range request.Messages {
		if message.Content != nil {
			switch content := message.Content.(type) {
			case string:
				if message.Role == "user" && strings.TrimSpace(content) != "" {
					hasUserText = true
				}
			case []any:
				for _, item := range content {
					part, ok := item.(map[string]any)
					if !ok || part["type"] != "text" || len(part) != 2 {
						return 1
					}
					text, ok := part["text"].(string)
					if !ok {
						return 1
					}
					if message.Role == "user" && strings.TrimSpace(text) != "" {
						hasUserText = true
					}
				}
			default:
				return 1
			}
		}
	}
	if hasUserText {
		return limit
	}
	return 1
}

func (p *Proxy) parallelStartDelay(r *http.Request, up *config.Upstream, model string, boost []string) time.Duration {
	delay := time.Duration(p.Cfg.Get().Routing.ParallelDelayMS) * time.Millisecond
	maxLead := max(delay, 5*time.Second)
	for _, raw := range p.requestCombinedModelRoutes(r.Context(), up, model, boost) {
		if !p.rawRouteReady(up, raw) {
			continue
		}
		if p.Health.FailureRank(up, raw) > 0 {
			// Old successful latency protects a healthy route's lead, not an
			// endpoint currently failing. Its provider allowance is unchanged.
			break
		}
		if timing := p.keyStartTiming(r, up, raw); timing.Samples > 0 {
			// A known slow thinker gets its observed prefill time, rather
			// than paying for speculative requests on every healthy call.
			learned := max(timing.Latency, timing.RecentMax)
			delay = max(delay, learned+learned/2+250*time.Millisecond)
		}
		break
	}
	// Successful timings include large histories and outages can follow a fast
	// response. Give a primary a measured lead without withholding every backup
	// for tens of seconds. Its own startup allowance remains unchanged.
	delay = min(delay, maxLead)
	// A learned slow start must still leave time for a backup before either
	// the gateway's startup cutoff or the client's earlier deadline. This
	// changes only when another attempt may start; it never cuts the first.
	deadline, bounded := r.Context().Value(requestStartDeadlineKey{}).(time.Time)
	if clientDeadline, ok := r.Context().Deadline(); ok && (!bounded || clientDeadline.Before(deadline)) {
		deadline, bounded = clientDeadline, true
	}
	if bounded {
		delay = min(delay, max(0, time.Until(deadline)/2))
	}
	return delay
}

func forkSearchSummary(a *attemptSummary) *attemptSummary {
	return &attemptSummary{
		client: a.client, started: a.started, bytes: a.bytes,
		targetRequest:         a.targetRequest,
		unresponsiveEndpoints: maps.Clone(a.unresponsiveEndpoints), invalidEndpoints: maps.Clone(a.invalidEndpoints),
		failedCredentials: maps.Clone(a.failedCredentials), exhaustedCredentials: maps.Clone(a.exhaustedCredentials),
		familyFailures: maps.Clone(a.familyFailures), searchHistory: maps.Clone(a.searchHistory),
		lastResort: a.lastResort, recoveryWait: a.recoveryWait,
		searchedCredentials: maps.Clone(a.searchedCredentials), searchAliases: maps.Clone(a.searchAliases),
		refusedAliases: maps.Clone(a.refusedAliases), refused: maps.Clone(a.refused), namedBy: maps.Clone(a.namedBy),
	}
}

func mergeFlags[K comparable](dst *map[K]bool, src map[K]bool) {
	if len(src) == 0 {
		return
	}
	if *dst == nil {
		*dst = map[K]bool{}
	}
	for key, value := range src {
		if value {
			(*dst)[key] = true
		}
	}
}

func mergeSearchSummary(a, child *attemptSummary, endpoint requestEndpoint) {
	for id := range child.upstreams {
		if a.upstreams == nil {
			a.upstreams, a.reasons = map[string]bool{}, map[string]int{}
		}
		a.upstreams[id] = true
	}
	for reason, count := range child.reasons {
		a.reasons[reason] += count
	}
	mergeFlags(&a.unresponsiveEndpoints, child.unresponsiveEndpoints)
	mergeFlags(&a.invalidEndpoints, child.invalidEndpoints)
	mergeFlags(&a.exhaustedCredentials, child.exhaustedCredentials)
	mergeFlags(&a.searchedCredentials, child.searchedCredentials)
	mergeFlags(&a.refusedAliases, child.refusedAliases)
	mergeFlags(&a.refused, child.refused)
	mergeFlags(&a.namedBy, child.namedBy)
	if len(child.failedCredentials) > 0 && a.failedCredentials == nil {
		a.failedCredentials = map[requestCredential]int{}
	}
	for key, count := range child.failedCredentials {
		a.failedCredentials[key] = max(a.failedCredentials[key], count)
	}
	if len(child.familyFailures) > 0 && a.familyFailures == nil {
		a.familyFailures = map[requestCredential]int{}
	}
	for key, count := range child.familyFailures {
		a.familyFailures[key] = max(a.familyFailures[key], count)
	}
	if len(child.searchAliases) > 0 && a.searchAliases == nil {
		a.searchAliases = map[searchAccount]string{}
	}
	for key, raw := range child.searchAliases {
		if key.endpoint == endpoint {
			a.searchAliases[key] = raw
		}
	}
	a.retryAfter(child.retryAt)
	for wake := range child.wakeups {
		a.waitFor(wake)
	}
	if a.deferred == nil && child.deferred != nil {
		a.deferred, a.deferredBy, a.deferredModel = child.deferred, child.deferredBy, child.deferredModel
	}
}

type parallelJob struct {
	visit      providerVisit
	group      int
	variant    int
	proven     bool
	done       bool
	notBefore  time.Time
	startedAt  time.Time
	recoveries int
	blockedBy  <-chan struct{}
	waiting    bool
}

func (j parallelJob) runnable(now time.Time) bool {
	if j.done || j.notBefore.After(now) {
		return false
	}
	if j.blockedBy != nil {
		select {
		case <-j.blockedBy:
		default:
			return false
		}
	}
	return true
}

type parallelResult struct {
	index      int
	attempts   int
	tried      bool
	summary    *attemptSummary
	writer     *searchWriter
	rates      map[string]bool
	finished   time.Time
	superseded bool
}

// Each worker runs the existing provider/credential/protocol path with private
// request bookkeeping. The coordinator alone merges evidence and schedules
// new endpoints. Workers never share a writable response or summary.
func (p *Proxy) serveParallelModel(w http.ResponseWriter, r *http.Request, typ string, errFn func(http.ResponseWriter, int, string, string), key *config.APIKey, body []byte, model string, cycle int, totalAttempts *int, rates map[string]bool, summary *attemptSummary, visits []providerVisit, limit int, boost []string) (bool, bool) {
	response := &searchResponse{ctx: r.Context(), writer: w, chosen: make(chan struct{})}
	results := make(chan parallelResult, limit)
	progress := make(chan int, limit)
	jobs := make([]parallelJob, len(visits))
	group := 0
	var previousReady bool
	previousVariant := -1
	previousStem := -1
	previousClass := -1
	for i, visit := range visits {
		ready, variant := p.routeReady(visit.up, model, boost, ""), p.variantPreference(visit.up, model, true, boost)
		stem := visit.stemRank
		if visit.pinned {
			ready = true
		} else {
			stem = p.upstreamConfiguredStemRank(visit.up, model)
		}
		if i > 0 && (ready != previousReady || variant != previousVariant || stem != previousStem || chanceClass(visit) != previousClass) {
			group++
		}
		job := parallelJob{visit: visit, group: group, variant: variant, proven: (visit.stage == verifiedCredentials || visit.chance.AliveKeys > 0) && chanceClass(visit) != 2}
		if visit.pinned {
			job.blockedBy = p.credentialWaitFor(visit.up, visit.key, visit.rawModel, summary.targetRequest)
			if job.blockedBy != nil {
				job.waiting = true
				summary.waitFor(job.blockedBy)
			}
			if when, ok := p.rateRecoveryWhen(r, visit, time.Time{}); ok {
				job.notBefore, job.waiting, job.proven = when, true, true
				job.visit.recovering = true
			}
		}
		jobs[i] = job
		previousReady, previousVariant, previousStem = ready, variant, stem
		previousClass = chanceClass(visit)
	}
	active := map[int]context.CancelCauseFunc{}
	preempting := map[int]bool{}
	busy := map[string]bool{}
	skippedTrace := map[string]bool{}
	allowances := map[requestEndpoint]*providerAllowance{}
	currentGroup := 0
	nextLaunch := time.Time{}
	chosen, canceled := response.chosen, r.Context().Done()
	stop := false
	terminal := false
	tried := false
	launch := func(index int) {
		job := jobs[index]
		jobs[index].done = true
		up := p.currentUpstream(job.visit.up)
		skip := func(reason string) {
			traceKey := job.visit.up.ID + "|" + reason
			if reason == "last_resort_budget_exhausted" {
				traceKey = reason
			}
			if !skippedTrace[traceKey] {
				skippedTrace[traceKey] = true
				p.trace(r, "route.parallel_skip", map[string]any{"upstream_id": job.visit.up.ID, "reason": reason, "cycle": cycle})
			}
		}
		if up == nil || summary.endpointInvalid(up) {
			skip("endpoint_changed_or_invalid")
			return
		}
		endpoint := visitAllowanceKey(job.visit)
		allowance := allowances[endpoint]
		if summary.endpointUnresponsive(up) && (job.visit.pinned && summary.endpointFailedForAnotherModel(up, model) || !job.visit.pinned && (job.visit.pass == nil || allowance == nil || allowance.expired())) {
			skip("provider_allowance_unavailable")
			return
		}
		// Check the assigned credential stage before reserving a lane, creating
		// a budget or training the launch delay from a route that cannot run.
		child := forkSearchSummary(summary)
		planning := withCredentialVisit(r, job.visit, model)
		routes := p.requestCombinedModelRoutes(r.Context(), up, model, boost)
		permitted := routes[:0]
		for _, raw := range routes {
			if allowedModel(key, raw) && !upstreamModelBlocked(up, raw) && up.ModelKeyAvailable(raw) &&
				(exactRequestedModel(r) == "" || exactModelRoute(model, raw)) {
				permitted = append(permitted, raw)
			}
		}
		routes = p.visitRoutes(planning, up, permitted, child)
		if len(routes) == 0 {
			if job.visit.pinned {
				if wake := p.credentialWaitFor(up, job.visit.key, job.visit.rawModel, summary.targetRequest); wake != nil {
					jobs[index].done, jobs[index].blockedBy, jobs[index].waiting = false, wake, true
					mergeSearchSummary(summary, child, requestEndpoint{up.ID, up.RoutingIdentity()})
					summary.waitFor(wake)
					skip("credential_in_flight")
					return
				}
			}
			if job.visit.recovering || job.waiting && job.proven {
				if when, ok := p.rateRecoveryWhen(r, job.visit, time.Time{}); ok && when.After(time.Now()) {
					jobs[index].done, jobs[index].notBefore, jobs[index].waiting = false, when, true
					jobs[index].visit.recovering = true
					return
				}
			}
			mergeSearchSummary(summary, child, requestEndpoint{up.ID, up.RoutingIdentity()})
			skip("no_eligible_credential")
			return
		}
		var allowed bool
		planning, allowed = p.withLastResortBudget(planning, summary, job.visit)
		if !allowed {
			skip("last_resort_budget_exhausted")
			return
		}
		ctx, cancel := context.WithCancelCause(r.Context())
		if deadline, ok := planning.Context().Value(lastResortDeadlineKey{}).(time.Time); ok {
			ctx = context.WithValue(ctx, lastResortDeadlineKey{}, deadline)
		}
		ctx = context.WithValue(ctx, parallelVisitKey{}, job.visit)
		ctx = context.WithValue(ctx, parallelProgressKey{}, &parallelProgress{notify: func() {
			select {
			case progress <- index:
			default:
			}
		}})
		ctx = context.WithValue(ctx, requestAttemptsKey{}, child)
		if trace := traceFrom(r); trace != nil {
			// A fresh traceContext per parallel job, not a struct copy: copying
			// *trace would duplicate its sync.Mutex (unsafe, and flagged by go
			// vet) while still sharing the seenOnce map by reference, so
			// concurrent jobs could write that map under different locks.
			ctx = context.WithValue(ctx, traceContextKey{}, &traceContext{
				id:                  trace.id,
				started:             trace.started,
				startTimeoutSeconds: trace.startTimeoutSeconds,
			})
		}
		request := withStartRoute(r.Clone(ctx), up, model)
		if allowance != nil {
			if allowance.expired() {
				jobs[index].done = true
				cancel(nil)
				summary.retryAfter(time.Now())
				return
			}
			allowance.resume()
			request = request.WithContext(context.WithValue(request.Context(), upstreamStartKey{}, allowance.budget))
		} else {
			if len(routes) > 0 {
				request = withStartRoute(request, up, routes[0])
			}
			request = p.withUpstreamStartBudget(request, len(body))
			budget, _ := request.Context().Value(upstreamStartKey{}).(*startAllowance)
			allowances[endpoint] = &providerAllowance{budget: budget}
		}
		writer := &searchWriter{response: response, ctx: ctx, id: int64(index + 1), cancel: cancel, header: make(http.Header)}
		localRates := maps.Clone(rates)
		active[index], busy[visitBusyKey(job.visit)], jobs[index].done = cancel, true, true
		jobs[index].startedAt = time.Now()
		lead := p.parallelStartDelay(request, up, model, boost)
		nextLaunch = time.Now().Add(lead)
		startFields := map[string]any{"upstream_id": up.ID, "parallel_limit": limit, "in_flight": len(active), "cycle": cycle, "lead_ms": lead.Milliseconds(), "proven_recovery": job.proven && job.group != currentGroup}
		addHitchanceTrace(startFields, job.visit)
		p.trace(r, "route.parallel_start", startFields)
		go func() {
			attempts := 0
			checked := true // Gateway client limits are checked once by the coordinator.
			_, attempted := p.serveModel(writer, request, typ, errFn, key, body, model, cycle, &attempts, localRates, &checked, child, nil)
			results <- parallelResult{index: index, attempts: attempts, tried: attempted, summary: child, writer: writer, rates: localRates, finished: time.Now(), superseded: context.Cause(request.Context()) == errSearchSuperseded}
		}()
	}
	for {
		credentialChanged := p.credentialChanges()
		winner := response.winner.Load()
		if stop || winner != 0 || r.Context().Err() != nil {
			stop = true
			for index, cancel := range active {
				if winner != int64(index+1) || r.Context().Err() != nil {
					cause := error(errSearchSuperseded)
					if r.Context().Err() != nil {
						cause = context.Cause(r.Context())
					}
					cancel(cause)
				}
			}
		}
		pending := -1
		now := time.Now()
		nextRecovery := time.Time{}
		if !stop {
			for i, job := range jobs {
				if job.runnable(now) && job.group == currentGroup && !busy[visitBusyKey(job.visit)] {
					pending = i
					break
				}
			}
			if pending < 0 && len(active) == 0 {
				for _, job := range jobs {
					if job.runnable(now) {
						currentGroup = job.group
						break
					}
				}
				for i, job := range jobs {
					if job.runnable(now) && job.group == currentGroup {
						pending = i
						break
					}
				}
			}
			// Untested routes may hedge a slow working route of the same
			// compatible variant. Historical failures never race either pool.
			if pending < 0 && len(active) > 0 && len(active) < limit {
				working, variant := true, -1
				for index := range active {
					working = working && chanceClass(jobs[index].visit) == 0
					variant = jobs[index].variant
				}
				if working {
					for i, job := range jobs {
						if job.runnable(now) && chanceClass(job.visit) == 1 && job.variant == variant && !busy[visitBusyKey(job.visit)] {
							pending = i
							break
						}
					}
				}
			}
			for _, job := range jobs {
				if (len(active) < limit || job.waiting && job.proven) && !job.done && job.notBefore.After(now) &&
					(nextRecovery.IsZero() || job.notBefore.Before(nextRecovery)) {
					nextRecovery = job.notBefore
				}
			}
			// A key that was occupied or cooling down may become ready while
			// the cold catalog is still running. Reuse that key immediately;
			// release one speculative lane if both lanes contain cold work.
			recovered := -1
			for i, job := range jobs {
				if !job.waiting || !job.proven || !job.runnable(now) || busy[visitBusyKey(job.visit)] {
					continue
				}
				compatible := len(active) == 0
				for index := range active {
					compatible = compatible || jobs[index].variant == job.variant
				}
				if !compatible {
					continue
				}
				up := p.currentUpstream(job.visit.up)
				if up != nil && p.keyReady(up, job.visit.key, job.visit.rawModel, summary.targetRequest) && (recovered < 0 || chanceLess(job.visit, jobs[recovered].visit)) {
					recovered = i
				}
			}
			if recovered >= 0 {
				pending, nextLaunch = recovered, now
				currentGroup = jobs[recovered].group
				if len(active) >= limit && len(preempting) == 0 {
					for i := len(jobs) - 1; i >= 0; i-- {
						if cancel, running := active[i]; running && !jobs[i].proven {
							preempting[i] = true
							cancel(errSearchSuperseded)
							p.trace(r, "route.cold_search_yield", map[string]any{"upstream_id": jobs[i].visit.up.ID, "ready_upstream_id": jobs[recovered].visit.up.ID, "cycle": cycle})
							break
						}
					}
				}
			}
		}
		if len(active) == 0 && pending < 0 && nextRecovery.IsZero() {
			break
		}
		if pending >= 0 && len(active) < limit && (len(active) == 0 || !time.Now().Before(nextLaunch)) {
			if !jobs[pending].waiting || !jobs[pending].proven {
				pending = p.pendingKeyJob(jobs, jobs[pending].group, busy, pending)
			}
			pending = diverseParallelJob(jobs, active, busy, pending, time.Now())
			launch(pending)
			continue
		}
		var timer *time.Timer
		var due <-chan time.Time
		wake := nextRecovery
		if pending >= 0 && len(active) < limit {
			if wake.IsZero() || nextLaunch.Before(wake) {
				wake = nextLaunch
			}
		}
		if !wake.IsZero() {
			timer = time.NewTimer(max(0, time.Until(wake)))
			due = timer.C
		}
		watchCredentials := false
		for _, job := range jobs {
			if !job.done && job.blockedBy != nil && !job.runnable(now) {
				watchCredentials = true
				break
			}
		}
		if !watchCredentials {
			credentialChanged = nil
		}
		select {
		case result := <-results:
			cancel := active[result.index]
			cancel(nil)
			delete(active, result.index)
			delete(preempting, result.index)
			up := jobs[result.index].visit.up
			delete(busy, visitBusyKey(jobs[result.index].visit))
			endpoint := requestEndpoint{up.ID, up.RoutingIdentity()}
			allowances[visitAllowanceKey(jobs[result.index].visit)].pausedAt = result.finished
			*totalAttempts += result.attempts
			tried = tried || result.tried
			if !result.superseded {
				mergeSearchSummary(summary, result.summary, endpoint)
			}
			if !result.superseded && result.attempts > 0 && response.winner.Load() == 0 && r.Context().Err() == nil {
				if recovery, ok := p.rateRecoveryJob(r, jobs[result.index], allowances[visitAllowanceKey(jobs[result.index].visit)]); ok {
					jobs = append(jobs, recovery)
					fields := map[string]any{"upstream_id": up.ID, "model": recovery.visit.rawModel, "retry_after_ms": max(0, time.Until(recovery.notBefore).Milliseconds()), "recovery": recovery.recoveries}
					addHitchanceTrace(fields, recovery.visit)
					p.trace(r, "route.rate_recovery_scheduled", fields)
				}
			}
			if value, ok := result.rates[requestRateKey(up, model)]; ok {
				rates[requestRateKey(up, model)] = value
			}
			if response.winner.Load() == 0 && result.summary.errorStatus != 0 && result.writer.status >= 400 {
				summary.deferred = &forwardResult{status: result.writer.status, header: result.writer.header.Clone(), body: append([]byte(nil), result.writer.body.Bytes()...)}
				summary.deferredBy, summary.deferredModel = up.ID, model
				terminal, stop = true, true
			}
			if response.winner.Load() == int64(result.index+1) {
				summary.answeredBy, summary.answeredModel = up.ID, model
				summary.streamBroke = result.summary.streamBroke
			} else if response.winner.Load() == 0 && result.writer.status >= 300 && summary.deferred == nil {
				summary.deferred = &forwardResult{status: result.writer.status, header: result.writer.header.Clone(), body: append([]byte(nil), result.writer.body.Bytes()...)}
				summary.deferredBy, summary.deferredModel = up.ID, model
			}
			if trace := traceFrom(r); trace != nil {
				trace.attempts = *totalAttempts
				if response.winner.Load() == 0 || response.winner.Load() == int64(result.index+1) {
					trace.selected = up.ID
				}
			}
			nextLaunch = time.Now() // A failed attempt should never leave a search slot idle.
		case <-chosen:
			chosen = nil
		case <-canceled:
			canceled = nil
		case index := <-progress:
			if _, running := active[index]; running {
				nextLaunch = maxTime(nextLaunch, time.Now().Add(streamHoldTime+50*time.Millisecond))
			}
		case <-due:
		case <-credentialChanged:
			for i := range jobs {
				if jobs[i].done || jobs[i].blockedBy == nil {
					continue
				}
				pendingVisits := []providerVisit{jobs[i].visit}
				p.refreshKeyChances(pendingVisits)
				jobs[i].visit = pendingVisits[0]
				jobs[i].proven = chanceClass(pendingVisits[0]) == 0
			}
			nextLaunch = time.Now()
		}
		if timer != nil {
			timer.Stop()
		}
	}
	if terminal && response.winner.Load() == 0 && r.Context().Err() == nil {
		summary.answerRefusal(w)
		return true, tried
	}
	return response.winner.Load() != 0 || r.Context().Err() != nil, tried
}

// A second credential on one provider does not hedge that provider's outage
// or shared throttling. Prefer another ready endpoint within the same history
// and variant group; single-provider pools still rotate their other keys.
func diverseParallelJob(jobs []parallelJob, active map[int]context.CancelCauseFunc, busy map[string]bool, current int, now time.Time) int {
	if current < 0 || len(active) == 0 {
		return current
	}
	occupied := map[string]bool{}
	for index := range active {
		occupied[jobs[index].visit.up.RoutingIdentity()] = true
	}
	if !occupied[jobs[current].visit.up.RoutingIdentity()] {
		return current
	}
	for index, job := range jobs {
		if job.group != jobs[current].group || !job.runnable(now) || busy[visitBusyKey(job.visit)] || occupied[job.visit.up.RoutingIdentity()] {
			continue
		}
		return index
	}
	return current
}
