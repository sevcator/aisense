package proxy

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
)

// Captured from llm7.io for a plain text request to glm-5.3-flash.
const llm7InvalidRequest = `{"error":{"message":"Invalid request.","type":"invalid_request_error","param":null,"code":"invalid_request"}}`

// One upstream answering a bare "Invalid request." must not end a request that
// thirty other upstreams can serve.
func TestBareInvalidRequestFromOneUpstreamDoesNotEndTheRequest(t *testing.T) {
	logs := captureServerLog(t)
	broken := recordUpstream(t, answerJSON(http.StatusBadRequest, llm7InvalidRequest))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("llm7", broken, "glm-5.3-flash", 1), upstreamFor("good", good, "glm-5.3-flash", 2)}
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(broken.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("status=%d broken=%d good=%d body=%s", res.Code, len(broken.seen()), len(good.seen()), res.Body.String())
	}
	if out := logs.String(); !strings.Contains(out, "key glm-5.3-flash via llm7") || !strings.Contains(out, "refused the request (invalid request.") {
		t.Fatalf("the refusal is not explained:\n%s", out)
	}
}

// When every upstream refuses, the client hears the first refusal promptly:
// each upstream is asked once and the request does not keep cycling.
func TestRefusalIsAnsweredWhenNoUpstreamAccepts(t *testing.T) {
	first := recordUpstream(t, answerJSON(http.StatusBadRequest, llm7InvalidRequest))
	second := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"message":"bad request","type":"invalid_request_error"}}`))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("first", first, "glm-5.3-flash", 1), upstreamFor("second", second, "glm-5.3-flash", 2)}
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	start := time.Now()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusBadRequest || !strings.Contains(res.Body.String(), "Invalid request.") {
		t.Fatalf("the first refusal must reach the client: status=%d body=%s", res.Code, res.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the request kept cycling for %s", elapsed)
	}
	if len(first.seen()) != 1 || len(second.seen()) != 1 {
		t.Fatalf("each upstream is asked once: first=%d second=%d", len(first.seen()), len(second.seen()))
	}
}

func askFlash(p *Proxy) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

// restKey rests an upstream's key for the model, as a spent quota would.

// Hermes got opencode's 400 "Model is unavailable." as a final answer while
// every other Claude route was only resting, and does not retry a 400. One
// provider's refusal now waits for the resting routes.
func TestOneRefusalWaitsForRestingRoutes(t *testing.T) {
	refusing := recordUpstream(t, answerJSON(http.StatusBadRequest, llm7InvalidRequest))
	resting := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-refusing", refusing, "glm-5.3-flash", 1), upstreamFor("b-resting", resting, "glm-5.3-flash", 2)}
	})
	if res := askFlash(p); res.Code != http.StatusOK || len(resting.seen()) != 1 || len(refusing.seen()) != 1 {
		t.Fatalf("status=%d refusing=%d resting=%d body=%s", res.Code, len(refusing.seen()), len(resting.seen()), res.Body.String())
	}
}

// Providers on two hosts refusing the same request is a verdict on the
// request: it ends without waiting for the resting routes.
func TestBareRefusalsStillAllowAnotherProviderToAnswer(t *testing.T) {
	first := recordUpstream(t, answerJSON(http.StatusBadRequest, llm7InvalidRequest))
	second := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"message":"bad request","type":"invalid_request_error"}}`))
	resting := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-first", first, "glm-5.3-flash", 1), upstreamFor("b-second", second, "glm-5.3-flash", 2), upstreamFor("c-resting", resting, "glm-5.3-flash", 3)}
	})
	start := time.Now()
	res := askFlash(p)
	if res.Code != http.StatusOK || len(resting.seen()) != 1 {
		t.Fatalf("status=%d resting=%d body=%s", res.Code, len(resting.seen()), res.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("waited %s for routes that rest", elapsed)
	}
}

