package proxy

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestDiagnosticWholeSearchTimeoutHonorsClientCancellation(t *testing.T) {
	p := protocolGateway(t)
	ctx, cancel := context.WithCancel(context.Background())
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	_, _, finish := p.withRequestStartTimeout(w, r, jsonErr)
	cancel()
	finish()
	if w.Body.Len() != 0 {
		t.Fatalf("client cancellation was misreported as a gateway timeout: %s", w.Body.String())
	}
}

func TestDiagnosticSearchTimeoutPreservesAggregateClassification(t *testing.T) {
	p := protocolGateway(t)
	summary := &attemptSummary{}
	summary.add("private-endpoint-identifier", "quota")
	summary.add("private-credential-owner", "auth")
	ctx := context.WithValue(context.Background(), requestAttemptsKey{}, summary)
	r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(ctx)
	w := httptest.NewRecorder()
	writer, _, finish := p.withRequestStartTimeout(w, r, jsonErr)
	writer.(*requestStartWriter).guard.cancel()
	finish()
	if w.Code != 504 || !strings.Contains(w.Body.String(), "tried 2 upstreams") || strings.Contains(w.Body.String(), "quota") || strings.Contains(w.Body.String(), "private-") {
		t.Fatalf("timeout did not preserve its aggregate classification: %d %s", w.Code, w.Body.String())
	}
}

