package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func enableParallelSearch(t *testing.T, p *Proxy) {
	t.Helper()
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ParallelUpstreams = 2
		c.Routing.ParallelDelayMS = 50
		c.Routing.ResponseStartTimeoutSeconds = 2
		c.Routing.RequestStartTimeoutSeconds = 4
		c.Models.AutomaticFallback = false
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

const parallelReply = `{"model":"glm-5.3","choices":[{"message":{"role":"assistant","content":"hello"}}]}`

const parallelBody = `{"model":"glm-5.3","messages":[{"role":"user","content":"Reply with OK"}]}`

func TestParallelSearchReachesWorkingUpstreamBeforeSilentOneTimesOut(t *testing.T) {
	var slowCalls, goodCalls atomic.Int32
	canceled := make(chan struct{}, 1)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		slowCalls.Add(1)
		<-r.Context().Done()
		canceled <- struct{}{}
	}))
	defer slow.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		io.WriteString(w, parallelReply)
	}))
	defer good.Close()
	a := &config.Upstream{ID: "silent", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	start := time.Now()
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || time.Since(start) > time.Second || slowCalls.Load() != 1 || goodCalls.Load() != 1 {
		t.Fatalf("silent upstream blocked parallel fallback: status=%d elapsed=%s slow=%d good=%d", w.Code, time.Since(start), slowCalls.Load(), goodCalls.Load())
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("unused provider request was not canceled")
	}
	if p.Health.FailureRank(a, "glm-5.3") != 0 {
		t.Fatal("canceling an unused attempt damaged its health")
	}
	if score := p.Health.KeyHitchance(a, "glm-5.3", config.KeyFingerprint("")); score.Percent != nil {
		t.Fatal("losing a speculative race trained a false key failure", score)
	}
	if next := exactRequest(p, "openai", parallelBody); next.Code != 200 || slowCalls.Load() != 1 || goodCalls.Load() != 2 {
		t.Fatal("the verified winner was not reused on the next request")
	}
}

func TestParallelSearchToolSchemasDoNotStrandAnAgentBehindASilentEndpoint(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			tools := []map[string]any{}
			for i := 0; i < 25; i++ {
				tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
					"name": fmt.Sprintf("fixture_%d", i), "description": strings.Repeat("Schema description. ", 100),
					"parameters": map[string]any{"type": "object", "properties": map[string]any{}},
				}})
			}
			body, _ := json.Marshal(map[string]any{"model": "glm-5.3", "stream": stream, "max_tokens": 32,
				"messages": []map[string]string{{"role": "user", "content": strings.Repeat("Synthetic history. ", 1200)}}, "tools": tools})
			if len(body) <= 64<<10 {
				t.Fatal("fixture must exceed the former whole-body cutoff")
			}
			var expected map[string]any
			json.Unmarshal(body, &expected)
			var slowCalls, goodCalls atomic.Int32
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				slowCalls.Add(1)
				<-r.Context().Done()
			}))
			defer slow.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var got map[string]any
				if json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got["messages"], expected["messages"]) || !reflect.DeepEqual(got["tools"], expected["tools"]) {
					t.Error("agent messages or function definitions changed during failover")
				}
				goodCalls.Add(1)
				io.WriteString(w, parallelReply)
			}))
			defer good.Close()
			p := protocolGateway(t,
				&config.Upstream{ID: "silent", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}},
				&config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
			enableParallelSearch(t, p)
			ctx, cancel := context.WithTimeout(context.Background(), time.Second)
			defer cancel()
			r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body))).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			r.Header.Set("X-Aisense-Routing", "exact")
			w := httptest.NewRecorder()
			p.ServeOpenAI(w, r)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") || slowCalls.Load() != 1 || goodCalls.Load() != 1 {
				t.Fatalf("function schemas disabled timely endpoint failover: status=%d slow=%d good=%d", w.Code, slowCalls.Load(), goodCalls.Load())
			}
		})
	}
}

