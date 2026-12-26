package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

// Bodies are captured from real providers (aisense-test-debug dumps).
const (
	commandcodeOpenAISpent    = `{"error":{"code":"BAD_REQUEST","message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error"}}`
	commandcodeAnthropicSpent = `{"error":{"message":"You have insufficient credits to make this request. Please purchase more credits to continue using the service.","type":"invalid_request_error"},"type":"error"}`
	dashscopeArrearage        = `{"error":{"code":"Arrearage","message":"Access denied, please make sure your account is in good standing. For details, see: https://help.aliyun.com/zh/model-studio/error-code#overdue-payment","param":null,"type":"Arrearage"},"id":"chatcmpl-952fd888","request_id":"952fd888"}`
	cloudflareTunnelDown      = `{"cloudflare_error":true,"detail":"The host is configured as a Cloudflare Tunnel, but Cloudflare is currently unable to reach it.","error_category":"config","error_code":1033,"error_name":"tunnel_error","owner_action_required":true,"retry_after":120,"retryable":true,"status":530}`
)

const okCompletion = `{"choices":[{"message":{"role":"assistant","content":"ok"}}]}`

func askGLM(p *Proxy) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","messages":[]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

// failingThenGood serves status/body from the first upstream and a normal
// completion from the second, counting calls to each.
func failingThenGood(t *testing.T, status int, body string) (p *Proxy, m *config.Manager, failingCalls, goodCalls *atomic.Int32) {
	t.Helper()
	failingCalls, goodCalls = new(atomic.Int32), new(atomic.Int32)
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		failingCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(failing.Close)
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		goodCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(okCompletion))
	}))
	t.Cleanup(good.Close)
	p, m = newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			{ID: "failing", Enabled: true, Type: "openai", BaseURL: failing.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"failing-key"}},
			{ID: "good", Enabled: true, Type: "openai", BaseURL: good.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"good-key"}},
		}
	})
	return p, m, failingCalls, goodCalls
}

// A relay that copies Anthropic's wording answers a spent balance with HTTP 400
// and a bare "invalid_request_error". The client must get the next upstream's
// answer, and the spent key must rest instead of being asked on every request.
func TestSpentBalance400FailsOverAndCoolsTheKey(t *testing.T) {
	for _, tc := range []struct{ name, body string }{
		{"openai style", commandcodeOpenAISpent},
		{"anthropic style", commandcodeAnthropicSpent},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, m, failing, good := failingThenGood(t, http.StatusBadRequest, tc.body)
			res := askGLM(p)
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
				t.Fatalf("the client received the upstream billing error: status=%d body=%s", res.Code, res.Body.String())
			}
			if failing.Load() == 0 {
				t.Fatal("the spent upstream was never asked, so the test proves nothing")
			}
			if !p.allCredentialsCooling(m.Get().Upstreams[0]) {
				t.Fatal("credential was not cooled down")
			}
			asked := failing.Load()
			if res := askGLM(p); res.Code != http.StatusOK {
				t.Fatalf("second request: status=%d body=%s", res.Code, res.Body.String())
			}
			if failing.Load() != asked {
				t.Fatalf("the resting key was asked again (%d -> %d calls)", asked, failing.Load())
			}
			if good.Load() < 2 {
				t.Fatalf("the healthy upstream served %d requests, want 2", good.Load())
			}
		})
	}
}

// Cloudflare answers 52x/530 when the origin or its tunnel is unreachable. That
// is an outage of the API base, never an answer the client should receive.
func TestCloudflareOriginErrorsFailOverToNextUpstream(t *testing.T) {
	for _, status := range []int{520, 521, 522, 523, 524, 525, 526, 530} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			p, _, failing, _ := failingThenGood(t, status, cloudflareTunnelDown)
			res := askGLM(p)
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
				t.Fatalf("the client received the Cloudflare error: status=%d body=%s", res.Code, res.Body.String())
			}
			if failing.Load() == 0 {
				t.Fatal("the failing upstream was never asked, so the test proves nothing")
			}
		})
	}
}

// DashScope answers an account in arrears with HTTP 400 and code "Arrearage".
// The key is spent for now: it must rest and the request must move on.
func TestOverdueAccount400FailsOverAndCoolsTheKey(t *testing.T) {
	p, m, failing, _ := failingThenGood(t, http.StatusBadRequest, dashscopeArrearage)
	res := askGLM(p)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
		t.Fatalf("the client received the overdue-account error: status=%d body=%s", res.Code, res.Body.String())
	}
	if failing.Load() == 0 {
		t.Fatal("the failing upstream was never asked, so the test proves nothing")
	}
	if !p.allCredentialsCooling(m.Get().Upstreams[0]) {
		t.Fatal("credential was not cooled down")
	}
}

