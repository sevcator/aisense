package proxy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestReadFirstSSEFrameBoundsUnterminatedLine(t *testing.T) {
	const limit = 64 << 10
	reader := bufio.NewReader(strings.NewReader("data: " + strings.Repeat("x", limit*2)))
	frame, err := readFirstSSEFrame(reader, limit)
	if !errors.Is(err, errStreamOpeningTooLarge) {
		t.Fatalf("unterminated oversized frame error = %v", err)
	}
	if len(frame) != limit {
		t.Fatalf("buffered opening = %d bytes, want %d", len(frame), limit)
	}
}

func TestAppendBufferedUpstreamBodyEnforcesLimit(t *testing.T) {
	first := []byte("first")
	body, err := appendBufferedUpstreamBody(first, strings.NewReader(strings.Repeat("x", maxBufferedUpstreamBody-len(first))))
	if err != nil || len(body) != maxBufferedUpstreamBody {
		t.Fatalf("body at limit: len=%d err=%v", len(body), err)
	}
	if _, err := appendBufferedUpstreamBody(first, strings.NewReader(strings.Repeat("x", maxBufferedUpstreamBody-len(first)+1))); err == nil {
		t.Fatal("oversized buffered upstream body was accepted")
	}
}

func TestStreamProgressRecognizesOutputNotMetadata(t *testing.T) {
	for _, tc := range []struct {
		name, frame      string
		answer, terminal bool
	}{
		{"role", `{"choices":[{"delta":{"role":"assistant","content":""}}]}`, false, false},
		{"empty tool", `{"choices":[{"delta":{"tool_calls":[{"index":0,"function":{}}]}}]}`, false, false},
		{"object metadata", `{"object":"chat.completion.chunk","id":"x"}`, false, false},
		{"whitespace", `{"choices":[{"delta":{"content":"  "}}]}`, false, false},
		{"usage", `{"choices":[],"usage":{"completion_tokens":1}}`, false, false},
		{"ping", `{"type":"ping"}`, false, false},
		{"Anthropic role", `{"type":"message_start","message":{"role":"assistant","content":[]}}`, false, false},
		{"empty text block", `{"type":"content_block_start","content_block":{"type":"text","text":""}}`, false, false},
		{"Responses created", `{"type":"response.created","response":{"status":"in_progress"}}`, false, false},
		{"text", `{"choices":[{"delta":{"content":"hello"}}]}`, true, false},
		{"buffered choice", `{"choices":[{"message":{"content":"hello"}}]}`, true, false},
		{"reasoning", `{"choices":[{"delta":{"reasoning_content":"thinking"}}]}`, true, false},
		{"tool", `{"choices":[{"delta":{"tool_calls":[{"id":"call1","function":{"name":"read_file"}}]}}]}`, true, false},
		{"legacy tool", `{"choices":[{"delta":{"function_call":{"name":"read_file"}}}]}`, true, false},
		{"Anthropic thinking", `{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"thinking"}}`, true, false},
		{"Anthropic arguments", `{"type":"content_block_delta","delta":{"type":"input_json_delta","partial_json":"{"}}`, true, false},
		{"Responses tool", `{"type":"response.output_item.added","item":{"type":"function_call","name":"read_file"}}`, true, false},
		{"Responses reasoning", `{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`, true, false},
		{"Responses completed answer", `{"type":"response.completed","response":{"output":[{"type":"message","content":[{"type":"output_text","text":"hello"}]}]}}`, true, true},
		{"custom", `custom payload`, true, false},
		{"custom JSON", `{"content":"custom payload"}`, true, false},
		{"error", `{"error":{"message":"unavailable"}}`, false, true},
		{"done", `[DONE]`, false, true},
		{"empty finish", `{"choices":[{"delta":{},"finish_reason":"stop"}]}`, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, delimiter := range []string{"\n", "\r\n"} {
				var p streamProgress
				wire := ": keepalive" + delimiter + delimiter + "data: " + tc.frame + delimiter + delimiter
				// Fragment every byte, including JSON and the frame delimiter.
				for _, b := range []byte(wire) {
					if err := p.feed([]byte{b}); err != nil {
						t.Fatal(err)
					}
				}
				if p.answer != tc.answer || p.terminal != tc.terminal {
					t.Fatalf("answer=%v terminal=%v", p.answer, p.terminal)
				}
			}
		})
	}
}

