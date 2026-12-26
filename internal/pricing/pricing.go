package pricing

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math"
	"net/http"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"aisense/internal/modelalias"
)

// Manager keeps a periodically refreshed map of model family → market price
// and benchmark performance score, fetched from public catalogs (models.dev,
// OpenRouter, LiteLLM, SWE-bench, Aider Polyglot). Tier ranking reads it live,
// so "auto-best"/"auto-cheap" always reflect current performance and
// cost-effectiveness instead of a frozen list. When a family has no online
// data, the modelalias heuristic fills the gap.
type Manager struct {
	// Enabled, Interval, and Sources are read live so operators can retune the
	// refresh through settings or the config file without a restart.
	Enabled  func() bool
	Interval func() time.Duration
	Sources  func() []string

	// IgnoreCerts mirrors the model-discovery TLS setting for catalog fetches.
	IgnoreCerts func() bool
	// Debug receives refresh events; may be nil.
	Debug func(event string, fields map[string]any)
	// OnRefresh is invoked after a successful catalog refresh so dependent
	// components (such as auto-refreshing combos) can update their model lists.
	OnRefresh func()

	cachePath string
	client    *http.Client

	mu       sync.RWMutex
	prices   map[string]Entry // key: modelalias.FamilyKey
	free     map[string]Entry // key: normalized raw name or FamilyKey for $0/free models
	fetched  time.Time
	lastErr  string
	sources  []string
	loadOnce sync.Once
}

// Entry is the market price (USD per 1M tokens) and optional benchmark
// performance score (0..100) of one model family. Sample keeps one catalogued
// spelling of the family so nearest-series matching can compare real version
// numbers — the FamilyKey itself is punctuation-free ("glm-5.3" → "glm53") and
// would misread "53" as a major version.
type Entry struct {
	Input           float64 `json:"input"`
	Output          float64 `json:"output"`
	Blended         float64 `json:"blended"`
	Score           float64 `json:"score,omitempty"`
	Free            bool    `json:"free,omitempty"`
	Source          string  `json:"source"`
	BenchmarkSource string  `json:"benchmark_source,omitempty"`
	Sample          string  `json:"sample,omitempty"`
}

// Price converts the modelalias heuristic score into a plausible market price
// (USD per 1M blended tokens) so online prices and heuristic estimates share
// one ordering scale. Known-price families always come from the network.
func PseudoPrice(score float64) float64 {
	price := 0.05 * math.Pow(1.16, score)
	if price < 0.01 {
		price = 0.01
	}
	if price > 3 {
		price = 3
	}
	return price
}

// New creates a manager with a JSON cache beside the config. The cache is
// loaded lazily on first use so a missing or corrupt file never blocks start.
func New(cachePath string) *Manager {
	return &Manager{cachePath: cachePath, prices: map[string]Entry{}, free: map[string]Entry{}}
}

