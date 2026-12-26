package proxy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"aisense/internal/config"
)

var errProviderDeferred = errors.New("provider request deferred by local admission control")

type providerRateContextKey struct{}
type providerRateContext struct {
	up         *config.Upstream
	key, model string
	lease      bool
}

func withProviderRateContext(r *http.Request, up *config.Upstream, key, model string, lease bool) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), providerRateContextKey{}, providerRateContext{up: up, key: key, model: model, lease: lease}))
}

// Every actual send, including session repairs, checks the current provider
// window. Observing exhausted success headers closes the gate before another
// request can consume a slot that the provider already says is unavailable.
func (p *Proxy) providerHTTPDo(client *http.Client, r *http.Request) (*http.Response, error) {
	rate, ok := r.Context().Value(providerRateContextKey{}).(providerRateContext)
	if ok && p.ProviderRateReadyAt(rate.up, rate.key, rate.model).After(time.Now()) {
		return nil, errProviderDeferred
	}
	resp, err := client.Do(r)
	if err == nil && resp != nil && ok {
		p.observeProviderRateHeaders(rate.up, rate.key, rate.model, resp.Header)
	}
	return resp, err
}

// ProviderRateReadyAt lets probe schedulers honor the same reset window as
// live traffic, rather than retrying early and losing the original evidence.
func (p *Proxy) ProviderRateReadyAt(up *config.Upstream, key, model string) time.Time {
	if up == nil || p.Cfg != nil && p.currentUpstream(up) == nil {
		return time.Time{}
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if state := p.upstreamKeys[up.ID]; state != nil && state.identity == keyPoolIdentity(up) {
		return rateRestFor(state, model, key).until
	}
	return time.Time{}
}

func (p *Proxy) observeProviderRateHeaders(up *config.Upstream, key, model string, header http.Header) {
	now := time.Now()
	delay, exhausted := exhaustedRateHeaders(header, now)
	if !exhausted || up == nil || p.currentUpstream(up) == nil {
		return
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	state := p.keyStateLocked(up)
	if state == nil {
		return
	}
	identity := rateModelKey(model, key)
	if rateIsKeyWide(header, "", model) {
		identity = rateModelKey("", key)
	}
	if state.rateLimits == nil {
		state.rateLimits = map[modelCredential]rateLimitRest{}
	}
	if _, found := state.rateLimits[identity]; !found && len(state.rateLimits) >= 512 {
		state.rateOverflowUntil = maxTime(state.rateOverflowUntil, now.Add(delay))
		return
	}
	rest := state.rateLimits[identity]
	rest.until, rest.observedAt = maxTime(rest.until, now.Add(delay)), now
	rest.serialUntil = maxTime(rest.serialUntil, now.Add(5*time.Minute))
	state.rateLimits[identity] = rest
}

func (p *Proxy) acquireProbeCredential(ctx context.Context, up *config.Upstream, key, model string) (func(), error) {
	if p.currentUpstream(up) == nil {
		return func() {}, nil
	}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p.upstreamKeyMu.Lock()
		state := p.keyStateLocked(up)
		if state == nil {
			p.upstreamKeyMu.Unlock()
			return nil, errProviderDeferred
		}
		identity := rateModelKey(model, key)
		if rateRestFor(state, model, key).until.After(time.Now()) {
			p.upstreamKeyMu.Unlock()
			return nil, errProviderDeferred
		}
		wake := credentialGateWake(state, model, key, time.Now())
		if wake == nil {
			if q := state.targetQueues[key]; q != nil && (q.head != nil || len(q.owners) > 0) {
				wake = q.changed
			}
		}
		if wake != nil {
			p.upstreamKeyMu.Unlock()
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-wake:
				continue
			}
		}
		if state.activity == nil {
			state.activity = map[modelCredential]*credentialActivity{}
		}
		activity := &credentialActivity{inFlight: 1, changed: make(chan struct{})}
		state.activity[identity] = activity
		release := p.credentialReleaseLocked(state, identity, activity)
		p.upstreamKeyMu.Unlock()
		return release, nil
	}
}

type providerProbeBody struct {
	io.ReadCloser
	p          *Proxy
	up         *config.Upstream
	key, model string
	status     int
	header     http.Header
	buffer     bytes.Buffer
	release    func()
	once       sync.Once
}

func (b *providerProbeBody) Read(dst []byte) (int, error) {
	n, err := b.ReadCloser.Read(dst)
	if n > 0 && b.buffer.Len() < 64<<10 {
		b.buffer.Write(dst[:min(n, (64<<10)-b.buffer.Len())])
	}
	if err != nil {
		b.finish()
	}
	return n, err
}
func (b *providerProbeBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish()
	return err
}
func (b *providerProbeBody) finish() {
	b.once.Do(func() {
		if b.p.currentUpstream(b.up) != nil {
			fr := &forwardResult{status: b.status, header: b.header, body: b.buffer.Bytes()}
			if fr.status >= 200 && fr.status < 300 && hasLogicalErrorEnvelope(fr.body) {
				fr.status = logicalErrorStatus(fr.body)
			}
			classifyCredentialIssue(b.up, fr)
			if temporaryRateLimit(fr) {
				b.p.markCredentialFailure(b.up, b.key, b.model, fr)
			}
		}
		b.release()
	})
}