func TestMetadataOnlyStreamsTimeoutBeforeCommitAndFailOver(t *testing.T) {
	for _, mode := range []string{"openai-native", "anthropic-native", "anthropic-converted"} {
		t.Run(mode, func(t *testing.T) {
			typ, path := "openai", "/v1/chat/completions"
			opening := "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\",\"content\":\"\"}}]}\n\n"
			if mode != "openai-native" {
				path = "/v1/messages"
				opening = strings.Split(anthropicStream, "event: content_block_start")[0]
				if mode == "anthropic-native" {
					typ = "anthropic"
				}
			}
			var slowCalls atomic.Int32
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != path {
					w.WriteHeader(404)
					return
				}
				input, _ := io.ReadAll(r.Body)
				if modelFromBody(input) == "" {
					w.WriteHeader(400)
					io.WriteString(w, `{"error":{"message":"messages required"}}`)
					return
				}
				slowCalls.Add(1)
				w.Header().Set("Content-Type", "text/event-stream")
				io.WriteString(w, opening)
				w.(http.Flusher).Flush()
				ticker := time.NewTicker(50 * time.Millisecond)
				defer ticker.Stop()
				for {
					select {
					case <-r.Context().Done():
						return
					case <-ticker.C:
						io.WriteString(w, ": keepalive\n\n")
						w.(http.Flusher).Flush()
					}
				}
			}))
			defer slow.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				if typ == "anthropic" {
					io.WriteString(w, anthropicStream)
				} else {
					io.WriteString(w, openaiStream)
				}
			}))
			defer good.Close()
			p := protocolGateway(t,
				&config.Upstream{AuthMode: "none", ID: "slow", Priority: 1, Enabled: true, BaseURL: slow.URL, Models: []string{"m"}},
				&config.Upstream{AuthMode: "none", ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}})
			if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
				t.Fatal(err)
			}
			start := time.Now()
			w := protocolRequest(p, typ, `{"model":"m","stream":true,"messages":[]}`)
			if w.Code != 200 || !strings.Contains(w.Body.String(), "hello") || time.Since(start) > 2500*time.Millisecond {
				t.Fatalf("status=%d duration=%s body=%s", w.Code, time.Since(start), w.Body.String())
			}
			if slowCalls.Load() != 1 || strings.Contains(w.Body.String(), "keepalive") {
				t.Fatal("metadata reached the client or the stalled route was retried")
			}
			if p.Health.StartTiming(p.Cfg.Get().Upstreams[0], "m").Samples != 0 {
				t.Fatal("metadata/timeout trained a successful startup estimate")
			}
		})
	}
}

func TestStartupLatencyDoesNotMeasureWholeStream(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+strings.Repeat("answer ", 100)+"\"}}]}\n\n")
		w.(http.Flusher).Flush()
		select {
		case <-r.Context().Done():
			return
		case <-time.After(1300 * time.Millisecond):
		}
		io.WriteString(w, "data: [DONE]\n\n")
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{AuthMode: "none", ID: "up", Enabled: true, BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	timing := p.Health.StartTiming(p.Cfg.Get().Upstreams[0], "m")
	if w.Code != 200 || !strings.Contains(w.Body.String(), "[DONE]") || timing.Samples != 1 || timing.Latency >= 500*time.Millisecond {
		t.Fatalf("status=%d timing=%+v", w.Code, timing)
	}
}

func TestUsefulStartupLatencyExcludesRoleDelay(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, openaiStream)
	}))
	defer api.Close()
	p := protocolGateway(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	r, _ := http.NewRequestWithContext(ctx, http.MethodGet, api.URL+"/v1/chat/completions", nil)
	r = p.withUpstreamStartBudget(r, 0)
	response, err := p.doWithResponseStartTimeout(r, false)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	guard := responseGuard(response)
	if _, err := io.ReadAll(response.Body); err != nil {
		t.Fatal(err)
	}
	if latency := guard.latency(); latency < 130*time.Millisecond || latency > 500*time.Millisecond {
		t.Fatalf("useful startup latency %s stopped at the role", latency)
	}
}

func TestAdaptiveStartupBudgetAndSharedAllowance(t *testing.T) {
	up := &config.Upstream{AuthMode: "none", ID: "up", Enabled: true, BaseURL: "https://example.invalid", Models: []string{"m"}}
	p := protocolGateway(t, up)
	useMeasuredRouting(t, p)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "m")
	if got := p.adaptiveStartTimeout(r, 0); got != 20*time.Second {
		t.Fatal(got)
	}
	for i := 0; i < 2; i++ {
		p.Health.RecordLatency(up, "m", 2*time.Second)
	}
	if got := p.adaptiveStartTimeout(r, 0); got != 20*time.Second {
		t.Fatalf("insufficient history changed timeout: %s", got)
	}
	p.Health.RecordLatency(up, "m", 2*time.Second)
	if got := p.adaptiveStartTimeout(r, 0); got != 5*time.Second {
		t.Fatalf("learned floor: %s", got)
	}
	if got := p.adaptiveStartTimeout(r, 256<<10); got != 48*time.Second {
		t.Fatalf("prompt allowance: %s", got)
	}

	if got := p.adaptiveStartTimeout(r, 0); got != 5*time.Second {
		t.Fatalf("failure penalty trained timeout: %s", got)
	}
	shared := p.withUpstreamStartBudget(r, 0)
	deadline, _ := upstreamStartDeadline(shared)
	alias := p.withUpstreamStartBudget(withStartRoute(shared, up, "m"), 0)
	aliasDeadline, _ := upstreamStartDeadline(alias)
	if !deadline.Equal(aliasDeadline) {
		t.Fatal("an alias/key retry received a new allowance")
	}
	if got := p.adaptiveStartTimeout(r, 0); got != 5*time.Second {
		t.Fatalf("retry patience: %s", got)
	}
	for i := 0; i < 10; i++ {
		p.Health.RecordLatency(up, "m", 60*time.Second)
	}
	if got := p.adaptiveStartTimeout(r, 0); got != 91*time.Second {
		t.Fatalf("successful slow starts were killed by the base timeout: %s", got)
	}
	changed := *up
	changed.BaseURL = "https://changed.invalid"
	if got := p.adaptiveStartTimeout(withStartRoute(r, &changed, "m"), 0); got != 20*time.Second {
		t.Fatal("edited endpoint inherited an old estimate", got)
	}
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	if got := p.adaptiveStartTimeout(r, 0); got != 91*time.Second {
		t.Fatalf("successful timing lost its bounded startup allowance: %s", got)
	}
	p.Health.RecordLatency(up, "m", 2*time.Minute)
	if got := p.adaptiveStartTimeout(r, 0); got != 120*time.Second {
		t.Fatalf("successful timing exceeded the absolute startup cap: %s", got)
	}
}

