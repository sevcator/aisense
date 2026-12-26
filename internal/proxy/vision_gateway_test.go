package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

type recordedUpstream struct {
	srv    *httptest.Server
	mu     sync.Mutex
	bodies []string
}

func recordUpstream(t *testing.T, answer func(w http.ResponseWriter, r *http.Request, body string)) *recordedUpstream {
	t.Helper()
	u := &recordedUpstream{}
	u.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		u.mu.Lock()
		u.bodies = append(u.bodies, string(b))
		u.mu.Unlock()
		answer(w, r, string(b))
	}))
	t.Cleanup(u.srv.Close)
	return u
}

func (u *recordedUpstream) seen() []string {
	u.mu.Lock()
	defer u.mu.Unlock()
	return append([]string(nil), u.bodies...)
}

func answerJSON(status int, body string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}
}

func upstreamFor(id string, u *recordedUpstream, model string, priority int) *config.Upstream {
	return &config.Upstream{ID: id, Enabled: true, Type: "openai", BaseURL: u.srv.URL, Models: []string{model}, AuthMode: "swap", APIKeys: []string{id + "-key"}, Priority: priority}
}

func upstreamByID(m *config.Manager, id string) *config.Upstream {
	for _, up := range m.Get().Upstreams {
		if up.ID == id {
			return up
		}
	}
	return nil
}

const imageTurn = `{"model":%q,"stream":%v,"messages":[{"role":"user","content":[{"type":"text","text":"what is on screen?"},{"type":"image_url","image_url":{"url":"` + pngData + `"}}]}]}`

func askWithImage(p *Proxy, model string, stream bool) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(imageTurn, model, stream)))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

const note = "[image omitted: this model cannot read images]"

// The user's choice: an image turn for text-only glm-5.3 is answered by a
// vision GLM model, which gets the image; glm-5.3 is not asked at all.
func TestImageTurnIsAnsweredByAVisionModel(t *testing.T) {
	logs := captureServerLog(t)
	vision := recordUpstream(t, answerJSON(200, okCompletion))
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("vision", vision, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	got := vision.seen()
	if len(got) != 1 || !strings.Contains(got[0], `"image_url"`) || !strings.Contains(got[0], `"model":"glm-5v-turbo"`) {
		t.Fatalf("the vision model must get the image under its own name: %v", got)
	}
	if n := len(text.seen()); n != 0 {
		t.Fatalf("glm-5.3 was asked %d times", n)
	}
	out := logs.String()
	for _, want := range []string{"key glm-5.3 cannot read images; trying glm-5v-turbo, glm-4.6v, glm-4.5v first [1 images", "key glm-5.3 answered by vision (glm-5v-turbo)"} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
	for _, secret := range []string{"base64", "iVBOR", "what is on screen"} {
		if strings.Contains(out, secret) {
			t.Errorf("the log leaked %q:\n%s", secret, out)
		}
	}
}

// When no vision model answers — spent, refusing the request, or down — the
// requested model answers with notes in place of the images. A refusal from a
// model the client never asked for is not handed to the client and rests nothing.
func TestImageTurnFallsBackToTheTextModelWithoutImages(t *testing.T) {
	logs := captureServerLog(t)
	spent := recordUpstream(t, answerJSON(402, `{"error":{"message":"insufficient balance"}}`))
	picky := recordUpstream(t, answerJSON(400, `{"error":{"message":"tools are not supported for this model","type":"invalid_request_error"}}`))
	broken := recordUpstream(t, answerJSON(500, `{"error":{"message":"internal error"}}`))
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			upstreamFor("spent", spent, "glm-5v-turbo", 1), upstreamFor("picky", picky, "glm-4.6v", 2),
			upstreamFor("broken", broken, "glm-4.5v", 3), upstreamFor("text", text, "glm-5.3", 4),
		}
	})
	if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	got := text.seen()
	if len(got) != 1 || strings.Contains(got[0], "image_url") || strings.Contains(got[0], "base64") || !strings.Contains(got[0], note) || !strings.Contains(got[0], "what is on screen?") {
		t.Fatalf("glm-5.3 must get the text with a note instead of the image: %v", got)
	}
	for name, u := range map[string]*recordedUpstream{"spent": spent, "picky": picky, "broken": broken} {
		if n := len(u.seen()); n != 1 {
			t.Errorf("%s asked %d times, want once", name, n)
		}
	}
	out := logs.String()
	for _, want := range []string{
		"key glm-4.6v via picky skipped for image requests: HTTP 400 (tools are not supported",
		"key glm-5.3: no vision model answered; sending it without the 1 images",
		"key glm-5.3 answered by text after",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("missing %q in:\n%s", want, out)
		}
	}
}