func (m *Manager) httpClient() *http.Client {
	if m.client != nil {
		return m.client
	}
	transport := &http.Transport{MaxIdleConns: 4}
	if m.IgnoreCerts != nil && m.IgnoreCerts() {
		transport.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	m.client = &http.Client{Timeout: 30 * time.Second, Transport: transport}
	return m.client
}

// Run refreshes when enabled and checks periodically for configuration changes.
// An installation with no enabled upstreams does not need an online catalog;
// the first refresh begins shortly after an upstream is added.
func (m *Manager) Run(ctx context.Context) {
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	var lastRefresh time.Time
	wasEnabled := false
	for {
		enabled := m.Enabled == nil || m.Enabled()
		if enabled && (!wasEnabled || time.Since(lastRefresh) >= m.currentInterval()) {
			lastRefresh = time.Now()
			m.refreshLogged(ctx)
		}
		wasEnabled = enabled
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (m *Manager) currentInterval() time.Duration {
	if m.Interval != nil {
		if d := m.Interval(); d >= time.Minute {
			return d
		}
	}
	return time.Hour
}

func (m *Manager) refreshLogged(ctx context.Context) {
	if m.Enabled != nil && !m.Enabled() {
		return
	}
	started := time.Now()
	count, sources, err := m.Refresh(ctx)
	if err != nil && count == 0 {
		m.mu.Lock()
		m.lastErr = err.Error()
		m.mu.Unlock()
		log.Printf("[aisense] tier pricing refresh failed: %v (keeping %d cached prices)", err, len(m.snapshot()))
		m.event("pricing.refresh_failed", map[string]any{"error": err.Error()})
		return
	}
	m.mu.Lock()
	m.lastErr = ""
	if err != nil {
		m.lastErr = err.Error()
	}
	m.mu.Unlock()
	log.Printf("[aisense] public tier price catalog refreshed: %d entries from %s in %s (not configured models)", count, strings.Join(sources, "+"), time.Since(started).Round(time.Millisecond))
	m.event("pricing.refreshed", map[string]any{"models": count, "sources": sources, "duration_ms": time.Since(started).Milliseconds()})
}

func (m *Manager) event(name string, fields map[string]any) {
	if m.Debug != nil {
		m.Debug(name, fields)
	}
}

type fetchResult struct {
	entries map[string]Entry
	free    map[string]Entry
	source  string
}

func (m *Manager) configuredSources() []string {
	if m.Sources != nil {
		if custom := m.Sources(); len(custom) > 0 {
			return custom
		}
	}
	return DefaultSources()
}

// Refresh fetches every configured catalog source (auto-detecting popular
// pricing/tier formats) and merges them into the cache. Earlier sources win on
// overlap; later sources fill missing families. A source that fails does not
// abort the refresh; total failure returns err.
func (m *Manager) Refresh(ctx context.Context) (int, []string, error) {
	var results []fetchResult
	var errs []string
	for _, rawURL := range m.configuredSources() {
		rawURL = strings.TrimSpace(rawURL)
		if rawURL == "" {
			continue
		}
		label := sourceLabelForURL(rawURL)
		paid, free, err := m.fetchCatalog(ctx, rawURL, label)
		if err != nil {
			errs = append(errs, label+": "+err.Error())
			continue
		}
		results = append(results, fetchResult{entries: paid, free: free, source: label})
	}
	if len(results) == 0 {
		return 0, nil, fmt.Errorf("all sources failed: %s", strings.Join(errs, "; "))
	}
	merged := map[string]Entry{}
	mergedFree := map[string]Entry{}
	var sources []string
	for _, result := range results {
		sources = append(sources, result.source)
		for key, entry := range result.entries {
			existing, exists := merged[key]
			if !exists {
				merged[key] = entry
				continue
			}
			// Merge pricing and benchmark scores across sources so a family
			// gets both its live token price and its benchmark performance score.
			if existing.Blended <= 0 && entry.Blended > 0 {
				existing.Input = entry.Input
				existing.Output = entry.Output
				existing.Blended = entry.Blended
				existing.Source = entry.Source
			}
			if existing.Score <= 0 && entry.Score > 0 {
				existing.Score = entry.Score
				existing.BenchmarkSource = entry.BenchmarkSource
			}
			if existing.Sample == "" && entry.Sample != "" {
				existing.Sample = entry.Sample
			}
			merged[key] = existing
		}
		for key, entry := range result.free {
			if _, exists := mergedFree[key]; !exists {
				mergedFree[key] = entry
			}
		}
	}
	m.mu.Lock()
	m.prices = merged
	m.free = mergedFree
	m.fetched = time.Now()
	m.sources = sources
	onRefresh := m.OnRefresh
	m.mu.Unlock()
	m.persist(merged, mergedFree)
	if onRefresh != nil {
		onRefresh()
	}
	return len(merged), sources, nil
}

func (m *Manager) fetchCatalog(ctx context.Context, rawURL, label string) (map[string]Entry, map[string]Entry, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("User-Agent", "aisense-tier-pricing/1.0")
	resp, err := m.httpClient().Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return nil, nil, err
	}
	paid, free, err := ParseCatalog(body, label)
	if err != nil {
		return nil, nil, err
	}
	if len(paid) == 0 && len(free) == 0 {
		return nil, nil, fmt.Errorf("no usable entries")
	}
	return paid, free, nil
}

// ------------------------------------------------------------------ parsing

// flexNumber accepts JSON numbers or numeric strings ("0.000003").
type flexNumber float64

func (f *flexNumber) UnmarshalJSON(data []byte) error {
	s := strings.Trim(strings.TrimSpace(string(data)), `"`)
	if s == "" || s == "null" {
		*f = 0
		return nil
	}
	value, err := strconv.ParseFloat(s, 64)
	if err != nil {
		*f = 0
		return nil
	}
	*f = flexNumber(value)
	return nil
}

func entryOf(in, out float64, source string) Entry {
	return Entry{Input: in, Output: out, Blended: (in + out) / 2, Source: source}
}

// ------------------------------------------------------------------ lookup

func (m *Manager) snapshot() map[string]Entry {
	m.loadOnce.Do(m.loadCache)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]Entry, len(m.prices))
	for key, entry := range m.prices {
		out[key] = entry
	}
	return out
}

