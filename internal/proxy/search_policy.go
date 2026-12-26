package proxy

import (
	"context"
	"net/http"
	"sync"
	"time"
)

type routeHistory uint8

const (
	historyWorking routeHistory = iota + 1
	historyUntested
	historyFailed
)

const (
	lastResortSearchTime     = 8 * time.Second
	lastResortAttemptTime    = 2 * time.Second
	minLastResortAttempt     = 250 * time.Millisecond
	maxAutomaticRecoveryWait = 5 * time.Second
	untestedFirstAttemptTime = 5 * time.Second
)

type searchWaitBudget struct {
	mu    sync.Mutex
	until time.Time
}

func (b *searchWaitBudget) deadline(window time.Duration) time.Time {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.until.IsZero() {
		b.until = time.Now().Add(window)
	}
	return b.until
}

type lastResortDeadlineKey struct{}
type searchCycleKey struct{}

func (p *Proxy) withLastResortBudget(r *http.Request, a *attemptSummary, visit providerVisit) (*http.Request, bool) {
	if chanceClass(visit) != 2 || a == nil {
		return r, true
	}
	if a.lastResort == nil {
		a.lastResort = &searchWaitBudget{}
	}
	deadline := a.lastResort.deadline(lastResortSearchTime)
	if time.Until(deadline) < minLastResortAttempt {
		return r, false
	}
	return r.WithContext(context.WithValue(r.Context(), lastResortDeadlineKey{}, deadline)), true
}

func automaticRecoveryFits(r *http.Request, when time.Time) bool {
	now := time.Now()
	if !when.After(now) {
		return true
	}
	if when.Sub(now) > maxAutomaticRecoveryWait {
		return false
	}
	if a := requestAttempts(r); a != nil && a.recoveryWait != nil {
		return !when.After(a.recoveryWait.deadline(maxAutomaticRecoveryWait))
	}
	return true
}

// Give the untested pool a complete pass and a bounded retry before opening
// the historical failure pool. If every promising key is resting, remaining
// eligible routes can be tried immediately instead of sleeping for minutes.
func stagedVisits(visits []providerVisit, cycle int, a *attemptSummary) []providerVisit {
	if cycle > 1 {
		return visits
	}
	ready := false
	for _, visit := range visits {
		ready = ready || chanceClass(visit) < 2 && visit.ready
	}
	if !ready {
		return visits
	}
	out := visits[:0]
	for _, visit := range visits {
		if chanceClass(visit) < 2 {
			out = append(out, visit)
		}
	}
	if len(out) != len(visits) {
		a.retryAfter(time.Now())
	}
	return out
}
