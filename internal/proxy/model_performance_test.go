package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestReasoningToToolLatencyRecordedWithoutCuttingStream(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"reasoning_content\":\"thinking\"}}]}\n\n")
		w.(http.Flusher).Flush()
		time.Sleep(150 * time.Millisecond)
		io.WriteString(w, openaiStream)
	}))
	defer api.Close()
	p := protocolGateway(t, &config.Upstream{AuthMode: "none", ID: "up", Enabled: true, BaseURL: api.URL, Models: []string{"m"}})
	if w := protocolRequest(p, "openai", `{"model":"m","stream":true,"messages":[]}`); w.Code != 200 {
		t.Fatal(w.Code)
	}
	got := p.Health.ModelTimings(p.Cfg.Get().Upstreams[0])["m"]
	if got.Samples != 1 || got.ReasoningMS < 100 || got.ReasoningMS > 1000 || got.StartMS >= got.ActionMS {
		t.Fatalf("reasoning/output phases not measured: %+v; startup=%+v models=%+v key=%+v", got,
			p.Health.StartTiming(p.Cfg.Get().Upstreams[0], "m"), p.Health.ModelTimings(p.Cfg.Get().Upstreams[0]),
			p.Health.KeyHitchance(p.Cfg.Get().Upstreams[0], "m", config.KeyFingerprint("")))
	}
}

func TestActionProgressDoesNotCountReasoning(t *testing.T) {
	for _, frame := range []string{`{"choices":[{"delta":{"reasoning":"thinking"}}]}`, `{"type":"content_block_delta","delta":{"thinking":"thinking"}}`, `{"type":"message_start","message":{"role":"assistant","content":[{"type":"thinking","thinking":"thinking"}]}}`, `{"type":"response.reasoning_summary_text.delta","delta":"thinking"}`} {
		if answer, _ := frameActionProgress([]byte("data: " + frame + "\n\n")); answer {
			t.Fatalf("reasoning counted as action: %s", frame)
		}
	}
	if answer, _ := frameActionProgress([]byte("data: {\"choices\":[{\"delta\":{\"tool_calls\":[{\"id\":\"call\",\"function\":{\"name\":\"test\"}}]}}]}\n\n")); !answer {
		t.Fatal("tool action was ignored")
	}
}

func TestResponseTimingPreservesOutputWithinOneClockTick(t *testing.T) {
	at := time.Now()
	var accepted time.Duration
	guard := &responseStartGuard{sentAt: at, answerAt: at, actionAt: at.Add(150 * time.Millisecond),
		onAccept: func(d time.Duration) { accepted = d }}
	guard.accept()
	start, action := guard.performance()
	if accepted <= 0 || start <= 0 || action < start || guard.latency() <= 0 {
		t.Fatal("useful output was discarded because timestamps shared a clock tick", accepted, start, action)
	}
}
