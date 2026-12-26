package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

func enableAutomaticVariants(t *testing.T, p *Proxy) {
	t.Helper()
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticVariants = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestAutomaticVariantsIsOptInAndExactRoutingBypassed(t *testing.T) {
	var seenModels []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenModels = append(seenModels, modelOf(r))
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+modelOf(r)+`"`))
	}))
	defer api.Close()

	up := &config.Upstream{
		ID:       "variants",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  api.URL,
		Models:   []string{"gpt-5.6-sol", "gpt-5.6-sol-free"},
	}
	p := protocolGateway(t, up)

	// Opt-in: off by default keeps exact spelling first.
	wOff := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if wOff.Code != 200 || len(seenModels) != 1 || seenModels[0] != "gpt-5.6-sol" {
		t.Fatalf("expected opt-in default to stay on gpt-5.6-sol, status=%d seen=%v", wOff.Code, seenModels)
	}

	enableAutomaticVariants(t, p)

	// Exact header bypasses automatic variant selection even when setting is enabled.
	wExact := exactRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if wExact.Code != 200 || len(seenModels) != 2 || seenModels[1] != "gpt-5.6-sol" || wExact.Header().Get("X-Aisense-Routing") != "exact" {
		t.Fatalf("expected X-Aisense-Routing: exact to forbid switching to -free, status=%d seen=%v", wExact.Code, seenModels)
	}

	// Normal request with AutomaticVariants enabled picks gpt-5.6-sol-free.
	wAuto := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if wAuto.Code != 200 || len(seenModels) != 3 || seenModels[2] != "gpt-5.6-sol-free" {
		t.Fatalf("expected automatic variants to pick gpt-5.6-sol-free, status=%d seen=%v", wAuto.Code, seenModels)
	}
}