// Lookup returns the cached online price of a model family. The exact family
// wins; otherwise the nearest version of the same vendor series is used.
func (m *Manager) Lookup(model string) (Entry, bool) {
	prices := m.snapshot()
	key := modelalias.FamilyKey(model)
	if key == "" {
		return Entry{}, false
	}
	if entry, ok := prices[key]; ok {
		return entry, true
	}
	return nearestSeries(prices, key, modelalias.BaseName(model))
}

func (m *Manager) freeSnapshot() map[string]Entry {
	m.loadOnce.Do(m.loadCache)
	m.mu.RLock()
	defer m.mu.RUnlock()
	out := make(map[string]Entry, len(m.free))
	for key, entry := range m.free {
		out[key] = entry
	}
	return out
}

// IsFree reports whether model is a free model either by explicit name marker
// (":free", "-free", ...) or by the cached public tier catalog ($0 / free).
func (m *Manager) IsFree(model string) bool {
	if modelalias.IsFreeModelName(model) {
		return true
	}
	free := m.freeSnapshot()
	if rawKey := normalizeFreeKey(model); rawKey != "" {
		if _, ok := free[rawKey]; ok {
			return true
		}
	}
	key := modelalias.FamilyKey(model)
	if key == "" {
		return false
	}
	if _, ok := free[key]; ok {
		// If a model also has a paid entry and the caller didn't pass a free
		// marker, only treat the family as free when it has no paid price.
		if _, hasPaid := m.snapshot()[key]; !hasPaid {
			return true
		}
	}
	return false
}

// PublicCatalog returns all cached public tier entries (paid + free), sorted
// best-to-worst with free models at the end.
func (m *Manager) PublicCatalog() []CatalogRow {
	paid := m.snapshot()
	free := m.freeSnapshot()
	rows := make([]CatalogRow, 0, len(paid)+len(free))
	seen := map[string]bool{}
	for key, entry := range paid {
		name := entry.Sample
		if name == "" {
			name = key
		}
		seen[key] = true
		rows = append(rows, CatalogRow{
			Family:          key,
			Model:           name,
			Input:           entry.Input,
			Output:          entry.Output,
			Blended:         entry.Blended,
			Score:           entry.Score,
			ValueScore:      costEffectivenessScore(effectiveQuality(name, entry, true), entry.Blended, false),
			Free:            false,
			Online:          true,
			Source:          entry.Source,
			BenchmarkSource: entry.BenchmarkSource,
		})
	}
	for key, entry := range free {
		name := entry.Sample
		if name == "" {
			name = key
		}
		fam := modelalias.FamilyKey(name)
		if fam == "" {
			fam = key
		}
		dedup := "free:" + normalizeFreeKey(name)
		if seen[dedup] {
			continue
		}
		seen[dedup] = true
		rows = append(rows, CatalogRow{
			Family:  fam,
			Model:   name,
			Input:   0,
			Output:  0,
			Blended: 0,
			Free:    true,
			Online:  true,
			Source:  entry.Source,
		})
	}
	sortPublicRows(rows)
	return rows
}

// RankRows returns full ranked rows (with pricing, benchmark score,
// cost-effectiveness value score, and free metadata) for a given model pool
// and tier ("auto-best", "auto-cheap", or "free").
func (m *Manager) RankRows(models []string, tier string) []CatalogRow {
	ranked := m.RankTierCandidates(models, tier)
	rows := make([]CatalogRow, 0, len(ranked))
	for i, name := range ranked {
		row := CatalogRow{
			Rank:   i + 1,
			Family: modelalias.FamilyKey(name),
			Model:  name,
			Free:   tier == modelalias.TierFree || m.IsFree(name),
		}
		entry, hasEntry := m.Lookup(name)
		if hasEntry && entry.Score > 0 {
			row.Score = entry.Score
			row.BenchmarkSource = entry.BenchmarkSource
		}
		if hasEntry && !row.Free && entry.Blended > 0 {
			row.Input = entry.Input
			row.Output = entry.Output
			row.Blended = entry.Blended
			row.Online = true
			row.Source = entry.Source
		} else if row.Free {
			row.Source = "free"
			if fEntry, ok := m.freeSnapshot()[normalizeFreeKey(name)]; ok && fEntry.Source != "" {
				row.Source = fEntry.Source
				row.Online = true
			} else if fEntry, ok := m.freeSnapshot()[row.Family]; ok && fEntry.Source != "" {
				row.Source = fEntry.Source
				row.Online = true
			}
		} else {
			p := PseudoPrice(modelalias.TierRank(name))
			row.Input = p
			row.Output = p
			row.Blended = p
			row.Source = "heuristic"
			if hasEntry && entry.Score > 0 && entry.BenchmarkSource != "" {
				row.Online = true
				row.Source = entry.BenchmarkSource
			}
		}
		q := effectiveQuality(name, entry, hasEntry)
		row.ValueScore = costEffectivenessScore(q, row.Blended, row.Free)
		rows = append(rows, row)
	}
	return rows
}

