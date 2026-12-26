package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func queueTestRequest(t *testing.T, p *Proxy, owner string) (*targetQueueRequest, context.CancelFunc) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	request := &targetQueueRequest{p: p, ctx: ctx, owner: owner, claims: map[*targetQueue]*targetWaiter{}}
	stop := context.AfterFunc(ctx, request.close)
	t.Cleanup(func() { cancel(); stop(); request.close() })
	return request, cancel
}

func queueFixture(t *testing.T) (*Proxy, *config.Upstream) {
	t.Helper()
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "swap", BaseURL: "https://fixture.invalid", APIKeys: []string{"one", "two"}, Models: []string{"m", "n"}}
	p := protocolGateway(t, up)
	return p, p.Cfg.Get().Upstreams[0]
}

func awaitQueueCondition(t *testing.T, condition func() bool) {
	t.Helper()
	until := time.Now().Add(2 * time.Second)
	for !condition() {
		if time.Now().After(until) {
			t.Fatal("queue condition did not become ready")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestTargetQueueRotatesUsersAndKeepsEachUsersFIFO(t *testing.T) {
	p, up := queueFixture(t)
	newRequest := func(owner string) *targetQueueRequest { r, _ := queueTestRequest(t, p, owner); return r }
	a1, a2, a3, b1, b2, c1 := newRequest("a"), newRequest("a"), newRequest("a"), newRequest("b"), newRequest("b"), newRequest("c")
	release, _, ok := p.acquireCredential(up, "one", "m", a1)
	if !ok {
		t.Fatal("first user was not admitted")
	}
	defer release()
	for _, r := range []*targetQueueRequest{a2, a3, b1, b2, c1} {
		if free, wake, ok := p.acquireCredential(up, "one", "m", r); ok || free != nil || wake == nil {
			t.Fatal("a queued request bypassed the active user")
		}
	}
	release()
	for _, r := range []*targetQueueRequest{b1, c1, a2, b2, a3} {
		free, wake, ok := p.acquireCredential(up, "one", "m", r)
		if !ok || free == nil {
			t.Fatalf("expected next owner %s, admitted=%v wake=%v", r.owner, ok, wake != nil)
		}
		free()
	}
	p.upstreamKeyMu.Lock()
	remaining := len(p.upstreamKeys[up.ID].targetQueues)
	p.upstreamKeyMu.Unlock()
	if remaining != 0 {
		t.Fatal("idle users left a target reserved")
	}
}

func TestTargetQueueCancellationCannotBlockFollowingUser(t *testing.T) {
	p, up := queueFixture(t)
	a, _ := queueTestRequest(t, p, "a")
	b, cancelB := queueTestRequest(t, p, "b")
	c, _ := queueTestRequest(t, p, "c")
	release, _, ok := p.acquireCredential(up, "one", "m", a)
	if !ok {
		t.Fatal("initial admission")
	}
	defer release()
	p.acquireCredential(up, "one", "m", b)
	p.acquireCredential(up, "one", "m", c)
	release() // B owns the next turn, but disconnects before sending.
	cancelB()
	awaitQueueCondition(t, func() bool {
		p.upstreamKeyMu.Lock()
		defer p.upstreamKeyMu.Unlock()
		q := p.upstreamKeys[up.ID].targetQueues["one"]
		return q != nil && q.head != nil && q.head.request == c
	})
	free, _, ok := p.acquireCredential(up, "one", "m", c)
	if !ok {
		t.Fatal("cancelled head blocked another user")
	}
	free()
}

func TestTargetQueueUsesOneKeyAcrossModelsAndKeepsOtherKeysParallel(t *testing.T) {
	p, up := queueFixture(t)
	a, _ := queueTestRequest(t, p, "a")
	b, _ := queueTestRequest(t, p, "b")
	c, _ := queueTestRequest(t, p, "c")
	release, _, ok := p.acquireCredential(up, "one", "m", a)
	if !ok {
		t.Fatal("initial admission")
	}
	defer release()
	if free, _, ok := p.acquireCredential(up, "one", "n", b); ok {
		free()
		t.Fatal("same key opened overlapping model requests")
	}
	other, _, ok := p.acquireCredential(up, "two", "m", c)
	if !ok {
		t.Fatal("another key was serialized behind this key")
	}
	other()
	release()
	free, _, ok := p.acquireCredential(up, "one", "n", b)
	if !ok {
		t.Fatal("different model did not get its turn")
	}
	free()
	// Without a queue ticket the existing per-model admission policy remains.
	one, _, ok := p.acquireCredential(up, "one", "m")
	if !ok {
		t.Fatal("legacy admission")
	}
	defer one()
	two, _, ok := p.acquireCredential(up, "one", "n")
	if !ok {
		t.Fatal("disabled queue changed legacy parallelism")
	}
	two()
}

func TestTargetQueueAlternateAdmissionDropsUnusedClaims(t *testing.T) {
	p, up := queueFixture(t)
	a, _ := queueTestRequest(t, p, "a")
	b, _ := queueTestRequest(t, p, "b")
	c, _ := queueTestRequest(t, p, "c")
	release, _, ok := p.acquireCredential(up, "one", "m", a)
	if !ok {
		t.Fatal("initial admission")
	}
	defer release()
	p.acquireCredential(up, "one", "m", b)
	p.acquireCredential(up, "one", "m", c)
	release()
	other, _, ok := p.acquireCredential(up, "two", "m", b)
	if !ok {
		t.Fatal("idle alternate key was not usable")
	}
	defer other()
	free, _, ok := p.acquireCredential(up, "one", "m", c)
	if !ok {
		t.Fatal("unused claim on original target blocked another user")
	}
	free()
}

func TestTargetQueueProbesWaitBehindPendingLiveUsers(t *testing.T) {
	p, up := queueFixture(t)
	a, _ := queueTestRequest(t, p, "a")
	b, _ := queueTestRequest(t, p, "b")
	release, _, ok := p.acquireCredential(up, "one", "m", a)
	if !ok {
		t.Fatal("initial admission")
	}
	defer release()
	p.acquireCredential(up, "one", "m", b)
	release()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	admitted := make(chan func(), 1)
	go func() {
		free, err := p.acquireProbeCredential(ctx, up, "one", "m")
		if err == nil {
			admitted <- free
		}
	}()
	select {
	case free := <-admitted:
		free()
		t.Fatal("probe skipped a waiting live user")
	case <-time.After(30 * time.Millisecond):
	}
	free, _, ok := p.acquireCredential(up, "one", "m", b)
	if !ok {
		t.Fatal("live user lost its next turn")
	}
	free()
	select {
	case releaseProbe := <-admitted:
		releaseProbe()
	case <-ctx.Done():
		t.Fatal("probe did not resume after live queue drained")
	}
}

func TestTargetQueueEditedEndpointDoesNotInheritReservations(t *testing.T) {
	p, up := queueFixture(t)
	a, _ := queueTestRequest(t, p, "a")
	b, _ := queueTestRequest(t, p, "b")
	c, _ := queueTestRequest(t, p, "c")
	oldRelease, _, ok := p.acquireCredential(up, "one", "m", a)
	if !ok {
		t.Fatal("initial admission")
	}
	defer oldRelease()
	p.acquireCredential(up, "one", "m", b)
	if err := p.Cfg.Update(func(cfg *config.Config) error { cfg.Upstreams[0].BaseURL = "https://edited.invalid"; return nil }); err != nil {
		t.Fatal(err)
	}
	current := p.Cfg.Get().Upstreams[0]
	newRelease, _, ok := p.acquireCredential(current, "one", "m", c)
	if !ok {
		t.Fatal("new endpoint inherited old reservations")
	}
	defer newRelease()
	b.close()
	oldRelease()
	if free, _, ok := p.acquireCredential(current, "one", "m"); ok {
		free()
		t.Fatal("old endpoint cleanup released the new endpoint's lease")
	}
}

func TestTargetQueueOwnerSeparatesAuthenticatedAndSharedKeyUsers(t *testing.T) {
	a := &config.APIKey{ID: "a", Key: "secret-a"}
	b := &config.APIKey{ID: "b", Key: "secret-b"}
	if targetQueueOwner(a, []byte(`{"user":"u1"}`)) == targetQueueOwner(b, []byte(`{"user":"u1"}`)) || targetQueueOwner(a, []byte(`{"user":"u1"}`)) == targetQueueOwner(a, []byte(`{"user":"u2"}`)) {
		t.Fatal("different users shared one turn identity")
	}
	if targetQueueOwner(a, []byte(`{"user":"u1","messages":["first"]}`)) != targetQueueOwner(a, []byte(`{"user":"u1","messages":["next"]}`)) {
		t.Fatal("a returning user changed queue identity")
	}
}

func TestTargetQueueServesConcurrentUsersWithoutMixingRequests(t *testing.T) {
	entered := make(chan string, 8)
	proceed := make(chan struct{}, 8)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			User string `json:"user"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		entered <- body.User
		select {
		case <-proceed:
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, "reply for "+body.User)
	}))
	defer api.Close()
	defer close(proceed)
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"one"}, Models: []string{"m"}})
	if err := p.Cfg.Update(func(cfg *config.Config) error {
		cfg.Routing.QueueTargetRequests = true
		cfg.Routing.ParallelUpstreams = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	type result struct {
		user string
		code int
		body string
	}
	results := make(chan result, 4)
	start := func(user string) {
		go func() {
			w := protocolRequest(p, "openai", fmt.Sprintf(`{"model":"m","user":%q,"messages":[{"role":"user","content":%q}]}`, user, user))
			results <- result{user, w.Code, w.Body.String()}
		}()
	}
	start("a")
	select {
	case got := <-entered:
		if got != "a" {
			t.Fatal(got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("initial request did not start")
	}
	for index, user := range []string{"a", "b", "c"} {
		start(user)
		want := index + 1
		awaitQueueCondition(t, func() bool {
			p.upstreamKeyMu.Lock()
			defer p.upstreamKeyMu.Unlock()
			state := p.upstreamKeys["up"]
			if state == nil {
				return false
			}
			q := state.targetQueues["one"]
			if q == nil {
				return false
			}
			n := 0
			for _, list := range q.users {
				n += len(list)
			}
			return n == want
		})
	}
	for _, want := range []string{"b", "c", "a"} {
		proceed <- struct{}{}
		select {
		case got := <-entered:
			if got != want {
				t.Fatalf("wanted user %s, got %s", want, got)
			}
		case <-time.After(3 * time.Second):
			t.Fatal("queued user did not start")
		}
	}
	proceed <- struct{}{}
	for i := 0; i < 4; i++ {
		select {
		case got := <-results:
			if got.code != 200 || !strings.Contains(got.body, "reply for "+got.user) {
				t.Fatal("request body or response crossed users")
			}
		case <-time.After(4 * time.Second):
			t.Fatal("request did not finish")
		}
	}
	// A human takes no slot while thinking about their next message.
	if len(p.upstreamKeys["up"].targetQueues) != 0 {
		t.Fatal("completed conversations retained queue reservations")
	}
}

func TestTargetQueueCancelledStreamReleasesTargetToWaitingUser(t *testing.T) {
	entered := make(chan string, 2)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct {
			User string `json:"user"`
		}
		json.NewDecoder(r.Body).Decode(&body)
		entered <- body.User
		if body.User == "a" {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", strings.Repeat("thinking ", 30))
			w.(http.Flusher).Flush()
			<-r.Context().Done()
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"choices":[{"message":{"content":"reply for b"}}]}`)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"one"}, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.QueueTargetRequests = true; return nil }); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	finishedA := make(chan struct{})
	go func() {
		defer close(finishedA)
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","user":"a","stream":true,"messages":[{"role":"user","content":"a"}]}`)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer client-key")
		p.ServeOpenAI(httptest.NewRecorder(), r)
	}()
	select {
	case got := <-entered:
		if got != "a" {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("stream did not start")
	}
	finishedB := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		finishedB <- protocolRequest(p, "openai", `{"model":"m","user":"b","messages":[{"role":"user","content":"b"}]}`)
	}()
	awaitQueueCondition(t, func() bool {
		p.upstreamKeyMu.Lock()
		defer p.upstreamKeyMu.Unlock()
		state := p.upstreamKeys["up"]
		if state == nil {
			return false
		}
		q := state.targetQueues["one"]
		return q != nil && len(q.users) > 0
	})
	select {
	case <-entered:
		t.Fatal("another user entered during an active stream")
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	select {
	case got := <-entered:
		if got != "b" {
			t.Fatal(got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled stream retained its target")
	}
	select {
	case w := <-finishedB:
		if w.Code != 200 || !strings.Contains(w.Body.String(), "reply for b") {
			t.Fatal("waiting user's response failed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("waiting user did not complete")
	}
	select {
	case <-finishedA:
	case <-time.After(2 * time.Second):
		t.Fatal("cancelled caller remained active")
	}
}

func TestTargetQueueWaitingDoesNotTrainProviderLatency(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"one"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.QueueTargetRequests = true; return nil }); err != nil {
		t.Fatal(err)
	}
	owner, _ := queueTestRequest(t, p, "occupier")
	release, _, ok := p.acquireCredential(up, "one", "m", owner)
	if !ok {
		t.Fatal("initial admission")
	}
	defer release()
	finished := make(chan *httptest.ResponseRecorder, 1)
	started := time.Now()
	go func() { finished <- protocolRequest(p, "openai", `{"model":"m","messages":[]}`) }()
	awaitQueueCondition(t, func() bool {
		p.upstreamKeyMu.Lock()
		defer p.upstreamKeyMu.Unlock()
		q := p.upstreamKeys["up"].targetQueues["one"]
		return q != nil && len(q.users) > 0
	})
	time.Sleep(400 * time.Millisecond)
	release()
	select {
	case w := <-finished:
		if w.Code != 200 {
			t.Fatal(w.Body.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued response did not complete")
	}
	score := p.Health.KeyHitchance(p.Cfg.Get().Upstreams[0], "m", config.KeyFingerprint("one"))
	if time.Since(started) < 400*time.Millisecond || score.AverageMS == nil || *score.AverageMS >= 200 {
		t.Fatal("local queue wait polluted the provider response timing")
	}
}

type queueCommitWriter struct {
	*httptest.ResponseRecorder
	committed chan struct{}
	once      sync.Once
}

func (w *queueCommitWriter) WriteHeader(status int) {
	w.ResponseRecorder.WriteHeader(status)
	if status >= 200 {
		w.once.Do(func() { close(w.committed) })
	}
}

func TestTargetQueueCommittedStreamDropsRejoinedHedge(t *testing.T) {
	for _, timeout := range []int{0, 5} {
		t.Run(fmt.Sprintf("startup=%d", timeout), func(t *testing.T) {
			startOutput := make(chan struct{})
			finishOutput := make(chan struct{})
			primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				select {
				case <-startOutput:
				case <-r.Context().Done():
					return
				}
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprintf(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":%q}}]}\n\n", strings.Repeat("thinking ", 40))
				w.(http.Flusher).Flush()
				select {
				case <-finishOutput:
					fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"done\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
				case <-r.Context().Done():
				}
			}))
			defer primary.Close()
			backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"choices":[{"message":{"content":"second user's answer"}}]}`)
			}))
			defer backup.Close()
			p := protocolGateway(t,
				&config.Upstream{ID: "primary", Enabled: true, BaseURL: primary.URL, AuthMode: "swap", APIKeys: []string{"a"}, Models: []string{"m"}},
				&config.Upstream{ID: "backup", Enabled: true, BaseURL: backup.URL, AuthMode: "swap", APIKeys: []string{"b"}, Models: []string{"m", "n"}},
			)
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Routing.QueueTargetRequests = true
				c.Routing.ParallelUpstreams = 2
				c.Routing.ParallelDelayMS = 50
				c.Routing.RequestStartTimeoutSeconds = timeout
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			occupier, _ := queueTestRequest(t, p, "occupier")
			freeBackup, _, ok := p.acquireCredential(p.Cfg.Get().Upstreams[1], "b", "m", occupier)
			if !ok {
				t.Fatal("backup initial admission")
			}
			defer freeBackup()
			ctx, cancel := context.WithCancel(context.Background())
			finished := make(chan struct{})
			defer func() {
				cancel()
				select {
				case <-finished:
				case <-time.After(2 * time.Second):
					t.Error("primary did not stop")
				}
			}()
			writer := &queueCommitWriter{ResponseRecorder: httptest.NewRecorder(), committed: make(chan struct{})}
			go func() {
				defer close(finished)
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","user":"first","stream":true,"messages":[{"role":"user","content":"hello"}]}`)).WithContext(ctx)
				r.Header.Set("Authorization", "Bearer client-key")
				p.ServeOpenAI(writer, r)
			}()
			// The primary has been admitted, then the planner queues its busy
			// backup again. This claim used to survive for the entire stream.
			awaitQueueCondition(t, func() bool {
				p.upstreamKeyMu.Lock()
				defer p.upstreamKeyMu.Unlock()
				first, second := p.upstreamKeys["primary"], p.upstreamKeys["backup"]
				if first == nil || second == nil {
					return false
				}
				q := second.targetQueues["b"]
				if q == nil || len(q.users) == 0 {
					return false
				}
				for _, activity := range first.activity {
					if activity.inFlight > 0 {
						return true
					}
				}
				return false
			})
			close(startOutput)
			select {
			case <-writer.committed:
			case <-time.After(2 * time.Second):
				t.Fatal("primary did not start its response")
			}
			freeBackup()
			secondCtx, secondCancel := context.WithTimeout(context.Background(), 700*time.Millisecond)
			defer secondCancel()
			second := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"n","user":"second","messages":[]}`)).WithContext(secondCtx)
			second.Header.Set("Authorization", "Bearer client-key")
			response := httptest.NewRecorder()
			p.ServeOpenAI(response, second)
			if response.Code != 200 || !strings.Contains(response.Body.String(), "second user's answer") {
				t.Fatalf("unused backup claim blocked another user during the primary stream: status=%d body=%s", response.Code, response.Body.String())
			}
			select {
			case <-finished:
				t.Fatal("test did not retain the active primary stream")
			default:
			}
			p.upstreamKeyMu.Lock()
			active := 0
			for _, activity := range p.upstreamKeys["primary"].activity {
				active += activity.inFlight
			}
			p.upstreamKeyMu.Unlock()
			if active != 1 {
				t.Fatal("response commitment released the active credential lease")
			}
			close(finishOutput)
			select {
			case <-finished:
			case <-time.After(2 * time.Second):
				t.Fatal("primary did not finish")
			}
			if !strings.Contains(writer.Body.String(), "[DONE]") {
				t.Fatal("stream terminator lost")
			}
		})
	}
}

func TestTargetQueueFinishedSearchCannotRejoinAlternate(t *testing.T) {
	p, up := queueFixture(t)
	first, _ := queueTestRequest(t, p, "first")
	other, _ := queueTestRequest(t, p, "other")
	free, _, ok := p.acquireCredential(up, "one", "m", other)
	if !ok {
		t.Fatal("initial admission")
	}
	defer free()
	first.finishSearch()
	if wake := p.credentialWaitFor(up, "one", "m", first); wake != nil {
		t.Fatal("finished search rejoined busy target")
	}
	if release, _, admitted := p.acquireCredential(up, "two", "m", first); admitted {
		release()
		t.Fatal("finished search acquired another credential")
	}
}
