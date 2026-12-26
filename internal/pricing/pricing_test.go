package pricing

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"aisense/internal/modelalias"
)

func TestPseudoPriceMonotonic(t *testing.T) {
	low := PseudoPrice(modelalias.TierRank("glm-5.3-flash"))
	high := PseudoPrice(modelalias.TierRank("claude-opus-4.6"))
	if low <= 0 || high <= low {
		t.Fatalf("pseudo prices not monotonic: %f vs %f", low, high)
	}
}

func TestParseModelsDev(t *testing.T) {
	body := []byte(`{
	  "openai": {"models": {
	    "gpt-5.6": {"cost": {"input": 1.25, "output": 10}},
	    "gpt-5.6-mini": {"cost": {"input": "0.05", "output": "0.4"}},
	    "broken": {"cost": {"input": 0, "output": 0}}
	  }},
	  "anthropic": {"models": {
	    "claude-opus-4.6": {"cost": {"input": 5, "output": 25}}
	  }}
	}`)
	entries, free, err := ParseCatalog(body, "models.dev")
	if err != nil {
		t.Fatal(err)
	}
	if got := entries[modelalias.FamilyKey("gpt-5.6")]; got.Input != 1.25 || got.Output != 10 {
		t.Fatalf("gpt-5.6 entry = %+v", got)
	}
	if got := entries[modelalias.FamilyKey("gpt-5.6-mini")]; got.Input != 0.05 {
		t.Fatalf("string prices not parsed: %+v", got)
	}
	if _, ok := entries[modelalias.FamilyKey("broken")]; ok {
		t.Fatal("zero-cost model must not be in paid entries")
	}
	if _, ok := free[modelalias.FamilyKey("broken")]; !ok {
		t.Fatal("zero-cost model should be in free entries")
	}
	if _, ok := entries[modelalias.FamilyKey("claude-opus-4.6")]; !ok {
		t.Fatal("claude-opus-4.6 missing")
	}
}

func TestParseOpenRouter(t *testing.T) {
	body := []byte(`{"data":[
	  {"id":"minimax/minimax-m3","pricing":{"prompt":"0.000001","completion":"0.000003"}},
	  {"id":"free/whatever","pricing":{"prompt":"0","completion":"0"}}
	]}`)
	entries, free, err := ParseCatalog(body, "openrouter")
	if err != nil {
		t.Fatal(err)
	}
	entry, ok := entries[modelalias.FamilyKey("minimax-m3")]
	if !ok || entry.Blended != 2 {
		t.Fatalf("minimax-m3 entry = %+v ok=%v (want blended 2.0 per 1M)", entry, ok)
	}
	if len(entries) != 1 {
		t.Fatalf("zero-price models must not be in paid entries, got %d entries", len(entries))
	}
	if _, ok := free[modelalias.FamilyKey("whatever")]; !ok {
		t.Fatalf("zero-price model should be in free entries: %+v", free)
	}
}

func TestLookupNearestSeries(t *testing.T) {
	m := New("")
	m.prices = map[string]Entry{
		modelalias.FamilyKey("glm-5.3"): {Input: 1, Output: 2, Blended: 1.5, Sample: "glm-5.3"},
	}
	m.fetched = time.Now()
	if entry, ok := m.Lookup("glm-5.3"); !ok || entry.Blended != 1.5 {
		t.Fatalf("exact lookup failed: %+v %v", entry, ok)
	}
	// "glm-5.4" is not catalogued; it borrows the nearest glm-5.x price.
	if entry, ok := m.Lookup("glm-5.4"); !ok || entry.Blended != 1.5 {
		t.Fatalf("nearest-series lookup failed: %+v %v", entry, ok)
	}
	if _, ok := m.Lookup("claude-opus-4.6"); ok {
		t.Fatal("unrelated family must not borrow a price")
	}
}

