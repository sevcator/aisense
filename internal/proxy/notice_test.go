package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

// What api.bedrock.com.de sent client podarok for claude-opus-4.6 (2026-10-02),
// for stream requests too, ~100 ms after each request.
const (
	bedrockBalance = `{"content":[{"text":"⚠️ Insufficient balance. Please top up your account to continue using the API.","type":"text"}],"id":"msg_balance_1790960798019","model":"claude-sonnet-4-6","role":"assistant","stop_reason":"end_turn","stop_sequence":null,"type":"message","usage":{"input_tokens":0,"output_tokens":0}}`
	bedrockRate    = `{"content":[{"text":"⚠️ Rate limit exceeded — You've exceeded 60 requests per minute. Please wait 11 seconds and try again.","type":"text"}],"id":"msg_01XFDUDYJgAACzvnptvVoYEL","model":"claude-sonnet-4-6","role":"assistant","stop_reason":"end_turn","stop_sequence":null,"type":"message","usage":{"input_tokens":0,"output_tokens":0}}`
	// bozrouter/bozstorebot sends an expired-key notice as a HTTP 200 answer.
	bozExpired = "⏳ PEMBERITAHUAN PENGGUNA: Masa aktif (durasi) kunci API ini telah HABIS / EXPIRED.\n Kunci ini disediakan resmi oleh Telegram @bozstorebot (https://bozrouter.com).\n Silakan perpanjang masa aktif kunci API Anda melalui @bozstorebot untuk melanjutkan penggunaan."
)

const goodStream = "data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"real answer\"},\"finish_reason\":null}]}\n\n" +
	"data: {\"id\":\"c1\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"

func answerStream(body string) func(http.ResponseWriter, *http.Request, string) {
	return func(w http.ResponseWriter, _ *http.Request, _ string) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, body)
	}
}

func askStream(p *Proxy, model string) *httptest.ResponseRecorder {
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":%q,"stream":true,"messages":[{"role":"user","content":"hi"}]}`, model)))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	return res
}

// Hermes reported "Provider returned an empty stream with no finish_reason":
// it asked for a stream and got bedrock's JSON notice. The notice is a spent
// balance: the key rests and the next upstream answers.
func TestBalanceNoticeSentAsAnAnswerMovesToTheNextUpstream(t *testing.T) {
	logs := captureServerLog(t)
	notice := recordUpstream(t, answerJSON(http.StatusOK, bedrockBalance))
	good := recordUpstream(t, answerStream(goodStream))
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-bedrock", notice, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
	})
	res := askStream(p, "glm-5.3")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "real answer") || strings.Contains(res.Body.String(), "balance") {
		t.Fatalf("status=%d body=%q", res.Code, res.Body.String())
	}
	if len(notice.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("notice=%d good=%d", len(notice.seen()), len(good.seen()))
	}
	if !p.allCredentialsCooling(upstreamByID(m, "a-bedrock")) {
		t.Fatal("spent credential was immediately reusable")
	}
	if keys := upstreamByID(m, "a-bedrock").APIKeys; len(keys) != 1 {
		t.Fatalf("a notice must never delete the key: %v", keys)
	}
	if out := logs.String(); !strings.Contains(out, "quota exhausted; trying the next route") {
		t.Fatalf("the notice is not explained:\n%s", out)
	}
}

// bozstorebot/bozrouter sends its expired-key notice as a HTTP 200 answer. It
// must rest the credential and let the next upstream answer instead of being
// passed to the client as a fake assistant message.
func TestExpiredKeyNoticeAsAnswerMovesToTheNextUpstream(t *testing.T) {
	b, _ := json.Marshal(bozExpired)
	noticeBody := `{"id":"chatcmpl-expired","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":` + string(b) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":0,"completion_tokens":0}}`
	notice := recordUpstream(t, answerJSON(http.StatusOK, noticeBody))
	good := recordUpstream(t, answerStream(goodStream))
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-boz", notice, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
	})
	res := askStream(p, "glm-5.3")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "real answer") || strings.Contains(res.Body.String(), "PEMBERITAHUAN") {
		t.Fatalf("status=%d body=%q", res.Code, res.Body.String())
	}
	if len(notice.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("notice=%d good=%d", len(notice.seen()), len(good.seen()))
	}
	up := upstreamByID(m, "a-boz")
	if !p.allCredentialsCooling(up) {
		t.Fatal("expired credential was immediately reusable")
	}
	if keys := up.APIKeys; len(keys) != 1 {
		t.Fatalf("a notice must never delete the key: %v", keys)
	}
}

