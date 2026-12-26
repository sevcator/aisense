package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/pricing"
)

func TestTierReachesWorkingFamilyOutsideSample(t *testing.T) {
	for _, online := range []bool{false, true} {
		for _, tier := range []string{"auto-best", "auto-cheap"} {
			t.Run(fmt.Sprintf("%s/online=%t", tier, online), func(t *testing.T) {
				var models []string
				prices := map[string]pricing.Entry{}
				for i := 0; i < modelalias.MaxTierCandidates+3; i++ {
					name := fmt.Sprintf("tier-%c", 'a'+i)
					models = append(models, name)
					prices[modelalias.FamilyKey(name)] = pricing.Entry{Blended: 1}
				}
				models = append(models, "tier-z")
				price := 0.5
				if tier == "auto-cheap" {
					price = 2
				}
				prices[modelalias.FamilyKey("tier-z")] = pricing.Entry{Blended: price}
				var calls atomic.Int32
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body struct{ Model string }
					_ = json.NewDecoder(r.Body).Decode(&body)
					if body.Model != "tier-z" {
						w.WriteHeader(404)
						_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
						return
					}
					_, _ = w.Write([]byte(okCompletion))
				}))
				defer up.Close()
				p := tierGateway(t, up.URL, models)
				if online {
					path := filepath.Join(t.TempDir(), "prices.json")
					body, _ := json.Marshal(map[string]any{"prices": prices})
					if err := os.WriteFile(path, body, 0600); err != nil {
						t.Fatal(err)
					}
					p.Pricing = pricing.New(path)
				}
				res := tierRequest(p, tier)
				if res.Code != 200 || calls.Load() <= modelalias.MaxTierCandidates {
					t.Fatalf("working family was never reached: status=%d calls=%d body=%s", res.Code, calls.Load(), res.Body.String())
				}
			})
		}
	}
}

func TestTierRestrictedKeyCanUseFamilyOutsideSample(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	models := []string{"tier-z"}
	for i := 0; i < modelalias.MaxTierCandidates+3; i++ {
		models = append(models, fmt.Sprintf("tier-%c", 'a'+i))
	}
	p := tierGateway(t, up.URL, models)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.APIKeys[0].AllowedModels = []string{"tier-z"}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		if res := tierRequest(p, tier); res.Code != 200 {
			t.Fatalf("allowed fallback for %s returned %d: %s", tier, res.Code, res.Body.String())
		}
	}
	if got := received(); !reflect.DeepEqual(got, []string{"tier-z", "tier-z"}) {
		t.Fatalf("tier escaped the key's allowlist: %v", got)
	}
}

