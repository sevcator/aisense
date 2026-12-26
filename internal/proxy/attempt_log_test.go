package proxy

import (
	"context"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func captureServerLog(t *testing.T) *syncBuffer {
	t.Helper()
	buf := &syncBuffer{}
	prev := log.Writer()
	log.SetOutput(buf)
	t.Cleanup(func() { log.SetOutput(prev) })
	return buf
}

// A failed attempt must be explained by the server log: who asked, which
// upstream, the status and the policy's answer. Never a credential or a prompt.
func TestFailedAttemptIsLoggedWithoutSecrets(t *testing.T) {
	logs := captureServerLog(t)
	p, _, failing, _ := failingThenGood(t, http.StatusBadRequest, commandcodeOpenAISpent)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[{"role":"user","content":"my-private-prompt"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || failing.Load() == 0 {
		t.Fatalf("setup: status=%d failing calls=%d", res.Code, failing.Load())
	}
	text := logs.String()
	for _, want := range []string{"key glm-5.3 via failing key:", "HTTP 400: quota exhausted; trying the next route"} {
		if !strings.Contains(text, want) {
			t.Errorf("the log does not explain the failed attempt (missing %q):\n%s", want, text)
		}
	}
	for _, secret := range []string{"failing-key", "good-key", "gateway-key", "my-private-prompt", "insufficient credits"} {
		if strings.Contains(text, secret) {
			t.Errorf("the log leaked %q:\n%s", secret, text)
		}
	}
}

// A response that reaches the client is the one place the provider's own error
// message is worth keeping: it is the whole diagnosis.
func TestTerminalResponseLogsTheProviderMessage(t *testing.T) {
	logs := captureServerLog(t)
	p, _ := newTestGateway(t, func(c *config.Config) {
		for i := 0; i < namedRefusalProof; i++ {
			u := recordUpstream(t, answerJSON(http.StatusBadRequest, unknownCreditLimit))
			c.Upstreams = append(c.Upstreams, upstreamFor(fmt.Sprintf("strict-%d", i), u, "glm-5.3", 1))
		}
	})
	if res := askGLM(p); res.Code != http.StatusBadRequest {
		t.Fatalf("status=%d", res.Code)
	}
	text := logs.String()
	for _, want := range []string{
		"returned to the client: unknown parameter: 'credit_limit'",
		// The outcome line says what the error cost, and never "answered by".
		"key glm-5.3 ended with HTTP 400 from strict-",
	} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in:\n%s", want, text)
		}
	}
	if strings.Contains(text, "answered by") {
		t.Fatalf("an error is not an answer:\n%s", text)
	}
}

// A client that disconnects while the router is still working is exactly the
// failure the client reports as "failed after retries"; it must leave a trace.
func TestClientGivingUpIsLogged(t *testing.T) {
	logs := captureServerLog(t)
	hung := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The server only notices a closed connection once the body was read.
		_, _ = io.Copy(io.Discard, r.Body)
		<-r.Context().Done()
	}))
	defer hung.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{{ID: "hung", Enabled: true, Type: "openai", BaseURL: hung.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"k"}}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer gateway-key")
	p.ServeOpenAI(httptest.NewRecorder(), req)
	want := "key glm-5.3: the client gave up after"
	if text := logs.String(); !strings.Contains(text, want) || !strings.Contains(text, "no upstream had answered") {
		t.Fatalf("missing %q in:\n%s", want, text)
	}
}

// A request that had to walk past many dead upstreams is answered, but the log
// says how hard it was, so a slow client report can be explained.
func TestLongWalkIsLoggedWhenFinallyAnswered(t *testing.T) {
	logs := captureServerLog(t)
	// Health is tracked per endpoint, so each spent upstream needs its own address.
	var spent []*httptest.Server
	for i := 0; i < 6; i++ {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":{"message":"insufficient balance"}}`))
		}))
		defer s.Close()
		spent = append(spent, s)
	}
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okCompletion))
	}))
	defer good.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		// Force the legacy complete walk: bounded measured-first exploration may
		// find the working route sooner, which is not a logging regression.

		for i, s := range spent {
			c.Upstreams = append(c.Upstreams, &config.Upstream{ID: fmt.Sprintf("spent-%d", i), Enabled: true, Type: "openai", BaseURL: s.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{fmt.Sprintf("spent-key-%d", i)}})
		}
		// Ties are ordered by upstream ID, so this one is asked last.
		c.Upstreams = append(c.Upstreams, &config.Upstream{ID: "z-good", Enabled: true, Type: "openai", BaseURL: good.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"good-key"}})
	})
	if res := askGLM(p); res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	text := logs.String()
	if !strings.Contains(text, "key glm-5.3 answered by z-good after 7 attempts in") || !strings.Contains(text, "quota exhausted ×6") {
		t.Fatalf("the long walk is not explained:\n%s", text)
	}
}