func TestParallelSearchImageFieldsInToolSchemasDoNotBlockAgentFailover(t *testing.T) {
	for _, model := range []string{"glm-5.3-flash", "inkling-small"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%v", model, stream), func(t *testing.T) {
				tools := []map[string]any{}
				for i := 0; i < 25; i++ {
					tools = append(tools, map[string]any{"type": "function", "function": map[string]any{
						"name": fmt.Sprintf("fixture_%d", i), "description": strings.Repeat("Synthetic tool documentation. ", 50),
						"parameters": map[string]any{"type": "object", "properties": map[string]any{"image_path": map[string]string{"type": "string"}}},
					}})
				}
				body, _ := json.Marshal(map[string]any{
					"model": model, "stream": stream, "reasoning_effort": "high", "tools": tools,
					"messages":        []map[string]string{{"role": "system", "content": strings.Repeat("Synthetic instructions. ", 650)}, {"role": "user", "content": "Reply with OK."}},
					"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "fixture", "schema": map[string]any{"type": "object", "properties": map[string]any{"image": map[string]string{"type": "string"}}}}},
				})
				var expected map[string]any
				json.Unmarshal(body, &expected)
				var slowCalls, goodCalls atomic.Int32
				slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					io.Copy(io.Discard, r.Body)
					slowCalls.Add(1)
					<-r.Context().Done()
				}))
				defer slow.Close()
				good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					var got map[string]any
					if json.NewDecoder(r.Body).Decode(&got) != nil || !reflect.DeepEqual(got["messages"], expected["messages"]) || !reflect.DeepEqual(got["tools"], expected["tools"]) || !reflect.DeepEqual(got["response_format"], expected["response_format"]) {
						t.Error("failover changed the agent request")
					}
					goodCalls.Add(1)
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"model\":\""+model+"\",\"choices\":[{\"delta\":{\"reasoning_content\":\"checking\"}}]}\n\n")
						w.(http.Flusher).Flush()
						io.WriteString(w, "data: {\"model\":\""+model+"\",\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\ndata: [DONE]\n\n")
					} else {
						json.NewEncoder(w).Encode(map[string]any{"model": model, "choices": []any{map[string]any{"message": map[string]string{"role": "assistant", "content": "OK"}}}})
					}
				}))
				defer good.Close()
				p := protocolGateway(t,
					&config.Upstream{ID: "silent", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: slow.URL, Models: []string{model}},
					&config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{model}})
				enableParallelSearch(t, p)
				ctx, cancel := context.WithTimeout(context.Background(), 1500*time.Millisecond)
				defer cancel()
				r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(string(body))).WithContext(ctx)
				r.Header.Set("Authorization", "Bearer client-key")
				w := httptest.NewRecorder()
				p.ServeOpenAI(w, r)
				if w.Code != 200 || !strings.Contains(w.Body.String(), "OK") || slowCalls.Load() != 1 || goodCalls.Load() != 1 {
					t.Fatalf("schema image fields disabled endpoint failover: status=%d silent=%d working=%d", w.Code, slowCalls.Load(), goodCalls.Load())
				}
			})
		}
	}
}

