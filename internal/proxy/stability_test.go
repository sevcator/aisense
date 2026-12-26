package proxy

import (
	"bytes"
	"compress/gzip"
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

// DashScope's 400 for NL's 1.8 MB glm-5.3 request (12:44 UTC) reached the
// client because it was gzip-compressed: no rule could read it.
const dashscopeInputTooLong = `{"error":{"message":"<400> InternalError.Algo.InvalidParameter: Range of input length should be [1, 98304]","type":"invalid_request_error","param":null,"code":"invalid_parameter_error"}}`

func gzipped(t *testing.T, s string) []byte {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	if _, err := gz.Write([]byte(s)); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// answerGzip compresses whatever the request asked for, as some servers do.
func answerGzip(t *testing.T, status int, body string) func(http.ResponseWriter, *http.Request, string) {
	compressed := gzipped(t, body)
	return func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Content-Encoding", "gzip")
		w.WriteHeader(status)
		_, _ = w.Write(compressed)
	}
}

func askGLMWith(p *Proxy, header http.Header) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	for name, values := range header {
		req.Header[name] = values
	}
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

func TestCompressedRefusalIsReadAndTheNextUpstreamAnswers(t *testing.T) {
	logs := captureServerLog(t)
	dashscope := recordUpstream(t, answerGzip(t, http.StatusBadRequest, dashscopeInputTooLong))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-dashscope", dashscope, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
	})
	res := askGLMWith(p, http.Header{"Accept-Encoding": {"gzip, deflate, br"}})
	if res.Code != http.StatusOK || len(dashscope.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("status=%d dashscope=%d good=%d body=%q", res.Code, len(dashscope.seen()), len(good.seen()), res.Body.String())
	}
	if out := logs.String(); !strings.Contains(out, "refused the request (<400> internalerror.algo.invalidparameter: range of input length") {
		t.Fatalf("the compressed refusal was not read:\n%s", out)
	}
}

// When every upstream refuses, the client gets the refusal readable: the bytes
// it receives and the headers describing them must agree.
func TestCompressedRefusalReachesTheClientDecoded(t *testing.T) {
	dashscope := recordUpstream(t, answerGzip(t, http.StatusBadRequest, dashscopeInputTooLong))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("dashscope", dashscope, "glm-5.3", 1)}
	})
	res := askGLMWith(p, http.Header{"Accept-Encoding": {"gzip"}})
	if res.Code != http.StatusBadRequest || res.Header().Get("Content-Encoding") != "" || !strings.Contains(res.Body.String(), "Range of input length") {
		t.Fatalf("status=%d encoding=%q body=%q", res.Code, res.Header().Get("Content-Encoding"), res.Body.String())
	}
}

func TestUpstreamsAreAskedForPlainBodies(t *testing.T) {
	var asked atomic.Value
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		asked.Store(r.Header.Get("Accept-Encoding"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okCompletion))
	}))
	defer upstream.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, Type: "openai", BaseURL: upstream.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"k"}}}
	})
	if res := askGLMWith(p, http.Header{"Accept-Encoding": {"gzip, br"}}); res.Code != http.StatusOK {
		t.Fatalf("status=%d", res.Code)
	}
	if got, _ := asked.Load().(string); got != "identity" {
		t.Fatalf("Accept-Encoding sent upstream = %q", got)
	}
}

// One upstream refusing glm-5.3 used to be asked first again on every request:
// all live upstreams share one priority and it kept its health rank. After a
// refusal it goes last for this model, so the next requests skip straight to
// the upstream that answers.
func TestRefusingUpstreamGoesLastOnLaterRequests(t *testing.T) {
	logs := captureServerLog(t)
	refusing := recordUpstream(t, answerJSON(http.StatusBadRequest, llm7InvalidRequest))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-refusing", refusing, "glm-5.3", 10), upstreamFor("b-good", good, "glm-5.3", 10)}
	})
	// Both have answered before (another model), so health alone cannot tell them apart.
	for _, id := range []string{"a-refusing", "b-good"} {
		p.Health.MarkSuccess(upstreamByID(m, id), "other-model")
	}
	for i := 0; i < 4; i++ {
		if res := askGLM(p); res.Code != http.StatusOK {
			t.Fatalf("request %d: status=%d body=%s", i+1, res.Code, res.Body.String())
		}
	}
	if n := len(refusing.seen()); n != 1 {
		t.Fatalf("the refusing upstream was asked %d times in 4 requests", n)
	}
	if out := logs.String(); !strings.Contains(out, "asking the other upstreams first; it goes last for this model for 2m0s") {
		t.Fatalf("the penalty is not explained:\n%s", out)
	}
}

