package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

// sseChat builds an OpenAI chat SSE frame.
func sseChat(content string) string {
	b, _ := json.Marshal(map[string]any{
		"id": "c1", "object": "chat.completion.chunk", "model": "deepseek-flash",
		"choices": []any{map[string]any{"index": 0, "delta": map[string]any{"content": content}, "finish_reason": nil}},
	})
	return "data: " + string(b) + "\n\n"
}

// A provider that drops the connection mid-answer must be resumed from the
// exact point the client stopped receiving: the continuation's repeated
// opening is dropped, new text arrives, and the stream ends with [DONE].
func TestBrokenStreamResumesFromExactPointWithoutDuplicate(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		raw, _ := io.ReadAll(r.Body)
		var req struct {
			Messages []struct {
				Role    string `json:"role"`
				Content string `json:"content"`
			} `json:"messages"`
		}
		json.Unmarshal(raw, &req)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Cache-Control", "no-cache")
		if n == 1 {
			// First attempt: open the stream with a role frame, send part of
			// the answer, then cut the connection without finish_reason or
			// [DONE]. The hold keeps the role frame until the answer shows.
			io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
			io.WriteString(w, sseChat("Hello, "))
			io.WriteString(w, sseChat("world"))
			w.(http.Flusher).Flush()
			hj, _ := w.(http.Hijacker)
			if hj != nil {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			return
		}
		// Only a continuation carries the resume instruction.
		if len(req.Messages) < 3 || req.Messages[len(req.Messages)-1].Role != "user" || !strings.Contains(req.Messages[len(req.Messages)-1].Content, "Continue") {
			t.Errorf("call %d is not a continuation: %+v", n, req.Messages)
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"message":"not a continuation"}}`)
			return
		}
		prev := req.Messages[len(req.Messages)-2]
		if prev.Role != "assistant" || !strings.Contains(prev.Content, "Hello") {
			t.Errorf("continuation missing partial assistant turn: %+v", req.Messages)
		}
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
		io.WriteString(w, sseChat("world is big."))
		io.WriteString(w, sseChat(" Bye."))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()

	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeDelayMS = 10
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, body)
	}
	reply := streamReply([]byte(body))
	got := reply.text
	want := "Hello, world is big. Bye."
	if got != want {
		t.Fatalf("resumed text = %q, want %q\nraw:\n%s", got, want, body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatal("resumed stream did not end with [DONE]")
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one continuation (2 upstream calls), got %d", calls.Load())
	}
}

// If the continuation fails too, the gateway closes the client's stream with
// a synthesized terminator instead of leaving it half-open.
func TestBrokenStreamClosesWithSynthesizedTerminator(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
		io.WriteString(w, sseChat("partial answer"))
		w.(http.Flusher).Flush()
		if calls.Load() == 1 {
			hj, _ := w.(http.Hijacker)
			if hj != nil {
				conn, _, err := hj.Hijack()
				if err == nil {
					conn.Close()
					return
				}
			}
			return
		}
		// The continuation answers 503: resume is impossible; the client's
		// stream must still be closed cleanly.
		io.WriteString(w, "data: {\"error\":{\"message\":\"provider unavailable\"}}\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()

	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeDelayMS = 10
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if w.Code != 200 || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("stream was not closed: status=%d body=%s", w.Code, body)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one continuation attempt, got %d calls", calls.Load())
	}
}

// The terminal frame for a broken stream follows the client's wire protocol.
func TestStreamTerminalFramePerProtocol(t *testing.T) {
	openai := sseChat("hi")
	if f := string(streamTerminalFrame([]byte(openai), "stop")); !strings.Contains(f, "data: [DONE]") || !strings.Contains(f, `"finish_reason":"stop"`) {
		t.Fatalf("openai terminator malformed: %s", f)
	}
	anthropic := "event: message_start\ndata: {\"type\":\"message_start\",\"message\":{\"id\":\"m\",\"type\":\"message\",\"role\":\"assistant\",\"content\":[],\"model\":\"m\"}}\n\n"
	f := string(streamTerminalFrame([]byte(anthropic), "stop"))
	if !strings.Contains(f, "event: message_stop") || !strings.Contains(f, "message_delta") {
		t.Fatalf("anthropic terminator malformed: %s", f)
	}
	responses := "event: response.created\ndata: {\"type\":\"response.created\",\"response\":{\"id\":\"r\"}}\n\n"
	f = string(streamTerminalFrame([]byte(responses), "stop"))
	if !strings.Contains(f, "response.completed") {
		t.Fatalf("responses terminator malformed: %s", f)
	}
}

// A stream that completes normally is never resumed.
func TestCompleteStreamNotResumed(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sseChat("done reply"))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "done reply") {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("complete stream triggered a second upstream call: %d", calls.Load())
	}
}

func TestResumePrefixOverlap(t *testing.T) {
	cases := []struct {
		existing, next string
		want           int
	}{
		{"Hello, world", "world is big", 5},
		{"Hello, world", " is big", 0},
		{"abcabc", "abcxyz", 3},
		{"partial", "", 0},
		{"", "anything", 0},
	}
	for _, c := range cases {
		if got := resumePrefixOverlap([]byte(c.existing), []byte(c.next)); got != c.want {
			t.Errorf("overlap(%q,%q) = %d, want %d", c.existing, c.next, got, c.want)
		}
	}
}

// A provider that stops mid-answer (idle stall, not socket close) is also
// treated as a cut: the idle timeout fires, the continuation resumes the
// sentence, and the client gets the whole answer.
func TestStalledStreamResumesFromExactPoint(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
		if n == 1 {
			io.WriteString(w, sseChat("First half, "))
			w.(http.Flusher).Flush()
			<-r.Context().Done() // stall until the gateway's idle guard cancels
			return
		}
		io.WriteString(w, sseChat("second half."))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamIdleTimeoutSeconds = 1
		c.Routing.StreamResumeDelayMS = 10
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, body)
	}
	if got, want := streamReply([]byte(body)).text, "First half, second half."; got != want {
		t.Fatalf("stalled resume text = %q, want %q\nraw:\n%s", got, want, body)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected one continuation after stall, got %d calls", calls.Load())
	}
}

func TestAppendContinuationTurnPreservesFields(t *testing.T) {
	body := `{"model":"m","stream":true,"temperature":0.3,"messages":[{"role":"user","content":"hi"}]}`
	out, err := appendContinuationTurn([]byte(body), []byte("partial text"))
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(out, &doc); err != nil {
		t.Fatal(err)
	}
	var stream bool
	json.Unmarshal(doc["stream"], &stream)
	var temp float64
	json.Unmarshal(doc["temperature"], &temp)
	if !stream || temp != 0.3 {
		t.Fatalf("fields lost: %s", out)
	}
	var msgs []map[string]any
	json.Unmarshal(doc["messages"], &msgs)
	if len(msgs) != 3 || msgs[1]["role"] != "assistant" || msgs[1]["content"] != "partial text" || msgs[2]["role"] != "user" {
		t.Fatalf("continuation turns malformed: %s", fmt.Sprint(msgs))
	}
}