func TestDiagnosticWholeSearchTimeoutStopsUnlimitedRetry(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		t.Run(typ, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				io.Copy(io.Discard, r.Body)
				select {
				case <-r.Context().Done():
				case <-time.After(3 * time.Second):
				}
			}))
			defer server.Close()
			p := protocolGateway(t, &config.Upstream{ID: "slow", Enabled: true, BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"key"}})
			if err := p.Cfg.Update(func(c *config.Config) error {

				c.Routing.ResponseStartTimeoutSeconds = 20
				c.Routing.RequestStartTimeoutSeconds = 1
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"m","stream":true,"messages":[]}`)).WithContext(ctx)
			r.Header.Set("Authorization", "Bearer client-key")
			w := httptest.NewRecorder()
			done := make(chan struct{})
			go func() {
				defer close(done)
				if typ == "anthropic" {
					p.ServeAnthropic(w, r)
				} else {
					p.ServeOpenAI(w, r)
				}
			}()
			select {
			case <-done:
			case <-time.After(2500 * time.Millisecond):
				cancel()
				<-done
				t.Fatal("whole search continued past its first-response deadline")
			}
			if w.Code != 504 || !strings.Contains(w.Body.String(), "request_start_timeout") {
				t.Fatalf("expected explicit timeout, got status=%d body=%s", w.Code, w.Body.String())
			}
		})
	}
}

func TestDiagnosticWholeSearchTimeoutDoesNotCutActiveStream(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\""+strings.Repeat("answer ", 100)+"\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(1300 * time.Millisecond)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"still streaming\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	p := protocolGateway(t, &config.Upstream{ID: "stream", Enabled: true, BaseURL: server.URL, Models: []string{"m"}, APIKeys: []string{"key"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.RequestStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "still streaming") || strings.Contains(w.Body.String(), "request_start_timeout") {
		t.Fatalf("active answer was truncated: status=%d body=%s", w.Code, w.Body.String())
	}
}

// The live diagnostic trace cached three HTTP 200 HTML frontend pages as
// successful GLM answers. A status alone must never warm the routing cache.
func TestDiagnosticHTMLSuccessFailsOverWithoutCaching(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", typ, stream), func(t *testing.T) {
				var badCalls atomic.Int32
				bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					badCalls.Add(1)
					w.Header().Set("Content-Type", "text/html; charset=utf-8")
					io.WriteString(w, "<!DOCTYPE html><html><body>API dashboard, not a model answer</body></html>")
				}))
				defer bad.Close()
				good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if typ == "anthropic" {
						io.WriteString(w, anthropicReply)
					} else {
						io.WriteString(w, openaiReply)
					}
				}))
				defer good.Close()
				p := protocolGateway(t,
					&config.Upstream{ID: "html", Priority: 1, Enabled: true, BaseURL: bad.URL, Models: []string{"m"}, APIKeys: []string{"one", "two"}},
					&config.Upstream{ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}, APIKeys: []string{"good-key"}})
				// Simulate a success wrongly persisted by the previous build.
				useMeasuredRouting(t, p) // force the stale cached HTML route to be inspected
				p.setCachedUpstream(typ, "m", p.Cfg.Get().Upstreams[0], "one")
				for i := 0; i < 2; i++ {
					res := protocolRequest(p, typ, fmt.Sprintf(`{"model":"m","stream":%t,"max_tokens":64,"messages":[]}`, stream))
					if res.Code != http.StatusOK || strings.Contains(res.Body.String(), "<html>") || !strings.Contains(res.Body.String(), "hello") {
						t.Fatalf("frontend passed as answer: status=%d body=%s", res.Code, res.Body.String())
					}
				}
				if badCalls.Load() != 1 {
					t.Fatalf("HTML endpoint retried with other credentials or cached: calls=%d", badCalls.Load())
				}
				for _, entry := range p.CachedUpstreams() {
					if entry.UpstreamID == "html" {
						t.Fatal("HTML frontend entered the success cache")
					}
				}
				for _, entry := range p.Cfg.Get().CachedRoutes {
					if entry.UpstreamID == "html" {
						t.Fatal("disproved HTML success survived in the persisted cache")
					}
				}
				if len(p.Cfg.Get().Upstreams[0].APIKeys) != 2 {
					t.Fatal("an invalid response deleted unrelated credentials")
				}
			})
		}
	}
}

func TestDiagnosticHTMLBodyDetectionPreservesRealJSON(t *testing.T) {
	for _, tc := range []struct {
		name, body, contentType string
		invalid                 bool
	}{
		{"actual minified doctype", "<!doctypehtml><head><title>Dashboard</title></head>", "application/json", true},
		{"ordinary html", "\n<!DOCTYPE html><html></html>", "text/plain", true},
		{"html root", "<html lang=\"en\"></html>", "application/json", true},
		{"model answer discussing html", `{"choices":[{"message":{"content":"<!doctype html><html>example</html>"}}]}`, "application/json", false},
		{"real JSON mislabeled html", openaiReply, "text/html", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &forwardResult{status: 200, header: http.Header{"Content-Type": []string{tc.contentType}}, body: []byte(tc.body)}
			if got := invalidSuccessfulAnswer(fr, "openai") != nil; got != tc.invalid {
				t.Fatalf("invalid=%t, want %t", got, tc.invalid)
			}
		})
	}
}

func TestDiagnosticCacheInvalidationKeepsNewerSuccessAndOtherPairs(t *testing.T) {
	p := protocolGateway(t,
		&config.Upstream{ID: "one", Enabled: true, BaseURL: "https://one.invalid", Models: []string{"m", "other"}, APIKeys: []string{"key"}},
		&config.Upstream{ID: "two", Enabled: true, BaseURL: "https://two.invalid", Models: []string{"m"}, APIKeys: []string{"key"}})
	one, two := p.Cfg.Get().Upstreams[0], p.Cfg.Get().Upstreams[1]
	p.setCachedUpstream("openai", "other", one, "key")
	p.setCachedUpstream("openai", "m", two, "key")
	started := time.Now().Add(-time.Second) // independent of Windows clock granularity
	p.setCachedUpstream("openai", "m", one, "key")
	if err := p.invalidateSuccessfulRoute(one, "openai", "m", started); err != nil {
		t.Fatal(err)
	}
	if len(p.CachedUpstreams()) != 3 {
		t.Fatalf("a delayed invalid response erased a newer success or another pair: runtime=%v saved=%v", p.CachedUpstreams(), p.Cfg.Get().CachedRoutes)
	}
	if err := p.invalidateSuccessfulRoute(one, "openai", "m", time.Now()); err != nil {
		t.Fatal(err)
	}
	if len(p.CachedUpstreams()) != 2 {
		t.Fatal("only the disproved pair should be removed")
	}
}

func TestDiagnosticNamedModelBudgetDoesNotCutStreamingAnswer(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"A real answer starts promptly and continues beyond its response-start allowance.\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(1100 * time.Millisecond)
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{AuthMode: "none", ID: "stream", Enabled: true, BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	res := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "[DONE]") {
		t.Fatalf("shared start budget truncated an active answer: status=%d body=%s", res.Code, res.Body.String())
	}
}

// A named-model request took 150 seconds on a single upstream's rejected keys.
// Cold search must visit other endpoints before exhausting a rejected key pool.
func TestDiagnosticNamedModelDoesNotExhaustRejectedKeyPool(t *testing.T) {
	var badCalls atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		badCalls.Add(1)
		select {
		case <-time.After(200 * time.Millisecond):
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		io.WriteString(w, `{"error":{"message":"Invalid API key"}}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, openaiReply)
	}))
	defer good.Close()
	keys := make([]string, 12)
	for i := range keys {
		keys[i] = fmt.Sprintf("rejected-%d", i)
	}
	p := protocolGateway(t,
		&config.Upstream{ID: "bad", Priority: 1, Enabled: true, BaseURL: bad.URL, Models: []string{"m"}, APIKeys: keys},
		&config.Upstream{ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}, APIKeys: []string{"working"}})
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ResponseStartTimeoutSeconds = 1; return nil }); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	res := protocolRequest(p, "openai", `{"model":"m","messages":[]}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") {
		t.Fatalf("fallback failed: status=%d body=%s", res.Code, res.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second || badCalls.Load() >= int32(len(keys)) {
		t.Fatalf("key pool monopolized search: elapsed=%s calls=%d", elapsed, badCalls.Load())
	}
}

// The trace ended a converted stream immediately after message_start with
// "unsupported cross-format feature: stream block thinking".
func TestDiagnosticConvertedThinkingStreamPreservesReasoningAndTools(t *testing.T) {
	thinking := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg-thinking\",\"model\":\"m\",\"content\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":0}}}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"thinking_delta\",\"thinking\":\"Check the code first.\"}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"signature_delta\",\"signature\":\"opaque-signature\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
		"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"tool_use\",\"id\":\"call1\",\"name\":\"read_file\",\"input\":{}}}\n\n" +
		"event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":1,\"delta\":{\"type\":\"input_json_delta\",\"partial_json\":\"{\\\"path\\\":\\\"main.go\\\"}\"}}\n\n" +
		"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":1}\n\n" +
		"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"tool_use\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":15}}\n\n" +
		"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == nil {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"messages required"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, thinking)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{AuthMode: "none", ID: "thinking", Enabled: true, BaseURL: api.URL + "/v1", Models: []string{"m"}})
	res := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	for _, want := range []string{`"reasoning_content":"Check the code first."`, `"reasoning_signature":"opaque-signature"`, `"name":"read_file"`, `"finish_reason":"tool_calls"`, "[DONE]"} {
		if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), want) || strings.Contains(res.Body.String(), `"error"`) {
			t.Fatalf("converted stream lost %s: status=%d body=%s", want, res.Code, res.Body.String())
		}
	}
}

func TestDiagnosticConvertedUnsupportedOpeningFailsOverBeforeCommit(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(404)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if body["model"] == nil {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"messages required"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		// Reasoning makes this a real-looking opening; an untranslatable block
		// follows in the same prefix, before any client bytes need be committed.
		io.WriteString(w, "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"bad\",\"model\":\"m\",\"content\":[]}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"thinking\",\"thinking\":\"Reasoning.\"}}\n\n"+
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":1,\"content_block\":{\"type\":\"untranslatable_provider_block\"}}\n\n")
	}))
	defer api.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, openaiStream)
	}))
	defer good.Close()
	p := protocolGateway(t,
		&config.Upstream{AuthMode: "none", ID: "bad", Enabled: true, Priority: 1, BaseURL: api.URL + "/v1", Models: []string{"m"}},
		&config.Upstream{AuthMode: "none", ID: "good", Enabled: true, Priority: 2, BaseURL: good.URL, Models: []string{"m"}})
	res := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if res.Code != http.StatusOK || res.Body.String() != openaiStream {
		t.Fatalf("unsupported opening committed before fallback: status=%d body=%s", res.Code, res.Body.String())
	}
}

func TestDiagnosticConvertedStreamPreflightIgnoresPartialFrames(t *testing.T) {
	for _, delimiter := range []string{"\n\n", "\r\n\r\n"} {
		opening := `data: {"type":"message_start","message":{"id":"m","model":"m","content":[]}}` + delimiter
		if err := preflightConvertedStream("anthropic", []byte(opening+`data: {"type":"content_block_delta"`)); err != nil {
			t.Fatalf("a fragmented frame was rejected: %v", err)
		}
	}
}