func TestAutomaticVariantsRoutesFreeBatchEffortNoneTools(t *testing.T) {
	var seen atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		seen.Store(m)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+m+`"`))
	}))
	defer api.Close()

	up := &config.Upstream{
		ID:       "catalog",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  api.URL,
		Models: []string{
			"openai/gpt-5.6-sol",
			"openai/gpt-5.6-sol:free",
			"gpt-5.6-sol-batch",
			"gpt-5.6-sol-1m",
			"gpt-5.6-sol-low",
			"gpt-5.6-sol-none-priority",
			"gpt-5.6-sol-for-coding",
			"gpt-5.6-luna",
		},
	}
	p := protocolGateway(t, up)
	enableAutomaticVariants(t, p)

	checkCase := func(name, typ, body, want string) {
		t.Helper()
		seen.Store("")
		w := protocolRequest(p, typ, body)
		got, _ := seen.Load().(string)
		if w.Code != 200 || got != want {
			t.Fatalf("%s: status=%d model=%q want=%q body=%s", name, w.Code, got, want, w.Body.String())
		}
	}

	// Normal request picks free think before free std; larger text picks batch; low picks low.
	// Also test separate sub-models (gpt-5.6-nano -> gpt-5.6-nano-low) and specialized prompts (vision/speech).
	// Normal text: default prefers free thinking before free std before paid.
	// Wait: test upstream has both free and paid variants plus thinking/nothinking:
	checkCase("normal_free", "openai",
		`{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hello"}]}`,
		"openai/gpt-5.6-sol:free",
	)

	// Bigger text switches to batch variant.
	bigText := strings.Repeat("context ", 9000)
	checkCase("big_text_batch", "openai",
		`{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"`+bigText+`"}]}`,
		"gpt-5.6-sol-batch",
	)

	// Auto-detected large context from messages + tool schemas selects -batch automatically.
	bigMsg := strings.Repeat("context ", 3500)
	bigToolDesc := strings.Repeat("schema_param_desc ", 1200)
	checkCase("auto_context_with_tools_batch", "openai",
		`{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"`+bigMsg+`"}],"tools":[{"type":"function","function":{"name":"lookup","description":"`+bigToolDesc+`","parameters":{"type":"object"}}}]}`,
		"gpt-5.6-sol-batch",
	)

	// No-think free MUST sit at the bottom below paid thinking/normal when thinking is not disabled.
	// Unrecognized filter variants sit at the very end after no-think and serve only as last-resort failover.
	var noThinkSeen []string
	noThinkAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		noThinkSeen = append(noThinkSeen, m)
		if m != "gpt-5.6-sol-canary" {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+m+`"`))
	}))
	defer noThinkAPI.Close()
	noThinkProxy := protocolGateway(t,
		&config.Upstream{ID: "up-think", Enabled: true, AuthMode: "none", BaseURL: noThinkAPI.URL + "/think", Models: []string{"gpt-5.6-sol-thinking"}},
		&config.Upstream{ID: "up-std", Enabled: true, AuthMode: "none", BaseURL: noThinkAPI.URL + "/std", Models: []string{"gpt-5.6-sol"}},
		&config.Upstream{ID: "up-nothink-free", Enabled: true, AuthMode: "none", BaseURL: noThinkAPI.URL + "/nf", Models: []string{"no-think/gpt-5.6-sol:free"}},
		&config.Upstream{ID: "up-canary", Enabled: true, AuthMode: "none", BaseURL: noThinkAPI.URL + "/canary", Models: []string{"gpt-5.6-sol-canary"}},
	)
	enableAutomaticVariants(t, noThinkProxy)
	wNoThink := protocolRequest(noThinkProxy, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hello"}]}`)
	if wNoThink.Code != 200 || len(noThinkSeen) != 4 ||
		noThinkSeen[0] != "gpt-5.6-sol-thinking" ||
		noThinkSeen[1] != "gpt-5.6-sol" ||
		noThinkSeen[2] != "no-think/gpt-5.6-sol:free" ||
		noThinkSeen[3] != "gpt-5.6-sol-canary" {
		t.Fatalf("unexpected failover sequence across think -> std -> no-think:free -> unrecognized: status=%d seen=%v body=%s", wNoThink.Code, noThinkSeen, wNoThink.Body.String())
	}

	// Low reasoning switches to -low.
	checkCase("low_reasoning", "openai",
		`{"model":"gpt-5.6-sol","reasoning_effort":"low","messages":[{"role":"user","content":"hi"}]}`,
		"gpt-5.6-sol-low",
	)

	// Reasoning disabled switches to non-thinking -none-priority.
	checkCase("none_reasoning_openai", "openai",
		`{"model":"gpt-5.6-sol","reasoning_effort":"none","messages":[{"role":"user","content":"hi"}]}`,
		"gpt-5.6-sol-none-priority",
	)
	checkCase("enable_thinking_false", "openai",
		`{"model":"gpt-5.6-sol","enable_thinking":false,"messages":[{"role":"user","content":"hi"}]}`,
		"gpt-5.6-sol-none-priority",
	)

	// Distinct sub-models stay separate (gpt-5.6-nano != gpt-5.6-sol/pro), while
	// variants inside gpt-5.6-nano (gpt-5.6-nano-low) still work seamlessly.
	var subModel string
	subAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		subModel = modelOf(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+subModel+`"`))
	}))
	defer subAPI.Close()
	subProxy := protocolGateway(t, &config.Upstream{
		ID:       "submodels",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  subAPI.URL,
		Models: []string{
			"gpt-5.6-nano",
			"gpt-5.6-nano-low",
			"gpt-5.6-nano-thinking",
			"no-think/gpt-5.6-nano",
			"gpt-5.6-pro",
			"gpt-5.6-sol-free",
			"gpt-5.6-nano-vision",
			"gpt-5.6-nano-speech",
		},
	})
	enableAutomaticVariants(t, subProxy)

	// Default nano prompt picks thinking BEFORE standard and no-think, never leaks into -pro/-sol/-speech/-vision.
	subModel = ""
	wNanoDefault := protocolRequest(subProxy, "openai", `{"model":"gpt-5.6-nano","messages":[{"role":"user","content":"hello"}]}`)
	if wNanoDefault.Code != 200 || subModel != "gpt-5.6-nano-thinking" {
		t.Fatalf("nano default: status=%d model=%q want=gpt-5.6-nano-thinking body=%s", wNanoDefault.Code, subModel, wNanoDefault.Body.String())
	}
	// Low reasoning on nano picks gpt-5.6-nano-low.
	subModel = ""
	wNanoLow := protocolRequest(subProxy, "openai", `{"model":"gpt-5.6-nano","reasoning_effort":"low","messages":[{"role":"user","content":"hello"}]}`)
	if wNanoLow.Code != 200 || subModel != "gpt-5.6-nano-low" {
		t.Fatalf("nano low: status=%d model=%q want=gpt-5.6-nano-low body=%s", wNanoLow.Code, subModel, wNanoLow.Body.String())
	}
	// Audio/speech prompt activates gpt-5.6-nano-speech only when audio/speech signal exists.
	subModel = ""
	wNanoAudio := protocolRequest(subProxy, "openai", `{"model":"gpt-5.6-nano","modalities":["text","audio"],"audio":{"voice":"alloy","format":"mp3"},"messages":[{"role":"user","content":"speak this"}]}`)
	if wNanoAudio.Code != 200 || subModel != "gpt-5.6-nano-speech" {
		t.Fatalf("nano audio: status=%d model=%q want=gpt-5.6-nano-speech body=%s", wNanoAudio.Code, subModel, wNanoAudio.Body.String())
	}
	// Image prompt activates gpt-5.6-nano-vision.
	subModel = ""
	wNanoVision := protocolRequest(subProxy, "openai", `{"model":"gpt-5.6-nano","messages":[{"role":"user","content":[{"type":"text","text":"what is this"},{"type":"image_url","image_url":{"url":"https://example.com/a.png"}}]}]}`)
	if wNanoVision.Code != 200 || subModel != "gpt-5.6-nano-vision" {
		t.Fatalf("nano vision: status=%d model=%q want=gpt-5.6-nano-vision body=%s", wNanoVision.Code, subModel, wNanoVision.Body.String())
	}

	// Tool call / coding request picks -for-coding over standard paid model.
	var codingModel string
	codingAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		codingModel = modelOf(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+codingModel+`"`))
	}))
	defer codingAPI.Close()
	codingProxy := protocolGateway(t, &config.Upstream{
		ID:       "coding-up",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  codingAPI.URL,
		Models:   []string{"gpt-5.6-sol", "gpt-5.6-sol-for-coding", "gpt-5.6-sol-search"},
	})
	enableAutomaticVariants(t, codingProxy)
	wCoding := protocolRequest(codingProxy, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"fix bug"}],"tools":[{"type":"function","function":{"name":"edit_file","parameters":{"type":"object"}}}]}`)
	if wCoding.Code != 200 || codingModel != "gpt-5.6-sol-for-coding" {
		t.Fatalf("tools_for_coding: status=%d model=%q want=%q body=%s", wCoding.Code, codingModel, "gpt-5.6-sol-for-coding", wCoding.Body.String())
	}

	// Anthropic thinking disabled switches native Anthropic upstream to -none-priority.
	var anthModel string
	anthAPI := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		anthModel = modelOf(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"`+anthModel+`","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`)
	}))
	defer anthAPI.Close()
	anthProxy := protocolGateway(t, &config.Upstream{
		ID:       "anth",
		Enabled:  true,
		Type:     "anthropic",
		AuthMode: "none",
		BaseURL:  anthAPI.URL,
		Models:   []string{"gpt-5.6-sol", "gpt-5.6-sol-free", "gpt-5.6-sol-none-priority"},
	})
	enableAutomaticVariants(t, anthProxy)
	wAnth := protocolRequest(anthProxy, "anthropic", `{"model":"gpt-5.6-sol","max_tokens":256,"thinking":{"type":"disabled"},"messages":[{"role":"user","content":"hi"}]}`)
	if wAnth.Code != 200 || anthModel != "gpt-5.6-sol-none-priority" {
		t.Fatalf("none_reasoning_anthropic: status=%d model=%q want=%q body=%s", wAnth.Code, anthModel, "gpt-5.6-sol-none-priority", wAnth.Body.String())
	}
}