func TestAutoCheapPrefersMostCostEffectiveMimo(t *testing.T) {
	var mu sync.Mutex
	var seen []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Model string }
		_ = json.NewDecoder(r.Body).Decode(&body)
		mu.Lock()
		seen = append(seen, body.Model)
		mu.Unlock()
		if body.Model != "mimo-v2.5-pro" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"error":{"message":"model not found"}}`))
			return
		}
		_, _ = w.Write([]byte(okCompletion))
	}))
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"mimo-v2.6-flash", "mimo-v2.5-pro", "mimo-v2-pro"})
	cache := filepath.Join(t.TempDir(), "prices.json")
	prices, _ := json.Marshal(map[string]any{"prices": map[string]pricing.Entry{
		modelalias.FamilyKey("mimo-v2.6-flash"): {Blended: 0.01},
		modelalias.FamilyKey("mimo-v2.5-pro"):   {Blended: 2},
		modelalias.FamilyKey("mimo-v2-pro"):     {Blended: 1},
	}})
	if err := os.WriteFile(cache, prices, 0600); err != nil {
		t.Fatal(err)
	}
	p.Pricing = pricing.New(cache)
	res := tierRequest(p, "auto-cheap")
	want := []string{"mimo-v2.6-flash", "mimo-v2-pro", "mimo-v2.5-pro"}
	mu.Lock()
	defer mu.Unlock()
	if res.Code != 200 || !reflect.DeepEqual(seen, want) {
		t.Fatalf("MiMo fallback order: status=%d got=%v want=%v body=%s", res.Code, seen, want, res.Body.String())
	}
}

func TestTierKeepsToolsAfterRefusalsFromThreeProviders(t *testing.T) {
	for _, tier := range []string{"auto-best", "auto-cheap"} {
		t.Run(tier, func(t *testing.T) {
			var upstreams []*config.Upstream
			var calls atomic.Int32
			for i := 0; i < 4; i++ {
				index := i
				up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					calls.Add(1)
					var body map[string]json.RawMessage
					_ = json.NewDecoder(r.Body).Decode(&body)
					if len(body["tools"]) == 0 || string(body["tool_choice"]) != `"auto"` {
						t.Error("tier removed the agent's tools or tool choice")
					}
					if index < 3 {
						w.WriteHeader(400)
						_, _ = w.Write([]byte(`{"error":{"message":"Tool use has not been enabled, because it is unsupported by this model","param":"tools"}}`))
						return
					}
					_, _ = w.Write([]byte(`{"choices":[{"message":{"role":"assistant","tool_calls":[{"id":"call_1","type":"function","function":{"name":"read","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`))
				}))
				defer up.Close()
				upstreams = append(upstreams, &config.Upstream{ID: fmt.Sprintf("up-%d", i), Type: "openai", Enabled: true, BaseURL: up.URL, AuthMode: "none", Models: []string{fmt.Sprintf("tier-%c", 'a'+i)}})
			}
			p := tierGateway(t, upstreams[0].BaseURL, upstreams[0].Models)
			if err := p.Cfg.Update(func(c *config.Config) error {
				c.Upstreams = upstreams
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			p.markToolsRejected("tier-a") // legacy direct-model learning must not strip tier tools
			req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"`+tier+`","messages":[{"role":"user","content":"read the file"}],"tools":[{"type":"function","function":{"name":"read","parameters":{"type":"object"}}}],"tool_choice":"auto"}`))
			req.Header.Set("Authorization", "Bearer gateway")
			res := httptest.NewRecorder()
			p.ServeOpenAI(res, req)
			if res.Code != 200 || calls.Load() != 4 || !strings.Contains(res.Body.String(), "call_1") {
				t.Fatalf("tier stopped at an incompatible model: status=%d calls=%d body=%s", res.Code, calls.Load(), res.Body.String())
			}
		})
	}
}

func TestTierReasoningHintAdaptsOnlyRejectedRoute(t *testing.T) {
	var calls atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		var body map[string]json.RawMessage
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !strings.Contains(string(body["messages"]), "9007199254740993") || len(body["tools"]) == 0 {
			t.Error("effort adaptation changed the conversation or tools")
		}
		if len(body["reasoning_effort"]) > 0 {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"error":{"message":"[{'type': 'extra_forbidden', 'loc': ('body', 'reasoning_effort'), 'msg': 'Extra inputs are not permitted'}]"}}`))
			return
		}
		_, _ = w.Write([]byte(okCompletion))
	}))
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"tier-a"})
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto-cheap","reasoning_effort":"medium","messages":[{"role":"user","content":"hi","task_id":9007199254740993}],"tools":[{"type":"function","function":{"name":"read"}}]}`))
		req.Header.Set("Authorization", "Bearer gateway")
		res := httptest.NewRecorder()
		p.ServeOpenAI(res, req)
		if res.Code != 200 {
			t.Fatalf("unsupported hint ended a tier request: %d %s", res.Code, res.Body.String())
		}
	}
	if calls.Load() != 3 {
		t.Fatalf("rejection was not learned for follow-up turns: calls=%d", calls.Load())
	}
	other := *p.Cfg.Get().Upstreams[0]
	other.BaseURL = "https://other.example"
	body := []byte(`{"reasoning_effort":"medium","messages":[]}`)
	if got := p.prepareTierEffort(&other, "tier-a", body); !bytes.Equal(got, body) {
		t.Fatal("a different endpoint inherited the rejection")
	}
	if got := p.prepareTierEffort(p.Cfg.Get().Upstreams[0], "tier-b", body); !bytes.Equal(got, body) {
		t.Fatal("another model inherited the rejection")
	}
}