func TestParallelSearchTextPartsReachWorkingEndpoint(t *testing.T) {
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer slow.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
	defer good.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "silent", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"Reply with OK."}]}]}`)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("text content parts disabled endpoint failover: status=%d", w.Code)
	}
}

func TestParallelSearchRejectsEmptySuccessAndErrorEnvelopes(t *testing.T) {
	for _, reply := range []string{`{"choices":[]}`, `{"choices":[{"message":{"content":"  "}}]}`, `{"choices":[{"message":{"tool_calls":[{}]}}]}`, `not a JSON answer`, `{"error":{"message":"quota exhausted"}}`, `<html>dashboard</html>`} {
		t.Run(reply[:min(12, len(reply))], func(t *testing.T) {
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, reply) }))
			defer bad.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
			defer good.Close()
			a := &config.Upstream{ID: "fake", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: bad.URL, Models: []string{"glm-5.3"}}
			b := &config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}}
			p := protocolGateway(t, a, b)
			enableParallelSearch(t, p)
			w := exactRequest(p, "openai", parallelBody)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") {
				t.Fatalf("invalid success won: status=%d", w.Code)
			}
			for _, route := range p.CachedUpstreams() {
				if route.UpstreamID == a.ID {
					t.Fatal("empty/error output became a verified route")
				}
			}
		})
	}
}

func TestParallelSearchClientCancellationStopsEveryAttempt(t *testing.T) {
	var calls, completed atomic.Int32
	provider := func(id string, priority int) *config.Upstream {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			calls.Add(1)
			<-r.Context().Done()
			completed.Add(1)
		}))
		t.Cleanup(server.Close)
		return &config.Upstream{ID: id, Enabled: true, Priority: priority, AuthMode: "none", BaseURL: server.URL, Models: []string{"glm-5.3"}}
	}
	a, b := provider("a", 1), provider("b", 2)
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(parallelBody)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if calls.Load() != 2 || w.Body.Len() != 0 {
		t.Fatalf("cancellation leaked requests or a false error: calls=%d body=%s", calls.Load(), w.Body.String())
	}
	until := time.Now().Add(time.Second)
	for completed.Load() != 2 && time.Now().Before(until) {
		time.Sleep(time.Millisecond)
	}
	if completed.Load() != 2 || p.Health.FailureRank(a, "glm-5.3") != 0 || p.Health.FailureRank(b, "glm-5.3") != 0 {
		t.Fatal("cancellation leaked an attempt or penalized providers")
	}
	for _, up := range []*config.Upstream{a, b} {
		if score := p.Health.KeyHitchance(up, "glm-5.3", config.KeyFingerprint("")); score.Percent != nil {
			t.Fatal("client deadline created a false key failure", score)
		}
	}
}

func TestParallelSearchProtectsObservedStartupTime(t *testing.T) {
	var fallback atomic.Int32
	known := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(250 * time.Millisecond)
		io.WriteString(w, parallelReply)
	}))
	defer known.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { fallback.Add(1); io.WriteString(w, parallelReply) }))
	defer other.Close()
	a := &config.Upstream{ID: "known", Enabled: true, AuthMode: "none", BaseURL: known.URL, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "other", Enabled: true, AuthMode: "none", BaseURL: other.URL, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Health.RecordLatency(a, "glm-5.3", 200*time.Millisecond)
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || fallback.Load() != 0 {
		t.Fatal("a healthy measured startup caused an unnecessary parallel request")
	}
}

func TestParallelSearchKeepsConcurrencyBoundedAcrossRetryCycles(t *testing.T) {
	var active, maximum, calls atomic.Int32
	var ups []*config.Upstream
	for _, id := range []string{"a", "b", "c", "d"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			calls.Add(1)
			n := active.Add(1)
			defer active.Add(-1)
			for old := maximum.Load(); n > old && !maximum.CompareAndSwap(old, n); old = maximum.Load() {
			}
			select {
			case <-time.After(100 * time.Millisecond):
			case <-r.Context().Done():
				return
			}
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"server unavailable"}}`)
		}))
		t.Cleanup(server.Close)
		ups = append(ups, &config.Upstream{ID: id, Enabled: true, AuthMode: "none", BaseURL: server.URL, Models: []string{"glm-5.3"}, Priority: len(ups)})
	}
	p := protocolGateway(t, ups...)
	enableParallelSearch(t, p)
	p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 0; return nil })
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 503 || maximum.Load() != 2 || active.Load() != 0 || calls.Load() != 4*fallbackRoutingCycles {
		t.Fatalf("parallel retries leaked work or exceeded their bound: status=%d max=%d active=%d calls=%d", w.Code, maximum.Load(), active.Load(), calls.Load())
	}
}

func TestParallelSearchNeverReplaysStartedThinkingStream(t *testing.T) {
	end := make(chan struct{})
	var once sync.Once
	finish := func() { once.Do(func() { close(end) }) }
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"choices":[{"delta":{"reasoning_content":"`+strings.Repeat("thinking ", 1000)+`"}}]}`+"\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-end:
			io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"final answer\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
		case <-r.Context().Done():
		}
	}))
	defer first.Close()
	var otherCalls atomic.Int32
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { otherCalls.Add(1); io.WriteString(w, parallelReply) }))
	defer other.Close()
	a := &config.Upstream{ID: "thinking", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "other", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: other.URL, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 1
		return nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	w := &flushSignalWriter{ResponseRecorder: httptest.NewRecorder(), flushed: make(chan struct{})}
	done := make(chan struct{})
	defer func() { cancel(); finish(); <-done }()
	go func() {
		defer close(done)
		r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","stream":true,"messages":[{"role":"user","content":"Reply with OK"}]}`)).WithContext(ctx)
		r.Header.Set("Authorization", "Bearer client-key")
		r.Header.Set("X-Aisense-Routing", "exact")
		p.ServeOpenAI(w, r)
	}()
	select {
	case <-w.flushed:
	case <-ctx.Done():
		t.Fatal("thinking was not streamed")
	}
	time.Sleep(1100 * time.Millisecond)
	finish()
	<-done
	if w.Code != 200 || otherCalls.Load() != 0 || !strings.Contains(w.Body.String(), "final answer") || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("an active thinking stream was replayed or cut: status=%d other=%d", w.Code, otherCalls.Load())
	}
}