func TestAutomaticVariantsIgnoresAISenseFiltersAndDisabledLevels(t *testing.T) {
	var gotModel string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotModel = modelOf(r)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, okCompletion)
	}))
	defer api.Close()

	up := &config.Upstream{
		ID:       "raw-catalog",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  api.URL,
		Models:   []string{"gpt-5.6-sol"},
		ModelAliases: map[string][]string{
			"gpt-5.6-sol": {"openai/gpt-5.6-sol", "openai/gpt-5.6-sol:free", "openai/gpt-5.6-sol:batch"},
		},
	}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticVariants = true
		// Disable free/batch presentation collapsing and ignore -free in tiers:
		// automatic_variants must still evaluate original unfiltered raw models.
		filter := true
		c.Models.TierAgentFilter = &filter
		c.Models.TierIgnoredModels = []string{"gpt-5.6-sol:free", "openai/gpt-5.6-sol:free"}
		c.Models.VariantLevels = []modelalias.VariantLevel{
			{Suffixes: []string{"free"}, Enabled: false},
			{Suffixes: []string{"batch"}, Enabled: false},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	w := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || gotModel != "openai/gpt-5.6-sol:free" {
		t.Fatalf("expected raw unfiltered alias openai/gpt-5.6-sol:free, status=%d got=%q body=%s", w.Code, gotModel, w.Body.String())
	}
}

func TestAutomaticVariantsFailoverAndSkipsCoolingRoute(t *testing.T) {
	var freeCalls, paidCalls atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		if strings.Contains(m, "free") {
			freeCalls.Add(1)
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"free backend overloaded"}}`)
			return
		}
		paidCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+m+`"`))
	}))
	defer api.Close()

	freeUp := &config.Upstream{ID: "free-up", Enabled: true, AuthMode: "none", BaseURL: api.URL + "/free", Models: []string{"gpt-5.6-sol-free"}}
	paidUp := &config.Upstream{ID: "paid-up", Enabled: true, AuthMode: "none", BaseURL: api.URL + "/paid", Models: []string{"gpt-5.6-sol"}}
	p := protocolGateway(t, freeUp, paidUp)
	enableAutomaticVariants(t, p)

	// First request tries freeUp, sees 503, fails over immediately to healthy paidUp.
	w1 := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi"}]}`)
	if w1.Code != 200 || freeCalls.Load() != 1 || paidCalls.Load() != 1 {
		t.Fatalf("first request failover failed: status=%d free=%d paid=%d body=%s", w1.Code, freeCalls.Load(), paidCalls.Load(), w1.Body.String())
	}

	// Second request sees freeUp is cooling/unhealthy and switches directly to healthy gpt-5.6-sol.
	w2 := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"hi again"}]}`)
	if w2.Code != 200 || freeCalls.Load() != 1 || paidCalls.Load() != 2 {
		t.Fatalf("expected second request to skip cooling freeUp: status=%d free=%d paid=%d", w2.Code, freeCalls.Load(), paidCalls.Load())
	}
}

func TestAutomaticVariantsRespectsBlocklistFamilyGuardAndFallback(t *testing.T) {
	var seen []string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		seen = append(seen, m)
		if strings.HasPrefix(m, "qwen3.7") || strings.Contains(m, "gpt-5.6-sol") {
			w.WriteHeader(503)
			io.WriteString(w, `{"error":{"message":"unavailable"}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, strings.ReplaceAll(openaiReply, `"model":"m"`, `"model":"`+m+`"`))
	}))
	defer api.Close()

	up := &config.Upstream{
		ID:       "multi",
		Enabled:  true,
		AuthMode: "none",
		BaseURL:  api.URL,
		Models:   []string{"qwen3.7-plus", "gpt-5.6-sol-1m", "gpt-5.6-sol-batch", "gpt-5.5"},
	}
	p := protocolGateway(t, up)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticVariants = true
		c.APIKeys[0].BlockedModels = []string{"gpt-5.6-sol-1m"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}

	// 1. qwen3.7-max must NOT cross into qwen3.7-plus when AutomaticFallback is false.
	wSep := protocolRequest(p, "openai", `{"model":"qwen3.7-max","messages":[{"role":"user","content":"hi"}]}`)
	if wSep.Code != 503 || len(seen) != 0 {
		t.Fatalf("qwen3.7-max leaked into unrelated family: status=%d seen=%v", wSep.Code, seen)
	}

	// 2. Large text skips key-blocked gpt-5.6-sol-1m and uses gpt-5.6-sol-batch,
	//    then falls back to gpt-5.5 when AutomaticFallback is also enabled.
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticFallback = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	huge := strings.Repeat("token ", 50000)
	wFallback := protocolRequest(p, "openai", `{"model":"gpt-5.6-sol","messages":[{"role":"user","content":"`+huge+`"}]}`)
	if wFallback.Code != 200 {
		t.Fatalf("expected fallback after variants exhausted: status=%d seen=%v body=%s", wFallback.Code, seen, wFallback.Body.String())
	}
	for _, s := range seen {
		if s == "gpt-5.6-sol-1m" {
			t.Fatalf("blocked variant gpt-5.6-sol-1m was attempted: %v", seen)
		}
	}
	if len(seen) < 2 || seen[0] != "gpt-5.6-sol-batch" || seen[len(seen)-1] != "gpt-5.5" {
		t.Fatalf("expected batch variant first then fallback gpt-5.5, got %v", seen)
	}
}