// A rate notice rests the key as long as it asks, not longer.
func TestRateNoticeRestsTheKeyAsLongAsItAsks(t *testing.T) {
	notice := recordUpstream(t, answerJSON(http.StatusOK, bedrockRate))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-bedrock", notice, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
		c.Upstreams[0].Models = append(c.Upstreams[0].Models, "glm-5.2")
	})
	if res := askGLM(p); res.Code != http.StatusOK || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%s", res.Code, len(good.seen()), res.Body.String())
	}
	up := p.Cfg.Get().Upstreams[0]
	until := p.nextCredentialReady(up, "glm-5.3")
	if left := time.Until(until); left < 9*time.Second || left > 12*time.Second {
		t.Fatalf("rate notice rest = %s", left)
	}
	if !p.keyReady(up, "a-bedrock-key", "glm-5.2") {
		t.Fatal("a model's rate notice rested unrelated models")
	}

}

// The same notice streamed as Anthropic events is caught before anything
// reaches the client.
func TestNoticeStreamedAsEventsMovesToTheNextUpstream(t *testing.T) {
	events := func(text string, input int) string {
		return fmt.Sprintf("event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"msg_1\",\"type\":\"message\",\"role\":\"assistant\",\"model\":\"claude-sonnet-4-6\",\"content\":[],\"stop_reason\":null,\"stop_sequence\":null,\"usage\":{\"input_tokens\":%d,\"output_tokens\":0}}}\n\n", input) +
			"event: content_block_start\ndata: {\"type\":\"content_block_start\",\"index\":0,\"content_block\":{\"type\":\"text\",\"text\":\"\"}}\n\n" +
			fmt.Sprintf("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"index\":0,\"delta\":{\"type\":\"text_delta\",\"text\":%q}}\n\n", text) +
			"event: content_block_stop\ndata: {\"type\":\"content_block_stop\",\"index\":0}\n\n" +
			"event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\",\"stop_sequence\":null},\"usage\":{\"output_tokens\":5}}\n\n" +
			"event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
	}
	notice := recordUpstream(t, answerStream(events("⚠️ Insufficient balance. Please top up your account to continue using the API.", 0)))
	good := recordUpstream(t, answerStream(events("real answer", 1200)))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-bedrock", notice, "claude-sonnet-4.6", 1), upstreamFor("b-good", good, "claude-sonnet-4.6", 2)}
	})
	req := httptest.NewRequest("POST", "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-4.6","max_tokens":64,"stream":true,"messages":[{"role":"user","content":"hi"}]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeAnthropic(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "real answer") || strings.Contains(res.Body.String(), "balance") {
		t.Fatalf("status=%d body=%q", res.Code, res.Body.String())
	}
	if len(notice.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("notice=%d good=%d", len(notice.seen()), len(good.seen()))
	}
}

