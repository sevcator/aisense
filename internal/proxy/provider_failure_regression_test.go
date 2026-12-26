package proxy

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestParallelSearchHedgesAnotherEndpointBeforeSecondKey(t *testing.T) {
	var first, second, backup atomic.Int32
	stalled := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		if r.Header.Get("Authorization") == "Bearer first" {
			first.Add(1)
		} else {
			second.Add(1)
		}
		<-r.Context().Done()
	}))
	defer stalled.Close()
	working := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { backup.Add(1); io.WriteString(w, parallelReply) }))
	defer working.Close()
	a := &config.Upstream{ID: "a", Enabled: true, BaseURL: stalled.URL, AuthMode: "swap", APIKeys: []string{"first", "second"}, Models: []string{"glm-5.3"}}
	b := &config.Upstream{ID: "b", Enabled: true, BaseURL: working.URL, AuthMode: "swap", APIKeys: []string{"backup"}, Models: []string{"glm-5.3"}}
	p := protocolGateway(t, a, b)
	enableParallelSearch(t, p)
	for _, row := range []struct {
		up      *config.Upstream
		key     string
		latency time.Duration
	}{{a, "first", time.Millisecond}, {a, "second", 2 * time.Millisecond}, {b, "backup", 3 * time.Millisecond}} {
		p.setCachedUpstream("openai", "glm-5.3", row.up, row.key, "glm-5.3")
		p.Health.RecordKeyResponse(row.up, "glm-5.3", config.KeyFingerprint(row.key), time.Now().Add(-time.Minute), row.latency)
	}
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.RequestStartTimeoutSeconds = 1
		c.Routing.ResponseStartTimeoutSeconds = 4
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := exactRequest(p, "openai", parallelBody)
	if w.Code != 200 || first.Load() != 1 || second.Load() != 0 || backup.Load() != 1 {
		t.Fatalf("one provider consumed both lanes: status=%d first=%d second=%d backup=%d", w.Code, first.Load(), second.Load(), backup.Load())
	}
}

func TestParallelEndpointDiversityRetainsGroupAndSingleProviderRecovery(t *testing.T) {
	a := &config.Upstream{ID: "a", BaseURL: "https://a.invalid"}
	b := &config.Upstream{ID: "b", BaseURL: "https://b.invalid"}
	jobs := []parallelJob{{visit: providerVisit{up: a, pinned: true, fingerprint: "one"}, group: 0, done: true}, {visit: providerVisit{up: a, pinned: true, fingerprint: "two"}, group: 0}, {visit: providerVisit{up: b, pinned: true, fingerprint: "three"}, group: 1}}
	active := map[int]context.CancelCauseFunc{0: func(error) {}}
	busy := map[string]bool{visitBusyKey(jobs[0].visit): true}
	if got := diverseParallelJob(jobs, active, busy, 1, time.Now()); got != 1 {
		t.Fatal("diversity bypassed a history/variant group")
	}
	jobs[2].group = 0
	if got := diverseParallelJob(jobs, active, busy, 1, time.Now()); got != 2 {
		t.Fatal("a ready distinct endpoint was not selected")
	}
	jobs[2].done = true
	if got := diverseParallelJob(jobs, active, busy, 1, time.Now()); got != 1 {
		t.Fatal("single-provider key recovery was disabled")
	}
}

func TestHistoricalLatencyCannotWithholdAllBackupsForAMinute(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: "https://fixture.invalid", Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.Health.RecordLatency(up, "m", 58*time.Second)
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "m")
	r = r.WithContext(context.WithValue(r.Context(), requestStartDeadlineKey{}, time.Now().Add(120*time.Second)))
	allowance := p.adaptiveStartTimeout(r, 1800000)
	if lead := p.parallelStartDelay(r, up, "m", nil); lead != 5*time.Second {
		t.Fatalf("old long-history timing withheld the backup: %s", lead)
	}
	if p.adaptiveStartTimeout(r, 1800000) != allowance || allowance < 58*time.Second {
		t.Fatal("the hedge limit shortened the primary provider's allowance")
	}
}

func TestBoundedParallelLeadRetainsConfiguredDelayAndEarlierDeadline(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, AuthMode: "none", BaseURL: "https://fixture.invalid", Models: []string{"m"}}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error { c.Routing.ParallelDelayMS = 4000; return nil }); err != nil {
		t.Fatal(err)
	}
	r := withStartRoute(httptest.NewRequest("POST", "/v1/chat/completions", nil), up, "m")
	if lead := p.parallelStartDelay(r, up, "m", nil); lead != 4*time.Second {
		t.Fatal("configured initial lead changed", lead)
	}
	p.Health.RecordLatency(up, "m", 58*time.Second)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if lead := p.parallelStartDelay(r.WithContext(ctx), up, "m", nil); lead <= 0 || lead > time.Second {
		t.Fatal("backup launch ignored the caller's earlier deadline", lead)
	}
}