// A model nobody declared text-only that refuses images is asked once more,
// on the same upstream, with notes instead of images. The refusal rests
// nothing: the same upstream serves text requests as before.
func TestUndeclaredModelRefusingImagesIsAskedAgainWithoutThem(t *testing.T) {
	logs := captureServerLog(t)
	u := recordUpstream(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "image_url") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"Model 'kimi-k3' does not support vision input.","code":"unsupported_model_feature","type":"invalid_request_error"}}`)
			return
		}
		_, _ = io.WriteString(w, okCompletion)
	})
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Models.VisionFallbacks = map[string][]string{}
		c.Upstreams = []*config.Upstream{upstreamFor("kimi", u, "kimi-k3", 1)}
	})
	if res := askWithImage(p, "kimi-k3", false); res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	got := u.seen()
	if len(got) != 2 || !strings.Contains(got[0], "image_url") || strings.Contains(got[1], "image_url") || !strings.Contains(got[1], note) {
		t.Fatalf("want the image request, then the same request with a note: %v", got)
	}
	if out := logs.String(); !strings.Contains(out, "key kimi-k3: kimi cannot read images; sending it without the 1 images") {
		t.Fatalf("the retry is not explained:\n%s", out)
	}
}

// "No endpoints found that support image input" (OpenRouter answers 404) from a
// vision fallback must not rest that endpoint for every client.
func TestImageRefusalFromAFallbackRestsNothing(t *testing.T) {
	refusing := recordUpstream(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "image_url") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"No endpoints found that support image input","code":404}}`)
			return
		}
		_, _ = io.WriteString(w, okCompletion)
	})
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("refusing", refusing, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK || len(text.seen()) != 1 {
		t.Fatalf("status=%d text calls=%d", res.Code, len(text.seen()))
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5v-turbo","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(refusing.seen()) != 2 {
		t.Fatalf("a text request must still reach that upstream: status=%d calls=%d", res.Code, len(refusing.seen()))
	}
}

// Every turn after a screenshot carries it again. A vision route that refused
// it is left out of image requests for a while, so later turns do not upload
// the images to it again; text requests still reach it.
func TestRefusedFallbackRouteIsNotAskedAgainSoon(t *testing.T) {
	picky := recordUpstream(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(body, "image_url") {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"provider returned error","type":"invalid_request_error"}}`)
			return
		}
		_, _ = io.WriteString(w, okCompletion)
	})
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("picky", picky, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	for turn := 1; turn <= 2; turn++ {
		if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK {
			t.Fatalf("turn %d: status=%d body=%s", turn, res.Code, res.Body.String())
		}
	}
	if n := len(picky.seen()); n != 1 {
		t.Fatalf("the refusing route got the images %d times, want once", n)
	}
	if n := len(text.seen()); n != 2 {
		t.Fatalf("glm-5.3 answered %d turns, want 2", n)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5v-turbo","messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(picky.seen()) != 2 {
		t.Fatalf("a text request must still reach that route: status=%d calls=%d", res.Code, len(picky.seen()))
	}
}

// Upstreams that take any model name ("*") are not asked for a vision fallback:
// in practice they fail it, and each try uploads the images again.
func TestVisionFallbacksUseOnlyUpstreamsThatListTheModel(t *testing.T) {
	anything := recordUpstream(t, answerJSON(200, okCompletion))
	vision := recordUpstream(t, answerJSON(200, okCompletion))
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		wild := upstreamFor("anything", anything, "*", 1)
		c.Upstreams = []*config.Upstream{wild, upstreamFor("vision", vision, "glm-4.6v", 2), upstreamFor("text", text, "glm-5.3", 3)}
	})
	if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if n := len(anything.seen()); n != 0 {
		t.Fatalf("the wildcard upstream got the images %d times", n)
	}
	if got := vision.seen(); len(got) != 1 || !strings.Contains(got[0], "image_url") {
		t.Fatalf("the listed vision model must answer: %v", got)
	}
}

// A vision fallback that never starts answering is cut off by the request's
// fallback budget, so glm-5.3 still answers before the client gives up.
func TestSlowVisionFallbackIsCutOffByTheBudget(t *testing.T) {
	budget, floor := visionFallbackBudget, visionAttemptFloor
	visionFallbackBudget, visionAttemptFloor = 300*time.Millisecond, 100*time.Millisecond
	t.Cleanup(func() { visionFallbackBudget, visionAttemptFloor = budget, floor })
	hung := recordUpstream(t, func(_ http.ResponseWriter, r *http.Request, _ string) { <-r.Context().Done() })
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("hung", hung, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	start := time.Now()
	if res := askWithImage(p, "glm-5.3", false); res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("the hung fallback held the request for %s", elapsed)
	}
	if len(hung.seen()) != 1 || len(text.seen()) != 1 {
		t.Fatalf("hung=%d text=%d", len(hung.seen()), len(text.seen()))
	}
}

// MD's failure: llm7's "model is currently unavailable" must move the request
// to the next upstream instead of ending it.
func TestModelUnavailable400MovesToTheNextUpstream(t *testing.T) {
	p, m, failing, good := failingThenGood(t, http.StatusBadRequest, `{"error":{"message":"Model 'glm-5.3' is currently unavailable.","code":"model_unavailable","type":"invalid_request_error"}}`)
	if res := askGLM(p); res.Code != http.StatusOK || failing.Load() == 0 || good.Load() != 1 {
		t.Fatalf("status=%d failing=%d good=%d body=%s", res.Code, failing.Load(), good.Load(), res.Body.String())
	}
	if p.Health.FailureRank(m.Get().Upstreams[0], "glm-5.3") != 1 {
		t.Fatal("unavailable model was not isolated")
	}

}

// An Anthropic client sending a screenshot inside a tool result to a model
// served only by an OpenAI-style upstream: the converter carries text only, so
// the note is what makes the request possible at all.
func TestAnthropicToolResultImageReachesAChatOnlyUpstream(t *testing.T) {
	var mu sync.Mutex
	var real []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/chat/completions" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var b map[string]any
		_ = json.Unmarshal(raw, &b)
		w.Header().Set("Content-Type", "application/json")
		if b["model"] == nil {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"messages must be an array"}}`)
			return
		}
		mu.Lock()
		real = append(real, string(raw))
		mu.Unlock()
		_, _ = io.WriteString(w, openaiReply)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Type: "anthropic", BaseURL: api.URL + "/v1/chat/completions", APIKeys: []string{"up-key"}, Models: []string{"glm-5.3"}, Enabled: true})
	body := `{"model":"glm-5.3","max_tokens":20,"messages":[{"role":"user","content":"take a screenshot"},` +
		`{"role":"assistant","content":[{"type":"tool_use","id":"call1","name":"screenshot","input":{}}]},` +
		`{"role":"user","content":[{"type":"tool_result","tool_use_id":"call1","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"iVBORw0KGgo"}}]}]}]}`
	w := protocolRequest(p, "anthropic", body)
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "hello") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(real) != 1 || strings.Contains(real[0], "iVBORw0KGgo") || !strings.Contains(real[0], "image omitted") {
		t.Fatalf("the converted request must carry the note, not the image: %v", real)
	}
}