func TestCannedReplyNeedsMoreThanItsWords(t *testing.T) {
	chat := func(text, usage string) string {
		b, _ := json.Marshal(text)
		out := `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":` + string(b) + `},"finish_reason":"stop"}]`
		if usage != "" {
			out += `,"usage":` + usage
		}
		return out + "}"
	}
	balance := "⚠️ Insufficient balance. Please top up your account to continue using the API."
	for _, tc := range []struct {
		name, contentType, body string
		canned                  bool
	}{
		{"bedrock balance", "application/json", bedrockBalance, true},
		{"bedrock rate limit", "application/json", bedrockRate, true},
		{"bozrouter expired, zero prompt tokens", "application/json", chat(bozExpired, `{"prompt_tokens":0,"completion_tokens":0}`), true},
		{"bozrouter expired, warning marker", "application/json", chat(bozExpired, ""), true},
		{"real answer discussing an expired key", "application/json", chat("Soal kunci API yang expired, saya sudah jelaskan cara perpanjangnya.", `{"prompt_tokens":31,"completion_tokens":17}`), false},
		{"no prompt tokens counted", "application/json", chat(balance, `{"prompt_tokens":0,"completion_tokens":0}`), true},
		{"no usage, a warning sign", "application/json", chat(balance, ""), true},
		{"prompt tokens counted", "application/json", chat(balance, `{"prompt_tokens":31,"completion_tokens":17}`), false},
		{"no usage, no warning sign", "application/json", chat("Insufficient balance means the account has no credit left.", ""), false},
		{"long answer", "application/json", chat(balance+strings.Repeat(" More explanation follows.", 20), `{"prompt_tokens":0}`), false},
		{"ordinary short answer", "application/json", chat("Hello!", `{"prompt_tokens":0}`), false},
		{"tool call", "application/json", `{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"⚠️ Rate limit exceeded","tool_calls":[{"id":"c","type":"function","function":{"name":"f","arguments":"{}"}}]}}],"usage":{"prompt_tokens":0}}`, false},
		{"chunks", "text/event-stream", "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"⚠️ Rate limit exceeded — please wait 6 seconds and try again.\"}}]}\n\ndata: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":0,\"completion_tokens\":0}}\n\ndata: [DONE]\n\n", true},
		{"chunks of a real answer", "text/event-stream", "data: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{\"content\":\"You hit the rate limit exceeded case.\"}}]}\n\ndata: {\"id\":\"x\",\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}],\"usage\":{\"prompt_tokens\":812,\"completion_tokens\":9}}\n\n", false},
	} {
		if _, canned := cannedReply(tc.contentType, []byte(tc.body), 0); canned != tc.canned {
			t.Errorf("%s: canned = %v, want %v", tc.name, canned, tc.canned)
		}
	}
}

func TestImplausibleTokenCountIsCanned(t *testing.T) {
	chat := func(text string, promptTokens int) string {
		b, _ := json.Marshal(text)
		return `{"id":"chatcmpl-1","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":` + string(b) + `},"finish_reason":"stop"}],"usage":{"prompt_tokens":` + strconv.Itoa(promptTokens) + `,"completion_tokens":12}}`
	}
	quote := "Never stop learning and growing."
	big := 512 * 1024
	for _, tc := range []struct {
		name         string
		requestBytes int
		promptTokens int
		canned       bool
	}{
		{"big request, tiny tokens", big, 313, true},
		{"big request, zero tokens", big, 0, true},
		{"big request, plausible tokens", big, 50000, false},
		{"small request, tiny tokens", 1024, 313, false},
		{"no request size", 0, 313, false},
	} {
		body := chat(quote, tc.promptTokens)
		if _, canned := cannedReply("application/json", []byte(body), tc.requestBytes); canned != tc.canned {
			t.Errorf("%s: canned = %v, want %v", tc.name, canned, tc.canned)
		}
	}
}

// import-modeloc-com sends motivational quotes as HTTP 200 with ~300 input
// tokens for 500 KB+ requests. The token count is implausible, so the proxy
// treats it as canned and moves to the next upstream.
func TestMotivationalQuoteWithImplausibleTokensIsSkipped(t *testing.T) {
	quoteBody := `{"id":"chatcmpl-q","object":"chat.completion","choices":[{"index":0,"message":{"role":"assistant","content":"Never stop learning and growing."},"finish_reason":"stop"}],"usage":{"prompt_tokens":313,"completion_tokens":8}}`
	quote := recordUpstream(t, answerJSON(http.StatusOK, quoteBody))
	good := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-modeloc", quote, "glm-5.3-flash", 1), upstreamFor("b-good", good, "glm-5.3-flash", 2)}
	})
	bigContent := strings.Repeat("a]", 256*1024)
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(fmt.Sprintf(`{"model":"glm-5.3-flash","messages":[{"role":"user","content":%q}]}`, bigContent)))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), `"ok"`) {
		t.Fatalf("status=%d body=%q", res.Code, res.Body.String())
	}
	if len(quote.seen()) != 1 || len(good.seen()) != 1 {
		t.Fatalf("quote=%d good=%d", len(quote.seen()), len(good.seen()))
	}
}

