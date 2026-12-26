package proxy

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"sync"
	"time"

	"aisense/internal/config"
)

type targetQueueRequestKey struct{}

// A request keeps no conversation content in the queue. API keys separate
// clients; the standard user field optionally distinguishes shared-key users.
func targetQueueOwner(key *config.APIKey, body []byte) string {
	var in struct {
		User string `json:"user"`
	}
	_ = json.Unmarshal(body, &in)
	return config.KeyFingerprint(key.ID + "\x00" + key.Key + "\x00" + in.User)
}

func requestTargetQueue(r *http.Request) *targetQueueRequest {
	t, _ := r.Context().Value(targetQueueRequestKey{}).(*targetQueueRequest)
	return t
}

// All queue state is guarded by upstreamKeyMu, alongside credential leases.
// Claims disappear on admission, committed response, or cancellation.
type targetQueueRequest struct {
	p              *Proxy
	ctx            context.Context
	owner          string
	claims         map[*targetQueue]*targetWaiter
	closed         bool
	searchFinished bool
}

type targetWaiter struct {
	request  *targetQueueRequest
	model    string
	ready    chan struct{}
	notified bool
}

type targetQueue struct {
	state     *upstreamKeyPoolState
	up        *config.Upstream
	key       string
	owners    []string
	users     map[string][]*targetWaiter
	head      *targetWaiter
	lastOwner string
	changed   chan struct{}
}

func (p *Proxy) targetQueueLocked(state *upstreamKeyPoolState, up *config.Upstream, key string) *targetQueue {
	if state.targetQueues == nil {
		state.targetQueues = map[string]*targetQueue{}
	}
	q := state.targetQueues[key]
	if q == nil {
		q = &targetQueue{state: state, up: up, key: key, users: map[string][]*targetWaiter{}, changed: make(chan struct{})}
		state.targetQueues[key] = q
	}
	return q
}

func (q *targetQueue) notifyChange() {
	close(q.changed)
	q.changed = make(chan struct{})
}

func notifyTargetWaiter(w *targetWaiter) {
	if !w.notified {
		close(w.ready)
		w.notified = true
	}
}

func (q *targetQueue) join(t *targetQueueRequest, model string) *targetWaiter {
	if w := t.claims[q]; w != nil {
		// A later cycle may retry the same (upstream, key) for a different
		// raw model once the first became exhausted/resting; keep the
		// existing queue position but track the model it actually wants, or
		// advanceTargetQueueLocked would judge availability against a stale
		// target.
		w.model = model
		return w
	}
	w := &targetWaiter{request: t, model: model, ready: make(chan struct{})}
	if len(q.users[t.owner]) == 0 {
		q.owners = append(q.owners, t.owner)
	}
	q.users[t.owner] = append(q.users[t.owner], w)
	t.claims[q] = w
	return w
}

func (q *targetQueue) remove(w *targetWaiter) {
	delete(w.request.claims, q)
	if q.head == w {
		q.head = nil
	} else {
		owner := w.request.owner
		list := q.users[owner]
		for i, pending := range list {
			if pending == w {
				list = slices.Delete(list, i, i+1)
				break
			}
		}
		if len(list) > 0 {
			q.users[owner] = list
		} else {
			delete(q.users, owner)
			for i, pending := range q.owners {
				if pending == owner {
					q.owners = append(q.owners[:i], q.owners[i+1:]...)
					break
				}
			}
		}
	}
	notifyTargetWaiter(w)
	q.notifyChange()
}

func targetCredentialResting(state *upstreamKeyPoolState, up *config.Upstream, key, model string, now time.Time) bool {
	return state.cooldown[key].After(now) || modelCredentialRest(state, up, key, model).After(now) || rateRestFor(state, model, key).until.After(now) || state.retiredModels[rateModelKey(model, "").model].After(now)
}

