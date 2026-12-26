package proxy

import (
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

const fakeGatewayErrorText = `三方请求失败: 401 {"error":{"message":"Authentication Error, Gitcode auth: token rejected (status=403)","type":"auth_error","param":"None","code":"401"}}`

func TestInvalidSuccessfulAnswerRejectsDisguisedUpstreamErrors(t *testing.T) {
	fakeJSON := `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":` + mustQuote(fakeGatewayErrorText) + `},"finish_reason":"stop"}]}`
	fakeSSE := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":" + mustQuote(fakeGatewayErrorText) + `}}]}` + "\n\ndata: [DONE]\n\n"
	invisibleJSON := `{"id":"x","object":"chat.completion","model":"m","choices":[{"index":0,"message":{"role":"assistant","content":"\u200b"},"finish_reason":"stop"}]}`
	invisibleSSE := "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\\u200b\"}}]}\n\ndata: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"
	for _, tc := range []struct {
		name, contentType, body string
		invalid                 bool
	}{
		{"gitcode json error", "application/json", fakeJSON, true},
		{"gitcode sse error", "text/event-stream", fakeSSE, true},
		{"invisible json", "application/json", invisibleJSON, true},
		{"invisible sse", "text/event-stream", invisibleSSE, true},
		{"empty choices relay answer", "application/json", `{"choices":[]}`, false},
		{"real json answer", "application/json", openaiReply, false},
		{"real sse answer", "text/event-stream", openaiStream, false},
		{"model discussing error", "application/json", `{"choices":[{"message":{"role":"assistant","content":"The provider said: ` + strings.ReplaceAll(fakeGatewayErrorText, `"`, `\"`) + ` and then recovered."},"finish_reason":"stop"}]}`, false},
		{"non-completion json", "application/json", `{"object":"list","data":[{"id":"m"}]}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fr := &forwardResult{status: 200, header: http.Header{"Content-Type": []string{tc.contentType}}, body: []byte(tc.body)}
			if got := invalidSuccessfulAnswer(fr, "openai") != nil; got != tc.invalid {
				t.Fatalf("invalid=%t, want %t", got, tc.invalid)
			}
		})
	}
}

func TestDisguisedUpstreamErrorFailsOverToNextUpstream(t *testing.T) {
	for _, typ := range []string{"openai", "anthropic"} {
		for _, stream := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/stream=%t", typ, stream), func(t *testing.T) {
				var badCalls atomic.Int32
				bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					badCalls.Add(1)
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":"+mustQuote(fakeGatewayErrorText)+"}}]}\n\ndata: [DONE]\n\n")
						return
					}
					w.Header().Set("Content-Type", "application/json")
					io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":`+mustQuote(fakeGatewayErrorText)+`},"finish_reason":"stop"}]}`)
				}))
				defer bad.Close()
				good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if stream {
						w.Header().Set("Content-Type", "text/event-stream")
						if typ == "anthropic" {
							io.WriteString(w, anthropicStream)
						} else {
							io.WriteString(w, openaiStream)
						}
						return
					}
					w.Header().Set("Content-Type", "application/json")
					if typ == "anthropic" {
						io.WriteString(w, anthropicReply)
					} else {
						io.WriteString(w, openaiReply)
					}
				}))
				defer good.Close()
				p := protocolGateway(t,
					&config.Upstream{ID: "bad", Priority: 1, Enabled: true, BaseURL: bad.URL, Models: []string{"m"}, APIKeys: []string{"bad-key"}},
					&config.Upstream{ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}, APIKeys: []string{"good-key"}})
				requestBody := fmt.Sprintf(`{"model":"m","stream":%t,"messages":[]}`, stream)
				res := protocolRequest(p, typ, requestBody)
				if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") || strings.Contains(res.Body.String(), "三方请求失败") {
					t.Fatalf("fake error was forwarded: status=%d body=%s", res.Code, res.Body.String())
				}
				if badCalls.Load() == 0 {
					t.Fatal("bad upstream was never tried")
				}
			})
		}
	}
}

func TestSplitDelayedDisguisedErrorStreamFailsOver(t *testing.T) {
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(1000 * time.Millisecond)
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"三方请求\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(100 * time.Millisecond)
		rest := "失败: 401 {\"error\":{\"message\":\"Authentication Error, Gitcode auth: token rejected (status=403)\",\"type\":\"auth_error\",\"param\":\"None\",\"code\":\"401\"}}"
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":"+mustQuote(rest)+"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, openaiStream)
	}))
	defer good.Close()
	p := protocolGateway(t,
		&config.Upstream{ID: "bad", Priority: 1, Enabled: true, BaseURL: bad.URL, Models: []string{"m"}, APIKeys: []string{"bad-key"}},
		&config.Upstream{ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}, APIKeys: []string{"good-key"}})
	res := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`)
	if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") || strings.Contains(res.Body.String(), "三方请求失败") {
		t.Fatalf("split delayed fake error was forwarded: status=%d body=%s", res.Code, res.Body.String())
	}
}

func TestInvisibleOnlyAnswerFailsOverToNextUpstream(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%t", stream), func(t *testing.T) {
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"\\u200b\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"choices":[{"message":{"role":"assistant","content":"\u200b"},"finish_reason":"stop"}]}`)
			}))
			defer bad.Close()
			good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if stream {
					w.Header().Set("Content-Type", "text/event-stream")
					io.WriteString(w, openaiStream)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, openaiReply)
			}))
			defer good.Close()
			p := protocolGateway(t,
				&config.Upstream{ID: "bad", Priority: 1, Enabled: true, BaseURL: bad.URL, Models: []string{"m"}, APIKeys: []string{"bad-key"}},
				&config.Upstream{ID: "good", Priority: 2, Enabled: true, BaseURL: good.URL, Models: []string{"m"}, APIKeys: []string{"good-key"}})
			res := protocolRequest(p, "openai", fmt.Sprintf(`{"model":"m","stream":%t,"messages":[]}`, stream))
			if res.Code != http.StatusOK || !strings.Contains(res.Body.String(), "hello") {
				t.Fatalf("invisible answer was forwarded: status=%d body=%q", res.Code, res.Body.String())
			}
		})
	}
}

func mustQuote(s string) string {
	return fmt.Sprintf("%q", s)
}