// Status reports the cache state for logs and the admin panel.
func (m *Manager) Status() (count int, fetched time.Time, sources []string, lastErr string) {
	prices := m.snapshot()
	m.mu.RLock()
	defer m.mu.RUnlock()
	return len(prices), m.fetched, append([]string(nil), m.sources...), m.lastErr
}

// FetchedAt returns when the online price catalog was last successfully
// refreshed. Callers that cache a ranking derived from the live catalog (e.g.
// tier ranking) use it, together with the config version, to know when a
// cached result is stale, without paying for a full snapshot copy.
func (m *Manager) FetchedAt() time.Time {
	m.loadOnce.Do(m.loadCache)
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.fetched
}

// seriesOf extracts the leading word run of a base name ("glm-5.3" → "glm").
func seriesOf(base string) string {
	base = strings.ToLower(strings.TrimSpace(base))
	var out strings.Builder
	for _, r := range base {
		if r >= 'a' && r <= 'z' {
			out.WriteRune(r)
			continue
		}
		break
	}
	return out.String()
}

// nearestSeries finds the online family with the same leading series and the
// closest version number, so "glm-5.4" borrows the price of "glm-5.3" when
// the exact release is not catalogued anywhere yet.
func nearestSeries(prices map[string]Entry, key, base string) (Entry, bool) {
	series := seriesOf(base)
	if series == "" || len(series) < 2 {
		return Entry{}, false
	}
	major, minor, ok := leadingVersion(base)
	best := ""
	bestDist := 1 << 30
	for candidate, entry := range prices {
		if candidate == key {
			continue
		}
		// Compare versions on the catalogued spelling, not the FamilyKey:
		// keys drop the version dot, so "glm-5.3" would read as major 53.
		name := entry.Sample
		if name == "" {
			name = candidate
		}
		if !strings.HasPrefix(strings.ToLower(name), series) {
			continue
		}
		cMajor, cMinor, cOK := leadingVersion(name)
		if !ok || !cOK {
			// No version to compare: accept only when the series is unique.
			if best == "" {
				best = candidate
			}
			continue
		}
		dist := abs(cMajor-major)*10 + abs(cMinor-minor)
		if dist < bestDist {
			bestDist, best = dist, candidate
		}
	}
	if best == "" || (ok && bestDist > 12) {
		return Entry{}, false
	}
	return prices[best], true
}

func leadingVersion(s string) (int, int, bool) {
	var major, minor int
	var has bool
	for i := 0; i < len(s); i++ {
		if s[i] >= '0' && s[i] <= '9' {
			start := i
			for i < len(s) && s[i] >= '0' && s[i] <= '9' {
				i++
			}
			major, _ = strconv.Atoi(s[start:i])
			has = true
			if i < len(s) && s[i] == '.' && i+1 < len(s) && s[i+1] >= '0' && s[i+1] <= '9' {
				major2, _ := strconv.Atoi(s[i+1 : i+2])
				minor = major2
			}
			break
		}
	}
	return major, minor, has
}