// Pick one pending user per turn, retaining FIFO order within each user.
// No reservation survives a response if no request is waiting.
func (p *Proxy) advanceTargetQueueLocked(q *targetQueue) {
	for identity, activity := range q.state.activity {
		if identity.key == q.key && activity.inFlight > 0 {
			return
		}
	}
	for {
		if q.head == nil && len(q.owners) > 0 {
			if len(q.owners) > 1 && q.owners[0] == q.lastOwner {
				q.owners = append(q.owners[1:], q.owners[0])
			}
			owner := q.owners[0]
			q.owners[0] = ""
			q.owners = q.owners[1:]
			list := q.users[owner]
			q.head = list[0]
			list[0] = nil
			if len(list) > 1 {
				q.users[owner] = list[1:]
				q.owners = append(q.owners, owner)
			} else {
				delete(q.users, owner)
			}
		}
		if q.head == nil {
			delete(q.state.targetQueues, q.key)
			q.notifyChange()
			p.notifyCredentialChangeLocked()
			return
		}
		w := q.head
		up := p.currentUpstream(q.up)
		if w.request.closed || w.request.searchFinished || w.request.ctx.Err() != nil || !credentialAllowed(up, q.key, w.model) || targetCredentialResting(q.state, up, q.key, w.model, time.Now()) {
			q.remove(w)
			continue
		}
		if !w.notified {
			notifyTargetWaiter(w)
			p.notifyCredentialChangeLocked()
		}
		return
	}
}

func (t *targetQueueRequest) dropOtherClaimsLocked(keep *targetQueue) {
	for q, w := range t.claims {
		if q == keep {
			continue
		}
		q.remove(w)
		t.p.advanceTargetQueueLocked(q)
	}
}

func (t *targetQueueRequest) close() {
	t.p.upstreamKeyMu.Lock()
	defer t.p.upstreamKeyMu.Unlock()
	if t.closed {
		return
	}
	t.closed = true
	t.dropOtherClaimsLocked(nil)
	t.p.notifyCredentialChangeLocked()
}

// A hedge may have rejoined a busy alternate after the winner was admitted.
// Once output is committed, no alternate may reserve a turn for this request.
// Active credential leases remain held until their response bodies are closed.
func (t *targetQueueRequest) finishSearch() {
	t.p.upstreamKeyMu.Lock()
	defer t.p.upstreamKeyMu.Unlock()
	if t.closed || t.searchFinished {
		return
	}
	t.searchFinished = true
	t.dropOtherClaimsLocked(nil)
	t.p.notifyCredentialChangeLocked()
}

// Wrap only the client writer, so provisional responses from losing candidates
// cannot finish the search. This also applies when the startup timer is disabled.
type targetQueueWriter struct {
	http.ResponseWriter
	target    *targetQueueRequest
	committed sync.Once
}

func (w *targetQueueWriter) WriteHeader(status int) {
	if status >= 200 {
		w.committed.Do(w.target.finishSearch)
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *targetQueueWriter) Write(b []byte) (int, error) {
	w.committed.Do(w.target.finishSearch)
	return w.ResponseWriter.Write(b)
}

func (w *targetQueueWriter) Flush() {
	// A flush may be a keepalive before useful model output. It must not end
	// the search or drop the request's place in another target's queue.
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *targetQueueWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (p *Proxy) notifyCredentialChangeLocked() {
	if p.credentialChanged != nil {
		close(p.credentialChanged)
		p.credentialChanged = make(chan struct{})
	}
}

// Enroll only targets already busy or queued. Idle alternate keys are never
// reserved speculatively while the request is using a different target.
func (p *Proxy) targetWaitLocked(state *upstreamKeyPoolState, up *config.Upstream, key, model string, t *targetQueueRequest) <-chan struct{} {
	q := state.targetQueues[key]
	busy := credentialGateWake(state, model, key, time.Now())
	if q == nil && busy == nil {
		return nil
	}
	if t == nil {
		if busy != nil {
			return busy
		}
		if q != nil {
			return q.changed
		}
		return nil
	}
	if t.closed || t.searchFinished || t.ctx.Err() != nil || !credentialAllowed(up, key, model) || targetCredentialResting(state, up, key, model, time.Now()) {
		return nil
	}
	q = p.targetQueueLocked(state, up, key)
	w := q.join(t, model)
	p.advanceTargetQueueLocked(q)
	return w.ready
}

func (p *Proxy) targetTurnLocked(state *upstreamKeyPoolState, up *config.Upstream, key, model string, t *targetQueueRequest) (<-chan struct{}, bool) {
	q := state.targetQueues[key]
	if t == nil {
		if q != nil && (q.head != nil || len(q.owners) > 0) {
			return q.changed, false
		}
		return nil, true
	}
	if t.closed || t.searchFinished || t.ctx.Err() != nil {
		return nil, false
	}
	q = p.targetQueueLocked(state, up, key)
	w := q.join(t, model)
	p.advanceTargetQueueLocked(q)
	if q.head != w {
		return w.ready, false
	}
	if wake := credentialPhysicalWake(state, model, key, time.Now()); wake != nil {
		return wake, false
	}
	q.lastOwner = t.owner
	q.remove(w)
	t.dropOtherClaimsLocked(q)
	return nil, true
}
