package proxy

import (
	"context"
	"net/http"
	"sync"
	"time"

	"aisense/internal/config"
)

type startRouteKey struct{}
type requestTypeKey struct{}
type startRoute struct {
	up    *config.Upstream
	model string
}

func withStartRoute(r *http.Request, up *config.Upstream, model string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), startRouteKey{}, startRoute{up: up, model: model}))
}

// Learn per endpoint/auth identity and exact upstream model. Three useful starts
// are required to shorten small-request budgets. Measurements do not expire.
// Fresh successful starts may extend the base so a known working route is not
// killed before its observed startup. Untested routes keep the configured base.
func (p *Proxy) adaptiveStartTimeout(r *http.Request, requestBytes int64) time.Duration {
	base := p.Cfg.Get().Routing.ResponseStartTimeoutSeconds
	normal := time.Duration(responseStartSeconds(base, requestBytes)) * time.Second
	route, ok := r.Context().Value(startRouteKey{}).(startRoute)
	if ok && p.Health != nil {
		timing := p.keyStartTiming(r, route.up, route.model)
		// A short smoke test does not predict prefill/thinking latency for a
		// full coding-agent history. Keep the configured allowance for large
		// requests instead of timing out the only proven working route.
		if timing.Samples > 0 && requestBytes < int64(largeRequestBytes) {
			extra := time.Duration(max(int64(0), requestBytes)/(64<<10)) * time.Second
			floor := min(normal, 5*time.Second+extra)
			// A few fast turns must not erase recently observed slow thinking.
			// The maximum covers the last eight useful starts.
			// Failed starts never train it. One real success may add patience,
			// but shortening still needs three samples to avoid a lucky probe
			// making the only working route unusable on the next request.
			learned := max(timing.Latency, timing.RecentMax)
			allowance := learned + learned/2 + time.Second + extra
			if allowance > normal {
				normal = min(allowance, 120*time.Second)
			} else if timing.Samples >= 3 {
				normal = max(floor, allowance)
			}
		}
		proven := timing.Samples > 0
		if phase, ok := r.Context().Value(tierSearchKey{}).(tierSearchPhase); ok {
			if entry, cached := phase.routes[pairFor(route.model, route.up)]; cached && entry.Identity == route.up.RoutingIdentity() && cachedCredentialPresent(route.up, entry.KeyFingerprint) {
				proven = true
			}
		} else if requestBytes >= int64(largeRequestBytes) && !proven {
			// Named requests have no tier phase. Persisted successful routes
			// still prove prefill compatibility after the process restarts.
			typ, _ := r.Context().Value(requestTypeKey{}).(string)
			if entry, cached := p.successfulRoutes(typ, route.model)[pairFor(route.model, route.up)]; cached && entry.Identity == route.up.RoutingIdentity() {
				proven = true
			}
		}
		if requestBytes >= int64(largeRequestBytes) && proven {
			// The live best agent route was repeatedly killed at 21s for 108 KiB
			// histories despite real prior answers. Do not extrapolate its small
			// smoke-test latency onto a tool history. This remains a startup-only
			// bound; client cancellation and shared key/alias allowances still win.
			normal = 2 * normal
			if timing.Samples > 0 {
				// Real 500 KiB agent histories took ~48s to start; a fixed 54s
				// allowance provided almost no room for prefill variation. Only
				// fresh successful timing may increase this allowance, never a
				// failed attempt or a different model.
				learned := max(timing.Latency, timing.RecentMax)
				extra := time.Duration(max(int64(0), requestBytes)/(64<<10)) * time.Second
				normal = max(normal, learned+learned/2+time.Second+extra)
			}
			normal = min(normal, 120*time.Second)
		}
	}
	if cycle, _ := r.Context().Value(searchCycleKey{}).(int); cycle == 1 {
		visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit)
		if !ok {
			visit, ok = r.Context().Value(parallelVisitKey{}).(providerVisit)
		}
		if ok && visit.pinned && chanceClass(visit) == 1 {
			normal = min(normal, untestedFirstAttemptTime)
		}
	}
	if deadline, ok := r.Context().Value(lastResortDeadlineKey{}).(time.Time); ok {
		normal = min(normal, lastResortAttemptTime, max(time.Millisecond, time.Until(deadline)))
	}
	return normal
}

// One key's aliases and compatibility retries share a startup allowance.
// Selecting another key gets a fresh allowance. This is independent of the
// auto-best/auto-cheap family budget and whole-request deadline. It must
// not be a context deadline, which would truncate an answer already streaming.
type upstreamStartKey struct{}

// Queueing for a local Tor restart is not time spent answering by a provider.
// These allowances are shared across retries, and may be paused by transport.
type startAllowance struct {
	mu       sync.Mutex
	deadline time.Time
}

// Endpoint rounds share the same active provider budget. Time spent trying
// another endpoint is charged only to the whole-request startup deadline.
type providerAllowance struct {
	budget   *startAllowance
	pausedAt time.Time
}

func (a *providerAllowance) expired() bool {
	deadline, ok := allowanceDeadline(a.budget)
	now := a.pausedAt
	if now.IsZero() {
		now = time.Now()
	}
	return !ok || !now.Before(deadline)
}

func (a *providerAllowance) pause() { a.pausedAt = time.Now() }

func (a *providerAllowance) resume() {
	if !a.pausedAt.IsZero() {
		a.budget.mu.Lock()
		a.budget.deadline = a.budget.deadline.Add(time.Since(a.pausedAt))
		a.budget.mu.Unlock()
		a.pausedAt = time.Time{}
	}
}

func allowanceDeadline(value any) (time.Time, bool) {
	switch budget := value.(type) {
	case *startAllowance:
		budget.mu.Lock()
		defer budget.mu.Unlock()
		return budget.deadline, true
	case time.Time:
		return budget, true
	default:
		return time.Time{}, false
	}
}

func (p *Proxy) withUpstreamStartBudget(r *http.Request, requestBytes int) *http.Request {
	if _, ok := upstreamStartDeadline(r); ok {
		return r
	}
	allowance := p.adaptiveStartTimeout(r, int64(requestBytes))
	fields := map[string]any{"budget_ms": allowance.Milliseconds(), "request_bytes": requestBytes, "large_history": requestBytes >= largeRequestBytes}
	if route, ok := r.Context().Value(startRouteKey{}).(startRoute); ok {
		fields["upstream_id"], fields["model"] = route.up.ID, route.model
		if p.Health != nil {
			timing := p.keyStartTiming(r, route.up, route.model)
			fields["samples"], fields["learned_latency_ms"], fields["recent_max_ms"] = timing.Samples, timing.Latency.Milliseconds(), timing.RecentMax.Milliseconds()
		}
	}
	if visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit); ok && visit.pinned {
		addHitchanceTrace(fields, visit)
	} else if visit, ok := r.Context().Value(parallelVisitKey{}).(providerVisit); ok && visit.pinned {
		addHitchanceTrace(fields, visit)
	}
	p.trace(r, "attempt.start_budget", fields)
	return r.WithContext(context.WithValue(r.Context(), upstreamStartKey{}, &startAllowance{deadline: time.Now().Add(allowance)}))
}

func upstreamStartDeadline(r *http.Request) (time.Time, bool) {
	return allowanceDeadline(r.Context().Value(upstreamStartKey{}))
}

func upstreamStartExpired(r *http.Request) bool {
	deadline, ok := upstreamStartDeadline(r)
	return ok && !time.Now().Before(deadline)
}