// The live NVIDIA trace had successful 20-second starts, then fast tool turns.
// EWMA alone cut the next 109 KB agent turn off after about 14 seconds.
func TestAdaptiveStartupBudgetKeepsRecentSlowThinkingAndAgentAllowance(t *testing.T) {
	up := &config.Upstream{AuthMode: "none", ID: "up", Enabled: true, BaseURL: "https://example.invalid", Models: []string{"glm-5.3-flash"}}
	p := protocolGateway(t, up)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "glm-5.3-flash")
	for _, ms := range []int{16000, 12200, 20000, 9600, 1350, 2000} {
		p.Health.RecordLatency(up, "glm-5.3-flash", time.Duration(ms)*time.Millisecond)
	}
	if got := p.adaptiveStartTimeout(r, 1024); got != 31*time.Second {
		t.Fatalf("recent slow thinking was forgotten: %s", got)
	}
	if got := p.adaptiveStartTimeout(r, 109300); got != 42*time.Second {
		t.Fatalf("observed agent request was cut short: %s", got)
	}
	for i := 0; i < 8; i++ {
		p.Health.RecordLatency(up, "glm-5.3-flash", time.Second)
	}
	if got := p.adaptiveStartTimeout(r, 1024); got > 6*time.Second {
		t.Fatalf("expired outlier still inflated small requests: %s", got)
	}
	if got := p.adaptiveStartTimeout(r, 64<<10); got != 42*time.Second {
		t.Fatalf("agent upload allowance shrank to smoke-test latency: %s", got)
	}
}

func TestFasterCachedRoutesWinWithoutChangingTierModelOrder(t *testing.T) {
	for _, model := range []string{"mimo-v2-flash", "auto-best", "auto-cheap"} {
		t.Run(model, func(t *testing.T) {
			calls := &routingCalls{}
			family := "mimo-v2-flash"
			slow := calls.upstream(t, "slow", []string{family}, 200)
			slow.Priority = -100
			fast := calls.upstream(t, "fast", []string{family}, 200)
			fast.Priority = 100
			catalog := calls.upstream(t, "catalog", []string{family}, 200)
			catalog.Priority = -200
			p := tierGateway(t, slow.BaseURL, []string{family})
			if err := p.Cfg.Update(func(c *config.Config) error { c.Upstreams = []*config.Upstream{catalog, slow, fast}; return nil }); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 3; i++ {
				p.Health.RecordLatency(slow, family, 18*time.Second)
				p.Health.RecordLatency(fast, family, time.Second)
			}
			p.setCachedUpstream("openai", family, fast, "")
			p.setCachedUpstream("openai", family, slow, "") // last winner is deliberately slow
			reloaded, err := config.Load(p.Cfg.Path())
			if err != nil {
				t.Fatal(err)
			}
			fresh := New(reloaded, p.Store)
			t.Cleanup(fresh.CloseTestConnections)
			if res := tierRequest(fresh, model); res.Code != 200 {
				t.Fatal(res.Code, res.Body.String())
			}
			if got := calls.snapshot(); !reflect.DeepEqual(got, []string{"fast/" + family}) {
				t.Fatalf("faster cached route did not win after restart: %v", got)
			}
		})
	}
}

func TestMetadataOpeningLimitDoesNotCommit(t *testing.T) {
	stream := strings.Repeat("data: {\"choices\":[{\"delta\":{\"role\":\"assistant\"}}]}\n\n", 10000)
	_, _, _, err := holdStream(context.Background(), strings.NewReader(stream))
	if !errors.Is(err, errStreamOpeningTooLarge) {
		t.Fatalf("metadata flood: %v", err)
	}
}