// An upstream that ignores "stream": true sends one JSON document; the client
// reads events and saw an empty stream. It gets the stream it asked for.
func TestJSONAnswerToAStreamRequestIsStreamed(t *testing.T) {
	plain := recordUpstream(t, answerJSON(http.StatusOK, `{"id":"chatcmpl-9","object":"chat.completion","created":1,"model":"glm-5.3","choices":[{"index":0,"message":{"role":"assistant","content":"hello","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{\"path\":\"a\"}"}}]},"finish_reason":"tool_calls"}],"usage":{"prompt_tokens":20,"completion_tokens":5,"total_tokens":25}}`))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("plain", plain, "glm-5.3", 1)}
	})
	res := askStream(p, "glm-5.3")
	if res.Code != http.StatusOK || !strings.HasPrefix(res.Header().Get("Content-Type"), "text/event-stream") || res.Header().Get("Content-Length") != "" {
		t.Fatalf("status=%d headers=%v body=%q", res.Code, res.Header(), res.Body.String())
	}
	reply := streamReply(res.Body.Bytes())
	if reply.text != "hello" || reply.finish != "tool_calls" || len(reply.calls) != 1 || reply.calls[0].Name != "read" || reply.calls[0].Arguments != `{"path":"a"}` || !strings.HasSuffix(res.Body.String(), "data: [DONE]\n\n") {
		t.Fatalf("reply=%+v body=%q", reply, res.Body.String())
	}
}