func TestParallelSearchCommitsOnlyOneSimultaneousWinner(t *testing.T) {
	entered := make(chan struct{}, 2)
	release := make(chan struct{})
	var once sync.Once
	unblock := func() { once.Do(func() { close(release) }) }
	var ups []*config.Upstream
	for _, id := range []string{"a", "b"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			entered <- struct{}{}
			select {
			case <-release:
				io.WriteString(w, `{"model":"glm-5.3","choices":[{"message":{"role":"assistant","content":"`+id+`"}}]}`)
			case <-r.Context().Done():
			}
		}))
		t.Cleanup(server.Close)
		ups = append(ups, &config.Upstream{ID: id, Enabled: true, AuthMode: "none", BaseURL: server.URL, Models: []string{"glm-5.3"}, Priority: len(ups)})
	}
	p := protocolGateway(t, ups...)
	enableParallelSearch(t, p)
	result := make(chan *httptest.ResponseRecorder, 1)
	go func() { result <- exactRequest(p, "openai", parallelBody) }()
	defer unblock()
	for range 2 {
		select {
		case <-entered:
		case <-time.After(2 * time.Second):
			unblock()
			<-result
			t.Fatal("both candidates did not start")
		}
	}
	unblock()
	w := <-result
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"content":"a"`) && !strings.Contains(w.Body.String(), `"content":"b"`) {
		t.Fatalf("invalid winner: %d %s", w.Code, w.Body.String())
	}
	if strings.Count(w.Body.String(), `"choices"`) != 1 || len(p.Cfg.Get().CachedRoutes) != 1 {
		t.Fatal("two competing responses were mixed or both recorded as the selected route")
	}
}

func TestParallelSearchKeepsActionBearingRequestsSequential(t *testing.T) {
	p := protocolGateway(t)
	enableParallelSearch(t, p)
	request := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, body := range []string{
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hello"}],"tools":[{"type":"web_search"}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hello"}],"web_search_options":{}}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":"hello"}],"provider_extension":{"actions":true}}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"input_audio","input_audio":{}}]}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"image_url","image_url":{"url":"data:image/png;base64,fixture"}}]}]}`,
		`{"model":"glm-5.3","messages":[{"role":"user","content":[{"type":"text","text":"hello","image_url":{"url":"fixture"}}]}]}`,
	} {
		if p.parallelSearchLimit(request, "openai", "glm-5.3", []byte(body), nil, false) != 1 {
			t.Fatal("a costly or action-bearing request was duplicated")
		}
	}
}

func TestParallelSearchDoesNotOverlapDuplicateEndpointEntries(t *testing.T) {
	var duplicateCalls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		duplicateCalls.Add(1)
		<-r.Context().Done()
	}))
	defer slow.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
	defer good.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "duplicate-a", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "duplicate-b", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "working", Enabled: true, Priority: 3, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || duplicateCalls.Load() != 1 {
		t.Fatalf("duplicate endpoints occupied the parallel pool: status=%d calls=%d", w.Code, duplicateCalls.Load())
	}
}