func abs(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

// ------------------------------------------------------------------ ranking

// TierCandidates returns a bounded sample of the complete tier ranking.
func (m *Manager) TierCandidates(models []string, tier string) []string {
	out := m.RankTierCandidates(models, tier)
	return out[:min(len(out), modelalias.MaxTierCandidates)]
}

// effectiveQuality returns a 0..100 performance score for a model family.
// Benchmark scores (SWE-bench / Aider Polyglot / custom benchmarks) are used
// directly when available; otherwise a smooth, strictly monotonic estimate is
// derived from live market price or heuristic TierRank.
func effectiveQuality(name string, entry Entry, hasEntry bool) float64 {
	if hasEntry && entry.Score > 0 {
		return entry.Score
	}
	price := PseudoPrice(modelalias.TierRank(name))
	if hasEntry && entry.Blended > 0 {
		price = entry.Blended
	}
	q := 35.0 + 18.0*math.Log10(math.Max(price, 0.01)+0.1)
	if q < 10 {
		return 10
	}
	if q > 82 {
		return 82
	}
	return q
}

// costEffectivenessScore computes performance per dollar for "auto-cheap".
func costEffectivenessScore(quality, blendedPrice float64, isFree bool) float64 {
	cost := blendedPrice
	if isFree || cost <= 0 {
		cost = 0.05
	}
	return quality / (cost + 0.15)
}

// RankTierCandidates ranks all selectable chat models:
// - "auto-best": highest-performing models first (benchmark score, then price/tier)
// - "auto-cheap": most cost-effective models first (performance per dollar)
// - "free": all free models (by name marker or $0 public catalog), best to worst
func (m *Manager) RankTierCandidates(models []string, tier string) []string {
	if tier == modelalias.TierFree {
		return m.rankFreeCandidates(models)
	}
	prices := m.snapshot()
	type candidate struct {
		name    string
		quality float64
		value   float64
		price   float64
		online  bool
	}
	seen := map[string]bool{}
	var entries []candidate
	for _, model := range models {
		if !modelalias.SelectableModel(model) {
			continue
		}
		name := modelalias.DisplayName(model)
		if !modelalias.SelectableModel(name) {
			continue
		}
		key := modelalias.FamilyKey(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		entry, ok := prices[key]
		if !ok {
			entry, ok = nearestSeries(prices, key, name)
		}
		isFree := m.IsFree(model)
		price := PseudoPrice(modelalias.TierRank(name))
		if ok && entry.Blended > 0 {
			price = entry.Blended
		}
		q := effectiveQuality(name, entry, ok)
		v := costEffectivenessScore(q, price, isFree)
		entries = append(entries, candidate{
			name:    name,
			quality: q,
			value:   v,
			price:   price,
			online:  ok,
		})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if tier == modelalias.TierCheap {
			if entries[i].value != entries[j].value {
				return entries[i].value > entries[j].value
			}
			if entries[i].price != entries[j].price {
				return entries[i].price < entries[j].price
			}
		} else {
			if entries[i].quality != entries[j].quality {
				return entries[i].quality > entries[j].quality
			}
			if entries[i].price != entries[j].price {
				return entries[i].price > entries[j].price
			}
		}
		if entries[i].online != entries[j].online {
			return entries[i].online
		}
		return entries[i].name < entries[j].name
	})
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.name)
	}
	return out
}

func (m *Manager) rankFreeCandidates(models []string) []string {
	prices := m.snapshot()
	type entry struct {
		name  string
		score float64
	}
	seen := map[string]bool{}
	var entries []entry
	for _, model := range models {
		if !modelalias.SelectableModel(model) {
			continue
		}
		if !m.IsFree(model) {
			continue
		}
		name := modelalias.DisplayName(model)
		if !modelalias.SelectableModel(name) {
			continue
		}
		key := modelalias.FamilyKey(name)
		if key == "" || seen[key] {
			continue
		}
		seen[key] = true
		score := PseudoPrice(modelalias.TierRank(name))
		if online, ok := prices[key]; ok && online.Blended > 0 {
			score = online.Blended
		}
		entries = append(entries, entry{name: name, score: score})
	}
	sort.SliceStable(entries, func(i, j int) bool {
		if entries[i].score != entries[j].score {
			return entries[i].score > entries[j].score
		}
		return entries[i].name < entries[j].name
	})
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.name)
	}
	return out
}

// ------------------------------------------------------------------ cache

type cacheFile struct {
	FetchedAt time.Time        `json:"fetched_at"`
	Sources   []string         `json:"sources,omitempty"`
	Prices    map[string]Entry `json:"prices"`
	Free      map[string]Entry `json:"free,omitempty"`
}

func (m *Manager) persist(prices, free map[string]Entry) {
	if m.cachePath == "" {
		return
	}
	m.mu.RLock()
	sources := append([]string(nil), m.sources...)
	m.mu.RUnlock()
	file := cacheFile{FetchedAt: time.Now(), Sources: sources, Prices: prices, Free: free}
	data, err := json.MarshalIndent(file, "", "  ")
	if err != nil {
		return
	}
	if err := os.WriteFile(m.cachePath, data, 0o600); err != nil {
		log.Printf("[aisense] tier pricing cache write failed: %v", err)
	}
}

func (m *Manager) loadCache() {
	if m.cachePath == "" {
		return
	}
	data, err := os.ReadFile(m.cachePath)
	if err != nil {
		return
	}
	var file cacheFile
	if err := json.Unmarshal(data, &file); err != nil || (len(file.Prices) == 0 && len(file.Free) == 0) {
		return
	}
	m.mu.Lock()
	if len(m.prices) == 0 && len(file.Prices) > 0 {
		m.prices = file.Prices
		m.fetched = file.FetchedAt
		if len(file.Sources) > 0 {
			m.sources = file.Sources
		}
	}
	if len(m.free) == 0 && len(file.Free) > 0 {
		m.free = file.Free
	}
	m.mu.Unlock()
}