func TestAutomaticVariantsLargeStreamingSpeculativeTimeoutFailsOverToProvenAndMergesBuckets(t *testing.T) {
	oldPhase, oldMax, oldMin, oldCold := speculativeVariantPhaseLimit, speculativeVariantAttemptMax, speculativeVariantAttemptMin, speculativeVariantColdMax
	speculativeVariantPhaseLimit = 400 * time.Millisecond
	speculativeVariantAttemptMax = 180 * time.Millisecond
	speculativeVariantAttemptMin = 100 * time.Millisecond
	speculativeVariantColdMax = 350 * time.Millisecond
	t.Cleanup(func() {
		speculativeVariantPhaseLimit, speculativeVariantAttemptMax, speculativeVariantAttemptMin, speculativeVariantColdMax = oldPhase, oldMax, oldMin, oldCold
	})

	var batchCalls, freeACalls, freeBCalls, oneMCalls, degradedCalls, provenCalls atomic.Int32
	var freeConcurrent, freeMaxConcurrent atomic.Int32
	hang := func(counter *atomic.Int32, trackConcurrent bool) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			io.Copy(io.Discard, r.Body)
			counter.Add(1)
			if trackConcurrent {
				cur := freeConcurrent.Add(1)
				for {
					prev := freeMaxConcurrent.Load()
					if cur <= prev || freeMaxConcurrent.CompareAndSwap(prev, cur) {
						break
					}
				}
				defer freeConcurrent.Add(-1)
			}
			<-r.Context().Done()
		}
	}

	batchSrv := httptest.NewServer(hang(&batchCalls, false))
	defer batchSrv.Close()
	freeASrv := httptest.NewServer(hang(&freeACalls, true))
	defer freeASrv.Close()
	freeBSrv := httptest.NewServer(hang(&freeBCalls, true))
	defer freeBSrv.Close()
	oneMSrv := httptest.NewServer(hang(&oneMCalls, false))
	defer oneMSrv.Close()
	degradedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		degradedCalls.Add(1)
		w.WriteHeader(503)
	}))
	defer degradedSrv.Close()
	provenSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		provenCalls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"chatcmpl-ok\",\"object\":\"chat.completion.chunk\",\"model\":\"deepseek-v4.1-flash\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"working\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer provenSrv.Close()

	batchUp := &config.Upstream{ID: "openrouter-batch", Enabled: true, AuthMode: "none", BaseURL: batchSrv.URL, Models: []string{"deepseek-v4.1-flash-batch"}, ModelAliases: map[string][]string{"deepseek-v4.1-flash-batch": {"deepseek/deepseek-v4.1-flash:batch"}}}
	freeAUp := &config.Upstream{ID: "free-a", Enabled: true, AuthMode: "none", BaseURL: freeASrv.URL, Models: []string{"deepseek-v4.1-flash-free"}}
	freeBUp := &config.Upstream{ID: "free-b", Enabled: true, AuthMode: "none", BaseURL: freeBSrv.URL, Models: []string{"deepseek-v4.1-flash-free"}}
	oneMUp := &config.Upstream{ID: "je-1m", Enabled: true, AuthMode: "none", BaseURL: oneMSrv.URL, Models: []string{"deepseek-v4.1-flash-1M"}}
	degradedUp := &config.Upstream{ID: "verboo-1fail", Enabled: true, AuthMode: "none", BaseURL: degradedSrv.URL, Models: []string{"deepseek-v4.1-flash"}}
	inferhubUp := &config.Upstream{ID: "inferhub-sub", Enabled: true, AuthMode: "none", BaseURL: degradedSrv.URL, Models: []string{"deepseek-v4.1-flash"}, ModelAliases: map[string][]string{"deepseek-v4.1-flash": {"alicn/deepseek-v4.1-flash", "az/DeepSeek-V4.1-Flash"}}}
	provenUp := &config.Upstream{ID: "rdfast-proven", Enabled: true, AuthMode: "none", BaseURL: provenSrv.URL, Models: []string{"deepseek-v4.1-flash"}}

	p := protocolGateway(t, batchUp, freeAUp, freeBUp, oneMUp, degradedUp, inferhubUp, provenUp)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticVariants = true
		c.Routing.RequestStartTimeoutSeconds = 10
		c.Routing.ResponseStartTimeoutSeconds = 20
		c.Routing.ParallelUpstreams = 4
		c.Routing.ParallelDelayMS = 50
		c.CachedRoutes = []config.CachedRoute{{
			Type:           "openai",
			Model:          "deepseek-v4.1-flash",
			UpstreamModel:  "deepseek-v4.1-flash",
			UpstreamID:     provenUp.ID,
			Identity:       provenUp.RoutingIdentity(),
			KeyFingerprint: config.KeyFingerprint(""),
			CachedAt:       time.Now(),
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// Single-sample 0% failure on verboo-1fail must mark it degraded immediately.
	p.Health.RecordKeyResponse(degradedUp, "deepseek-v4.1-flash", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 0)
	p.Health.RecordKeyResponse(provenUp, "deepseek-v4.1-flash", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 50*time.Millisecond)

	largePrompt := strings.Repeat("large history context token ", 3000) // > 64 KiB and >= 12k tokens
	body := `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"` + largePrompt + `"}]}`

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	vplan := p.buildAutomaticVariantPlan(req, "deepseek-v4.1-flash", []byte(body), p.Cfg.Get().APIKeys[0])
	if vplan == nil {
		t.Fatal("expected automatic variant plan")
	}
	// Vendor-prefixed aliases (alicn/..., az/..., bare deepseek-v4.1-flash) must merge into one standard bucket.
	stdCount := 0
	for _, att := range vplan.attempts {
		if strings.Contains(strings.ToLower(att), "batch") || strings.Contains(strings.ToLower(att), "free") || strings.Contains(strings.ToLower(att), "1m") {
			continue
		}
		stdCount++
	}
	if stdCount != 1 {
		t.Fatalf("expected all standard vendor spellings to merge into 1 bucket, got attempts=%v", vplan.attempts)
	}
	if !vplan.isAttemptProven("deepseek-v4.1-flash") {
		t.Fatalf("expected standard bucket with cached proven route to be marked proven")
	}

	// Request 1: speculative hanging batch/free/1M must time out fast under probe budget,
	// engage parallel racing across freeA/freeB, record 0% failure on timed-out probes,
	// and fail over cleanly to proven rdfast!
	started := time.Now()
	w1 := protocolRequest(p, "openai", body)
	elapsed := time.Since(started)
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), "working") {
		t.Fatalf("expected failover to proven upstream within speculative budget: status=%d elapsed=%s body=%s", w1.Code, elapsed, w1.Body.String())
	}
	if provenCalls.Load() != 1 {
		t.Fatalf("expected proven upstream to answer request 1, provenCalls=%d", provenCalls.Load())
	}
	if degradedCalls.Load() != 0 {
		t.Fatalf("expected 1-sample failed route verboo-1fail not to preempt proven route, degradedCalls=%d", degradedCalls.Load())
	}
	if freeACalls.Load()+freeBCalls.Load() >= 2 && freeMaxConcurrent.Load() < 2 {
		t.Fatalf("expected parallel racing across free upstreams, freeA=%d freeB=%d maxConcurrent=%d", freeACalls.Load(), freeBCalls.Load(), freeMaxConcurrent.Load())
	}
	if elapsed > 2*time.Second {
		t.Fatalf("request 1 took too long despite speculative probe limit: %s", elapsed)
	}
	// Timed-out speculative batch probe must have recorded 0% failure so it doesn't stall again on retry.
	if hc := p.Health.KeyHitchance(batchUp, "deepseek/deepseek-v4.1-flash:batch", config.KeyFingerprint("")); hc.ObservedKeys == 0 || hc.FailedKeys == 0 || hc.Percent == nil || *hc.Percent != 0 {
		t.Fatalf("expected timed-out speculative probe to record failure evidence, got %+v", hc)
	}

	// Request 2: previously timed-out speculative variants are now degraded; proven rdfast runs without stalling on them.
	beforeBatch := batchCalls.Load()
	w2 := protocolRequest(p, "openai", body)
	if w2.Code != 200 || provenCalls.Load() != 2 {
		t.Fatalf("expected request 2 to succeed on proven upstream: status=%d provenCalls=%d body=%s", w2.Code, provenCalls.Load(), w2.Body.String())
	}
	if batchCalls.Load() != beforeBatch {
		t.Fatalf("expected degraded batch upstream to be demoted below proven on request 2: before=%d after=%d", beforeBatch, batchCalls.Load())
	}
}