func TestTierMovesOnAfterOneFamilyStartBudget(t *testing.T) {
	var slowCalls atomic.Int32
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		slowCalls.Add(1)
		<-r.Context().Done()
	}))
	defer slow.Close()
	good, received := tierUpstream(t)
	defer good.Close()
	p := tierGateway(t, slow.URL, []string{"tier-a"})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ResponseStartTimeoutSeconds = 1
		c.Upstreams[0].Priority = 1
		c.Upstreams = append(c.Upstreams,
			&config.Upstream{ID: "second-slow", Type: "openai", Enabled: true, BaseURL: slow.URL, AuthMode: "none", Models: []string{"tier-a"}, Priority: 2},
			&config.Upstream{ID: "good", Type: "openai", Enabled: true, BaseURL: good.URL, AuthMode: "none", Models: []string{"tier-z"}, Priority: 3})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 4*time.Second)
	defer cancel()
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto-best","messages":[]}`)).WithContext(ctx)
	req.Header.Set("Authorization", "Bearer gateway")
	res := httptest.NewRecorder()
	start := time.Now()
	p.ServeOpenAI(res, req)
	if res.Code != 200 || slowCalls.Load() != 1 || !reflect.DeepEqual(received(), []string{"tier-z"}) {
		t.Fatalf("tier spent its budget on repeated slow providers: status=%d slow=%d good=%v", res.Code, slowCalls.Load(), received())
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("tier did not move to the next family promptly: %s", elapsed)
	}
	if p.Health.FailureRank(p.Cfg.Get().Upstreams[0], "tier-z") != 0 {
		t.Fatal("a tier's shared timeout rested unrelated models or persisted an endpoint outage")
	}
}

func TestTierStartBudgetDoesNotCutAnAnswerInProgress(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{\"content\":\"An answer that started on time continues streaming beyond the family start budget.\"}}]}\n\n"))
		w.(http.Flusher).Flush()
		time.Sleep(1100 * time.Millisecond)
		_, _ = w.Write([]byte("data: {\"choices\":[{\"delta\":{},\"finish_reason\":\"stop\"}]}\n\ndata: [DONE]\n\n"))
	}))
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"tier-a"})
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Routing.ResponseStartTimeoutSeconds = 1
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"auto-best","messages":[],"stream":true}`))
	req.Header.Set("Authorization", "Bearer gateway")
	res := httptest.NewRecorder()
	p.ServeOpenAI(res, req)
	if res.Code != 200 || !strings.Contains(res.Body.String(), "[DONE]") {
		t.Fatalf("family budget cut off a live answer: %d %s", res.Code, res.Body.String())
	}
}

func TestTierUsesAdvertisedRoutesAndExcludesSafetyClassifiers(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"nvidia/llama-3.1-nemotron-safety-guard-8b-v3", "claude-opus-4.6"})
	if res := tierRequest(p, "auto-cheap"); res.Code != 200 {
		t.Fatalf("tier status=%d body=%s", res.Code, res.Body.String())
	}
	if got := received(); !reflect.DeepEqual(got, []string{"claude-opus-4.6"}) {
		t.Fatalf("tier selected a classifier or speculative alias: %v", got)
	}
}

func TestTierWithNoEligibleModelsDoesNotSendLiteralTier(t *testing.T) {
	up, received := tierUpstream(t)
	defer up.Close()
	p := tierGateway(t, up.URL, []string{"*"})
	if res := tierRequest(p, "auto-best"); res.Code != 503 {
		t.Fatalf("empty tier status=%d body=%s", res.Code, res.Body.String())
	}
	if got := received(); len(got) != 0 {
		t.Fatalf("literal tier reached a wildcard upstream: %v", got)
	}
}

func TestUnsupportedTierEffortDetection(t *testing.T) {
	for _, text := range []string{
		"`reasoning_effort` is not supported with this model",
		"unsupported parameter: reasoning_effort",
		"[{'type': 'extra_forbidden', 'loc': ('body', 'reasoning_effort'), 'msg': 'Extra inputs are not permitted'}]",
	} {
		if !effortUnsupportedError([]byte(text)) {
			t.Fatalf("missed explicit unsupported effort: %s", text)
		}
	}
	for _, text := range []string{
		"unsupported parameter: max_tokens",
		"reasoning_effort must be high",
		"reasoning_effort is required",
		"invalid value for reasoning_effort",
	} {
		if effortUnsupportedError([]byte(text)) {
			t.Fatalf("misread a different validation failure: %s", text)
		}
	}
}
