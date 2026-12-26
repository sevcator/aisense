package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestStreamResumePassesSwapAuthKey(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer real-upstream-key" {
			w.WriteHeader(http.StatusUnauthorized)
			io.WriteString(w, `{"error":{"message":"invalid upstream key"}}`)
			return
		}
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			io.WriteString(w, sseChat("Part 1. "))
			w.(http.Flusher).Flush()
			return // EOF without [DONE]
		}
		io.WriteString(w, sseChat("Part 2."))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()

	p := protocolGateway(t, &config.Upstream{
		ID: "up-swap", Enabled: true, AuthMode: "swap", APIKeys: []string{"real-upstream-key"},
		BaseURL: api.URL, Models: []string{"m"},
	})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeAttempts = 3
		c.Routing.StreamResumeDelayMS = 5
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if w.Code != 200 {
		t.Fatalf("status=%d body=%s", w.Code, body)
	}
	if got := streamReply([]byte(body)).text; got != "Part 1. Part 2." {
		t.Fatalf("resumed text = %q, want %q", got, "Part 1. Part 2.")
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatal("missing [DONE]")
	}
}

func TestStreamResumeMultiCutCompletesFullResponse(t *testing.T) {
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		switch n {
		case 1:
			io.WriteString(w, sseChat("Alpha "))
			w.(http.Flusher).Flush()
		case 2:
			io.WriteString(w, sseChat("Alpha Beta "))
			w.(http.Flusher).Flush()
		case 3:
			io.WriteString(w, sseChat("Beta Gamma."))
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			w.(http.Flusher).Flush()
		}
	}))
	defer api.Close()

	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeAttempts = 5
		c.Routing.StreamResumeDelayMS = 5
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if got := streamReply([]byte(body)).text; got != "Alpha Beta Gamma." {
		t.Fatalf("resumed text = %q, want %q\nraw:\n%s", got, "Alpha Beta Gamma.", body)
	}
	if calls.Load() != 3 {
		t.Fatalf("expected 3 upstream calls, got %d", calls.Load())
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatal("missing [DONE]")
	}
}

func TestStreamResumeInterceptsMidStreamErrorFrame(t *testing.T) {
	oldHold := streamHoldTime
	streamHoldTime = 20 * time.Millisecond
	defer func() { streamHoldTime = oldHold }()

	prefixText := "Start middle "
	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
			io.WriteString(w, sseChat(prefixText))
			w.(http.Flusher).Flush()
			// Wait past streamHoldTime so the stream is committed before the error arrives mid-stream.
			time.Sleep(60 * time.Millisecond)
			io.WriteString(w, "data: {\"error\":{\"message\":\"Incomplete upstream response\"}}\n\n")
			w.(http.Flusher).Flush()
			return
		}
		io.WriteString(w, sseChat("Finish."))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer api.Close()

	p := protocolGateway(t, &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"m"}})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeAttempts = 3
		c.Routing.StreamResumeDelayMS = 5
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if strings.Contains(body, "Incomplete upstream response") {
		t.Fatalf("raw mid-stream error leaked to client:\n%s", body)
	}
	if got := streamReply([]byte(body)).text; got != prefixText+"Finish." {
		t.Fatalf("resumed text = %q, want %q", got, prefixText+"Finish.")
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatal("missing [DONE]")
	}
}

func TestStreamResumeFallsBackToHealthyUpstream(t *testing.T) {
	var primaryCalls atomic.Int32
	primary := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if primaryCalls.Add(1) == 1 {
			w.Header().Set("Content-Type", "text/event-stream")
			io.WriteString(w, sseChat("From primary. "))
			w.(http.Flusher).Flush()
			return
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		io.WriteString(w, `{"error":{"message":"primary down"}}`)
	}))
	defer primary.Close()

	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer backup-key" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, sseChat("Completed by backup."))
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"stop\"}]}\n\n")
		io.WriteString(w, "data: [DONE]\n\n")
		w.(http.Flusher).Flush()
	}))
	defer backup.Close()

	p := protocolGateway(t,
		&config.Upstream{ID: "primary", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: primary.URL, Models: []string{"m"}},
		&config.Upstream{ID: "backup", Enabled: true, Priority: 2, AuthMode: "swap", APIKeys: []string{"backup-key"}, BaseURL: backup.URL, Models: []string{"m"}},
	)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.StreamResumeAttempts = 3
		c.Routing.StreamResumeDelayMS = 5
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if got := streamReply([]byte(body)).text; got != "From primary. Completed by backup." {
		t.Fatalf("resumed text = %q, want %q\nraw:\n%s", got, "From primary. Completed by backup.", body)
	}
	if !strings.Contains(body, "data: [DONE]") {
		t.Fatal("missing [DONE]")
	}
}

func TestStreamResumeContinuesOnPrematureLengthTruncation(t *testing.T) {
	oldHold := streamHoldTime
	streamHoldTime = 20 * time.Millisecond
	defer func() { streamHoldTime = oldHold }()

	var calls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		if n == 1 {
			io.WriteString(w, `data: {"id":"c1","object":"chat.completion.chunk","model":"m","choices":[{"index":0,"delta":{"role":"assistant"},"finish_reason":null}]}`+"\n\n")
			io.WriteString(w, sseChat("First half "))
			w.(http.Flusher).Flush()
			time.Sleep(60 * time.Millisecond)
			io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{},\"finish_reason\":\"length\"}]}\n\n")
			io.WriteString(w, "data: [DONE]\n\n")
			w.(http.Flusher).Flush()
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
		c.Routing.StreamResumeAttempts = 3
		c.Routing.StreamResumeDelayMS = 5
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := protocolRequest(p, "openai", `{"model":"m","stream":true,"max_tokens":8192,"messages":[{"role":"user","content":"hi"}]}`)
	body := w.Body.String()
	if got := streamReply([]byte(body)).text; got != "First half second half." {
		t.Fatalf("resumed text = %q, want %q\nraw:\n%s", got, "First half second half.", body)
	}
	if calls.Load() != 2 {
		t.Fatalf("expected 2 calls (initial + continuation), got %d", calls.Load())
	}
	if strings.Contains(body, `"finish_reason":"length"`) {
		t.Fatalf("premature finish_reason=length leaked to client:\n%s", body)
	}
	if !strings.Contains(body, `"finish_reason":"stop"`) || !strings.Contains(body, "data: [DONE]") {
		t.Fatalf("missing clean stop/[DONE] terminator:\n%s", body)
	}
}