func TestAutomaticVariantsComboDdipsikExpandsVariantsAndRacesInParallel(t *testing.T) {
	oldPhase, oldMax, oldMin, oldCold := speculativeVariantPhaseLimit, speculativeVariantAttemptMax, speculativeVariantAttemptMin, speculativeVariantColdMax
	speculativeVariantPhaseLimit = 350 * time.Millisecond
	speculativeVariantAttemptMax = 160 * time.Millisecond
	speculativeVariantAttemptMin = 90 * time.Millisecond
	speculativeVariantColdMax = 300 * time.Millisecond
	t.Cleanup(func() {
		speculativeVariantPhaseLimit, speculativeVariantAttemptMax, speculativeVariantAttemptMin, speculativeVariantColdMax = oldPhase, oldMax, oldMin, oldCold
	})

	var freeConcurrent, freeMaxConcurrent atomic.Int32
	hangFree := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.Copy(io.Discard, r.Body)
		cur := freeConcurrent.Add(1)
		for {
			prev := freeMaxConcurrent.Load()
			if cur <= prev || freeMaxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		defer freeConcurrent.Add(-1)
		<-r.Context().Done()
	})
	freeASrv := httptest.NewServer(hangFree)
	defer freeASrv.Close()
	freeBSrv := httptest.NewServer(hangFree)
	defer freeBSrv.Close()

	var v41Down atomic.Bool
	var v41Calls, codingFlashCalls atomic.Int32
	rdfastSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		if m == "deepseek-v4.1-flash" {
			v41Calls.Add(1)
			if v41Down.Load() {
				w.WriteHeader(503)
				io.WriteString(w, `{"error":{"message":"v4.1 busy"}}`)
				return
			}
		}
		if m == "deepseek-v4-flash-for-coding" {
			codingFlashCalls.Add(1)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"chatcmpl-combo\",\"object\":\"chat.completion.chunk\",\"model\":\""+m+"\",\"choices\":[{\"index\":0,\"delta\":{\"role\":\"assistant\",\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer rdfastSrv.Close()

	degradedSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(503)
		io.WriteString(w, `{"error":{"message":"degraded"}}`)
	}))
	defer degradedSrv.Close()

	freeA := &config.Upstream{ID: "free-a", Enabled: true, AuthMode: "none", BaseURL: freeASrv.URL, Models: []string{"deepseek-v4.1-flash-free"}}
	freeB := &config.Upstream{ID: "free-b", Enabled: true, AuthMode: "none", BaseURL: freeBSrv.URL, Models: []string{"deepseek-v4.1-flash-free"}}
	degradedV41 := &config.Upstream{ID: "degraded-v41", Enabled: true, AuthMode: "none", BaseURL: degradedSrv.URL, Models: []string{"deepseek-v4.1-flash-1017"}}
	rdfast := &config.Upstream{ID: "rdfast", Enabled: true, AuthMode: "none", BaseURL: rdfastSrv.URL, Models: []string{"deepseek-v4.1-flash", "deepseek-v4-flash", "deepseek-v4-flash-for-coding"}}

	p := protocolGateway(t, freeA, freeB, degradedV41, rdfast)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Models.AutomaticVariants = true
		c.Routing.RequestStartTimeoutSeconds = 10
		c.Routing.ResponseStartTimeoutSeconds = 20
		c.Routing.ParallelUpstreams = 4
		c.Routing.ParallelDelayMS = 50
		c.Combos = []*config.ModelCombo{{
			Name:   "ddipsik",
			Models: []string{"deepseek-v4.1-flash", "deepseek-v4-pro-max", "deepseek-v4-flash"},
		}}
		c.CachedRoutes = []config.CachedRoute{{
			Type:           "openai",
			Model:          "deepseek-v4.1-flash",
			UpstreamModel:  "deepseek-v4.1-flash",
			UpstreamID:     rdfast.ID,
			Identity:       rdfast.RoutingIdentity(),
			KeyFingerprint: config.KeyFingerprint(""),
			CachedAt:       time.Now(),
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p.Health.RecordKeyResponse(degradedV41, "deepseek-v4.1-flash-1017", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 0)
	p.Health.RecordKeyResponse(rdfast, "deepseek-v4.1-flash", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 40*time.Millisecond)

	body := `{"model":"ddipsik","stream":true,"messages":[{"role":"user","content":"fix bug"}],"tools":[{"type":"function","function":{"name":"edit_file","parameters":{"type":"object"}}}]}`

	// Verify parallelSearchLimit engages for combo attempts even without vplan.
	if lim := p.parallelSearchLimit(httptest.NewRequest("POST", "/v1/chat/completions", nil), "openai", "deepseek-v4-flash", []byte(body), nil, false); lim != 4 {
		t.Fatalf("expected combo parallelSearchLimit = 4, got %d", lim)
	}

	// Request 1: ddipsik races speculative free-a/free-b in parallel, times out fast under
	// speculative budget, and answers cleanly from proven deepseek-v4.1-flash on rdfast.
	w1 := protocolRequest(p, "openai", body)
	if w1.Code != 200 || !strings.Contains(w1.Body.String(), `"model":"deepseek-v4.1-flash"`) || v41Calls.Load() != 1 {
		t.Fatalf("expected ddipsik request 1 to answer via proven deepseek-v4.1-flash: status=%d calls=%d body=%s", w1.Code, v41Calls.Load(), w1.Body.String())
	}
	if freeMaxConcurrent.Load() < 2 {
		t.Fatalf("expected free-a and free-b to race in parallel inside ddipsik combo, maxConcurrent=%d", freeMaxConcurrent.Load())
	}

	// Request 2: when deepseek-v4.1-flash returns 503, ddipsik walks through the combo
	// onto deepseek-v4-flash and automatically picks -for-coding for the tool request.
	v41Down.Store(true)
	w2 := protocolRequest(p, "openai", body)
	if w2.Code != 200 || !strings.Contains(w2.Body.String(), `"model":"deepseek-v4-flash-for-coding"`) || codingFlashCalls.Load() != 1 {
		t.Fatalf("expected ddipsik to fail over onto deepseek-v4-flash-for-coding: status=%d codingCalls=%d body=%s", w2.Code, codingFlashCalls.Load(), w2.Body.String())
	}
}

func TestSpellingStemOrderAutoVariantsAndParallel(t *testing.T) {
	runScenario := func(t *testing.T, automaticVariants bool, reqModel string, prefix string) []string {
		t.Helper()
		var mu sync.Mutex
		var attempts []string
		record := func(id string, fail bool) http.HandlerFunc {
			return func(w http.ResponseWriter, r *http.Request) {
				sentModel := modelOf(r)
				mu.Lock()
				attempts = append(attempts, id+"->"+sentModel)
				mu.Unlock()
				if fail {
					w.WriteHeader(502)
					io.WriteString(w, `{"error":{"message":"bad gateway"}}`)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				io.WriteString(w, `{"id":"chatcmpl-stem","object":"chat.completion","model":"`+sentModel+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
			}
		}

		// Use reverse alphabetical IDs AND reverse registration order so neither
		// upstream ID sorting nor config order can accidentally yield stem order.
		var ups []*config.Upstream
		if automaticVariants {
			s5 := httptest.NewServer(record("v-shorthand", false))
			defer s5.Close()
			ups = append(ups, &config.Upstream{ID: "v-shorthand", Enabled: true, AuthMode: "none", BaseURL: s5.URL, Models: []string{"aug/" + prefix + "4.6"}})
		}
		s4 := httptest.NewServer(record("w-swap-dot", automaticVariants))
		defer s4.Close()
		s3 := httptest.NewServer(record("x-swap-dash", true))
		defer s3.Close()
		s2 := httptest.NewServer(record("y-dash", true))
		defer s2.Close()
		s1 := httptest.NewServer(record("z-dot", true))
		defer s1.Close()

		ups = append(ups,
			&config.Upstream{ID: "w-swap-dot", Enabled: true, AuthMode: "none", BaseURL: s4.URL, Models: []string{"claude-4.6-" + prefix}},
			&config.Upstream{ID: "x-swap-dash", Enabled: true, AuthMode: "none", BaseURL: s3.URL, Models: []string{"provider/claude-4-6-" + prefix}},
			&config.Upstream{ID: "y-dash", Enabled: true, AuthMode: "none", BaseURL: s2.URL, Models: []string{"ant/claude-" + prefix + "-4-6"}},
			&config.Upstream{ID: "z-dot", Enabled: true, AuthMode: "none", BaseURL: s1.URL, Models: []string{"anthropic/claude-" + prefix + "-4.6"}},
		)

		p := protocolGateway(t, ups...)
		if err := p.Cfg.Update(func(c *config.Config) error {
			c.Models.AutomaticVariants = automaticVariants
			c.Routing.ParallelUpstreams = 4
			c.Routing.ParallelDelayMS = 50
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		w := protocolRequest(p, "openai", `{"model":"`+reqModel+`","messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != 200 {
			t.Fatalf("expected 200 after stem failover (auto=%v model=%s), got %d: %s", automaticVariants, reqModel, w.Code, w.Body.String())
		}
		return attempts
	}

	t.Run("automatic_variants=true walks *claude-opus-4.6* -> *claude-opus-4-6* -> *claude-4-6-opus* -> *claude-4.6-opus* -> shorthand", func(t *testing.T) {
		got := runScenario(t, true, "claude-opus-4.6", "opus")
		want := []string{
			"z-dot->anthropic/claude-opus-4.6",
			"y-dash->ant/claude-opus-4-6",
			"x-swap-dash->provider/claude-4-6-opus",
			"w-swap-dot->claude-4.6-opus",
			"v-shorthand->aug/opus4.6",
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("stem order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("automatic_variants=false walks *claude-sonnet-4.6* -> *claude-sonnet-4-6* -> *claude-4-6-sonnet* -> *claude-4.6-sonnet*", func(t *testing.T) {
		got := runScenario(t, false, "claude-sonnet-4.6", "sonnet")
		want := []string{
			"z-dot->anthropic/claude-sonnet-4.6",
			"y-dash->ant/claude-sonnet-4-6",
			"x-swap-dash->provider/claude-4-6-sonnet",
			"w-swap-dot->claude-4.6-sonnet",
		}
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Fatalf("stem order mismatch:\ngot:  %v\nwant: %v", got, want)
		}
	})

	t.Run("automatic_variants=false preserves upstream stem visit order for forced claude-opus-4.6", func(t *testing.T) {
		got := runScenario(t, false, "claude-opus-4.6", "opus")
		wantOrder := []string{"z-dot", "y-dash", "x-swap-dash", "w-swap-dot"}
		if len(got) != len(wantOrder) {
			t.Fatalf("expected %d attempts, got %v", len(wantOrder), got)
		}
		for i, prefix := range wantOrder {
			if !strings.HasPrefix(got[i], prefix+"->") {
				t.Fatalf("expected upstream %d to be %s, got %v", i, prefix, got)
			}
		}
	})

	t.Run("automatic_variants=true single upstream walks all 4 spelling buckets in order", func(t *testing.T) {
		var mu sync.Mutex
		var attempts []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqModel := modelOf(r)
			mu.Lock()
			attempts = append(attempts, reqModel)
			mu.Unlock()
			if reqModel != "claude-4.6-opus" {
				w.WriteHeader(404)
				io.WriteString(w, `{"error":{"message":"model_not_found"}}`)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			io.WriteString(w, `{"id":"chatcmpl-single","object":"chat.completion","model":"claude-4.6-opus","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
		}))
		defer srv.Close()

		up := &config.Upstream{
			ID:       "multi-spell",
			Enabled:  true,
			AuthMode: "none",
			BaseURL:  srv.URL,
			Models:   []string{"claude-4.6-opus", "claude-4-6-opus", "claude-opus-4-6", "claude-opus-4.6-thinking"},
		}
		p := protocolGateway(t, up)
		enableAutomaticVariants(t, p)
		w := protocolRequest(p, "openai", `{"model":"claude-opus-4.6","messages":[{"role":"user","content":"hi"}]}`)
		if w.Code != 200 {
			t.Fatalf("expected 200 after single-upstream stem failover, got %d: %s", w.Code, w.Body.String())
		}
		want := []string{
			"claude-opus-4.6-thinking",
			"claude-opus-4-6",
			"claude-4-6-opus",
			"claude-4.6-opus",
		}
		if strings.Join(attempts, ",") != strings.Join(want, ",") {
			t.Fatalf("single-upstream stem order mismatch:\ngot:  %v\nwant: %v", attempts, want)
		}
	})
}

func TestProxyDebugTraceLogging(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl-dbg","object":"chat.completion","model":"glm-5.3","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := protocolGateway(t, &config.Upstream{ID: "dbg-up", Enabled: true, AuthMode: "none", BaseURL: srv.URL, Models: []string{"glm-5.3"}})
	p.Debug = true
	var buf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevOut)

	w := protocolRequest(p, "openai", `{"model":"glm-5.3","messages":[{"role":"user","content":"ping"}]}`)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	logs := buf.String()
	for _, want := range []string{"[aisense:debug] event=request.start", "event=route.candidates", "event=attempt.start", "event=attempt.complete"} {
		if !strings.Contains(logs, want) {
			t.Fatalf("missing debug trace %q in logs:\n%s", want, logs)
		}
	}
}

func TestVariantSelectionContextMatchesLargePayloadsAndSkipsBinary(t *testing.T) {
	var msgs []any
	chunk := strings.Repeat("hello world ", 200)
	for i := 0; i < 600; i++ {
		role := "user"
		if i%2 == 1 {
			role = "assistant"
		}
		msgs = append(msgs, map[string]any{"role": role, "content": chunk})
	}
	msgs = append(msgs, map[string]any{
		"role": "user",
		"content": []any{
			map[string]any{"type": "text", "text": "```go\nfmt.Println(1)\n```"},
			map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64," + strings.Repeat("A", 16384)}},
			map[string]any{"inlineData": map[string]any{"mimeType": "audio/mp3", "data": strings.Repeat("B", 8192)}},
		},
	})
	doc := map[string]any{
		"model":    "deepseek-v4.1-flash",
		"messages": msgs,
		"tools": []any{
			map[string]any{"type": "function", "function": map[string]any{"name": "web_search", "parameters": map[string]any{"type": "object"}}},
		},
		"reasoning_effort": "high",
	}
	body, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	legacyRoot, ok := decodeJSONValue(body)
	if !ok {
		t.Fatal("decodeJSONValue failed")
	}
	wantText, wantTokens, wantImg, wantAudio, wantCoding := inspectPayloadContent(legacyRoot.(map[string]any))

	got := variantSelectionContextForRequest(nil, body, &config.Config{})
	if got.TextBytes != wantText || got.ContextTokens != wantTokens || got.HasImages != wantImg || got.HasAudio != wantAudio || got.HasCodingPrompt != wantCoding {
		t.Fatalf("mismatch vs inspectPayloadContent:\ngot:  text=%d tokens=%d img=%v audio=%v coding=%v\nwant: text=%d tokens=%d img=%v audio=%v coding=%v",
			got.TextBytes, got.ContextTokens, got.HasImages, got.HasAudio, got.HasCodingPrompt,
			wantText, wantTokens, wantImg, wantAudio, wantCoding)
	}
	if !got.HasTools || !got.HasSearchTool || got.Effort != modelalias.EffortHigh {
		t.Fatalf("unexpected tools/effort signals: %+v", got)
	}
}

func TestSpeculativeProbeTimeoutAnd413DoNotPenalizeUpstream(t *testing.T) {
	// 1. Speculative probe timeout must not poison a working upstream with a multi-minute cooldown.
	stopSlow := make(chan struct{})
	slowSpec := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-stopSlow:
		case <-time.After(10 * time.Second):
		}
	}))
	defer func() {
		close(stopSlow)
		slowSpec.Close()
	}()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		m := modelOf(r)
		if m == "" {
			m = "deepseek-v4.1-flash"
		}
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl-ok","object":"chat.completion","model":"`+m+`","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer good.Close()

	upSpec := &config.Upstream{ID: "spec-up", Enabled: true, AuthMode: "none", BaseURL: slowSpec.URL, Models: []string{"deepseek-v4.1-flash-free"}}
	upGood := &config.Upstream{ID: "good-up", Enabled: true, AuthMode: "none", BaseURL: good.URL, Models: []string{"deepseek-v4.1-flash"}}
	p := protocolGateway(t, upSpec, upGood)
	p.Health.RecordKeyResponse(upGood, "deepseek-v4.1-flash", config.KeyFingerprint(""), time.Now().Add(-time.Minute), 100*time.Millisecond)
	enableAutomaticVariants(t, p)

	w := protocolRequest(p, "openai", `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 {
		t.Fatalf("expected 200 from fallback after speculative timeout, got %d: %s", w.Code, w.Body.String())
	}
	if rank := p.Health.FailureRank(upSpec, "deepseek-v4.1-flash-free"); rank != 0 {
		t.Fatalf("speculative probe timeout penalized upstream cooldown (rank=%d)", rank)
	}

	// 2. HTTP 413 Payload Too Large must defer for this request without resting small requests later.
	reject413 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		io.WriteString(w, `{"error":{"message":"payload too large"}}`)
	}))
	defer reject413.Close()
	up413 := &config.Upstream{ID: "up-413", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: reject413.URL, Models: []string{"glm-5.3"}}
	upFallback := &config.Upstream{ID: "up-ok", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3"}}
	p2 := protocolGateway(t, up413, upFallback)
	w2 := protocolRequest(p2, "openai", fmt.Sprintf(`{"model":"glm-5.3","messages":[{"role":"user","content":%q}]}`, strings.Repeat("x", 1024)))
	if w2.Code != 200 {
		t.Fatalf("expected 200 after 413 deferral, got %d: %s", w2.Code, w2.Body.String())
	}
	if rank := p2.Health.FailureRank(up413, "glm-5.3"); rank != 0 {
		t.Fatalf("HTTP 413 penalized upstream health (rank=%d)", rank)
	}
}

func TestParallelSearchAcceptsCompatibleDeepSeekReportedModel(t *testing.T) {
	rdfastLike := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"id\":\"1\",\"model\":\"deepseek-chat\",\"choices\":[{\"delta\":{\"content\":\"real answer\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer rdfastLike.Close()
	backup := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(100 * time.Millisecond)
		io.WriteString(w, `{"id":"2","model":"deepseek-v4.1-flash","choices":[{"message":{"content":"backup"}}]}`)
	}))
	defer backup.Close()

	p := protocolGateway(t,
		&config.Upstream{ID: "rdfast-like", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: rdfastLike.URL, Models: []string{"deepseek-v4.1-flash"}},
		&config.Upstream{ID: "backup", Enabled: true, Priority: 2, AuthMode: "none", BaseURL: backup.URL, Models: []string{"deepseek-v4.1-flash"}},
	)
	enableParallelSearch(t, p)
	w := protocolRequest(p, "openai", `{"model":"deepseek-v4.1-flash","stream":true,"messages":[{"role":"user","content":"hi"}]}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), "real answer") {
		t.Fatalf("expected non-exact parallel search to accept compatible deepseek-chat reply, got status=%d body=%s", w.Code, w.Body.String())
	}
	if responseModelMatches([]byte(`{"model":"claude-haiku-4.5"}`), []string{"claude-opus-4.6"}) {
		t.Fatal("claude-haiku-4.5 must not satisfy claude-opus-4.6")
	}
	if responseModelMatches([]byte(`{"model":"deepseek-v4-flash"}`), []string{"glm-5.3"}) {
		t.Fatal("deepseek-v4-flash must not satisfy glm-5.3")
	}
}

