package proxy

import (
	"context"
	"errors"
	"net/http"
	"sync"
	"time"

	"aisense/internal/config"
)

type keyResponseObservationKey struct{}

// One selected key owns one observation through protocol/parameter repairs.
// Queued Tor preparation and credential admission do not train server latency.
type keyResponseObservation struct {
	mu                             sync.Mutex
	up                             *config.Upstream
	model, fingerprint             string
	attempted, firstSent, lastSent time.Time
	paused                         time.Duration
	finished                       bool
	probe                          bool
}

func responseObservation(r *http.Request) *keyResponseObservation {
	o, _ := r.Context().Value(keyResponseObservationKey{}).(*keyResponseObservation)
	return o
}

func (o *keyResponseObservation) sent() {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	now := time.Now()
	if o.firstSent.IsZero() {
		o.firstSent = now
		o.attempted = now
	}
	o.lastSent = now
}

func (o *keyResponseObservation) pause(d time.Duration) {
	if o == nil {
		return
	}
	o.mu.Lock()
	defer o.mu.Unlock()
	if !o.firstSent.IsZero() {
		o.paused += d
	}
}

func (p *Proxy) acceptKeyResponse(o *keyResponseObservation, latency time.Duration) {
	if o == nil || latency <= 0 || p.Health == nil {
		return
	}
	o.mu.Lock()
	if o.finished || o.firstSent.IsZero() {
		o.mu.Unlock()
		return
	}
	o.finished = true
	d := max(time.Nanosecond, o.lastSent.Sub(o.firstSent)+latency-o.paused)
	o.mu.Unlock()
	if current := p.currentUpstream(o.up); current != nil {
		p.Health.RecordKeyResponse(current, o.model, o.fingerprint, o.attempted, d)
	}
}

func (p *Proxy) finishKeyResponse(r *http.Request, o *keyResponseObservation, fr *forwardResult, err error) {
	if o == nil || p.Health == nil {
		return
	}
	o.mu.Lock()
	if o.finished {
		o.mu.Unlock()
		if r.Context().Err() == nil {
			current := p.currentUpstream(o.up)
			if current == nil {
				return
			}
			if err != nil || fr != nil && (fr.invalidAnswer || !fr.committed && len(fr.body) > 0 && !responseModelMatches(fr.body, []string{o.model})) {
				p.Health.RejectKeyResponse(current, o.model, o.fingerprint, o.attempted)
			} else if fr != nil && fr.streamFailed {
				p.Health.RecordKeyResponse(current, o.model, o.fingerprint, o.attempted, 0)
			}
		}
		return
	}
	if o.firstSent.IsZero() {
		o.mu.Unlock()
		return
	}
	o.finished = true
	o.mu.Unlock()
	// Caller cancellation, the whole-search deadline and losing a speculative
	// race do not establish that this key exceeded its own startup allowance.
	if r.Context().Err() != nil && !(o.probe && (errors.Is(r.Context().Err(), context.DeadlineExceeded) || isSpeculativeVariantTimeout(r.Context()))) {
		return
	}
	if fr != nil && fr.cooling {
		return
	}
	current := p.currentUpstream(o.up)
	if current == nil {
		return
	}
	if err != nil || fr != nil && (fr.status < 200 || fr.status >= 300 || fr.invalidAnswer || fr.streamFailed) {
		p.Health.RecordKeyResponse(current, o.model, o.fingerprint, o.attempted, 0)
	}
}