// fumuyun cut NL's streams after they had started, again and again. The client
// keeps its partial answer, and the next request starts elsewhere.
func TestBrokenStreamSendsTheNextRequestElsewhere(t *testing.T) {
	logs := captureServerLog(t)
	var breaking atomic.Int32
	cut := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		breaking.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		// The same-model continuation is refused; the broken stream must then
		// close cleanly and the next request must start elsewhere.
		if breaking.Load() > 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":{"message":"continuation unavailable"}}`)
			return
		}
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"par\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		// Break after the gateway has actually committed useful output. An
		// immediate break inside the opening hold can now fail over safely.
		time.Sleep(streamHoldTime + 50*time.Millisecond)
		conn, _, err := w.(http.Hijacker).Hijack()
		if err == nil {
			conn.Close()
		}
	}))
	defer cut.Close()
	whole := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"whole\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer whole.Close()
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			{ID: "a-cut", Enabled: true, Type: "openai", BaseURL: cut.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"cut-key"}},
			{ID: "b-whole", Enabled: true, Type: "openai", BaseURL: whole.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"whole-key"}},
		}
	})
	for _, id := range []string{"a-cut", "b-whole"} {
		p.Health.MarkSuccess(upstreamByID(m, id), "other-model")
	}
	ask := func() string {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","stream":true,"messages":[]}`))
		req.Header.Set("Authorization", "Bearer gateway-key")
		res := httptest.NewRecorder()
		p.ServeOpenAI(res, req)
		return res.Body.String()
	}
	if first := ask(); !strings.Contains(first, "par") {
		t.Fatalf("the first request should have started on a-cut: %q", first)
	}
	for i := 0; i < 3; i++ {
		if next := ask(); !strings.Contains(next, "whole") {
			t.Fatalf("request %d went back to the broken stream: %q", i+2, next)
		}
	}
	// One continuation on the same upstream is the resume path; a second
	// request must never go back to the breaking upstream.
	if n := breaking.Load(); n != 2 {
		t.Fatalf("the breaking upstream was asked %d times", n)
	}
	if out := logs.String(); !strings.Contains(out, "the stream broke after the response had started; the client got a partial answer; it goes last for this model for 2m0s") {
		t.Fatalf("the broken stream is not explained:\n%s", out)
	}
}

// NL's 1.8 MB history made fumuyun, tokenhub and z-ai miss the response-start
// deadline; each miss rested the whole endpoint, persisted and doubling, for MD
// too. A slow start with a huge prompt now rests only that model, in memory.
func TestSlowStartWithAHugePromptDoesNotRestTheEndpoint(t *testing.T) {
	defer func(old int) { largeRequestBytes = old }(largeRequestBytes)
	largeRequestBytes = 1 << 10
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices a closed connection once the body was read.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
		case <-time.After(5 * time.Second):
		}
	}))
	defer slow.Close()
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Routing.ResponseStartTimeoutSeconds = 1
		c.Upstreams = []*config.Upstream{
			{ID: "a-slow", Enabled: true, Type: "openai", BaseURL: slow.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"slow-key"}},
			upstreamFor("b-good", good, "glm-5.3", 0),
		}
	})
	history := strings.Repeat("x", 2<<10)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"glm-5.3","messages":[{"role":"user","content":%q}]}`, history)))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%s", res.Code, len(good.seen()), res.Body.String())
	}
	if rank := p.Health.FailureRank(upstreamByID(m, "a-slow"), "glm-5.3"); rank != 1 {
		t.Fatalf("the slow upstream should rest for this model in memory, rank = %d", rank)
	}
}

// A refusal no rule recognises proves nothing about the request: a relay's own
// wording or an odd status must not end a request other upstreams can serve.
func TestUnrecognisedRefusalMovesToTheNextUpstream(t *testing.T) {
	odd := recordUpstream(t, answerJSON(http.StatusUnprocessableEntity, `{"error":{"message":"upstream said no"}}`))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-odd", odd, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
	})
	if res := askGLM(p); res.Code != http.StatusOK || len(odd.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("status=%d odd=%d good=%d body=%s", res.Code, len(odd.seen()), len(good.seen()), res.Body.String())
	}
}

// Providers serve the same model with different context windows: one that
// cannot fit a long agent history must not end the request.
func TestContextLimitOfOneProviderMovesToTheNextUpstream(t *testing.T) {
	small := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"message":"This model's maximum context length is 131072 tokens. However, your messages resulted in 501234 tokens. Please reduce the length of the messages.","type":"invalid_request_error","param":"messages","code":"context_length_exceeded"}}`))
	large := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-small", small, "glm-5.3", 1), upstreamFor("b-large", large, "glm-5.3", 2)}
	})
	if res := askGLM(p); res.Code != http.StatusOK || len(large.seen()) != 1 {
		t.Fatalf("status=%d large=%d body=%s", res.Code, len(large.seen()), res.Body.String())
	}
}