// A chat request answered in Messages format reaches the client as a chat
// completion, streamed or not.
func TestMessagesAnswerToAChatRequestIsConverted(t *testing.T) {
	const message = `{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","stop_sequence":null,"usage":{"input_tokens":20,"output_tokens":3}}`
	up := recordUpstream(t, answerJSON(http.StatusOK, message))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("up", up, "glm-5.3", 1)}
	})
	res := askGLM(p)
	var completion struct {
		Object  string `json:"object"`
		Choices []struct {
			Message      struct{ Content string } `json:"message"`
			FinishReason string                   `json:"finish_reason"`
		} `json:"choices"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &completion); err != nil || completion.Object != "chat.completion" || len(completion.Choices) != 1 ||
		completion.Choices[0].Message.Content != "hello" || completion.Choices[0].FinishReason != "stop" {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	streamed := askStream(p, "glm-5.3")
	if reply := streamReply(streamed.Body.Bytes()); reply.text != "hello" || reply.finish != "stop" || !strings.Contains(streamed.Body.String(), "chat.completion.chunk") {
		t.Fatalf("reply=%+v body=%q", reply, streamed.Body.String())
	}
}

// A stream that ends without saying anything is no answer: the next upstream
// is asked, and the empty one rests for this model only, in memory.
func TestEmptyStreamMovesToTheNextUpstream(t *testing.T) {
	empty := recordUpstream(t, answerStream("data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\ndata: [DONE]\n\n"))
	good := recordUpstream(t, answerStream(goodStream))
	p, m := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-empty", empty, "glm-5.3", 1), upstreamFor("b-good", good, "glm-5.3", 2)}
	})
	res := askStream(p, "glm-5.3")
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "real answer") || len(good.seen()) != 1 {
		t.Fatalf("status=%d good=%d body=%q", res.Code, len(good.seen()), res.Body.String())
	}
	if rank := p.Health.FailureRank(upstreamByID(m, "a-empty"), "glm-5.3"); rank == 0 {
		t.Fatal("the empty upstream should rest for this model")
	}
}

// conduit lists claude-opus-4.6 but refused the forced first spelling,
// "unknown model: claude-opus-4.6-thinking"; the request then went to 47 other
// upstreams and the client got that refusal. The next spelling is tried on the
// same upstream first.
func TestRefusedModelSpellingTriesTheNextOneOnTheSameUpstream(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	conduit := recordUpstream(t, func(w http.ResponseWriter, _ *http.Request, body string) {
		model := modelFromBody([]byte(body))
		mu.Lock()
		sent = append(sent, model)
		mu.Unlock()
		if model != "claude-opus-4.6" {
			answerJSON(http.StatusBadRequest, `{"error":{"message":"unknown model: `+model+`","type":"invalid_request_error"}}`)(w, nil, "")
			return
		}
		answerJSON(http.StatusOK, okCompletion)(w, nil, "")
	})
	other := recordUpstream(t, answerJSON(http.StatusOK, okCompletion))
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{upstreamFor("a-conduit", conduit, "claude-opus-4.6", 1), upstreamFor("b-other", other, "claude-opus-4.6", 2)}
	})
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"claude-opus-4.6","messages":[]}`))
	req.Header.Set("Authorization", "Bearer gateway-key")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != http.StatusOK || len(other.seen()) != 0 {
		t.Fatalf("status=%d other=%d body=%s", res.Code, len(other.seen()), res.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if got := strings.Join(sent, ","); got != "claude-opus-4.6-thinking,claude-opus-4-6-thinking,claude-opus-4.6" {
		t.Fatalf("spellings sent to conduit: %s", got)
	}
}

// firstWriteRecorder notes when the client got its first bytes.
type firstWriteRecorder struct {
	*httptest.ResponseRecorder
	once  sync.Once
	first time.Time
}

func (r *firstWriteRecorder) Write(b []byte) (int, error) {
	r.once.Do(func() { r.first = time.Now() })
	return r.ResponseRecorder.Write(b)
}

// The hold costs a real stream little: reasoning lets it through at once, and
// a stream that says nothing yet stays uncommitted until actual output.
func TestStreamHoldLetsARealAnswerThrough(t *testing.T) {
	defer func(old time.Duration) { streamHoldTime = old }(streamHoldTime)
	for _, tc := range []struct {
		name, opening         string
		hold, within, atLeast time.Duration
	}{
		// Reasoning is no notice: through long before the hold would end.
		{"reasoning", "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"reasoning_content\":\"Let me think\"}}]}\n\n", 1200 * time.Millisecond, 600 * time.Millisecond, 0},
		// Nothing yet: through when the hold ends, long before the answer.
		{"nothing yet", "data: {\"id\":\"x\",\"object\":\"chat.completion.chunk\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n", 200 * time.Millisecond, 2100 * time.Millisecond, 1400 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			streamHoldTime = tc.hold
			slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = io.WriteString(w, tc.opening)
				w.(http.Flusher).Flush()
				select {
				case <-r.Context().Done():
					return
				case <-time.After(1500 * time.Millisecond):
				}
				_, _ = io.WriteString(w, goodStream)
			}))
			defer slow.Close()
			p, _ := newTestGateway(t, func(c *config.Config) {
				c.Upstreams = []*config.Upstream{{ID: "slow", Enabled: true, Type: "openai", BaseURL: slow.URL, Models: []string{"glm-5.3"}, AuthMode: "swap", APIKeys: []string{"k"}}}
			})
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"glm-5.3","stream":true,"messages":[]}`))
			req.Header.Set("Authorization", "Bearer gateway-key")
			res := &firstWriteRecorder{ResponseRecorder: httptest.NewRecorder()}
			start := time.Now()
			p.ServeOpenAI(res, req)
			if !strings.Contains(res.Body.String(), "real answer") {
				t.Fatalf("body=%q", res.Body.String())
			}
			if waited := res.first.Sub(start); waited > tc.within || waited < tc.atLeast {
				t.Fatalf("the client waited %s for the first bytes", waited)
			}
		})
	}
}