// Z.ai's Anthropic endpoint (captured 09:04): HTTP 200 carrying a failure
// envelope. The client must get the next upstream's answer; the key rests but
// is kept, because the failure may be the endpoint's header style, not the key.
func TestDisguisedAuthFailureFailsOverWithoutDeletingTheKey(t *testing.T) {
	p, m, failing, good := failingThenGood(t, http.StatusOK, `{"code":401,"msg":"Authentication Failed","success":false}`)
	res := askGLM(p)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) || failing.Load() == 0 || good.Load() != 1 {
		t.Fatalf("status=%d failing=%d good=%d body=%s", res.Code, failing.Load(), good.Load(), res.Body.String())
	}
	up := m.Get().Upstreams[0]
	if len(up.APIKeys) != 1 || up.APIKeys[0] != "failing-key" {
		t.Fatalf("a disguised error must not delete the key: %v", up.APIKeys)
	}
	if !p.allCredentialsCooling(up) {
		t.Fatal("credential was not cooled down")
	}
}

const unknownCreditLimit = `{"error":{"type":"invalid_request_error","message":"Unknown parameter: 'credit_limit'"}}`

// Providers disagree about fields: one that rejects a parameter another accepts
// must not end the request. The refusal is not a spent key either, so nothing
// is cooled although the text mentions a billing-looking field.
func TestNamedFieldRefusalFromOneProviderMovesOn(t *testing.T) {
	p, m, failing, good := failingThenGood(t, http.StatusBadRequest, unknownCreditLimit)
	res := askGLM(p)
	if res.Code != http.StatusOK || failing.Load() != 1 || good.Load() != 1 {
		t.Fatalf("status=%d failing=%d good=%d body=%s", res.Code, failing.Load(), good.Load(), res.Body.String())
	}
	if p.allCredentialsCooling(m.Get().Upstreams[0]) {
		t.Fatal("field refusal cooled the credential")
	}
}

// Once providers on three hosts name the same mistake it is the client's: the
// client hears it, and the rest of the pool is not walked.
func TestNamedFieldRefusalAgreedByThreeProvidersReachesTheClient(t *testing.T) {
	var strict []*recordedUpstream
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		for i := 0; i < namedRefusalProof; i++ {
			u := recordUpstream(t, answerJSON(http.StatusBadRequest, unknownCreditLimit))
			strict = append(strict, u)
			c.Upstreams = append(c.Upstreams, upstreamFor(fmt.Sprintf("strict-%d", i), u, "glm-5.3", 1))
		}
		c.Upstreams = append(c.Upstreams, upstreamFor("good", good, "glm-5.3", 2))
	})
	res := askGLM(p)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "credit_limit") {
		t.Fatalf("an agreed client mistake must reach the client: status=%d body=%s", res.Code, res.Body.String())
	}
	for i, u := range strict {
		if n := len(u.seen()); n != 1 {
			t.Fatalf("strict-%d asked %d times", i, n)
		}
	}
	if n := len(good.seen()); n != 0 {
		t.Fatalf("the pool was walked past the agreement: good asked %d times", n)
	}
}

// Entries for one provider (z-ai, z-ai-2, z-ai-3) share its host and its
// opinion: their refusals together are one vote, not three.
func TestNamedFieldRefusalsFromOneHostCountOnce(t *testing.T) {
	shared := recordUpstream(t, answerJSON(http.StatusBadRequest, unknownCreditLimit))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		for i := 0; i < namedRefusalProof; i++ {
			// One host, one base path per entry, as api.z.ai/api/paas/v4 and
			// api.z.ai/api/anthropic are (identical URLs would be merged).
			up := upstreamFor(fmt.Sprintf("z-ai-%d", i), shared, "glm-5.3", 1)
			up.BaseURL = fmt.Sprintf("%s/route-%d/v1", shared.srv.URL, i)
			c.Upstreams = append(c.Upstreams, up)
		}
		c.Upstreams = append(c.Upstreams, upstreamFor("good", good, "glm-5.3", 2))
	})
	if res := askGLM(p); res.Code != http.StatusOK || len(shared.seen()) != namedRefusalProof || len(good.seen()) != 1 {
		t.Fatalf("status=%d shared=%d good=%d body=%s", res.Code, len(shared.seen()), len(good.seen()), res.Body.String())
	}
}
