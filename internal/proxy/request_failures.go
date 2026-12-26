package proxy

import (
	"context"
	"net/http"
	"reflect"
	"sort"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

type requestEndpoint struct {
	id, identity string
}

type requestCredential struct {
	endpoint           requestEndpoint
	model, fingerprint string
}

type searchAccount struct {
	endpoint           requestEndpoint
	model, fingerprint string
}

type requestAttemptsKey struct{}

func requestAttempts(r *http.Request) *attemptSummary {
	a, _ := r.Context().Value(requestAttemptsKey{}).(*attemptSummary)
	return a
}

// Changing the model name must not give a stalled endpoint another turn before
// the other endpoints have been searched. A new cycle can revalidate it.
func (a *attemptSummary) markEndpointUnresponsive(up *config.Upstream) {
	if a == nil || up == nil {
		return
	}
	if a.unresponsiveEndpoints == nil {
		a.unresponsiveEndpoints = map[requestEndpoint]bool{}
	}
	a.unresponsiveEndpoints[requestEndpoint{up.ID, up.RoutingIdentity()}] = true
	a.retryAfter(time.Now())
}

func (a *attemptSummary) endpointUnresponsive(up *config.Upstream) bool {
	return a != nil && up != nil && a.unresponsiveEndpoints[requestEndpoint{up.ID, up.RoutingIdentity()}]
}

func (a *attemptSummary) endpointFailedForAnotherModel(up *config.Upstream, model string) bool {
	if !a.endpointUnresponsive(up) {
		return false
	}
	endpoint := requestEndpoint{up.ID, up.RoutingIdentity()}
	for key := range a.searchedCredentials {
		if key.endpoint == endpoint && modelalias.FamilyKey(key.model) == modelalias.FamilyKey(model) {
			return false
		}
	}
	return true
}

// An HTML frontend is not recoverable by rotating credentials or repeating
// the same request. An endpoint edit gets a distinct identity and can be tried.
func (a *attemptSummary) markEndpointInvalid(up *config.Upstream) {
	if a == nil || up == nil {
		return
	}
	if a.invalidEndpoints == nil {
		a.invalidEndpoints = map[requestEndpoint]bool{}
	}
	a.invalidEndpoints[requestEndpoint{up.ID, up.RoutingIdentity()}] = true
}

func (a *attemptSummary) endpointInvalid(up *config.Upstream) bool {
	return a != nil && up != nil && a.invalidEndpoints[requestEndpoint{up.ID, up.RoutingIdentity()}]
}

func credentialAttempt(up *config.Upstream, model, key string) requestCredential {
	return requestCredential{requestEndpoint{up.ID, up.RoutingIdentity()}, model, config.KeyFingerprint(key)}
}

func (a *attemptSummary) keyFailed(up *config.Upstream, model, key string) {
	if a == nil {
		return
	}
	if a.failedCredentials == nil {
		a.failedCredentials = map[requestCredential]int{}
	}
	a.failedCredentials[credentialAttempt(up, model, key)]++
	if a.familyFailures == nil {
		a.familyFailures = map[requestCredential]int{}
	}
	identity := credentialAttempt(up, modelalias.FamilyKey(model), key)
	a.familyFailures[identity]++
}

func (a *attemptSummary) credentialRetriesExhausted(up *config.Upstream, model, key string) bool {
	return a != nil && a.familyFailures[credentialAttempt(up, modelalias.FamilyKey(model), key)] >= fallbackRoutingCycles
}

// Within a request, an old success cannot pin every retry to the same failing
// key. Try the remaining credentials before giving a failed one another turn.
func (a *attemptSummary) orderCredentials(up *config.Upstream, model string, keys []string) []string {
	if a == nil {
		return keys
	}
	ready := keys[:0]
	for _, key := range keys {
		if !a.exhaustedCredentials[credentialAttempt(up, model, key)] {
			ready = append(ready, key)
		}
	}
	keys = ready
	sort.SliceStable(keys, func(i, j int) bool {
		return a.failedCredentials[credentialAttempt(up, model, keys[i])] < a.failedCredentials[credentialAttempt(up, model, keys[j])]
	})
	return keys
}

func (a *attemptSummary) exhaustCredential(up *config.Upstream, model, key string) {
	if a == nil {
		return
	}
	if a.exhaustedCredentials == nil {
		a.exhaustedCredentials = map[requestCredential]bool{}
	}
	a.exhaustedCredentials[credentialAttempt(up, model, key)] = true
}

func (a *attemptSummary) credentialExhausted(up *config.Upstream, model, key string) bool {
	return a != nil && a.exhaustedCredentials[credentialAttempt(up, model, key)]
}

func (a *attemptSummary) markCredentialSearched(up *config.Upstream, model, key string) {
	if a == nil {
		return
	}
	if a.searchedCredentials == nil {
		a.searchedCredentials = map[requestCredential]bool{}
	}
	a.searchedCredentials[credentialAttempt(up, model, key)] = true
}

func (a *attemptSummary) credentialSearched(up *config.Upstream, model, key string) bool {
	return a != nil && a.searchedCredentials[credentialAttempt(up, model, key)]
}

func searchAccountFor(up *config.Upstream, model, key string) searchAccount {
	return searchAccount{requestEndpoint{up.ID, up.RoutingIdentity()}, model, config.KeyFingerprint(key)}
}

func (a *attemptSummary) recordSearchAlias(up *config.Upstream, requested, raw, key string) {
	if a == nil {
		return
	}
	if a.searchAliases == nil {
		a.searchAliases = map[searchAccount]string{}
	}
	a.searchAliases[searchAccountFor(up, requested, key)] = raw
}

func (a *attemptSummary) searchAliasAllowed(up *config.Upstream, requested, raw, key string) bool {
	if a == nil {
		return true
	}
	previous := a.searchAliases[searchAccountFor(up, requested, key)]
	return previous == "" || previous == raw || a.refusedAliases[credentialAttempt(up, previous, key)]
}

func (a *attemptSummary) refuseSearchAlias(up *config.Upstream, model, key string) {
	if a == nil {
		return
	}
	if a.refusedAliases == nil {
		a.refusedAliases = map[requestCredential]bool{}
	}
	a.refusedAliases[credentialAttempt(up, model, key)] = true
}

func (a *attemptSummary) waitFor(ch <-chan struct{}) {
	if a == nil || ch == nil {
		return
	}
	if a.wakeups == nil {
		a.wakeups = map[<-chan struct{}]bool{}
	}
	if len(a.wakeups) < 256 {
		a.wakeups[ch] = true
	} else if !a.wakeups[ch] {
		// A very large configured pool can exceed the subscription bound.
		// Keep bounded retry polling so an untracked release cannot be lost.
		a.retryAfter(time.Now())
	}
}

func (a *attemptSummary) retryAfter(when time.Time) {
	if a != nil && !when.IsZero() && (a.retryAt.IsZero() || when.Before(a.retryAt)) {
		a.retryAt = when
	}
}

// Each credential/model gets at most three failed network attempts even when
// the outer deadline is long. Busy leases can still wake without using attempts.
const fallbackRoutingCycles = 3

func (a *attemptSummary) nextCycle(ctx context.Context, cycle int) bool {
	_, bounded := ctx.Value(requestStartDeadlineKey{}).(time.Time)
	if !bounded && cycle >= fallbackRoutingCycles || a.retryAt.IsZero() && len(a.wakeups) == 0 {
		return false
	}
	backoff := min(5*time.Second, 250*time.Millisecond*time.Duration(1<<min(cycle-1, 5)))
	cases := []reflect.SelectCase{{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ctx.Done())}}
	delay := max(backoff, time.Until(a.retryAt))
	if a.retryAt.IsZero() && bounded {
		// Release signals resume busy credentials immediately. Also recheck
		// configuration periodically: adding a key or editing an endpoint
		// must not wait for an unrelated old stream to finish.
		delay = 5 * time.Second
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(timer.C)})
	for ch := range a.wakeups {
		cases = append(cases, reflect.SelectCase{Dir: reflect.SelectRecv, Chan: reflect.ValueOf(ch)})
	}
	chosen, _, _ := reflect.Select(cases)
	if chosen == 0 || ctx.Err() != nil {
		return false
	}
	a.unresponsiveEndpoints = nil
	a.searchedCredentials = nil
	a.searchAliases = nil
	a.retryAt = time.Time{}
	a.wakeups = nil
	return true
}