// A streamed answer from the vision model is the answer: once it has started,
// glm-5.3 is never asked.
func TestStreamedVisionAnswerIsFinal(t *testing.T) {
	vision := recordUpstream(t, func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, openaiStream)
	})
	text := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("vision", vision, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	res := askWithImage(p, "glm-5.3", true)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") || len(text.seen()) != 0 {
		t.Fatalf("status=%d text calls=%d body=%s", res.Code, len(text.seen()), res.Body.String())
	}
}

// Requests without images are routed exactly as before.
func TestRequestWithoutImagesIsUntouched(t *testing.T) {
	text := recordUpstream(t, answerJSON(200, okCompletion))
	vision := recordUpstream(t, answerJSON(200, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("vision", vision, "glm-5v-turbo", 1), upstreamFor("text", text, "glm-5.3", 2)}
	})
	body := `{"model":"glm-5.3","messages":[{"role":"user","content":"a plain \"image\" word"}]}`
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(vision.seen()) != 0 {
		t.Fatalf("status=%d vision calls=%d", res.Code, len(vision.seen()))
	}
	if got := text.seen(); len(got) != 1 || got[0] != string(rewriteModelInBody([]byte(body), "glm-5.3")) {
		t.Fatalf("the body changed: %v", got)
	}
}
