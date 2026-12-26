package proxy

import (
	"sync"
	"time"

	"aisense/internal/config"
)

type credentialActivity struct {
	inFlight int
	changed  chan struct{}
}

// The coordinator subscribes before examining its pending jobs, so a lease
// released between planning and select cannot lose its wakeup. Individual job
// channels still identify which credential actually became available.
func (p *Proxy) credentialChanges() <-chan struct{} {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if p.credentialChanged == nil {
		p.credentialChanged = make(chan struct{})
	}
	return p.credentialChanged
}

func (p *Proxy) credentialWaitFor(up *config.Upstream, key, model string, targets ...*targetQueueRequest) <-chan struct{} {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if up == nil || !p.keyPoolSnapshotCurrent(up) {
		return nil
	}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		return nil
	}
	if len(targets) > 0 && targets[0] != nil {
		return p.targetWaitLocked(state, up, key, model, targets[0])
	}
	return credentialGateWake(state, model, key, time.Now())
}

// Callers hold upstreamKeyMu. Activities belong to the exact pool snapshot so
// releasing an old request cannot change an edited endpoint's accounting.
func (p *Proxy) keyStateLocked(up *config.Upstream) *upstreamKeyPoolState {
	if !p.keyPoolSnapshotCurrent(up) {
		return nil
	}
	if p.upstreamKeys == nil {
		p.upstreamKeys = map[string]*upstreamKeyPoolState{}
	}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		state = &upstreamKeyPoolState{identity: keyPoolIdentity(up), cooldown: map[string]time.Time{}}
		p.upstreamKeys[up.ID] = state
	}
	return state
}

func rateRecoveryRequired(rest rateLimitRest, now time.Time) bool {
	return rest.serialUntil.After(now) || !rest.until.IsZero() && now.Sub(rest.until) <= 5*time.Minute
}

func credentialGateBusy(state *upstreamKeyPoolState, model, key string, now time.Time) bool {
	return credentialGateWake(state, model, key, now) != nil
}

func credentialGateWake(state *upstreamKeyPoolState, model, key string, now time.Time) <-chan struct{} {
	if wake := credentialPhysicalWake(state, model, key, now); wake != nil {
		return wake
	}
	if q := state.targetQueues[key]; q != nil && (q.head != nil || len(q.owners) > 0) {
		return q.changed
	}
	return nil
}

func credentialPhysicalWake(state *upstreamKeyPoolState, model, key string, now time.Time) <-chan struct{} {
	identity := rateModelKey(model, key)
	activity := state.activity[identity]
	if activity != nil && activity.inFlight > 0 {
		return activity.changed
	}
	if state.targetQueues[key] != nil {
		for credential, active := range state.activity {
			if credential.key == key && active.inFlight > 0 {
				return active.changed
			}
		}
	}
	if rateRecoveryRequired(state.rateLimits[rateModelKey("", key)], now) {
		for credential, active := range state.activity {
			if credential.key == key && active.inFlight > 0 {
				return active.changed
			}
		}
	}
	return nil
}

// One request owns a credential/model until its complete response is consumed.
// Independent keys and endpoints retain parallelism; simultaneous clients and
// probes cannot open a burst against the same credential before headers arrive.
func (p *Proxy) acquireCredential(up *config.Upstream, key, model string, targets ...*targetQueueRequest) (func(), <-chan struct{}, bool) {
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if p.Cfg != nil {
		up = p.currentUpstream(up)
	}
	if !credentialAllowed(up, key, model) {
		return nil, nil, false
	}
	state := p.keyStateLocked(up)
	if state == nil {
		return nil, nil, false
	}
	now := time.Now()
	identity := rateModelKey(model, key)
	if state.cooldown[key].After(now) || modelCredentialRest(state, up, key, model).After(now) || rateRestFor(state, model, key).until.After(now) || state.retiredModels[identity.model].After(now) {
		return nil, nil, false
	}
	var target *targetQueueRequest
	if len(targets) > 0 {
		target = targets[0]
	}
	if target != nil || state.targetQueues[key] != nil {
		if wake, admitted := p.targetTurnLocked(state, up, key, model, target); !admitted {
			return nil, wake, false
		}
	}
	if wake := credentialPhysicalWake(state, model, key, now); wake != nil {
		return nil, wake, false
	}
	if state.activity == nil {
		state.activity = map[modelCredential]*credentialActivity{}
	}
	activity := state.activity[identity]
	if activity == nil {
		activity = &credentialActivity{changed: make(chan struct{})}
		state.activity[identity] = activity
	}
	activity.inFlight++
	return p.credentialReleaseLocked(state, identity, activity), nil, true
}

func (p *Proxy) credentialReleaseLocked(state *upstreamKeyPoolState, identity modelCredential, activity *credentialActivity) func() {
	var once sync.Once
	release := func() {
		once.Do(func() {
			p.upstreamKeyMu.Lock()
			defer p.upstreamKeyMu.Unlock()
			activity.inFlight--
			close(activity.changed)
			p.notifyCredentialChangeLocked()
			if activity.inFlight == 0 {
				delete(state.activity, identity)
			} else {
				activity.changed = make(chan struct{})
			}
			if q := state.targetQueues[identity.key]; q != nil {
				p.advanceTargetQueueLocked(q)
			}
		})
	}
	return release
}

func (p *Proxy) waitForCredentialRelease(up *config.Upstream, model string, summary *attemptSummary) {
	if summary == nil || up == nil {
		return
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		return
	}
	now := time.Now()
	family := rateModelKey(model, "").model
	for key, q := range state.targetQueues {
		if q.head != nil || len(q.owners) > 0 {
			if summary.targetRequest != nil {
				summary.waitFor(p.targetWaitLocked(state, up, key, model, summary.targetRequest))
			} else {
				summary.waitFor(q.changed)
			}
		}
	}
	for identity, activity := range state.activity {
		if activity.inFlight > 0 && (summary.targetRequest != nil || identity.model == family || rateRecoveryRequired(state.rateLimits[rateModelKey("", identity.key)], now)) {
			if summary.targetRequest != nil {
				summary.waitFor(p.targetWaitLocked(state, up, identity.key, model, summary.targetRequest))
			} else {
				summary.waitFor(activity.changed)
			}
		}
	}
}