func TestTierCandidatesOnlinePriceWins(t *testing.T) {
	m := New("")
	// The online catalog says the futuristic-looking family is nearly free.
	m.prices = map[string]Entry{
		modelalias.FamilyKey("gpt-9.9"): {Input: 0.01, Output: 0.02, Blended: 0.015},
	}
	m.fetched = time.Now()
	models := []string{"gpt-9.9", "claude-opus-4.6"}
	cheap := m.TierCandidates(models, modelalias.TierCheap)
	if len(cheap) != 2 || cheap[0] != "gpt-9.9" {
		t.Fatalf("auto-cheap walk = %v, want gpt-9.9 first by cost-effectiveness", cheap)
	}
	best := m.TierCandidates(models, modelalias.TierBest)
	if len(best) != 2 || best[0] != "claude-opus-4.6" {
		t.Fatalf("auto-best walk = %v, want claude-opus-4.6 first", best)
	}
}

func TestAutoCheapRanksByCostEffectiveness(t *testing.T) {
	m := New("")
	m.prices = map[string]Entry{
		modelalias.FamilyKey("mimo-v2.6-flash"): {Blended: 0.01, Score: 65},
		modelalias.FamilyKey("mimo-v2.5-pro"):   {Blended: 2, Score: 75},
		modelalias.FamilyKey("mimo-v2-pro"):     {Blended: 1, Score: 60},
	}
	models := []string{"mimo-v2.6-flash", "mimo-v2.5-pro", "mimo-v2-pro"}
	if got, want := m.RankTierCandidates(models, modelalias.TierCheap), []string{"mimo-v2.6-flash", "mimo-v2-pro", "mimo-v2.5-pro"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("auto-cheap order: got=%v want=%v", got, want)
	}
	if got, want := m.RankTierCandidates(models, modelalias.TierBest), []string{"mimo-v2.5-pro", "mimo-v2.6-flash", "mimo-v2-pro"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("auto-best benchmark order: got=%v want=%v", got, want)
	}
}

func TestParseBenchmarkSourcesAndMerge(t *testing.T) {
	sweBody := []byte(`{"leaderboards":[
		{"name":"Verified","results":[
			{"name":"Agent + Claude","resolved":79.2,"tags":["Model: claude-opus-4-5"]},
			{"name":"Ensemble","resolved":85.0,"tags":["Model: claude-opus-4-5","Model: o3"]}
		]},
		{"name":"Multilingual","results":[
			{"name":"Gemini 3 Flash","resolved":72.7,"tags":["Model: gemini-3-flash"]}
		]}
	]}`)
	paid, _, err := ParseCatalog(sweBody, "swebench")
	if err != nil {
		t.Fatalf("swebench parse: %v", err)
	}
	if got := paid[modelalias.FamilyKey("claude-opus-4.5")]; got.Score != 79.2 || got.BenchmarkSource != "swebench" {
		t.Fatalf("swebench claude-opus-4.5 = %+v, want score 79.2", got)
	}
	if got := paid[modelalias.FamilyKey("gemini-3-flash")]; got.Score != 72.7 {
		t.Fatalf("swebench gemini-3-flash = %+v, want score 72.7", got)
	}

	aiderBody := []byte(`
- dirname: 2025-02-25--gemini
  model: Gemini 2.0 Pro
  pass_rate_2: 58.4
  command: aider --model gemini/gemini-2.0-pro
- dirname: 2025-03-01--deepseek
  model: deepseek-v3
  pass_rate_2: 64.0
  command: aider --model deepseek/deepseek-v3
`)
	paid, _, err = ParseCatalog(aiderBody, "aider")
	if err != nil {
		t.Fatalf("aider parse: %v", err)
	}
	if got := paid[modelalias.FamilyKey("deepseek-v3")]; got.Score != 64.0 || got.BenchmarkSource != "aider" {
		t.Fatalf("aider deepseek-v3 = %+v, want score 64.0", got)
	}
}