func TestSpeculativeBudgetRespectsFloorAndCompactsDebugLogs(t *testing.T) {
	plan := &automaticVariantPlan{
		attempts:        []string{"v1", "v2", "v3", "proven-v4"},
		attemptSet:      map[string]bool{"v1": true, "v2": true, "v3": true, "proven-v4": true},
		bucketProven:    map[string]bool{"proven-v4": true},
		hasProvenBucket: true,
	}
	budget := &automaticVariantSearchBudget{
		plan:          plan,
		specPhaseInit: true,
		specPhaseEnd:  time.Now().Add(1500 * time.Millisecond), // below production 2s skipFloor
	}
	if _, skip := budget.nextBudget("v2", 1); !skip {
		t.Fatal("expected remaining speculative budget below floor to skip instead of launching doomed short probe")
	}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"id":"chatcmpl-dbg","object":"chat.completion","model":"deepseek-v4.1-flash","choices":[{"index":0,"message":{"role":"assistant","content":"ok"},"finish_reason":"stop"}]}`)
	}))
	defer srv.Close()

	p := protocolGateway(t,
		&config.Upstream{ID: "up-1", Enabled: true, Priority: 1, AuthMode: "none", BaseURL: srv.URL, Models: []string{"deepseek-v4.1-flash"}},
	)
	p.Debug = true
	var buf bytes.Buffer
	prevOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prevOut)

	reqBody := `{"model":"deepseek-v4.1-flash","messages":[{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},{"role":"user","content":"u2"}]}`
	w := protocolRequest(p, "openai", reqBody)
	if w.Code != 200 {
		t.Fatalf("expected 200, got %d: %s", w.Code, w.Body.String())
	}
	logs := buf.String()
	if strings.Contains(logs, "event=scheduler.select") {
		t.Fatalf("did not expect redundant scheduler.select trace line:\n%s", logs)
	}
	if !strings.Contains(logs, `"position":1`) || !strings.Contains(logs, `"in_flight":`) {
		t.Fatalf("expected attempt.start to carry merged position and in_flight:\n%s", logs)
	}
	if strings.Count(logs, "event=deepseek.compatibility") > 1 {
		t.Fatalf("expected at most one deepseek.compatibility line per request:\n%s", logs)
	}

	req := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	tc := &traceContext{id: "compact-skip", started: time.Now()}
	req = req.WithContext(context.WithValue(req.Context(), traceContextKey{}, tc))
	buf.Reset()
	budget.skipped = []string{"v2", "v3"}
	budget.flushSkipped(p, req, 1)
	flushLogs := buf.String()
	if strings.Count(flushLogs, "event=route.automatic_variant_speculative_skip") != 1 || !strings.Contains(flushLogs, `"skipped_count":2`) {
		t.Fatalf("expected single consolidated speculative skip summary line, got:\n%s", flushLogs)
	}
}