func TestParallelSearchRespectsVariantPreference(t *testing.T) {
	var baseCalls atomic.Int32
	variant := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, parallelReply)
	}))
	defer variant.Close()
	base := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { baseCalls.Add(1); io.WriteString(w, parallelReply) }))
	defer base.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "variant", Enabled: true, AuthMode: "none", BaseURL: variant.URL, Models: []string{"glm-5.3-fast"}},
		&config.Upstream{ID: "base", Enabled: true, AuthMode: "none", BaseURL: base.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	p.Cfg.Update(func(c *config.Config) error { c.Models.FastMode = true; return nil })
	w := protocolRequest(p, "openai", parallelBody)
	if w.Code != 200 || baseCalls.Load() != 0 {
		t.Fatal("a faster base route defeated the requested variant preference")
	}
}

func TestParallelSearchCannotUseAnAliasForAnotherModelFamily(t *testing.T) {
	var substituted atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.Copy(io.Discard, r.Body); <-r.Context().Done() }))
	defer slow.Close()
	wrong := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if modelOf(r) != "glm-5.3" {
			substituted.Add(1)
		}
		io.WriteString(w, `{"model":"deepseek-v4-flash","choices":[{"message":{"content":"another model"}}]}`)
	}))
	defer wrong.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "target", Enabled: true, AuthMode: "none", BaseURL: slow.URL, Models: []string{"glm-5.3"}},
		&config.Upstream{ID: "wrong", Enabled: true, AuthMode: "none", BaseURL: wrong.URL, Models: []string{"deepseek-v4-flash"}, ModelAliases: map[string][]string{"deepseek-v4-flash": {"glm-5.3"}}})
	enableParallelSearch(t, p)
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(parallelBody)).WithContext(ctx)
	r.Header.Set("Authorization", "Bearer client-key")
	r.Header.Set("X-Aisense-Routing", "exact")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	if substituted.Load() != 0 || w.Body.Len() != 0 {
		t.Fatalf("exact parallel routing used another model family: substituted=%d status=%d body=%s", substituted.Load(), w.Code, w.Body.String())
	}
}

func TestParallelSearchMetadataCannotWinOrBlockFallback(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"glm-5.3\",\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer first.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
	defer good.Close()
	p := protocolGateway(t, &config.Upstream{ID: "metadata", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3"}}, &config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	start := time.Now()
	w := exactRequest(p, "openai", `{"model":"glm-5.3","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if w.Code != 200 || time.Since(start) > time.Second || !strings.Contains(w.Body.String(), "hello") {
		t.Fatal("metadata or HTTP headers blocked a useful response")
	}
}

func TestParallelSearchRejectsStreamingModelSubstitution(t *testing.T) {
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"model\":\"deepseek-v4-flash\",\"choices\":[{\"delta\":{\"content\":\"wrong answer\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer first.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, parallelReply) }))
	defer good.Close()
	p := protocolGateway(t, &config.Upstream{ID: "wrong", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: first.URL, Models: []string{"glm-5.3"}}, &config.Upstream{ID: "working", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}})
	enableParallelSearch(t, p)
	w := exactRequest(p, "openai", `{"model":"glm-5.3","stream":true,"messages":[{"role":"user","content":"hello"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") || strings.Contains(w.Body.String(), "wrong answer") {
		t.Fatal("a response from a different model won the search")
	}
	for _, route := range p.CachedUpstreams() {
		if route.UpstreamID == "wrong" {
			t.Fatal("a model substitution warmed the route cache")
		}
	}
}

func TestParallelSearchStopsAfterConfirmedClientParameterError(t *testing.T) {
	var ups []*config.Upstream
	for _, id := range []string{"a", "b", "c"} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"Unknown parameter: parallel_tool_calls"}}`)
		}))
		t.Cleanup(server.Close)
		ups = append(ups, &config.Upstream{ID: id, Enabled: true, Priority: len(ups), AuthMode: "none", BaseURL: server.URL, Models: []string{"glm-5.3"}})
	}
	var later atomic.Int32
	last := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { later.Add(1); io.WriteString(w, parallelReply) }))
	defer last.Close()
	ups = append(ups, &config.Upstream{ID: "later", Enabled: true, Priority: 3, AuthMode: "none", BaseURL: last.URL, Models: []string{"glm-5.3"}})
	p := protocolGateway(t, ups...)
	enableParallelSearch(t, p)
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 400 || later.Load() != 0 {
		t.Fatalf("confirmed client errors kept searching: status=%d later=%d", w.Code, later.Load())
	}
}