// roundTripMap redirects fixed URLs at local test servers so Refresh is
// hermetic: the real catalogs are never contacted.
type roundTripMap map[string]string

func (m roundTripMap) RoundTrip(req *http.Request) (*http.Response, error) {
	target, ok := m[req.URL.String()]
	if !ok {
		return nil, context.DeadlineExceeded
	}
	resp, err := http.Get(target)
	if err != nil {
		return nil, err
	}
	resp.Request = req
	return resp, nil
}

func TestRefreshMergesSourcesAndCaches(t *testing.T) {
	modelsDev := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"openai":{"models":{"gpt-5.6":{"cost":{"input":1,"output":2}}}}}`))
	}))
	defer modelsDev.Close()
	openrouter := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"data":[{"id":"glm-5.3","pricing":{"prompt":"0.000002","completion":"0.000004"}}]}`))
	}))
	defer openrouter.Close()

	swebench := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"leaderboards":[{"name":"Verified","results":[{"name":"GPT-5.6","resolved":81.5,"tags":["Model: gpt-5.6"]}]}]}`))
	}))
	defer swebench.Close()

	dir := t.TempDir()
	m := New(filepath.Join(dir, "tier-pricing.json"))
	m.Sources = func() []string {
		return []string{
			"https://models.dev/api.json",
			"https://openrouter.ai/api/v1/models",
			"https://raw.githubusercontent.com/swe-bench/swe-bench.github.io/master/data/leaderboards.json",
		}
	}
	refreshed := false
	m.OnRefresh = func() { refreshed = true }
	m.client = &http.Client{Transport: roundTripMap(map[string]string{
		"https://models.dev/api.json":                                                             modelsDev.URL,
		"https://openrouter.ai/api/v1/models":                                                     openrouter.URL,
		"https://raw.githubusercontent.com/swe-bench/swe-bench.github.io/master/data/leaderboards.json": swebench.URL,
	})}
	count, sources, err := m.Refresh(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if count != 2 || len(sources) != 3 {
		t.Fatalf("count=%d sources=%v", count, sources)
	}
	if !refreshed {
		t.Fatal("OnRefresh hook was not called")
	}
	if got, ok := m.snapshot()[modelalias.FamilyKey("gpt-5.6")]; !ok || got.Blended != 1.5 || got.Score != 81.5 {
		t.Fatalf("gpt-5.6 merged entry = %+v ok=%v (want blended=1.5 score=81.5)", got, ok)
	}
	if _, ok := m.snapshot()[modelalias.FamilyKey("glm-5.3")]; !ok {
		t.Fatal("openrouter entry missing after refresh")
	}
	// The cache file exists and reloads into a fresh manager.
	if _, err := os.Stat(m.cachePath); err != nil {
		t.Fatalf("cache file: %v", err)
	}
	fresh := New(m.cachePath)
	if entry, ok := fresh.Lookup("glm-5.3"); !ok || entry.Blended != 3 {
		t.Fatalf("fresh manager cache lookup = %+v %v", entry, ok)
	}
}

func TestRunRespectsEnabledFlag(t *testing.T) {
	enabled := false
	m := New("")
	m.Enabled = func() bool { return enabled }
	m.Interval = func() time.Duration { return time.Hour }
	done := make(chan struct{})
	go func() {
		m.Run(context.Background())
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("Run returned before context cancellation")
	case <-time.After(200 * time.Millisecond):
	}
	// A disabled manager never fetches and never blocks; cancelling ctx stops it.
}

func TestParseCatalogPopularFormatsAndFreeModels(t *testing.T) {
	// LiteLLM model_prices_and_context_window.json
	litellm := []byte(`{
		"sample_spec": {"input_cost_per_token": 0.001, "output_cost_per_token": 0.002},
		"claude-opus-4.6": {"input_cost_per_token": 0.000015, "output_cost_per_token": 0.000075, "mode": "chat"},
		"qwen/qwen3-coder:free": {"input_cost_per_token": 0, "output_cost_per_token": 0, "mode": "chat"}
	}`)
	paid, free, err := ParseCatalog(litellm, "litellm")
	if err != nil {
		t.Fatalf("litellm parse error: %v", err)
	}
	if got := paid[modelalias.FamilyKey("claude-opus-4.6")]; got.Input != 15 || got.Output != 75 {
		t.Fatalf("litellm claude-opus-4.6 = %+v", got)
	}
	if _, ok := free["qwen3-coder:free"]; !ok {
		t.Fatalf("litellm free model missing: %+v", free)
	}

	// CSV format
	csvBody := []byte("model,input_per_1m,output_per_1m,free\ngpt-5.6,2.5,10,false\nllama-3.3-70b,0,0,true\n")
	paid, free, err = ParseCatalog(csvBody, "csv")
	if err != nil {
		t.Fatalf("csv parse error: %v", err)
	}
	if got := paid[modelalias.FamilyKey("gpt-5.6")]; got.Input != 2.5 || got.Output != 10 {
		t.Fatalf("csv gpt-5.6 = %+v", got)
	}
	if _, ok := free[modelalias.FamilyKey("llama-3.3-70b")]; !ok {
		t.Fatalf("csv free model missing: %+v", free)
	}

	// Markdown table format
	mdBody := []byte("| Rank | Model | Input / 1M | Output / 1M | Free |\n| --- | --- | --- | --- | --- |\n| 1 | `glm-5.3` | $1.0 | $3.0 | |\n| 2 | `gemma-3-27b` | $0 | $0 | yes |\n")
	paid, free, err = ParseCatalog(mdBody, "markdown")
	if err != nil {
		t.Fatalf("markdown parse error: %v", err)
	}
	if got := paid[modelalias.FamilyKey("glm-5.3")]; got.Blended != 2 {
		t.Fatalf("markdown glm-5.3 = %+v", got)
	}
	if _, ok := free[modelalias.FamilyKey("gemma-3-27b")]; !ok {
		t.Fatalf("markdown free model missing: %+v", free)
	}

	// Plain text tier list
	txtBody := []byte("S: claude-opus-4.6, gpt-5.6\nfree: deepseek-r1:free\n")
	paid, free, err = ParseCatalog(txtBody, "text")
	if err != nil {
		t.Fatalf("text parse error: %v", err)
	}
	if _, ok := paid[modelalias.FamilyKey("claude-opus-4.6")]; !ok {
		t.Fatalf("text tier S model missing: %+v", paid)
	}
	if _, ok := free["deepseek-r1:free"]; !ok {
		t.Fatalf("text free tier model missing: %+v", free)
	}
}

func TestFormatCatalogAndFreeTierRanking(t *testing.T) {
	m := New("")
	m.prices = map[string]Entry{
		modelalias.FamilyKey("claude-opus-4.6"): {Input: 15, Output: 75, Blended: 45, Source: "models.dev", Sample: "claude-opus-4.6"},
	}
	m.free = map[string]Entry{
		modelalias.FamilyKey("gemma-3-27b"): {Free: true, Source: "openrouter", Sample: "gemma-3-27b"},
	}
	models := []string{"claude-opus-4.6", "deepseek/deepseek-r1:free", "gemma-3-27b"}
	freeWalk := m.RankTierCandidates(models, modelalias.TierFree)
	if len(freeWalk) != 2 {
		t.Fatalf("free walk = %v, want 2 free models (name-tagged + catalog $0)", freeWalk)
	}
	rows := m.PublicCatalog()
	for _, format := range []string{"json", "litellm", "openrouter", "csv", "tsv", "markdown", "text"} {
		body, _, _, err := FormatCatalog(rows, format)
		if err != nil || body == "" {
			t.Fatalf("FormatCatalog(%q) failed: err=%v body=%q", format, err, body)
		}
	}
}