// opencode's answer itself is a model that cannot be served there: the model
// rests on that route and the next upstream gets a turn before another key.
// Other spellings do not renew its startup allowance.
func TestModelUnavailableAnswerRestsTheModelThere(t *testing.T) {
	captureServerLog(t)
	opencode := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"message":"Upstream request failed: Model is unavailable.","type":"server_error"}}`))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, m := newTestGateway(t, func(c *config.Config) {
		up := upstreamFor("a-opencode", opencode, "glm-5.3-flash", 1)
		up.APIKeys = append(up.APIKeys, "a-opencode-key-2")
		c.Upstreams = []*config.Upstream{up, upstreamFor("b-good", good, "glm-5.3-flash", 2)}
	})
	if res := askFlash(p); res.Code != http.StatusOK || len(good.seen()) != 1 || len(opencode.seen()) != 1 {
		t.Fatalf("status=%d opencode=%d good=%d body=%s", res.Code, len(opencode.seen()), len(good.seen()), res.Body.String())
	}
	if p.Health.FailureRank(upstreamByID(m, "a-opencode"), "glm-5.3-flash") != 1 {
		t.Fatal("unavailable model was not isolated")
	}

}

// MD's request at 08:42: an Anthropic-only upstream needs the chat request
// converted, and the converter cannot carry reasoning_effort. That is this
// upstream's limitation, not the client's mistake: the next upstream answers.
func TestConversionFailureMovesToTheNextUpstream(t *testing.T) {
	anthropicOnly := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path != "/v1/messages" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"messages must be an array"}}`))
	}))
	defer anthropicOnly.Close()
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			{ID: "z-ai-2", Enabled: true, Type: "anthropic", BaseURL: anthropicOnly.URL + "/v1/messages", Models: []string{"glm-5.3-flash"}, AuthMode: "swap", APIKeys: []string{"z-key"}, Priority: 1},
			upstreamFor("good", good, "glm-5.3-flash", 2),
		}
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","reasoning_effort":"high","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%s", res.Code, len(good.seen()), res.Body.String())
	}
}

// MD's case (10:08, 12:01): z-ai-3 answers glm-5.3-flash with HTTP 400
// "this model always engages in thinking … please use low, high, or max" while
// other upstreams serve it. The client must not receive that refusal.
func TestThinkingModeRefusalMovesToTheNextUpstream(t *testing.T) {
	refusing := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"code":"1210","message":"This model always engages in thinking and cannot be disabled; please use low, high, or max"}}`))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("zai3", refusing, "glm-5.3-flash", 1), upstreamFor("good", good, "glm-5.3-flash", 2)}
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3-flash","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	req.Header.Set("Content-Type", "application/json")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%s", res.Code, len(good.seen()), res.Body.String())
	}
}

// Upstreams with more ready keys go before upstreams with fewer ready keys
// at the same priority. A quarantined upstream is skipped entirely.

// An upstream where every key is quarantined for the model must not be tried
// at all — not even as a last resort. The next upstream answers instead.

// MD's case: an upstream says the model cannot read images, but the request
// has no image part to replace (only a tool schema mentions an image). The
// refusal must not end the request either.
func TestImageRefusalWithoutImagePartsMovesOn(t *testing.T) {
	refusing := recordUpstream(t, answerJSON(http.StatusBadRequest, `{"error":{"message":"Model 'glm-5.3-flash' does not support vision input.","code":"unsupported_model_feature","type":"invalid_request_error"}}`))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("llm7", refusing, "glm-5.3-flash", 1), upstreamFor("good", good, "glm-5.3-flash", 2)}
	})
	body := `{"model":"glm-5.3-flash","tools":[{"type":"function","function":{"name":"send_photo","parameters":{"type":"object","properties":{"image":{"type":"string"}}}}}],"messages":[{"role":"user","content":"hi"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%s", res.Code, len(good.seen()), res.Body.String())
	}
}