func TestWholeSearchCancellationPreservesPriorKeySuccess(t *testing.T) {
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: "https://fixture.invalid", AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	fp := config.KeyFingerprint("key")
	p.Health.RecordKeyResponse(up, "m", fp, time.Now().Add(-time.Minute), time.Second)
	ctx, cancel := context.WithCancelCause(context.Background())
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil).WithContext(ctx)
	o := &keyResponseObservation{up: up, model: "m", fingerprint: fp}
	o.sent()
	cancel(errRequestStartTimeout)
	p.finishKeyResponse(r, o, nil, context.Canceled)
	if score := p.Health.KeyHitchance(up, "m", fp); score.Percent == nil || *score.Percent != 100 || score.FailedKeys != 0 || score.SuccessfulSamples != 1 {
		t.Fatal("local routing deadline poisoned a working key's history", score)
	}
	// A genuine per-key startup timeout remains evidence against the key.
	fresh := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	o = &keyResponseObservation{up: up, model: "m", fingerprint: fp}
	o.sent()
	p.finishKeyResponse(fresh, o, nil, errResponseStartTimeout)
	if score := p.Health.KeyHitchance(up, "m", fp); score.Percent == nil || *score.Percent != 0 || score.FailedKeys != 1 {
		t.Fatal("individual key timeout stopped recording failures", score)
	}
}

func TestWholeSearchDeadlineDoesNotReportNetworkFailure(t *testing.T) {
	entered := make(chan struct{}, 1)
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.Context().Done()
	}))
	defer api.Close()
	up := &config.Upstream{ID: "up", Enabled: true, BaseURL: api.URL, AuthMode: "swap", APIKeys: []string{"key"}, Models: []string{"m"}}
	p := protocolGateway(t, up)
	p.Health.RecordKeyResponse(up, "m", config.KeyFingerprint("key"), time.Now().Add(-time.Minute), time.Second)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	summary := &attemptSummary{}
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m","messages":[]}`)).WithContext(context.WithValue(ctx, requestAttemptsKey{}, summary))
	r.Header.Set("Authorization", "Bearer client-key")
	go func() {
		select {
		case <-entered:
			cancel(errRequestStartTimeout)
		case <-ctx.Done():
		}
	}()
	checked, attempts := true, 0
	p.serveModel(httptest.NewRecorder(), r, "openai", jsonErr, p.Cfg.Get().APIKeys[0], []byte(`{"model":"m","messages":[]}`), "m", 1, &attempts, map[string]bool{}, &checked, summary, nil)
	if summary.reasons["network error"] != 0 {
		t.Fatal("gateway cancellation was counted as an upstream network error")
	}
}

func TestNativeStreamPreservesUsageAndDoneAfterFinishReason(t *testing.T) {
	for _, finish := range []string{"stop", "tool_calls"} {
		t.Run(finish, func(t *testing.T) {
			first := "data: {\"choices\":[{\"delta\":{\"content\":\"OK\"}}]}\n\n"
			last := "data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"" + finish + "\"}]}\n\n"
			usage := "data: {\"choices\":[],\"usage\":{\"completion_tokens\":2}}\n\n"
			transport := io.NopCloser(io.MultiReader(strings.NewReader(first), strings.NewReader(last), strings.NewReader(usage), strings.NewReader("data: [DONE]\n\n")))
			body := &guardedResponseBody{ReadCloser: transport, guard: &responseStartGuard{cancel: func() {}}, success: true, progress: &streamProgress{}, idleProgress: &streamProgress{continuous: true}}
			defer body.Close()
			data, err := io.ReadAll(body)
			if err != nil || !strings.Contains(string(data), usage) || !strings.HasSuffix(string(data), "data: [DONE]\n\n") {
				t.Fatal("finish_reason truncated the response before usage/DONE", err)
			}
		})
	}
}

func TestMessageStopReasonDoesNotReplaceMessageStopEvent(t *testing.T) {
	var progress streamProgress
	progress.continuous = true
	if err := progress.feed([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"},\"usage\":{\"output_tokens\":5}}\n\n")); err != nil {
		t.Fatal(err)
	}
	if progress.complete {
		t.Fatal("a message delta prematurely completed the transport")
	}
	if err := progress.feed([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n")); err != nil || !progress.complete {
		t.Fatal("message_stop did not complete the transport", err)
	}
}
