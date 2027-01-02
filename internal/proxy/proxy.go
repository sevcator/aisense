package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/textproto"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"aisense/internal/config"
	"aisense/internal/dubias"
	"aisense/internal/modelalias"
	"aisense/internal/pricing"
	"aisense/internal/protocol"
	"aisense/internal/routehealth"
	"aisense/internal/store"
	"aisense/internal/upstreamerror"
)

type Proxy struct {
	Cfg    *config.Manager
	Store  *store.Store
	Health *routehealth.Manager
	// Pricing feeds the built-in auto-best/auto-cheap router with live benchmarks and prices;
	// nil falls back to the offline heuristic ranking.
	Pricing *pricing.Manager
	// Dubias maps deceptive upstream models to their real underlying model names.
	Dubias *dubias.Manager
	Debug   bool
	// DebugErrors saves request inputs and outputs (and attempt diagnostics) to
	// the responses/ folder as JSON whenever an error or output anomaly occurs.
	DebugErrors bool
	// DebugLast saves the full dialogue and diagnostics to last-responses/:
	// "all" saves every exchange, "auto" saves once generation has stopped.
	DebugLast string
	mu        sync.Mutex
	rl        map[string]*window

	clientMu             sync.RWMutex
	clients              map[string]*http.Client // pooled per destination (direct / proxy URL)
	sessionRequirementMu sync.RWMutex
	sessionRequirements  map[string]sessionRequirement

	upstreamKeyMu     sync.Mutex
	upstreamKeys      map[string]*upstreamKeyPoolState
	credentialChanged chan struct{}

	// tpdReserved holds, per key ID, the estimated tokens of requests that
	// passed rateCheck's TPD admission but have not yet recorded their actual
	// usage via Store.Add. Without it, concurrent or large in-flight requests
	// all see the same not-yet-updated Store.DayTokens total and all pass the
	// check, overspending the daily budget by an unbounded multiple of it.
	// Guarded by mu, same as rl.
	tpdReserved  map[string]int64
	modelAliasMu sync.Mutex
	modelAliases map[string]routeEntry // key: upID|familyKey|thinking

	// cachedUpstreams retains successful combinations. Per-model
	// startup measurements determine which eligible endpoint is attempted first.
	cachedUpstreamMu sync.RWMutex
	cachedUpstreams  map[string]*CachedUpstreamEntry // key: typ + ":" + familyKey

	// usedModels is the set of display-normalised model names that have been
	// served successfully since process start (ephemeral — resets on restart).
	usedModels sync.Map // string → time.Time

	// visionResting holds vision fallback routes that recently failed an image
	// request (upstreamID|model → time.Time until); see visionRouteRest.
	visionResting sync.Map

	// Native reasoning is cached by exact client/history/message identity.
	reasoningMu     sync.Mutex
	reasoningCache  map[string]reasoningCacheEntry // bounded content-addressed history
	reasoningDemand map[string]time.Time

	// Models that always require reasoning_effort (effort.go).
	effortDemandMu           sync.Mutex
	effortDemand             map[string]bool
	toolsRejectedMu          sync.Mutex
	toolsRejected            map[string]bool
	tierEffortRejected       sync.Map // tierEffortRoute -> bool; scoped to the endpoint and raw model
	tierToolsRejected        sync.Map // tierEffortRoute -> bool; explicit tool-use incompatibility only
	completionTokensRequired sync.Map // tierEffortRoute -> bool; explicit max_tokens incompatibility
	implicitOutputBudgets    sync.Map // outputBudgetKey -> outputBudget; provider-quoted default limits

	// Upstreams whose configured scheme does not match their server protocol
	// get their working scheme remembered here (see schemeheal.go).
	schemeHealMu sync.Mutex
	schemeHeals  map[string]schemeHealEntry // key: upstream ID

	// rankedTierPool (tierPool scan + tierRank sort over the whole catalog) is
	// expensive and tierWalk runs on every request, tier or not, so its result
	// is cached per tier name until the config or the live price catalog moves.
	tierCacheMu sync.Mutex
	tierCache   map[string]tierCacheEntry // key: tier name
}

type tierCacheEntry struct {
	cfg     *config.Config
	priceAt time.Time // zero and ignored when Pricing is nil
	ranked  []string
}

const maxBufferedUpstreamBody = 32 << 20

// routeEntry is a sticky model→route mapping with a creation timestamp so it
// can be expired after StickyUpstreamTTLHours.
type routeEntry struct {
	route    string
	cachedAt time.Time
}

// CachedUpstreamEntry records the latest verified response for a route.
type CachedUpstreamEntry struct {
	Type           string                   `json:"type"`
	Model          string                   `json:"model"`
	UpstreamModel  string                   `json:"upstream_model,omitempty"`
	UpstreamID     string                   `json:"upstream_id"`
	KeyFingerprint string                   `json:"-"`
	CachedAt       time.Time                `json:"cached_at"`
	Identity       string                   `json:"-"`
	StartTiming    *config.RouteStartTiming `json:"start_timing,omitempty"`
}

type upstreamKeyPoolState struct {
	identity          string // exact endpoint plus authentication context
	cursor            uint64
	cooldown          map[string]time.Time
	cooldownStrikes   map[string]int
	models            map[modelCredential]time.Time
	rateLimits        map[modelCredential]rateLimitRest
	rateOverflowUntil time.Time
	activity          map[modelCredential]*credentialActivity
	retiredModels     map[string]time.Time
	targetQueues      map[string]*targetQueue
}

type modelCredential struct{ model, key string }

type window struct {
	start time.Time
	count int
}

func New(cfg *config.Manager, st *store.Store) *Proxy {
	p := &Proxy{
		Cfg:             cfg,
		Store:           st,
		Health:          routehealth.New(),
		rl:              map[string]*window{},
		clients:         map[string]*http.Client{},
		upstreamKeys:    map[string]*upstreamKeyPoolState{},
		modelAliases:    map[string]routeEntry{},
		cachedUpstreams: map[string]*CachedUpstreamEntry{},
		reasoningCache:  map[string]reasoningCacheEntry{},
		reasoningDemand: map[string]time.Time{},
		effortDemand:    map[string]bool{},
		toolsRejected:   map[string]bool{},
		schemeHeals:     map[string]schemeHealEntry{},
	}
	// Served-model history survives restarts through the persisted cached
	// routes, so the panel never falls back to an empty "no data" state.
	for _, route := range cfg.Get().CachedRoutes {
		if route.Model != "" && route.Model != "*" {
			p.usedModels.Store(route.Model, route.CachedAt)
		}
	}
	// Old cache entries have no timing and keep the configured startup cap.
	// Restore only identity- and credential-validated successful pairs.
	for _, entry := range p.successfulRouteEntries("openai", "") {
		p.restoreRouteTiming(entry)
	}
	for _, entry := range p.successfulRouteEntries("anthropic", "") {
		p.restoreRouteTiming(entry)
	}
	return p
}

func (p *Proxy) restoreRouteTiming(entry CachedUpstreamEntry) {
	if entry.StartTiming == nil {
		return
	}
	for _, up := range p.Cfg.Get().Upstreams {
		if up.ID == entry.UpstreamID {
			timing := entry.StartTiming
			model := entry.UpstreamModel
			if model == "" {
				model = entry.Model
			}
			p.Health.RestoreStartTiming(up, model, routehealth.StartTiming{Latency: time.Duration(timing.LatencyMS * float64(time.Millisecond)), Samples: timing.Samples, ObservedAt: timing.ObservedAt, RecentMax: time.Duration(timing.RecentMaxMS * float64(time.Millisecond))})
			return
		}
	}
}

type traceContext struct {
	id                  string
	started             time.Time
	attempts            int
	selected            string
	startTimeoutSeconds int
	mu                  sync.Mutex
	seenOnce            map[string]bool
}

type traceContextKey struct{}

func newTraceID() string {
	buf := make([]byte, 16)
	_, _ = rand.Read(buf)
	return hex.EncodeToString(buf)
}

func traceFrom(r *http.Request) *traceContext {
	if r == nil {
		return nil
	} // background lifecycle events have no HTTP request
	trace, _ := r.Context().Value(traceContextKey{}).(*traceContext)
	return trace
}

func (p *Proxy) traceOnce(r *http.Request, event, key string, fields map[string]any) {
	if p == nil || !p.Debug {
		return
	}
	if tc := traceFrom(r); tc != nil {
		tc.mu.Lock()
		if tc.seenOnce == nil {
			tc.seenOnce = make(map[string]bool, 8)
		}
		dedupKey := event + "\x00" + key
		if tc.seenOnce[dedupKey] {
			tc.mu.Unlock()
			return
		}
		tc.seenOnce[dedupKey] = true
		tc.mu.Unlock()
	}
	p.trace(r, event, fields)
}

func (p *Proxy) trace(r *http.Request, event string, fields map[string]any) {
	if p == nil || !p.Debug {
		return
	}
	traceID := ""
	var elapsedMS int64
	if tc := traceFrom(r); tc != nil {
		traceID = tc.id
		if !tc.started.IsZero() {
			elapsedMS = time.Since(tc.started).Milliseconds()
		}
	}
	if len(fields) == 0 {
		log.Printf("[aisense:debug] event=%s trace=%s elapsed_ms=%d", event, traceID, elapsedMS)
		return
	}
	payload, err := json.Marshal(fields)
	if err != nil {
		log.Printf("[aisense:debug] event=%s trace=%s elapsed_ms=%d fields=%v", event, traceID, elapsedMS, fields)
		return
	}
	log.Printf("[aisense:debug] event=%s trace=%s elapsed_ms=%d %s", event, traceID, elapsedMS, string(payload))
}

// ---------------------------------------------------------------------------
// error helpers

func jsonErr(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": typ},
	})
}

func anthropicErr(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"type":  "error",
		"error": map[string]any{"type": typ, "message": msg},
	})
}

func modelUnavailableMsg(model string) string {
	return "the requested model " + model + " is unavailable"
}

// attemptSummary collects why the upstreams could not serve a model. The client
// only hears "unavailable"; the reasons go to the server log and the trace.
type attemptSummary struct {
	upstreams             map[string]bool
	reasons               map[string]int
	unresponsiveEndpoints map[requestEndpoint]bool
	invalidEndpoints      map[requestEndpoint]bool
	failedCredentials     map[requestCredential]int
	familyFailures        map[requestCredential]int
	searchHistory         map[requestCredential]routeHistory
	lastResort            *searchWaitBudget
	recoveryWait          *searchWaitBudget
	exhaustedCredentials  map[requestCredential]bool
	searchedCredentials   map[requestCredential]bool
	searchAliases         map[searchAccount]string
	refusedAliases        map[requestCredential]bool
	retryAt               time.Time
	wakeups               map[<-chan struct{}]bool
	targetRequest         *targetQueueRequest
	// Only the server log reads these: who asked, when, the request's shape,
	// and who answered with which model.
	client        string
	started       time.Time
	answeredBy    string
	answeredModel string
	errorStatus   int  // the client got this upstream error, not an answer
	streamBroke   bool // the answer started but the upstream cut it off
	images        int
	bytes         int
	// A refusal that may be one upstream's own limitation waits here until
	// the other upstreams had their turn; refused leaves its sender out.
	deferred      *forwardResult
	deferredBy    string
	deferredModel string
	refused       map[string]bool
	namedBy       map[string]bool // hosts whose refusal named a field
	// tpdEstimate is this request's TPD admission reservation (see rateCheck
	// and releaseTPDReservation), computed once so the amount released
	// exactly matches what was reserved.
	tpdEstimate int64
}

func (a *attemptSummary) add(upstreamID, reason string) {
	if a == nil {
		return
	}
	if a.upstreams == nil {
		a.upstreams, a.reasons = map[string]bool{}, map[string]int{}
	}
	a.upstreams[upstreamID] = true
	a.reasons[reason]++
}

// Plain words for the categories the policy produces.
var reasonWords = map[string]string{
	"auth":       "rejected key",
	"limit":      "spent quota",
	"rate_limit": "rate limit",
	"model":      "model not served there",
	"outage":     "API base down",
	"cooling":    "still cooling down",
	"request":    "request refused",
	"transient":  "API base down",
	"quota":      "spent quota",
	"vision":     "cannot read images",
	"":           "unclassified error",
}

func (a *attemptSummary) String() string {
	if a == nil || len(a.upstreams) == 0 {
		return ""
	}
	words := make([]string, 0, len(a.reasons))
	for reason, count := range a.reasons {
		word := reasonWords[reason]
		if word == "" {
			word = reason
		}
		if count > 1 {
			word += " ×" + strconv.Itoa(count)
		}
		words = append(words, word)
	}
	sort.Strings(words)
	return " (tried " + strconv.Itoa(len(a.upstreams)) + " upstreams: " + strings.Join(words, ", ") + ")"
}

// ---------------------------------------------------------------------------
// rate limiting

func (p *Proxy) rateCheck(key *config.APIKey, tpdEstimate int64) (bool, string) {
	if key.RPM <= 0 && key.RPD <= 0 && key.TPD <= 0 {
		return true, ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := time.Now()
	for _, lim := range []struct {
		n    int
		name string
		span time.Duration
	}{
		{key.RPM, "rpm", time.Minute},
		{key.RPD, "rpd", 24 * time.Hour},
	} {
		if lim.n <= 0 {
			continue
		}
		w := p.rl[key.ID+"|"+lim.name]
		if w == nil || now.Sub(w.start) >= lim.span {
			w = &window{start: now, count: 1}
			p.rl[key.ID+"|"+lim.name] = w
		} else if w.count >= lim.n {
			return false, lim.name
		} else {
			w.count++
		}
	}
	if key.TPD > 0 {
		in, out := p.Store.DayTokens(key.ID)
		// Recorded usage lags: it only lands after the upstream responds, via
		// Store.Add. Reserve this request's estimate against the budget now,
		// so concurrent or large in-flight requests can't all see the same
		// stale total and all pass. Released by releaseTPDReservation once the
		// request completes and its actual usage (if any) has been recorded.
		if in+out+p.tpdReserved[key.ID]+tpdEstimate > int64(key.TPD) {
			return false, "tpd"
		}
		if p.tpdReserved == nil {
			p.tpdReserved = map[string]int64{}
		}
		p.tpdReserved[key.ID] += tpdEstimate
	}
	return true, ""
}

// releaseTPDReservation undoes the reservation rateCheck added for this
// request's estimate once the request has finished (and recorded any actual
// usage), so it stops counting against future admission checks.
func (p *Proxy) releaseTPDReservation(keyID string, estimate int64) {
	if estimate <= 0 {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if v := p.tpdReserved[keyID] - estimate; v > 0 {
		p.tpdReserved[keyID] = v
	} else {
		delete(p.tpdReserved, keyID)
	}
}

// estimateRequestTokens bounds how many tokens a request could plausibly
// consume, for TPD admission purposes: a rough prompt-size estimate from the
// body length plus the client's declared output cap, or a conservative
// provider-output-ceiling default (matching the assumption already made in
// output_budget.go) when none was declared.
func estimateRequestTokens(body []byte) int64 {
	output := int64(131072)
	if declared, ok := declaredMaxTokens(body); ok {
		output = declared
	}
	return int64(len(body)/4) + output
}

func declaredMaxTokens(body []byte) (int64, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return 0, false
	}
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		raw, ok := doc[field]
		if !ok {
			continue
		}
		var n int64
		if json.Unmarshal(raw, &n) == nil && n > 0 {
			return n, true
		}
	}
	return 0, false
}

func allowedModel(key *config.APIKey, model string) bool {
	// The blacklist always wins over any whitelist.
	for _, m := range key.BlockedModels {
		if m == "*" || modelalias.Matches(m, model) {
			return false
		}
	}
	if len(key.AllowedModels) == 0 {
		return true
	}
	for _, m := range key.AllowedModels {
		if m == "*" || modelalias.Matches(m, model) {
			return true
		}
	}
	return false
}

func (p *Proxy) findKey(r *http.Request) *config.APIKey {
	cred := strings.TrimSpace(strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "))
	if cred == "" {
		cred = strings.TrimSpace(r.Header.Get("x-api-key"))
	}
	if cred == "" {
		return nil
	}
	for _, k := range p.Cfg.Get().APIKeys {
		if k != nil && !k.IsManagement() && k.Key == cred {
			return k
		}
	}
	return nil
}

// ---------------------------------------------------------------------------
// routing

func (p *Proxy) eligibleCandidatesWithContext(ctx context.Context, typ, model string, preferThinking bool, boost []string) []*config.Upstream {
	if plan := automaticVariantPlanFromContext(ctx); plan != nil && plan.ownsAttempt(model) {
		return plan.eligibleUpstreams(p, model)
	}
	cfg := p.Cfg.Get()
	var out []*config.Upstream
	for _, up := range cfg.Upstreams {
		if !up.Enabled {
			continue
		}
		if _, ok := resolveUpstreamModelBoost(up, model, preferThinking, boost); ok {
			out = append(out, up)
		} else if p.Dubias != nil && len(p.Dubias.DeceptiveRawRoutes(up.ID, model)) > 0 {
			out = append(out, up)
		}
	}
	return out
}

func (p *Proxy) candidates(typ, model string, preferThinking bool, boost []string) []*config.Upstream {
	return p.candidatesWithContext(context.Background(), typ, model, preferThinking, boost)
}

func (p *Proxy) candidatesWithContext(ctx context.Context, typ, model string, preferThinking bool, boost []string) []*config.Upstream {
	cands := p.Health.Order(p.eligibleCandidatesWithContext(ctx, typ, model, preferThinking, boost), model)
	return p.preferSuccessfulRoutesWithContext(ctx, typ, model, cands, preferThinking, boost)
}

func userModelName(model string) string {
	return modelalias.BaseName(model)
}

// resolveUpstreamModel maps a requested model onto one of the upstream's
// models. Aliases are matched leniently: provider prefixes, '.' vs '-', and
// the -thinking suffix are ignored for matching. preferThinking ranks
// -thinking variants first; exact (prefix-stripped) string matches win
// within the same class. A "*" wildcard passes the request through.
func resolveUpstreamModel(up *config.Upstream, requested string, preferThinking bool) (string, bool) {
	return resolveUpstreamModelBoost(up, requested, preferThinking, nil)
}

// resolveUpstreamModelBoost additionally prefers specialized variant routes
// (e.g. -low for reasoning_effort=low, -fast in fast mode) when the upstream
// actually serves such a variant family.
func resolveUpstreamModelBoost(up *config.Upstream, requested string, preferThinking bool, boost []string) (string, bool) {
	if upstreamModelBlocked(up, requested) {
		return "", false
	}
	if candidates := modelalias.CandidatesBoost(up.Models, up.ModelAliases, requested, preferThinking, boost); len(candidates) > 0 {
		return candidates[0], true
	}
	return "", false
}

// displayModelName renders a model for user-facing listings: provider prefix
// stripped, -thinking collapsed into the base name, and single-digit
// hyphen-separated version segments turned into dots (claude-opus-4-6 ->
// claude-opus-4.6).
func displayModelName(m string) string {
	return modelalias.DisplayName(m)
}

func upstreamModelBlocked(up *config.Upstream, requested string) bool {
	for _, blocked := range up.BlockedModels {
		if blocked == "*" || modelalias.Matches(blocked, requested) {
			return true
		}
	}
	return !up.AllowedByWhitelist(requested)
}

// Resolve across the complete enabled catalog, before health/policy filtering:
// a blocked exact route must not cause substitution onto a different family.
func (p *Proxy) fuzzyRoutingModel(typ, requested string) (string, bool) {
	var names []string
	for _, up := range p.Cfg.Get().Upstreams {
		if !up.Enabled {
			continue
		}
		var explicit []string
		for _, model := range up.Models {
			if strings.TrimSpace(model) == "*" || modelalias.IsJunkName(model) {
				continue
			}
			explicit = append(explicit, model)
		}
		if len(explicit) == 0 {
			continue
		}
		if len(modelalias.Candidates(explicit, up.ModelAliases, requested, false)) > 0 {
			return "", false
		}
		for _, model := range explicit {
			if routes := up.ModelAliases[model]; len(routes) > 0 {
				names = append(names, routes...)
			} else {
				names = append(names, model)
			}
		}
	}
	return modelalias.FuzzyMatchAtPercent(names, requested, p.Cfg.Get().Models.EffectiveTextMatchPercentage())
}

// Fuzzy routing only uses advertised raw routes, never synthesized thinking or
// effort variants, and never lets a wildcard evade the selected target policy.
func fuzzyModelRoutes(up *config.Upstream, key *config.APIKey, requested, target string) []string {
	return fuzzyModelRoutesAtPercent(up, key, requested, target, modelalias.DefaultTextMatchPercentage)
}

func fuzzyModelRoutesAtPercent(up *config.Upstream, key *config.APIKey, requested, target string, percent int) []string {
	if !allowedModel(key, requested) || !allowedModel(key, target) ||
		upstreamModelBlocked(up, requested) || upstreamModelBlocked(up, target) {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, model := range up.Models {
		routes := up.ModelAliases[model]
		if len(routes) == 0 {
			routes = []string{model}
		}
		for _, raw := range routes {
			if !modelalias.Matches(raw, target) || seen[raw] || upstreamModelBlocked(up, model) ||
				upstreamModelBlocked(up, raw) || !allowedModel(key, model) || !allowedModel(key, raw) {
				continue
			}
			if _, ok := modelalias.FuzzyMatchAtPercent([]string{raw}, requested, percent); ok {
				out = append(out, raw)
				seen[raw] = true
				if len(out) == modelalias.MaxCandidates {
					return out
				}
			}
		}
	}
	return out
}

func (p *Proxy) writeModelsList(w http.ResponseWriter, typ string, key *config.APIKey) {
	type modelItem struct {
		ID      string `json:"id"`
		Object  string `json:"object"`
		Created int64  `json:"created"`
		OwnedBy string `json:"owned_by"`
	}
	var names []string
	for _, up := range p.Cfg.Get().Upstreams {
		if !up.ModelsVisible() {
			continue
		}
		for _, raw := range up.VisibleModelNames() {
			if p.Dubias != nil {
				if real, deceptive := p.Dubias.RealModelName(up.ID, raw); deceptive {
					if modelalias.SelectableModel(real) && allowedModel(key, real) {
						names = append(names, real)
					}
					continue
				}
			}
			model := displayModelName(raw)
			if model == "" || model == "*" || !modelalias.SelectableModel(model) || !modelalias.SelectableModel(raw) || !allowedModel(key, model) {
				continue
			}
			names = append(names, raw)
		}
	}
	options := p.Cfg.Get().Models.VariantOptions()
	items := []modelItem{}
	for _, model := range modelalias.PresentationNames(names, options) {
		items = append(items, modelItem{ID: model, Object: "model", Created: 0, OwnedBy: "aisense"})
	}
	for _, combo := range p.comboNamesFor(key) {
		items = append(items, modelItem{ID: combo, Object: "model", Created: 0, OwnedBy: "aisense"})
	}
	for _, tier := range []string{modelalias.TierBest, modelalias.TierCheap, modelalias.TierFree} {
		if walk := p.tierWalk(tier, key); len(walk) > 0 {
			items = append(items, modelItem{ID: tier, Object: "model", Created: 0, OwnedBy: "aisense"})
		}
	}
	sort.Slice(items, func(i, j int) bool { return items[i].ID < items[j].ID })
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": items})
}

func isModelsListPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	return path == "/models" || path == "/v1/models" || path == "/model" || path == "/v1/model"
}

func modelIDFromRetrievePath(path string) (string, bool) {
	path = strings.TrimSuffix(path, "/")
	for _, prefix := range []string{"/v1/models/", "/models/", "/v1/model/", "/model/"} {
		if strings.HasPrefix(path, prefix) && len(path) > len(prefix) {
			return userModelName(path[len(prefix):]), true
		}
	}
	return "", false
}

func isModelEndpointPath(path string) bool {
	path = strings.TrimSuffix(path, "/")
	return path == "/model" || path == "/v1/model" || strings.HasPrefix(path, "/model/") || strings.HasPrefix(path, "/v1/model/")
}

// comboNamesFor lists the combos this API key may use: either the key allows
// the combo name itself, or it allows at least one model the combo stands for.
func (p *Proxy) comboNamesFor(key *config.APIKey) []string {
	cfg := p.Cfg.Get()
	out := []string{}
	for _, name := range cfg.ComboNames() {
		if allowedModel(key, name) || anyAllowedModel(key, cfg.ComboModels(name)) {
			out = append(out, name)
		}
	}
	return out
}

func anyAllowedModel(key *config.APIKey, models []string) bool {
	for _, model := range models {
		if allowedModel(key, model) {
			return true
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// built-in auto-model tiers ("auto-best" / "auto-cheap" / "free")

// tierPool collects every selectable model the enabled catalog currently
// advertises: the raw routes tiers are ranked and later resolved against.
func (p *Proxy) tierPool() []string {
	var pool []string
	cfg := p.Cfg.Get()
	for _, up := range cfg.Upstreams {
		pool = append(pool, cfg.Models.TierModelNames(up)...)
	}
	return pool
}

// freeTierPool collects every selectable visible model (including ":free" /
// "-free" alias spellings) eligible for the built-in "free" tier.
func (p *Proxy) freeTierPool() []string {
	var pool []string
	cfg := p.Cfg.Get()
	for _, up := range cfg.Upstreams {
		pool = append(pool, cfg.Models.FreeTierModelNames(up)...)
	}
	return pool
}

// tierRank orders a model pool for a tier: by the live online price catalog
// when the pricing manager is wired, otherwise by the offline heuristic.
func (p *Proxy) tierRank(pool []string, tier string) []string {
	if p.Pricing != nil {
		return p.Pricing.RankTierCandidates(pool, tier)
	}
	return modelalias.RankTierCandidates(pool, tier)
}

// tierWalk expands a built-in tier name into the ordered list of models to
// try, keeping only models this API key may use. It returns nil for every
// name that is not a tier.
func (p *Proxy) tierWalk(model string, key *config.APIKey) []string {
	tier, ok := modelalias.TierName(model)
	if !ok {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, name := range p.rankedTierPool(tier) {
		if seen[name] || !allowedModel(key, name) {
			continue
		}
		seen[name] = true
		out = append(out, name)
	}
	return out
}

// rankedTierPool returns the catalog-wide ranked candidate list for tier:
// every enabled upstream's eligible models (tierPool/freeTierPool), ordered
// by tierRank. Every request through the main handler calls tierWalk once —
// even for a specific, non-tier model, just to size a fallback check — so
// this full catalog scan plus sort is cached per tier name until either the
// config changes (new *config.Config, compared by pointer identity) or, when
// an online price manager is wired, its catalog is refreshed; the cache never
// grows past the handful of built-in tier names. The per-key allow filter in
// tierWalk still runs on every call: it is cheap and the result differs by key.
func (p *Proxy) rankedTierPool(tier string) []string {
	cfg := p.Cfg.Get()
	var priceAt time.Time
	if p.Pricing != nil {
		priceAt = p.Pricing.FetchedAt()
	}
	p.tierCacheMu.Lock()
	if entry, ok := p.tierCache[tier]; ok && entry.cfg == cfg && entry.priceAt.Equal(priceAt) {
		p.tierCacheMu.Unlock()
		return entry.ranked
	}
	p.tierCacheMu.Unlock()

	pool := p.tierPool()
	if tier == modelalias.TierFree {
		pool = p.freeTierPool()
	}
	ranked := p.tierRank(pool, tier)

	p.tierCacheMu.Lock()
	if p.tierCache == nil {
		p.tierCache = map[string]tierCacheEntry{}
	}
	p.tierCache[tier] = tierCacheEntry{cfg: cfg, priceAt: priceAt, ranked: ranked}
	p.tierCacheMu.Unlock()
	return ranked
}

func (p *Proxy) writeModelObject(w http.ResponseWriter, key *config.APIKey, model string) bool {
	if model == "" || modelalias.IsMetaName(model) || modelalias.IsJunkName(model) {
		return false
	}
	if tier, ok := modelalias.TierName(model); ok {
		if walk := p.tierWalk(tier, key); len(walk) > 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": tier, "object": "model", "created": 0, "owned_by": "aisense"})
			return true
		}
		return false
	}
	for _, combo := range p.comboNamesFor(key) {
		if strings.EqualFold(combo, model) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": combo, "object": "model", "created": 0, "owned_by": "aisense"})
			return true
		}
	}
	if !allowedModel(key, model) {
		return false
	}
	cfg := p.Cfg.Get()
	for _, up := range cfg.Upstreams {
		if p.Dubias != nil && up.ModelsVisible() && len(p.Dubias.DeceptiveRawRoutes(up.ID, model)) > 0 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"id": model, "object": "model", "created": 0, "owned_by": "aisense"})
			return true
		}
		if cfg.Models.AutomaticVariants && up.ModelsVisible() {
			for _, raw := range up.Models {
				if (modelalias.Matches(raw, model) || modelalias.SameVariantRoot(raw, model)) && !upstreamModelBlocked(up, raw) {
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(map[string]any{"id": model, "object": "model", "created": 0, "owned_by": "aisense"})
					return true
				}
			}
			continue
		}
		if !up.ModelVisible(model) {
			continue
		}
		for _, raw := range up.Models {
			if modelalias.Matches(raw, model) && !upstreamModelBlocked(up, model) {
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"id": model, "object": "model", "created": 0, "owned_by": "aisense"})
				return true
			}
		}
	}
	return false
}

func (p *Proxy) stickyTTL() time.Duration {
	h := p.Cfg.Get().Routing.StickyUpstreamTTLHours
	if h <= 0 {
		h = 24
	}
	return time.Duration(h) * time.Hour
}

// routeStateKey identifies a sticky model→route mapping. The boost class is
// part of the key so a route remembered for reasoning_effort=low never leaks
// into an effort=high request.
func routeStateKey(upID, requested string, preferThinking bool, boost []string) string {
	return upID + "|" + modelalias.FamilyKey(requested) + "|" + strconv.FormatBool(preferThinking) + "|" + strings.Join(boost, ",")
}

func (p *Proxy) modelRouteCandidates(up *config.Upstream, requested string, preferThinking bool, boost []string) []string {
	candidates := modelalias.CandidatesBoost(up.Models, up.ModelAliases, requested, preferThinking, boost)
	if len(candidates) < 2 {
		return candidates
	}
	stateKey := routeStateKey(up.ID, requested, preferThinking, boost)
	p.modelAliasMu.Lock()
	entry := p.modelAliases[stateKey]
	// Expire sticky entry if TTL has passed.
	if entry.route != "" && time.Since(entry.cachedAt) > p.stickyTTL() {
		delete(p.modelAliases, stateKey)
		entry = routeEntry{}
	}
	p.modelAliasMu.Unlock()
	if entry.route == "" || candidates[0] == entry.route {
		return candidates
	}
	for i, candidate := range candidates[1:] {
		if candidate == entry.route {
			copy(candidates[1:i+2], candidates[0:i+1])
			candidates[0] = entry.route
			break
		}
	}
	return candidates
}

func (p *Proxy) rememberModelRoute(up *config.Upstream, requested string, preferThinking bool, boost []string, raw string) {
	if raw == "" {
		return
	}
	stateKey := routeStateKey(up.ID, requested, preferThinking, boost)
	p.modelAliasMu.Lock()
	if p.modelAliases == nil {
		p.modelAliases = map[string]routeEntry{}
	}
	p.modelAliases[stateKey] = routeEntry{route: raw, cachedAt: time.Now()}
	p.modelAliasMu.Unlock()
}

// forgetModelRoute clears the sticky route remembered by rememberModelRoute for
// every thinking/variant class. Called when all model aliases for an upstream
// are exhausted so the next request does not lead with the broken route.
func (p *Proxy) forgetModelRoute(up *config.Upstream, requested string) {
	prefix := up.ID + "|" + modelalias.FamilyKey(requested) + "|"
	p.modelAliasMu.Lock()
	for key := range p.modelAliases {
		if strings.HasPrefix(key, prefix) {
			delete(p.modelAliases, key)
		}
	}
	p.modelAliasMu.Unlock()
}

func upstreamCacheKey(typ, model string) string {
	return typ + ":" + modelalias.FamilyKey(model)
}

func (p *Proxy) getCachedUpstream(typ, model string) *config.Upstream {
	key := upstreamCacheKey(typ, model)

	p.cachedUpstreamMu.RLock()
	entry := p.cachedUpstreams[key]
	p.cachedUpstreamMu.RUnlock()

	if entry == nil {
		return nil
	}

	cfg := p.Cfg.Get()
	for _, up := range cfg.Upstreams {
		if up.ID == entry.UpstreamID && up.Enabled {
			return up
		}
	}
	return nil
}

func (p *Proxy) setCachedUpstream(typ, model string, up *config.Upstream, usedKey string, rawModels ...string) {
	if up == nil {
		return
	}
	displayName := displayModelName(model)
	if displayName == "" || displayName == "*" {
		displayName = userModelName(model)
	}
	entry := &CachedUpstreamEntry{
		Type:           typ,
		Model:          displayName,
		UpstreamID:     up.ID,
		KeyFingerprint: config.KeyFingerprint(usedKey),
		CachedAt:       time.Now(),
		Identity:       up.RoutingIdentity(),
	}
	if len(rawModels) > 0 {
		entry.UpstreamModel = rawModels[0]
	}
	if p.Health != nil {
		timingModel := model
		if entry.UpstreamModel != "" {
			timingModel = entry.UpstreamModel
		}
		if timing := p.Health.StartTiming(up, timingModel); timing.Samples > 0 {
			entry.StartTiming = &config.RouteStartTiming{LatencyMS: float64(timing.Latency) / float64(time.Millisecond), Samples: timing.Samples, ObservedAt: timing.ObservedAt, RecentMaxMS: float64(timing.RecentMax) / float64(time.Millisecond)}
		}
	}
	cacheKey := upstreamCacheKey(typ, model)
	p.cachedUpstreamMu.Lock()
	if p.cachedUpstreams == nil {
		p.cachedUpstreams = map[string]*CachedUpstreamEntry{}
	}
	prev := p.cachedUpstreams[cacheKey]
	p.cachedUpstreams[cacheKey] = entry
	p.cachedUpstreamMu.Unlock()
	// Every successful response reaches here, so persisting on every call would
	// force a config save (disk read + write under the global config lock) at
	// the rate of ordinary proxy traffic. The in-memory cache above, used for
	// routing, is still refreshed every time; the on-disk copy — used only to
	// restore routing hints across a restart — is debounced to this interval
	// while the route itself (upstream/credential/raw-model) stays the same.
	if prev != nil && prev.UpstreamID == entry.UpstreamID && prev.KeyFingerprint == entry.KeyFingerprint && prev.UpstreamModel == entry.UpstreamModel && entry.CachedAt.Sub(prev.CachedAt) < cacheRoutePersistInterval {
		return
	}
	if err := p.Cfg.RecordCachedModelRoute(up, typ, displayName, entry.UpstreamModel, entry.KeyFingerprint, entry.StartTiming); err != nil {
		log.Printf("[aisense] could not save cached route: %v", err)
	}
}

// cacheRoutePersistInterval bounds how often setCachedUpstream persists a
// repeated route hit to disk; see the comment at its call site.
const cacheRoutePersistInterval = 5 * time.Minute

// recordUsedModel records a successfully-served model name in the in-process
// used-models set (Feature 1).
func (p *Proxy) recordUsedModel(model string) {
	displayName := displayModelName(model)
	if displayName == "" || displayName == "*" {
		displayName = userModelName(model)
	}
	if displayName == "" || displayName == "*" {
		return
	}
	p.usedModels.LoadOrStore(displayName, time.Now())
}

// UsedModels returns the display-normalised names of models that have been
// served at least once since process start, sorted alphabetically.
func (p *Proxy) UsedModels() []string {
	var out []string
	p.usedModels.Range(func(k, _ any) bool {
		for _, up := range p.Cfg.Get().Upstreams {
			if up.ModelVisible(k.(string)) {
				out = append(out, k.(string))
				break
			}
		}
		return true
	})
	sort.Strings(out)
	return out
}

// CachedUpstreams presents verified routes that are currently usable. Historical
// success evidence is retained independently for routing and never expires.
func (p *Proxy) CachedUpstreams() []CachedUpstreamEntry {
	cfg := p.Cfg.Get()
	owners := make(map[string]*config.Upstream, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		if up != nil && up.Enabled {
			owners[up.ID] = up
		}
	}
	entries := map[string]CachedUpstreamEntry{}
	add := func(entry CachedUpstreamEntry) {
		up := owners[entry.UpstreamID]
		if up == nil || entry.Identity != "" && entry.Identity != up.RoutingIdentity() || !up.ModelVisible(entry.Model) || !cachedCredentialPresent(up, entry.KeyFingerprint) || !p.cachedEntryAvailable(up, entry) {
			return
		}
		key := (config.CachedRoute{Type: entry.Type, Model: entry.Model, UpstreamModel: entry.UpstreamModel, UpstreamID: entry.UpstreamID, KeyFingerprint: entry.KeyFingerprint}).CacheKey()
		if old, ok := entries[key]; !ok || entry.CachedAt.After(old.CachedAt) {
			entries[key] = entry
		}
	}
	for _, saved := range cfg.CachedRoutes {
		add(CachedUpstreamEntry{Type: saved.Type, Model: saved.Model, UpstreamModel: saved.UpstreamModel, UpstreamID: saved.UpstreamID, KeyFingerprint: saved.KeyFingerprint, CachedAt: saved.CachedAt, Identity: saved.Identity, StartTiming: saved.StartTiming})
	}
	p.cachedUpstreamMu.Lock()
	defer p.cachedUpstreamMu.Unlock()
	for k, e := range p.cachedUpstreams {
		if up := owners[e.UpstreamID]; up == nil || e.Identity != "" && e.Identity != up.RoutingIdentity() {
			delete(p.cachedUpstreams, k)
			continue
		}
		add(*e)
	}
	out := make([]CachedUpstreamEntry, 0, len(entries))
	for _, entry := range entries {
		out = append(out, entry)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Model != out[j].Model {
			return out[i].Model < out[j].Model
		}
		return out[i].UpstreamID < out[j].UpstreamID
	})
	return out
}

func (p *Proxy) combinedModelRoutes(up *config.Upstream, requested string, boost []string) []string {
	out := make([]string, 0, modelalias.MaxCandidates)
	seen := map[string]bool{}
	if modelalias.IsThinking(requested) {
		for _, route := range modelalias.ListingNames(up.Models, up.ModelAliases) {
			if strings.EqualFold(userModelName(route), userModelName(requested)) && !seen[route] {
				seen[route] = true
				out = append(out, route)
			}
		}
	}
	for _, route := range modelalias.BoostedVariantCandidates(up.Models, up.ModelAliases, requested, false, boost) {
		if !upstreamModelBlocked(up, route) && !seen[route] {
			seen[route] = true
			out = append(out, route)
		}
	}
	if route := p.rememberedModelRoute(up, requested, boost); route != "" {
		if !seen[route] {
			seen[route] = true
			out = append(out, route)
		}
	}
	forced := modelalias.ForcedCandidates(requested)
	for _, route := range forced {
		if !seen[route] && len(out) < modelalias.MaxCandidates {
			seen[route] = true
			out = append(out, route)
		}
	}
	passes := []bool{false}
	if len(forced) > 0 || modelalias.SupportsThinking(up.Models, up.ModelAliases, requested) {
		passes = []bool{true, false}
	}
	for _, preferThinking := range passes {
		for _, route := range p.modelRouteCandidates(up, requested, preferThinking, boost) {
			if !seen[route] && len(out) < modelalias.MaxCandidates {
				seen[route] = true
				out = append(out, route)
			}
		}
	}
	return out
}

func (p *Proxy) rememberedModelRoute(up *config.Upstream, requested string, boost []string) string {
	valid := map[string]bool{}
	for _, route := range modelalias.ForcedCandidates(requested) {
		valid[route] = true
	}
	for _, preferThinking := range []bool{true, false} {
		for _, route := range modelalias.CandidatesBoost(up.Models, up.ModelAliases, requested, preferThinking, boost) {
			valid[route] = true
		}
	}
	p.modelAliasMu.Lock()
	remembered := ""
	for _, preferThinking := range []bool{true, false} {
		key := routeStateKey(up.ID, requested, preferThinking, boost)
		entry := p.modelAliases[key]
		if entry.route == "" || !valid[entry.route] {
			delete(p.modelAliases, key)
			continue
		}
		if time.Since(entry.cachedAt) > p.stickyTTL() {
			delete(p.modelAliases, key)
			continue
		}
		remembered = entry.route
		break
	}
	p.modelAliasMu.Unlock()
	if remembered != "" {
		return p.fastestEquivalentModelRoute(up, requested, remembered, valid)
	}
	var newest config.CachedRoute
	for _, route := range p.Cfg.Get().CachedRoutes {
		if route.UpstreamID != up.ID || route.Identity != up.RoutingIdentity() || modelalias.FamilyKey(route.Model) != modelalias.FamilyKey(requested) || !valid[route.UpstreamModel] || !cachedCredentialPresent(up, route.KeyFingerprint) {
			continue
		}
		if route.CachedAt.After(newest.CachedAt) && p.cachedEntryReady(up, CachedUpstreamEntry{Model: route.Model, UpstreamModel: route.UpstreamModel, KeyFingerprint: route.KeyFingerprint}) {
			newest = route
		}
	}
	return p.fastestEquivalentModelRoute(up, requested, newest.UpstreamModel, valid)
}

func retryAfterCooldown(header http.Header) time.Duration {
	const maximum = 24 * time.Hour
	duration := 10 * time.Second
	value := strings.TrimSpace(header.Get("Retry-After"))
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil && seconds >= 0 {
		// Clamp before multiplying to prevent duration overflow.
		if seconds >= int64(maximum/time.Second) {
			return maximum
		}
		duration = time.Duration(seconds) * time.Second
	} else if when, err := http.ParseTime(value); err == nil && when.After(time.Now()) {
		duration = min(time.Until(when), maximum)
	}
	return duration
}

// upstreamURL maps the client path onto the upstream base URL.
// If baseURL already ends with the remainder (OmniRoute-style full endpoint
// URLs like https://api.deepseek.com/responses), use it verbatim.
func upstreamURL(base, prefix, clientPath string) string {
	return protocol.Endpoint(config.NormalizeBaseURL(base), strings.TrimPrefix(strings.TrimPrefix(clientPath, prefix), "/"))
}

// ---------------------------------------------------------------------------
// forwarding

type forwardResult struct {
	startGuard *responseStartGuard // useful output latency, excluding Tor queueing
	// Original provider evidence is distinct from a translated client error.
	// Nil leaves native responses unchanged; local failures never populate it.
	upstreamEvidence *upstreamEvidence
	localFailure     bool // validation/conversion output is not upstream evidence
	// protocolUnsupported marks a local failure that is specific to this
	// upstream (the resolver could not confirm any compatible endpoint for the
	// operation). Unlike client-request-shape failures, it can be resolved by
	// trying the next eligible upstream.
	protocolUnsupported bool
	cooling             bool
	streamFailed        bool
	status              int
	header              http.Header
	body                []byte
	committed           bool   // true when the response was already streamed to the client
	usedKey             string // the upstream credential this result was fetched with
	// visionRejected marks an upstream that refused the request because it
	// cannot read its images. That says nothing about the key or the endpoint,
	// so no policy decision is recorded for it.
	visionRejected bool
	// invalidAnswer is a web frontend masquerading as an API response. Its
	// earlier success-cache entry must be removed, unlike temporary rate limits.
	invalidAnswer   bool
	credentialIssue credentialIssue
	// notice is a provider notice that came as the model's answer (canned.go).
	notice string
}

func hasLogicalErrorEnvelope(body []byte) bool {
	return upstreamerror.HasErrorEnvelope(body)
}

func logicalErrorStatus(body []byte) int {
	if missingProviderSession(http.StatusBadRequest, body) {
		return http.StatusBadRequest
	}
	lower := upstreamerror.ErrorText(body)
	if modelalias.RetryableError(http.StatusBadRequest, lower) {
		return http.StatusNotFound
	}
	for _, marker := range []string{"rate limit", "too many requests"} {
		if strings.Contains(lower, marker) {
			return http.StatusTooManyRequests
		}
	}
	for _, marker := range []string{"unauthorized", "authentication", "invalid api key", "invalid_api_key", "your key is invalid", "need to sign in", "not signed in"} {
		if strings.Contains(lower, marker) {
			return http.StatusUnauthorized
		}
	}
	for _, marker := range []string{"unavailable", "inactive", "overloaded", "overload", "temporarily unavailable"} {
		if strings.Contains(lower, marker) {
			return http.StatusServiceUnavailable
		}
	}
	return http.StatusBadGateway
}

func readFirstSSEFrame(reader *bufio.Reader, limit int) ([]byte, error) {
	var first bytes.Buffer
	for first.Len() < limit {
		line, err := reader.ReadSlice('\n')
		remaining := limit - first.Len()
		if len(line) > remaining {
			first.Write(line[:remaining])
			return first.Bytes(), errStreamOpeningTooLarge
		}
		first.Write(line)
		if err != bufio.ErrBufferFull && len(bytes.TrimSpace(line)) == 0 && bytes.Contains(first.Bytes(), []byte("data:")) {
			return first.Bytes(), err
		}
		if err == bufio.ErrBufferFull {
			continue
		}
		if err != nil {
			return first.Bytes(), err
		}
	}
	return first.Bytes(), errStreamOpeningTooLarge
}

func appendBufferedUpstreamBody(first []byte, rest io.Reader) ([]byte, error) {
	if len(first) > maxBufferedUpstreamBody {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", maxBufferedUpstreamBody)
	}
	remaining := maxBufferedUpstreamBody - len(first)
	tail, err := io.ReadAll(io.LimitReader(rest, int64(remaining)+1))
	if err != nil {
		return nil, err
	}
	if len(tail) > remaining {
		return nil, fmt.Errorf("upstream response exceeds %d bytes", maxBufferedUpstreamBody)
	}
	return append(first, tail...), nil
}

type responseStartGuard struct {
	mu       sync.Mutex
	stopped  bool
	timer    *time.Timer
	cancel   context.CancelFunc
	timedOut atomic.Bool
	limit    time.Duration
	sentAt   time.Time
	answerAt time.Time
	actionAt time.Time
	onAnswer func(time.Duration)
	onAccept func(time.Duration)
	onSend   func()
	accepted bool
	onAction func(time.Duration, time.Duration)
}

// A valid response can arrive within one clock tick on a fast local relay.
// Keep it measurable instead of treating a zero duration as missing output.
func responseElapsed(sent, arrived time.Time) time.Duration {
	return max(time.Nanosecond, arrived.Sub(sent))
}

func (g *responseStartGuard) actionStarted() {
	g.mu.Lock()
	if !g.actionAt.IsZero() || g.sentAt.IsZero() {
		g.mu.Unlock()
		return
	}
	g.actionAt = time.Now()
	action := responseElapsed(g.sentAt, g.actionAt)
	reasoning := time.Duration(0)
	if !g.answerAt.IsZero() {
		reasoning = g.actionAt.Sub(g.answerAt)
	}
	callback := g.onAction
	g.mu.Unlock()
	if callback != nil {
		callback(action, reasoning)
	}
}

func (g *responseStartGuard) performance() (time.Duration, time.Duration) {
	if g == nil {
		return 0, 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sentAt.IsZero() || g.answerAt.IsZero() {
		return 0, 0
	}
	start := responseElapsed(g.sentAt, g.answerAt)
	if g.actionAt.IsZero() {
		return start, 0
	}
	return start, max(start, responseElapsed(g.sentAt, g.actionAt))
}

func (g *responseStartGuard) answered() {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return
	}
	g.answerAt = time.Now()
	g.stopped = true
	if g.timer != nil {
		g.timer.Stop()
	}
	latency, callback := responseElapsed(g.sentAt, g.answerAt), g.onAnswer
	g.mu.Unlock()
	if callback != nil {
		callback(latency)
	}
}

func (g *responseStartGuard) latency() time.Duration {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.sentAt.IsZero() || g.answerAt.IsZero() {
		return 0
	}
	return responseElapsed(g.sentAt, g.answerAt)
}

// accept trains timing only after the opening response passed validation.
func (g *responseStartGuard) accept() {
	if g == nil {
		return
	}
	g.mu.Lock()
	if g.accepted || g.sentAt.IsZero() || g.answerAt.IsZero() {
		g.mu.Unlock()
		return
	}
	g.accepted = true
	latency, callback := responseElapsed(g.sentAt, g.answerAt), g.onAccept
	g.mu.Unlock()
	if callback != nil {
		callback(latency)
	}
}

func (g *responseStartGuard) err() error {
	g.mu.Lock()
	limit := g.limit
	g.mu.Unlock()
	if limit > 0 && limit < time.Second {
		return fmt.Errorf("%w after %s", errResponseStartTimeout, limit.Round(time.Millisecond))
	}
	return fmt.Errorf("%w after %s", errResponseStartTimeout, limit.Round(time.Second))
}

func (g *responseStartGuard) started() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stopped = true
	if g.timer != nil {
		g.timer.Stop()
	}
}

func (g *responseStartGuard) arm(limit time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped {
		return
	}
	g.limit = limit
	g.sentAt = time.Now()
	if g.onSend != nil {
		g.onSend()
	}
	if g.timer != nil {
		g.timer.Stop()
	}
	g.timer = time.AfterFunc(limit, g.timeout)
}

func (g *responseStartGuard) timeout() {
	g.mu.Lock()
	if g.stopped {
		g.mu.Unlock()
		return
	}
	g.stopped = true
	g.timedOut.Store(true)
	g.mu.Unlock()
	g.cancel()
}

type guardedResponseBody struct {
	io.ReadCloser
	guard          *responseStartGuard
	progress       *streamProgress
	actionProgress *streamProgress
	onProgress     func()
	success        bool
	hasBody        bool
	history        *responseHistoryAttempt
	idle           *streamIdleGuard
	idleProgress   *streamProgress
	streamDone     bool
}

func (b *guardedResponseBody) Read(p []byte) (int, error) {
	if b.streamDone {
		return 0, io.EOF
	}
	n, err := b.ReadCloser.Read(p)
	if b.idle != nil && b.idle.timedOut.Load() {
		return 0, errStreamIdleTimeout
	}
	// Headers came in time but the first byte of the answer did not: report the
	// timeout, not the cancellation it caused.
	if b.guard.timedOut.Load() {
		return 0, b.guard.err()
	}
	if n > 0 && b.success {
		if b.history != nil {
			b.history.writer.Write(p[:n])
		}
		if b.idleProgress != nil {
			before := b.idleProgress.activity
			if progressErr := b.idleProgress.feed(p[:n]); progressErr != nil {
				return 0, progressErr
			}
			if b.idleProgress.activity > before {
				b.idle.progress()
			}
			b.streamDone = b.idleProgress.complete
		}
		b.hasBody = true
		if b.progress == nil {
			// Buffered responses become usable when their complete body arrives.
		} else if progressErr := b.progress.feed(p[:n]); progressErr != nil {
			b.guard.started()
			return 0, progressErr
		} else if b.progress.answer {
			b.guard.answered()
			if b.onProgress != nil {
				b.onProgress()
			}
		}
		if b.progress == nil {
		} else if b.actionProgress != nil {
			if actionErr := b.actionProgress.feed(p[:n]); actionErr == nil && b.actionProgress.answer {
				b.guard.actionStarted()
			}
		}
	}
	if err == io.EOF && b.success && b.progress == nil && b.hasBody {
		b.guard.answered()
		b.guard.actionStarted()
	}
	if err != nil || !b.success {
		b.guard.started()
		b.idle.close()
	}
	return n, err
}

func responseGuard(resp *http.Response) *responseStartGuard {
	if body, ok := resp.Body.(*guardedResponseBody); ok {
		return body.guard
	}
	return nil
}

func (b *guardedResponseBody) Close() error {
	b.idle.close()
	b.guard.started()
	b.guard.cancel()
	return b.ReadCloser.Close()
}

// responseStartSeconds is how long an attempt may take to start answering. The
// clock runs from the first byte sent and covers uploading the body and the
// provider reading it, so a large request (a long agent history, screenshots)
// gets one more second per 64 KiB, up to the configured maximum.
func responseStartSeconds(base int, contentLength int64) int {
	if base < 1 {
		base = 20
	}
	seconds := base
	if contentLength > 0 {
		seconds += int(contentLength / (64 << 10))
	}
	if seconds > 120 {
		seconds = 120
	}
	if seconds < base {
		seconds = base
	}
	return seconds
}

// errResponseStartTimeout marks an upstream that did not start answering in
// time. With a huge prompt that says more about the prompt than the endpoint.
var errResponseStartTimeout = errors.New("response start timeout")

// largeRequestBytes is where a request is big enough (a long agent history,
// screenshots) that a slow start is no evidence against the endpoint.
var largeRequestBytes = 64 << 10

func (p *Proxy) responseStartTimeout(req *http.Request) (time.Duration, error) {
	timeout := p.adaptiveStartTimeout(req, req.ContentLength)
	// A vision fallback must start answering within the request's fallback
	// budget; once it has started, the answer is never cut.
	if deadline, ok := req.Context().Value(responseStartDeadlineKey{}).(time.Time); ok {
		if left := max(time.Until(deadline), visionAttemptFloor); left < timeout {
			timeout = left
		}
	}
	if deadline, ok := tierDeadline(req); ok {
		left := time.Until(deadline)
		if left <= 0 {
			return 0, errResponseStartTimeout
		}
		timeout = min(timeout, left)
	}
	if deadline, ok := upstreamStartDeadline(req); ok {
		left := time.Until(deadline)
		if left <= 0 {
			return 0, errResponseStartTimeout
		}
		timeout = min(timeout, left)
	}
	if deadline, ok := req.Context().Value(requestStartDeadlineKey{}).(time.Time); ok && exactRequestedModel(req) == "" && p.hasMultipleEnabledUpstreams() {
		left := time.Until(deadline)
		if left >= 20*time.Second && timeout >= left {
			// Reserve failover headroom so a single silent/hung upstream cannot
			// consume 100% of the whole-request startup budget and race
			// errRequestStartTimeout ahead of errResponseStartTimeout (which
			// would starve fallback routes and skip key-timeout penalties).
			timeout = min(timeout, (left*2)/3)
		}
	}
	return timeout, nil
}

func (p *Proxy) hasMultipleEnabledUpstreams() bool {
	if p == nil || p.Cfg == nil {
		return false
	}
	enabled := 0
	for _, up := range p.Cfg.Get().Upstreams {
		if up != nil && up.Enabled {
			enabled++
			if enabled >= 2 {
				return true
			}
		}
	}
	return false
}

type responseStartGuardKey struct{}

func (p *Proxy) doWithResponseStartTimeout(req *http.Request, useProxy bool) (*http.Response, error) {
	timeout, err := p.responseStartTimeout(req)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(req.Context())
	guard := &responseStartGuard{cancel: cancel, limit: timeout}
	if route, ok := req.Context().Value(startRouteKey{}).(startRoute); ok && route.up != nil && route.model != "" {
		observation := responseObservation(req)
		guard.onSend = observation.sent
		guard.onAccept = func(latency time.Duration) {
			p.acceptKeyResponse(observation, latency)
			if p.Health != nil && p.currentUpstream(route.up) != nil {
				p.Health.RecordLatency(route.up, route.model, latency)
			}
		}
		guard.onAnswer = func(latency time.Duration) {
			p.trace(req, "upstream.answer_start", map[string]any{"upstream_id": route.up.ID, "model": route.model, "start_latency_ms": latency.Milliseconds(), "start_budget_ms": timeout.Milliseconds()})
		}
		guard.onAction = func(latency, reasoning time.Duration) {
			p.trace(req, "upstream.action_start", map[string]any{"upstream_id": route.up.ID, "model": route.model, "action_start_latency_ms": latency.Milliseconds(), "reasoning_wait_ms": reasoning.Milliseconds()})
		}
	}
	req = req.WithContext(context.WithValue(ctx, responseStartGuardKey{}, guard))
	client := p.httpClientFor(req.Context(), useProxy)
	guard.arm(timeout)
	resp, err := p.providerHTTPDo(client, req)
	if err != nil {
		guard.started()
		cancel()
		if guard.timedOut.Load() {
			return nil, guard.err()
		}
		return nil, err
	}
	history := responseHistoryOf(req.Context())
	history.begin(resp)
	body := &guardedResponseBody{ReadCloser: resp.Body, guard: guard, success: resp.StatusCode >= 200 && resp.StatusCode < 300, history: history}
	if strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream") && (resp.Header.Get("Content-Encoding") == "" || strings.EqualFold(resp.Header.Get("Content-Encoding"), "identity")) {
		body.progress = &streamProgress{}
		body.actionProgress = &streamProgress{actionOnly: true}
		seconds := p.Cfg.Get().Routing.StreamIdleTimeoutSeconds
		if seconds <= 0 {
			seconds = 60
		}
		body.idle = &streamIdleGuard{limit: time.Duration(seconds) * time.Second, cancel: cancel}
		body.idleProgress = &streamProgress{continuous: true}
		if req.Context().Value(parallelVisitKey{}) != nil {
			route, _ := req.Context().Value(startRouteKey{}).(startRoute)
			visit, _ := req.Context().Value(credentialVisitKey{}).(providerVisit)
			body.progress.models = []string{route.model, visit.model}
			body.progress.strictModel = exactRequestedModel(req) != ""
			if progress, ok := req.Context().Value(parallelProgressKey{}).(*parallelProgress); ok {
				body.onProgress = progress.ready
			}
		}
	}
	resp.Body = body
	return resp, nil
}

var hopHeaders = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "TE": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true, "Host": true,
}

// forwardOnce sends one request. Non-stream responses are fully buffered and
// NOT written to the client (caller decides after failover logic). Streams
// commit to w immediately once data starts flowing.
// The request and response pass through byte-for-byte: every header the
// client sent is forwarded (minus hop-by-hop), the body is untouched, and the
// response body+headers go back verbatim (DisableCompression keeps
// Content-Encoding intact). Only the credential header is swapped per
// upstream auth mode.
// buildUpstreamRequest assembles the outgoing request for one attempt. When
// sanitize is non-nil (Antigravity-backed route), client-identifying headers
// are scrubbed and a neutral official User-Agent is set instead; credential
// headers stay under the control of the per-upstream auth mode below.
func (p *Proxy) buildUpstreamRequest(up *config.Upstream, typ string, r *http.Request, body []byte, url, upstreamKey string, sanitize *antigravity) (*http.Request, error) {
	if openCodeEndpoint(url) || p.providerSessionRequired(up) {
		prepared, err := withProviderSession(r, body, requestSessionScope(r))
		if err != nil {
			return nil, err
		}
		r = prepared
	}
	r = withStartRoute(r, up, modelFromBody(body))
	req, err := http.NewRequestWithContext(r.Context(), r.Method, url, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	// full header passthrough (minus hop-by-hop)
	for k, vs := range r.Header {
		if hopHeaders[textproto.CanonicalMIMEHeaderKey(k)] || strings.EqualFold(k, "X-Aisense-Routing") || strings.EqualFold(k, "X-Aisense-Session") {
			continue
		}
		for _, v := range vs {
			req.Header.Add(k, v)
		}
	}
	if sanitize != nil {
		scrubClientHeaders(req.Header)
		req.Header.Set("User-Agent", officialUserAgent)
	}
	if openCodeEndpoint(req.URL.String()) || p.providerSessionRequired(up) {
		req, err = openCodeHeaders(req, body)
		if err != nil {
			return nil, err
		}
	} else if ua := req.Header.Get("User-Agent"); ua == "" || isGenericScriptUserAgent(ua) {
		// Retain the existing SDK default for other upstreams and replace
		// generic script User-Agents (e.g. Python-urllib, curl, Go-http-client)
		// that Cloudflare-fronted upstreams reject with Error 1010.
		req.Header.Set("User-Agent", "OpenAI/Python 1.99.0")
	}
	if req.Header.Get("Accept") == "" {
		req.Header.Set("Accept", "application/json")
	}
	// aisense reads every answer it may act on — error bodies, usage, reasoning,
	// the conversation log — so it asks for plain bytes. Passing the client's
	// "gzip" on made DashScope answer a compressed 400 that no rule could read.
	req.Header.Set("Accept-Encoding", "identity")
	// credential handling per auth mode
	switch authMode(up) {
	case "passthrough":
		// keep client headers exactly as received
	case "none":
		req.Header.Del("Authorization")
		req.Header.Del("x-api-key")
	case "oauth":
		tok, err := p.oauthBearer(r.Context(), up)
		if err != nil {
			return nil, fmt.Errorf("oauth: %w", err)
		}
		req.Header.Del("Authorization")
		req.Header.Del("x-api-key")
		if typ == "anthropic" {
			req.Header.Set("x-api-key", tok)
		} else {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
	default: // "swap"
		if upstreamKey != "" {
			req.Header.Del("Authorization")
			req.Header.Del("x-api-key")
			if typ == "anthropic" {
				req.Header.Set("x-api-key", upstreamKey)
			} else {
				req.Header.Set("Authorization", "Bearer "+upstreamKey)
			}
		}
		// Cookie/web providers use explicit passthrough authentication.
	}
	if typ == "anthropic" && req.Header.Get("Anthropic-Version") == "" {
		req.Header.Set("Anthropic-Version", "2023-06-01")
	}
	req.Header.Del("Content-Length")
	return req, nil
}

// forwardNative sends one request over the client's native wire format.
// Responses pass through byte-for-byte, except on Antigravity-backed routes
// (san non-nil) where tool names are restored in buffered bodies and SSE
// frames are piped through a line-buffered remapper before reaching the
// client. Non-stream responses are fully buffered and NOT written to the
// client (caller decides after failover logic). Streams commit to w
// immediately once data starts flowing.
func (p *Proxy) forwardNative(up *config.Upstream, typ, prefix string, r *http.Request, body []byte, capture *bytes.Buffer, w http.ResponseWriter, upstreamKey string, san *antigravity) (*forwardResult, error) {
	body = p.prepareImplicitOutputBudget(up, typ, body, upstreamKey)
	body = p.prepareCompletionTokens(up, typ, body)
	url := upstreamURL(up.BaseURL, prefix, r.URL.Path)
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}
	doOnce := func(u string) (*http.Response, error) {
		req, err := p.buildUpstreamRequest(up, typ, r, body, u, upstreamKey, san)
		if err != nil {
			return nil, err
		}
		return p.doWithResponseStartTimeout(req, up.UseProxy)
	}
	resp, err := doOnce(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	streaming := isStreaming(body)
	op := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, prefix), "/")
	fr := &forwardResult{status: resp.StatusCode, header: resp.Header.Clone(), startGuard: responseGuard(resp)}

	if !streaming {
		fr.body, err = io.ReadAll(io.LimitReader(resp.Body, maxBufferedUpstreamBody+1))
		if err == nil && len(fr.body) > maxBufferedUpstreamBody {
			return nil, fmt.Errorf("upstream response exceeds %d bytes", maxBufferedUpstreamBody)
		}
		resp.Body.Close()
		fr.decode()
		if san != nil {
			fr.body = san.restoreResponse(fr.body)
		}
		success := fr.status >= 200 && fr.status < 300
		notice, canned := "", false
		if success {
			notice, canned = cannedReply(resp.Header.Get("Content-Type"), fr.body, len(body))
		}
		switch {
		case success && hasLogicalErrorEnvelope(fr.body):
			fr.status = logicalErrorStatus(fr.body)
		case canned:
			fr = cannedFailure(fr.header, notice, typ)
		default:
			if invalid := invalidSuccessfulAnswer(fr, typ); invalid != nil {
				fr, success = invalid, false
			}
			if success {
				fitAnswer(op, false, fr)
			}
		}
		fr = p.autofixHTTPS(up, prefix, r, body, fr, doOnce)
		if capture != nil {
			capture.Write(fr.body)
		}
		return fr, err
	}

	// Streaming requests sometimes receive a normal JSON response. Buffer it
	// completely so a top-level error envelope cannot masquerade as HTTP 200,
	// and send a real answer on as the stream the client asked for.
	contentType := strings.ToLower(resp.Header.Get("Content-Type"))
	if fr.status < 300 && !strings.Contains(contentType, "text/event-stream") {
		fr.body, err = io.ReadAll(io.LimitReader(resp.Body, maxBufferedUpstreamBody+1))
		if err == nil && len(fr.body) > maxBufferedUpstreamBody {
			return nil, fmt.Errorf("upstream response exceeds %d bytes", maxBufferedUpstreamBody)
		}
		fr.decode()
		if san != nil {
			fr.body = san.restoreResponse(fr.body)
		}
		if hasLogicalErrorEnvelope(fr.body) {
			fr.status = logicalErrorStatus(fr.body)
		} else if notice, ok := cannedReply(contentType, fr.body, len(body)); ok {
			fr = cannedFailure(fr.header, notice, typ)
		} else {
			if invalid := invalidSuccessfulAnswer(fr, typ); invalid != nil {
				fr = invalid
			}
			if fr.status >= 200 && fr.status < 300 {
				fitAnswer(op, true, fr)
			}
		}
		if capture != nil {
			capture.Write(fr.body)
		}
		return fr, err
	}

	// For SSE, hold the opening of an answer back until it shows real content
	// (streamhold.go), then buffer the first complete data frame before
	// committing. Error events, notices and empty streams can then use the
	// normal alias and upstream failover path.
	var source io.Reader = resp.Body
	if fr.status < 300 {
		held, complete, rest, holdErr := holdStream(r.Context(), resp.Body)
		if holdErr != nil {
			return nil, holdErr
		}
		source = rest
		if complete {
			if hasLogicalErrorEnvelope(held) {
				fr.body = held
				fr.status = logicalErrorStatus(held)
				if capture != nil {
					capture.Write(fr.body)
				}
				return fr, nil
			}
			if notice, ok := cannedReply("text/event-stream", held, len(body)); ok {
				return cannedFailure(fr.header, notice, typ), nil
			}
			if invalid := invalidSuccessfulAnswer(&forwardResult{status: fr.status, header: fr.header, body: held}, typ); invalid != nil {
				return invalid, nil
			}
			if streamWithoutAnswer(held) {
				return nil, errEmptyStream
			}
		}
		if reason := invalidCompletionAnswer(fr.header.Get("Content-Type"), held); reason != "" {
			return invalidAnswerResult(fr.header, reason, typ), nil
		}
	}
	reader := bufio.NewReader(source)
	first, readErr := readFirstSSEFrame(reader, 64<<10)
	if fr.status >= 300 {
		fr.body, err = appendBufferedUpstreamBody(first, reader)
		if err != nil {
			return nil, err
		}
		fr.decode()
		fr = p.autofixHTTPS(up, prefix, r, body, fr, doOnce)
		if capture != nil {
			capture.Write(fr.body)
		}
		return fr, nil
	}
	if hasLogicalErrorEnvelope(first) {
		fr.body, err = appendBufferedUpstreamBody(first, reader)
		if err != nil {
			return nil, err
		}
		fr.status = logicalErrorStatus(fr.body)
		if capture != nil {
			capture.Write(fr.body)
		}
		return fr, nil
	}
	if readErr != nil {
		if readErr == io.EOF {
			return nil, fmt.Errorf("upstream stream ended before its first frame")
		}
		return nil, readErr
	}
	if reason := invalidCompletionAnswer(fr.header.Get("Content-Type"), first); reason != "" {
		return invalidAnswerResult(fr.header, reason, typ), nil
	}
	capturedWire := streamCaptureOf(w)
	streamCompleted := func() bool {
		return capturedWire != nil && streamTerminalReportOf(capturedWire.captured()).complete
	}
	// Commit once. Every incomplete exit must bypass success revalidation;
	// cancellation may happen even when the last buffered read reports EOF,
	// except when the client closed the connection AFTER already receiving the
	// complete terminal SSE frame (e.g. OpenAI Python SDK closing on [DONE]).
	fr.startGuard.accept()
	fr.committed = true
	defer func() {
		if r.Context().Err() != nil && !streamCompleted() {
			fr.streamFailed = true
		}
	}()
	copyHeader(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	fl := w.(http.Flusher)
	// Antigravity-backed routes: SSE is remapped through a line-buffered,
	// JSON-aware transformer (neutral tool names back to client names) while
	// keeping the existing flush/backpressure/cancellation behavior.
	rem := newSSERemapper(san)
	writeStream := func(b []byte) bool {
		if r.Context().Err() != nil {
			fr.streamFailed = true
			return false
		}
		if len(b) == 0 {
			return true
		}
		if capture != nil && capture.Len() < 2<<20 {
			capture.Write(b)
		}
		n, werr := w.Write(b)
		if werr == nil && n != len(b) {
			werr = io.ErrShortWrite
		}
		if werr != nil {
			fr.streamFailed = true
			p.trace(r, "client.write_error", map[string]any{"error": werr.Error()})
			return false
		}
		fl.Flush()
		return true
	}
	emit := func(raw []byte) bool { return writeStream(rem.transform(raw)) }
	flushTail := func() {
		if !fr.streamFailed {
			writeStream(rem.finish())
		}
	}
	if len(first) > 0 {
		if !emit(first) {
			fr.startGuard.accept()
			fr.committed = true
			return fr, nil
		}
	}
	// A stream that ends without its protocol terminator (socket closed,
	// read timed out, error event) is a cut, not a completion. Once the
	// client already received model output, try one continuation on the same
	// upstream/model, then close with a synthesized terminator so the client
	// records a finished reply instead of waiting on a half-open stream
	// (stream_resume.go).
	//
	// A deliberate local cancellation (server shutdown, parallel loser) is
	// not a cut: it closes the connection as it always did.
	finishBroken := func() bool {
		if capturedWire == nil || fl == nil {
			return false
		}
		if r.Context().Err() != nil {
			return false
		}
		captured := capturedWire.captured()
		if len(bytes.TrimSpace(captured)) == 0 {
			return false
		}
		if streamTerminalReportOf(captured).complete {
			return false
		}
		proto := wireProtocolFromFormat(typ)
		if !streamWireConsistent(captured, proto) {
			return false
		}
		return p.resumeOrTerminate(w, fl, r.Context(), up, typ, prefix, r, body, captured, proto, upstreamKey)
	}
	if readErr != nil {
		if readErr != io.EOF {
			fr.streamFailed = true
			p.trace(r, "upstream.read_error", map[string]any{"error": readErr.Error()})
			flushTail()
			// A read failure mid-stream is a cut: resume or close cleanly.
			finishBroken()
			fr.startGuard.accept()
			fr.committed = true
			return fr, errStreamBroken
		}
		flushTail()
		finishBroken()
		fr.startGuard.accept()
		fr.committed = true
		return fr, nil
	}
	isSSE := strings.Contains(strings.ToLower(fr.header.Get("Content-Type")), "text/event-stream") &&
		(fr.header.Get("Content-Encoding") == "" || strings.EqualFold(fr.header.Get("Content-Encoding"), "identity"))
	if isSSE {
		sseReader := newSSEFrameReader(reader)
		continueOnLength := !requestExplicitSmallMaxTokens(body) && streamResumeAllowed(r.Context())
		truncatedLength := false
		for {
			frame, rerr := sseReader.next()
			if len(frame) > 0 {
				if frameIsStreamError(frame) {
					// Never forward a mid-stream error event to a client that
					// already has partial output; seamlessly resume instead,
					// while still marking fr.streamFailed so the faulty
					// upstream is penalized for subsequent requests.
					fr.streamFailed = true
					p.trace(r, "upstream.stream_error_frame", map[string]any{"upstream_id": up.ID})
					flushTail()
					finishBroken()
					fr.startGuard.accept()
					fr.committed = true
					return fr, errStreamBroken
				}
				if continueOnLength && frameIsLengthFinish(frame) {
					truncatedLength = true
					if stripped, ok := stripLengthFinishFromFrame(frame); ok {
						if !emit(stripped) {
							break
						}
					}
					if rerr != nil {
						flushTail()
						finishBroken()
						break
					}
					continue
				}
				if truncatedLength && streamTerminalReportOf(frame).complete {
					// Suppress [DONE] after premature finish_reason="length"
					// and seamlessly continue the response via finishBroken().
					p.trace(r, "upstream.length_truncation_resume", map[string]any{"upstream_id": up.ID})
					flushTail()
					finishBroken()
					break
				}
				if !emit(frame) {
					break
				}
				tapLiveStreamFrame(frame)
			}
			if rerr != nil {
				if rerr != io.EOF {
					if r.Context().Err() != nil && streamCompleted() {
						break
					}
					fr.streamFailed = true
					p.trace(r, "upstream.read_error", map[string]any{"error": rerr.Error()})
					flushTail()
					finishBroken()
					fr.startGuard.accept()
					fr.committed = true
					return fr, errStreamBroken
				}
				flushTail()
				finishBroken()
				break
			}
		}
		fr.startGuard.accept()
		fr.committed = true
		return fr, nil
	}
	buf := make([]byte, 32<<10)
	for {
		n, rerr := reader.Read(buf)
		if n > 0 {
			if !emit(buf[:n]) {
				break
			}
		}
		if rerr != nil {
			if rerr != io.EOF {
				if r.Context().Err() != nil && streamCompleted() {
					break
				}
				fr.streamFailed = true
				p.trace(r, "upstream.read_error", map[string]any{"error": rerr.Error()})
				flushTail()
				finishBroken()
				fr.startGuard.accept()
				fr.committed = true
				return fr, errStreamBroken
			}
			flushTail()
			finishBroken()
			break
		}
	}
	fr.startGuard.accept()
	fr.committed = true
	return fr, nil
}

func (p *Proxy) upstreamKeyOrder(up *config.Upstream, model string, targets ...*targetQueueRequest) []string {
	keys := config.NormalizeAPIKeys(up.APIKeys)
	if authMode(up) != "swap" {
		keys = []string{""}
	}
	usable := make([]string, 0, len(keys))
	for _, key := range keys {
		if p.keyReady(up, key, model, targets...) {
			usable = append(usable, key)
		}
	}
	if len(usable) == 0 {
		return nil
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if !p.keyPoolSnapshotCurrent(up) {
		return nil
	}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		state = &upstreamKeyPoolState{identity: keyPoolIdentity(up), cooldown: map[string]time.Time{}}
		p.upstreamKeys[up.ID] = state
	}
	offset := int(state.cursor % uint64(len(usable)))
	state.cursor++
	return append(usable[offset:], usable[:offset]...)
}

func (p *Proxy) markUpstreamKeyFailure(up *config.Upstream, key string, status int, header http.Header) {
	duration := 5 * time.Minute
	if status == http.StatusTooManyRequests {
		duration = retryAfterCooldown(header)
	} else if status == http.StatusPaymentRequired && header.Get("Retry-After") != "" {
		duration = max(duration, retryAfterCooldown(header))
	}
	p.upstreamKeyMu.Lock()
	defer p.upstreamKeyMu.Unlock()
	if !p.keyPoolSnapshotCurrent(up) {
		return
	}
	state := p.upstreamKeys[up.ID]
	if state == nil || state.identity != keyPoolIdentity(up) {
		state = &upstreamKeyPoolState{identity: keyPoolIdentity(up), cooldown: map[string]time.Time{}}
		p.upstreamKeys[up.ID] = state
	}
	if status != http.StatusTooManyRequests {
		if state.cooldownStrikes == nil {
			state.cooldownStrikes = map[string]int{}
		}
		strikes := state.cooldownStrikes[key]
		duration = max(duration, min(time.Hour, (5*time.Minute)<<min(strikes, 4)))
		state.cooldownStrikes[key] = min(strikes+1, 4)
	}
	until := time.Now().Add(duration)
	if until.After(state.cooldown[key]) {
		state.cooldown[key] = until
	}
}

// forwardOnce tries ready credentials within one provider startup allowance,
// including account-specific catalog failures and transient provider errors.
func (p *Proxy) forwardOnce(up *config.Upstream, typ, prefix string, r *http.Request, body []byte, capture *bytes.Buffer, w http.ResponseWriter) (*forwardResult, error) {
	model := modelFromBody(body)
	if model == "" {
		model = r.URL.Query().Get("model")
	}
	r = p.withUpstreamStartBudget(withStartRoute(r, up, model), len(body))
	up = p.currentUpstream(up)
	if up == nil {
		return credentialsUnavailable(typ), nil
	}
	keys := p.upstreamKeyOrder(up, model, requestTargetQueue(r))
	keys = p.filterVisitCredentials(r, up, model, keys)
	keys = p.preferSuccessfulCredential(typ, model, up, keys)
	keys = requestAttempts(r).orderCredentials(up, model, keys)
	if visit, ok := r.Context().Value(credentialVisitKey{}).(providerVisit); ok && visit.pass != nil && len(keys) > 1 {
		keys = keys[:1]
	}
	if len(keys) == 0 {
		p.waitForCredentialRelease(up, model, requestAttempts(r))
		return credentialsUnavailable(typ), nil
	}
	var last *forwardResult
	for i, key := range keys {
		if err := r.Context().Err(); err != nil {
			return nil, err
		}
		if tierExpired(r) || upstreamStartExpired(r) {
			break
		}
		attempt := p.currentUpstream(up)
		if attempt == nil {
			break
		}
		if !p.keyReady(attempt, key, model, requestTargetQueue(r)) {
			p.waitForCredentialRelease(attempt, model, requestAttempts(r))
			continue
		}
		fr, err := p.forwardCredential(attempt, typ, prefix, r, body, capture, w, model, key)
		if err != nil {
			if last != nil && errors.Is(err, errResponseStartTimeout) && upstreamStartExpired(r) {
				requestAttempts(r).markEndpointUnresponsive(attempt)
				return last, nil
			}
			if r.Context().Err() == nil && (fr == nil || !fr.committed) && i < len(keys)-1 && !upstreamStartExpired(r) && !tierExpired(r) {
				if capture != nil {
					capture.Reset()
				}
				continue
			}
			return fr, err
		}
		if fr.cooling {
			continue
		}
		last = fr
		if fr.localFailure || fr.committed || fr.status >= 200 && fr.status < 300 || fr.visionRejected || retiredModel(fr) {
			return fr, nil
		}
		if modelAccessDenied(fr) || nameRefused(fr) || modelDown(fr) || credentialFailure(fr) || transientUpstreamFailure(fr) {
			if i < len(keys)-1 {
				if capture != nil {
					capture.Reset()
				}
				continue
			}
		}
		return fr, nil
	}
	if last == nil {
		last = credentialsUnavailable(typ)
	}
	return last, nil
}

// autofixHTTPS retries a failed attempt over https when the upstream says
// plain HTTP was sent to an HTTPS port, and persists the fixed base_url
// (with the merge/delete https-twin logic). The marker is proof the port
// speaks TLS, so the URL is fixed even when the retry fails (e.g. cert not
// ignored yet) — the original response still goes to the client.
func (p *Proxy) autofixHTTPS(up *config.Upstream, prefix string, r *http.Request, body []byte, fr *forwardResult, doOnce func(string) (*http.Response, error)) *forwardResult {
	if fr.status < 400 || !p.Cfg.Get().ModelDiscovery.AutoFixProblems ||
		!strings.HasPrefix(strings.ToLower(up.BaseURL), "http://") ||
		!config.IsPlainHTTPOnHTTPS(string(fr.body)) {
		return fr
	}
	if r.Context().Err() != nil {
		return fr
	}
	httpsBase := config.HTTPSBaseFor(up.BaseURL)
	if httpsBase == "" {
		return fr
	}
	httpsURL := upstreamURL(httpsBase, prefix, r.URL.Path)
	if r.URL.RawQuery != "" {
		httpsURL += "?" + r.URL.RawQuery
	}
	resp2, err := doOnce(httpsURL)
	if err != nil {
		p.trace(r, "upstream.error", map[string]any{"upstream_id": up.ID, "error": err.Error()})
		p.persistHTTPSFix(up.ID, httpsBase)
		log.Printf("[aisense] upstream %s auto-fixed http -> https (%s); retry failed: %v", up.ID, httpsBase, err)
		return fr
	}
	defer resp2.Body.Close()
	b2, _ := io.ReadAll(io.LimitReader(resp2.Body, maxBufferedUpstreamBody+1))
	if resp2.StatusCode >= 300 && config.IsPlainHTTPOnHTTPS(string(b2)) {
		return fr // https side also reports the marker — leave the URL as is
	}
	p.persistHTTPSFix(up.ID, httpsBase)
	log.Printf("[aisense] upstream %s auto-fixed http -> https (%s)", up.ID, httpsBase)
	fr.status = resp2.StatusCode
	fr.header = resp2.Header.Clone()
	fr.body = b2
	return fr
}

// persistHTTPSFix rewrites the upstream base_url to https, merging with an
// existing https twin (missing keys copied; identical keys drop the http
// upstream).
func (p *Proxy) persistHTTPSFix(upID, fixedBase string) {
	_ = p.Cfg.Update(func(c *config.Config) error {
		for _, u := range c.Upstreams {
			if u.ID == upID {
				u.BaseURL = fixedBase
				c.Upstreams, _, _ = config.MergeProtocolWinner(c.Upstreams, u)
				return nil
			}
		}
		return nil
	})
}

func authMode(up *config.Upstream) string {
	if up.AuthMode != "" {
		return up.AuthMode
	}
	return "swap"
}

func copyHeader(dst, src http.Header) {
	for k, vs := range src {
		if (strings.EqualFold(k, "X-Aisense-Routing") || strings.EqualFold(k, "X-Aisense-Requested-Model")) && dst.Get(k) != "" {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

func (p *Proxy) prefixFor(typ string) string {
	cfg := p.Cfg.Get()
	if typ == "anthropic" {
		if cfg.Server.Anthropic.Path != "" {
			return cfg.Server.Anthropic.Path
		}
		return "/v1"
	}
	if cfg.Server.OpenAI.Path != "" {
		return cfg.Server.OpenAI.Path
	}
	return "/v1"
}

func isStreaming(body []byte) bool {
	var probe map[string]any
	if err := json.Unmarshal(body, &probe); err != nil {
		return false
	}
	if v, ok := probe["stream"].(bool); ok && v {
		return true
	}
	return false
}

// ---------------------------------------------------------------------------
// usage extraction

type usageData struct {
	In  int64
	Out int64
}

func extractUsage(typ string, buf []byte) usageData {
	var u usageData
	// 1) whole buffer is valid JSON (non-stream)
	if len(buf) > 0 && buf[0] == '{' {
		u2 := parseUsageJSON(typ, buf)
		if u2.In > 0 || u2.Out > 0 {
			return u2
		}
	}
	// 2) SSE: scan "data: {...}" lines, keep the last with usage
	lines := bytes.Split(buf, []byte("\n"))
	for _, ln := range lines {
		ln = bytes.TrimSpace(ln)
		if !bytes.HasPrefix(ln, []byte("data:")) {
			continue
		}
		payload := bytes.TrimSpace(bytes.TrimPrefix(ln, []byte("data:")))
		if len(payload) == 0 || payload[0] == '[' {
			continue
		}
		if u2 := parseUsageJSON(typ, payload); u2.In > 0 || u2.Out > 0 {
			if u2.In > 0 {
				u.In = u2.In
			}
			if u2.Out > 0 {
				u.Out = u2.Out
			}
		}
	}
	return u
}

func parseUsageJSON(typ string, b []byte) usageData {
	var u usageData
	switch typ {
	case "anthropic":
		var envelope struct {
			Message json.RawMessage `json:"message"`
		}
		if json.Unmarshal(b, &envelope) == nil && len(envelope.Message) > 0 {
			return parseUsageJSON(typ, envelope.Message)
		}
		var m struct {
			Usage struct {
				InputTokens   int64 `json:"input_tokens"`
				OutputTokens  int64 `json:"output_tokens"`
				CacheRead     int64 `json:"cache_read_input_tokens"`
				CacheCreation int64 `json:"cache_creation_input_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(b, &m) == nil {
			u.In, u.Out = m.Usage.InputTokens+m.Usage.CacheRead+m.Usage.CacheCreation, m.Usage.OutputTokens
		}
	default:
		var m struct {
			Usage struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
				InputTokens      int64 `json:"input_tokens"`
				OutputTokens     int64 `json:"output_tokens"`
			} `json:"usage"`
		}
		if json.Unmarshal(b, &m) == nil {
			u.In = m.Usage.PromptTokens
			u.Out = m.Usage.CompletionTokens
			if u.In == 0 {
				u.In = m.Usage.InputTokens
			}
			if u.Out == 0 {
				u.Out = m.Usage.OutputTokens
			}
		}
	}
	return u
}

func modelFromBody(body []byte) string {
	var m struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &m)
	return m.Model
}

// effortFromBody extracts the client-requested reasoning effort. It
// understands the OpenAI chat/completions field (reasoning_effort), the
// responses API object (reasoning.effort), a generic top-level "effort", and
// Anthropic-style output_config.effort. Values like "none"/"default"/"auto"
// mean no preference.
func effortFromBody(body []byte) string {
	var m struct {
		ReasoningEffort any `json:"reasoning_effort"`
		Reasoning       any `json:"reasoning"`
		Effort          any `json:"effort"`
		OutputConfig    any `json:"output_config"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	effortString := func(v any) string {
		s, _ := v.(string)
		return s
	}
	normalize := func(s string) string {
		s = strings.ToLower(strings.TrimSpace(s))
		switch s {
		case "", "none", "off", "disable", "disabled", "default", "auto", "null":
			return ""
		}
		if len(s) > 16 {
			return ""
		}
		return s
	}
	if e := normalize(effortString(m.ReasoningEffort)); e != "" {
		return e
	}
	if r, ok := m.Reasoning.(map[string]any); ok {
		if e := normalize(effortString(r["effort"])); e != "" {
			return e
		}
	}
	if e := normalize(effortString(m.Effort)); e != "" {
		return e
	}
	if oc, ok := m.OutputConfig.(map[string]any); ok {
		if e := normalize(effortString(oc["effort"])); e != "" {
			return e
		}
	}
	return ""
}

func rewriteModelInBody(body []byte, upstreamModel string) []byte {
	if upstreamModel == "" {
		return body
	}
	var rawDoc map[string]json.RawMessage
	if json.Unmarshal(body, &rawDoc) != nil {
		return body
	}
	var cur string
	if json.Unmarshal(rawDoc["model"], &cur) != nil || cur == "" || cur == upstreamModel {
		return body
	}
	encoded, err := json.Marshal(upstreamModel)
	if err != nil {
		return body
	}
	rawDoc["model"] = encoded
	next, ok := marshalJSON(rawDoc)
	if !ok {
		return body
	}
	return next
}

// ---------------------------------------------------------------------------
// entry points

func (p *Proxy) ServeOpenAI(w http.ResponseWriter, r *http.Request) {
	p.serve(w, r, "openai", jsonErr)
}

func (p *Proxy) ServeAnthropic(w http.ResponseWriter, r *http.Request) {
	p.serve(w, r, "anthropic", anthropicErr)
}

func (p *Proxy) serve(w http.ResponseWriter, r *http.Request, typ string, errFn func(http.ResponseWriter, int, string, string)) {
	r = r.WithContext(context.WithValue(r.Context(), requestTypeKey{}, typ))
	if p.Debug {
		if traceFrom(r) == nil {
			r = r.WithContext(context.WithValue(r.Context(), traceContextKey{}, &traceContext{id: newTraceID(), started: time.Now()}))
		}
		p.trace(r, "request.start", map[string]any{"type": typ, "method": r.Method, "path": r.URL.Path, "remote": r.RemoteAddr})
	}
	debugRec, debugWriter := p.newDebugCapture(w, r, typ)
	if debugRec != nil {
		r = r.WithContext(context.WithValue(r.Context(), debugCaptureKey{}, debugRec))
		w = debugWriter
		defer debugRec.finish(r)
	}
	// Every streaming answer keeps a bounded copy of what the client has
	// already received, so a mid-stream break can be resumed from that exact
	// point (stream_resume.go).
	capture := &streamCaptureWriter{ResponseWriter: w, max: maxCaptureBytes}
	w = capture
	r, _ = withStreamResume(r)
	if r.Method == http.MethodOptions {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	key := p.findKey(r)
	if key == nil || !key.Enabled {
		// A silent connection close looks like a stalled provider to agent
		// clients. Return the same explicit HTTP error on real servers and
		// test writers, without forwarding anything or disclosing a key.
		// Authenticate BEFORE reading r.Body so unauthenticated callers cannot
		// exhaust memory or disk by streaming up to 256 MiB request bodies.
		message := "invalid api key"
		if strings.TrimSpace(r.Header.Get("Authorization")) == "" && strings.TrimSpace(r.Header.Get("x-api-key")) == "" {
			message = "missing api key"
		}
		p.trace(r, "request.authentication_failed", map[string]any{"status": http.StatusUnauthorized, "reason": message, "path": r.URL.Path, "remote": r.RemoteAddr})
		w.Header().Set("Cache-Control", "no-store")
		errFn(w, http.StatusUnauthorized, "authentication_error", message)
		return
	}
	readStart := time.Now()
	body, _ := io.ReadAll(io.LimitReader(r.Body, 256<<20))
	if r.Body != nil {
		r.Body.Close()
	}
	if debugRec != nil {
		debugRec.setInput(body)
	}
	if readDur := time.Since(readStart); readDur >= 500*time.Millisecond {
		p.trace(r, "request.body_read", map[string]any{"bytes": len(body), "read_ms": readDur.Milliseconds()})
	}
	if p.hasProviderSessionUpstream() {
		prepared, err := withProviderSession(r, body, key.Key)
		if err != nil {
			errFn(w, http.StatusBadRequest, "invalid_request_error", err.Error())
			return
		}
		r = prepared
	}

	model := modelFromBody(body)
	if model == "" {
		model = r.URL.Query().Get("model")
	}

	if isModelsListPath(r.URL.Path) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			errFn(w, http.StatusMethodNotAllowed, "invalid_request_error", "model listing endpoint only supports GET")
			return
		}
		p.writeModelsList(w, typ, key)
		p.touchKey(key)
		return
	}
	if modelID, ok := modelIDFromRetrievePath(r.URL.Path); ok {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			errFn(w, http.StatusMethodNotAllowed, "invalid_request_error", "model retrieve endpoint only supports GET")
			return
		}
		if p.writeModelObject(w, key, modelID) {
			p.touchKey(key)
			return
		}
		errFn(w, http.StatusNotFound, "not_found_error", "model "+modelID+" was not found")
		return
	}
	if isModelEndpointPath(r.URL.Path) {
		errFn(w, http.StatusMethodNotAllowed, "invalid_request_error", "model endpoint only supports GET")
		return
	}
	if model == "" {
		errFn(w, 400, "invalid_request_error", "model field is required")
		return
	}
	rawRequestedModel := model
	model = userModelName(model)
	if debugRec != nil {
		debugRec.setModel(model)
	}
	// Placeholder names ("free", "unknown", provider routers, ...) are removed
	// from the catalog: they never route, so a client asking for one by name
	// hears that immediately before attempting any upstream requests.
	if modelalias.IsJunkName(model) {
		errFn(w, 404, "not_found_error", "model "+model+" is not available")
		return
	}
	routedRequest, routingErr := withExactRouting(r, model, len(p.Cfg.Get().ComboModels(model)) > 0)
	if routingErr != nil {
		errFn(w, http.StatusBadRequest, "invalid_request_error", routingErr.Error())
		return
	}
	r = routedRequest
	exact := exactRequestedModel(r) != ""
	if exact {
		w.Header().Set("X-Aisense-Routing", "exact")
		w.Header().Set("X-Aisense-Requested-Model", model)
		p.trace(r, "route.exact", map[string]any{"requested_model": model})
	}
	tierWalk := p.tierWalk(model, key)
	if !allowedModel(key, model) && !anyAllowedModel(key, p.Cfg.Get().ComboModels(model)) && len(tierWalk) == 0 {
		errFn(w, 403, "permission_error", "model "+model+" is not allowed for this api key")
		return
	}
	if modelalias.IsTierName(model) && len(tierWalk) == 0 {
		errFn(w, 503, "unavailable", modelUnavailableMsg(model))
		return
	}
	var automatic []string
	if !exact && (strings.HasSuffix(r.URL.Path, "/chat/completions") || strings.HasSuffix(r.URL.Path, "/messages")) {
		automatic = p.automaticModelWalk(model, key)
	}
	var vplan *automaticVariantPlan
	comboModels := p.Cfg.Get().ComboModels(model)
	if !exact && len(tierWalk) == 0 {
		if len(comboModels) > 0 {
			vplan = p.buildAutomaticVariantComboPlan(r, model, comboModels, body, key)
		} else {
			vplan = p.buildAutomaticVariantPlan(r, rawRequestedModel, body, key)
		}
	}
	if vplan != nil && len(vplan.attempts) > 0 {
		r = r.WithContext(context.WithValue(r.Context(), automaticVariantPlanKey{}, vplan))
		if len(comboModels) == 0 && (len(vplan.attempts) > 1 || !strings.EqualFold(vplan.attempts[0], model)) {
			w.Header().Set("X-Aisense-Routing", "automatic")
			w.Header().Set("X-Aisense-Requested-Model", model)
		}
	}
	automaticFallbackExpanded := len(automatic) > 0
	if len(automatic) > 0 {
		if vplan == nil || len(vplan.attempts) == 0 {
			tierWalk = automatic
		}
		r = r.WithContext(context.WithValue(r.Context(), automaticPreferenceKey{}, modelalias.FamilyKey(model)))
		w.Header().Set("X-Aisense-Routing", "automatic")
		w.Header().Set("X-Aisense-Requested-Model", model)
	}
	// Built-in tiers ("auto-best" = highest performing, "auto-cheap" = most cost-effective) and
	// combos walk their models in order: the next one takes over as soon as
	// no upstream can serve the current one.
	attempts := tierWalk
	tierExpanded := len(attempts) > 0
	if vplan != nil && len(vplan.attempts) > 0 {
		attempts = append([]string(nil), vplan.attempts...)
		for _, alt := range automatic {
			if vplan.ownsAttempt(alt) || modelalias.SameVariantRoot(alt, rawRequestedModel) {
				continue
			}
			attempts = append(attempts, alt)
		}
		tierExpanded = false
	}
	if len(attempts) == 0 {
		attempts = p.Cfg.Get().ComboModels(model)
	}
	if len(attempts) == 0 {
		attempts = []string{model}
	} else if vplan != nil && len(vplan.attempts) > 0 {
		preview := vplan.attempts
		if len(preview) > 12 {
			preview = preview[:12]
		}
		p.trace(r, "route.automatic_variants", map[string]any{"requested_model": rawRequestedModel, "variant_count": len(vplan.attempts), "variants": preview})
		if len(automatic) > 0 {
			p.trace(r, "route.automatic_fallback", map[string]any{"requested_model": model, "models": attempts})
		}
	} else if len(automatic) > 0 {
		p.trace(r, "route.automatic_fallback", map[string]any{"requested_model": model, "models": attempts})
	} else if tierExpanded {
		p.trace(r, "tier.expand", map[string]any{"tier": model, "models": attempts})
	} else {
		p.trace(r, "combo.expand", map[string]any{"combo": model, "models": attempts})
	}
	rateChecked := false
	summary := &attemptSummary{client: clientLabel(key), started: time.Now(), bytes: len(body), tpdEstimate: estimateRequestTokens(body)}
	defer func() {
		if rateChecked {
			p.releaseTPDReservation(key.ID, summary.tpdEstimate)
		}
	}()
	if p.Cfg.Get().Routing.QueueTargetRequests {
		target := &targetQueueRequest{p: p, ctx: r.Context(), owner: targetQueueOwner(key, body), claims: map[*targetQueue]*targetWaiter{}}
		stop := context.AfterFunc(r.Context(), target.close)
		defer func() { stop(); target.close() }()
		summary.targetRequest = target
		r = r.WithContext(context.WithValue(r.Context(), targetQueueRequestKey{}, target))
	}
	r = r.WithContext(context.WithValue(r.Context(), requestAttemptsKey{}, summary))
	// A request carrying images asks the vision fallbacks of a text-only model
	// first; the model itself then answers with the images replaced by notes.
	var vision *visionRoute
	if !exact {
		attempts, vision = planVision(body, attempts, p.Cfg.Get().Models, key)
	}
	if vision != nil {
		summary.images, summary.bytes = vision.images, vision.bytes
		if !vision.hasNativeVision {
			summary.logVisionPlan(model, vision.fallbacks(attempts))
		}
	} else if !exact && mayHaveImages(body) {
		if paths := imagePaths(body); len(paths) > 0 {
			summary.logUnrecognisedImages(model, paths)
		}
	}
	totalAttempts := 0
	defer func() { summary.logOutcome(model, totalAttempts, r) }()
	p.rememberProvidedReasoning(key, body)
	originalRequest := r
	w, r, finishStart := p.withRequestStartTimeout(w, r, errFn)
	defer func() { finishStart(); r = originalRequest }()
	if summary.targetRequest != nil {
		w = &targetQueueWriter{ResponseWriter: w, target: summary.targetRequest}
	}
	rateLimited := map[string]bool{}
	phases := []tierSearchPhase{{}}
	if tierExpanded {
		known := p.tierCachedRoutes(typ, vision.tierCacheCandidates(attempts), key, body)
		phases = []tierSearchPhase{{routes: known}}
		if len(known) > 0 {
			phases = append([]tierSearchPhase{{cached: true, routes: known}}, phases...)
		}
	}
	var variantBudget automaticVariantSearchBudget
	if vplan != nil {
		reqDeadline, hasReqDeadline := r.Context().Value(requestStartDeadlineKey{}).(time.Time)
		variantBudget = automaticVariantSearchBudget{plan: vplan, reqDeadline: reqDeadline, hasReqDeadline: hasReqDeadline}
	}
	for cycle := 1; ; cycle++ {
		for _, phase := range phases {
			request := r
			if tierExpanded {
				request = r.WithContext(context.WithValue(r.Context(), tierSearchKey{}, phase))
			}
			for _, attempt := range attempts {
				if r.Context().Err() != nil {
					return
				}
				if phase.cached && vision.isTextOnly(attempt) {
					continue
				}
				modelRequest := request
				if (tierExpanded || automaticFallbackExpanded) && !vplan.ownsAttempt(attempt) {
					// Each endpoint retains its learned prefill allowance.
					modelRequest = request.WithContext(context.WithValue(request.Context(), tierRoutingKey{}, struct{}{}))
				}
				done, continueSearch := p.serveVariantAttempt(w, modelRequest, typ, errFn, key, body, attempt, cycle, &totalAttempts, rateLimited, &rateChecked, summary, vision, &variantBudget)
				if continueSearch {
					continue
				}
				if done {
					variantBudget.flushSkipped(p, r, cycle)
					return
				}
			}
			variantBudget.flushSkipped(p, r, cycle)
		}
		if !summary.nextCycle(r.Context(), cycle) {
			break
		}
		p.trace(r, "route.retry_cycle", map[string]any{"cycle": cycle + 1})
	}
	if r.Context().Err() != nil {
		return
	}
	if summary.deferred != nil {
		summary.answerRefusal(w)
		return
	}
	if reasons := summary.String(); reasons != "" {
		log.Printf("[aisense] %s unavailable%s", sanitizeLogField(model), reasons)
		p.trace(r, "route.unavailable", map[string]any{"model": model, "reasons": strings.TrimSpace(reasons)})
	}
	message := modelUnavailableMsg(model)
	if exact {
		message = "Requested model " + model + " is unavailable; exact routing forbids fallback to other models"
	}
	errFn(w, 503, "unavailable", message)
}

// serveModel routes one model name. It reports whether the client was answered
// — false only when no upstream could serve the model and nothing has been
// written yet, so a combo can move on to its next model — and whether any
// upstream was actually asked, which tells the caller apart from the case where
// every upstream was merely cooling down.
func (p *Proxy) serveModel(w http.ResponseWriter, r *http.Request, typ string, errFn func(http.ResponseWriter, int, string, string), key *config.APIKey, body []byte, model string, cycle int, totalAttempts *int, rateLimited map[string]bool, rateChecked *bool, summary *attemptSummary, vision *visionRoute) (answered, tried bool) {
	r = r.WithContext(context.WithValue(r.Context(), searchCycleKey{}, cycle))
	if r.Context().Err() != nil {
		return true, false
	}
	if !allowedModel(key, model) {
		return false, tried // a combo never sends a model this API key may not use
	}
	tierRequested := isTierRequest(r)
	if tierRequested && !automaticPreferredModel(r, model) {
		if eligible, _ := p.Cfg.Get().Models.AgentTierDecision(model); !eligible {
			return false, false
		}
	}
	// A vision fallback is only tried while its budget lasts, and it never
	// answers the client with an error of its own: the client asked for another
	// model, which still gets its turn.
	fallback := vision.isFallback(model)
	if fallback && vision.expired() {
		return false, false
	}
	requestedModel := model
	textMatchPercentage := p.Cfg.Get().Models.EffectiveTextMatchPercentage()
	fuzzyTarget, fuzzy := "", false
	if exactRequestedModel(r) == "" && !automaticVariantPlanFromContext(r.Context()).ownsAttempt(model) {
		fuzzyTarget, fuzzy = p.fuzzyRoutingModel(typ, model)
	}
	if fuzzy {
		if !allowedModel(key, fuzzyTarget) {
			if fallback {
				return false, false
			}
			errFn(w, 403, "permission_error", "model "+fuzzyTarget+" is not allowed for this api key")
			return true, tried
		}
		model = userModelName(fuzzyTarget)
	}
	// A model declared text-only gets the images as notes.
	sendBody, stripped := body, false
	if vision != nil && !fallback {
		if _, textOnly := p.Cfg.Get().Models.VisionFallbacksFor(requestedModel); textOnly {
			sendBody, stripped = vision.stripped, true
			if !vision.noted {
				vision.noted = true
				reason := "it cannot read images"
				if len(vision.fallback) > 0 {
					reason = "no vision model answered"
				}
				summary.logImagesDropped(requestedModel, reason)
			}
		}
	}
	filterFuzzy := func(candidates []*config.Upstream) []*config.Upstream {
		candidates = filterTierSearch(r.Context(), model, candidates)
		if fallback {
			// A vision fallback is asked only where the vision model is listed
			// by name: "*" upstreams accept any name and mostly fail, and every
			// such try uploads the images again.
			out := candidates[:0]
			for _, up := range candidates {
				if !routehealth.WildcardOnly(up, model) {
					out = append(out, up)
				}
			}
			candidates = out
		}
		if !fuzzy {
			return candidates
		}
		out := candidates[:0]
		for _, up := range candidates {
			if len(fuzzyModelRoutesAtPercent(up, key, requestedModel, fuzzyTarget, textMatchPercentage)) > 0 {
				out = append(out, up)
			}
		}
		return out
	}
	// Reasoning effort (and the optional fast mode) may map onto specialized
	// upstream model variants (gpt-5.6-sol-low, …-fast, ...). The boost only
	// reorders candidate routes; the request body itself is still forwarded
	// with whatever model route wins, and authorization above still applies
	// to the model name the client actually asked for.
	boost := p.routingBoost(model, key, body)
	if fuzzy || automaticVariantPlanFromContext(r.Context()).ownsAttempt(model) {
		boost = nil
	}
	cands := filterFuzzy(p.modelSearchCandidates(r, typ, model, boost, false))
	if len(cands) == 0 {
		return false, tried
	}

	if !*rateChecked {
		if ok, lim := p.rateCheck(key, summary.tpdEstimate); !ok {
			errFn(w, 429, "rate_limit_error", "rate limit exceeded ("+lim+")")
			return true, tried
		}
		*rateChecked = true
	}
	if _, parallel := r.Context().Value(parallelVisitKey{}).(providerVisit); !parallel {
		candidateIDs := make([]string, 0, len(cands))
		for _, candidate := range cands {
			candidateIDs = append(candidateIDs, candidate.ID)
		}
		p.trace(r, "route.candidates", map[string]any{"model": model, "upstreams": candidateIDs, "count": len(candidateIDs)})
	}

	prefix := p.prefixFor(typ)
	cfg := p.Cfg.Get()
	var capture bytes.Buffer
	// skipFallback drops an upstream of a vision fallback for this request
	// instead of handing its error to the client.
	skipFallback := func(up *config.Upstream, status int, why string) {
		vision.markDead(up.ID, requestedModel)
		p.restVisionRoute(up.ID, requestedModel)

		summary.logVisionSkip(requestedModel, up.ID, status, why)
		p.Store.Add(key.ID, requestedModel, 0, 0, false)
		capture.Reset()
	}
	{
		cands = filterFuzzy(p.modelSearchCandidates(r, typ, model, boost, true))
		// A provider that just answered 429 is the last resort in this round.
		// Persisted rate-limit state gives the same order to the next request.
		limited := map[string]bool{}
		for _, up := range cands {
			limited[up.ID] = rateLimited[requestRateKey(up, model)] || p.allCredentialsCooling(up)
		}
		sort.SliceStable(cands, func(i, j int) bool { return !limited[cands[i].ID] && limited[cands[j].ID] })
		visits := p.providerVisitsWithContext(r.Context(), typ, model, cands, boost, summary)
		if visit, ok := r.Context().Value(parallelVisitKey{}).(providerVisit); ok {
			visits = []providerVisit{visit}
		} else {
			visits = stagedVisits(visits, cycle, summary)
			limit := p.parallelSearchLimit(r, typ, model, body, vision, fuzzy)
			endpoints := map[string]bool{}
			for _, visit := range visits {
				endpoints[visit.up.RoutingIdentity()] = true
			}
			p.trace(r, "route.search_policy", map[string]any{"model": model, "parallel_limit": min(limit, len(endpoints)), "eligible_endpoints": len(endpoints), "request_bytes": len(body)})
			if limit > 1 && len(endpoints) > 1 {
				return p.serveParallelModel(w, r, typ, errFn, key, body, model, cycle, totalAttempts, rateLimited, summary, visits, limit, boost)
			}
		}
		allowances := map[requestEndpoint]*providerAllowance{}
		if assigned, parallel := r.Context().Value(parallelVisitKey{}).(providerVisit); parallel {
			// Preserve the coordinator's allowance for this selected key when
			// its worker revalidates the endpoint and compatible model aliases.
			if budget, ok := r.Context().Value(upstreamStartKey{}).(*startAllowance); ok {
				endpoint := visitAllowanceKey(assigned)
				allowances[endpoint] = &providerAllowance{budget: budget}
			}
		}
		for index := 0; index < len(visits); index++ {
			p.rerankRemainingKeys(visits[index:])
			visit := visits[index]
			if chanceClass(visit) == 2 && summary.lastResort != nil && !summary.lastResort.deadline(lastResortSearchTime).After(time.Now()) {
				continue
			}
			up := p.currentUpstream(visit.up)
			if up == nil {
				continue
			}
			if !p.upstreamEligibleForRequest(r.Context(), up, model, true, boost) {
				continue
			}
			endpoint := visitAllowanceKey(visit)
			allowance := allowances[endpoint]
			if r.Context().Err() != nil {
				return true, tried
			}
			if tierExpired(r) {
				break
			}
			if summary.endpointInvalid(up) {
				continue
			}
			if summary.endpointUnresponsive(up) && (!visit.pinned || summary.endpointFailedForAnotherModel(up, model)) {
				// An alternative key for the same model can still use this
				// provider's original remaining allowance; another model cannot.
				if visit.pass == nil || allowance == nil {
					continue
				}
				if allowance.expired() {
					continue
				}
			}
			if fallback && (vision.expired() || vision.isDead(up.ID, requestedModel) || p.visionRouteResting(up.ID, requestedModel)) {
				continue
			}
			if summary.refusedBy(up.ID, requestedModel) {
				continue
			}
			routes := p.requestCombinedModelRoutes(r.Context(), up, model, boost)
			if isTierRequest(r) {
				routes = advertisedTierRoutes(up, routes)
			}
			if fuzzy {
				routes = fuzzyModelRoutesAtPercent(up, key, requestedModel, fuzzyTarget, textMatchPercentage)
			}
			permitted := routes[:0]
			for _, route := range routes {
				if exactRequestedModel(r) != "" && !exactModelRoute(requestedModel, route) {
					continue
				}
				if tierRequested {
					eligible, _ := cfg.Models.AgentTierDecision(route)
					if (!eligible && !automaticPreferredModel(r, route)) || p.tierToolRouteRejected(up, route) {
						continue
					}
				}
				if !upstreamModelBlocked(up, route) && allowedModel(key, route) && up.ModelKeyAvailable(route) {
					permitted = append(permitted, route)
				}
			}
			routes = permitted
			visitRequest := withCredentialVisit(r, visit, model)
			routes = p.visitRoutes(visitRequest, up, routes, summary)
			if len(routes) == 0 {
				continue
			}
			var allowed bool
			visitRequest, allowed = p.withLastResortBudget(visitRequest, summary, visit)
			if !allowed {
				continue
			}
			(*totalAttempts)++
			if trace := traceFrom(r); trace != nil {
				trace.attempts = *totalAttempts
				trace.selected = up.ID
			}
			release := p.Health.Begin(up)
			startFields := map[string]any{
				"cycle":            cycle,
				"attempt":          *totalAttempts,
				"position":         index + 1,
				"total":            len(visits),
				"upstream_id":      up.ID,
				"in_flight":        p.Health.InFlight(up),
				"credential_stage": visit.stage.String(),
			}
			addHitchanceTrace(startFields, visit)
			p.trace(r, "attempt.start", startFields)
			candidateRequest := withStartRoute(visitRequest, up, routes[0])
			if allowance != nil {
				allowance.resume()
				candidateRequest = candidateRequest.WithContext(context.WithValue(candidateRequest.Context(), upstreamStartKey{}, allowance.budget))
			} else {
				candidateRequest = p.withUpstreamStartBudget(candidateRequest, len(sendBody))
				budget, _ := candidateRequest.Context().Value(upstreamStartKey{}).(*startAllowance)
				allowance = &providerAllowance{budget: budget}
				allowances[endpoint] = allowance
			}
			var fr *forwardResult
			var err error
			usedRoute := ""
			aliasFailure := false
			usedThinking := false
			// Thinking-mode providers that require reasoning_content passed
			// back get the cached reasoning injected before forwarding.
			prepareBody := func(b []byte) []byte {
				b = p.prepareEffortBody(model, p.prepareReasoningBody(model, key, b))
				if !isTierRequest(r) && exactRequestedModel(r) == "" {
					b = p.prepareToolsBody(model, b)
				}
				return b
			}
			attemptBody := prepareBody(sendBody)
			for aliasIndex, upstreamModel := range routes {
				if tierExpired(r) || upstreamStartExpired(candidateRequest) {
					break
				}
				usedRoute = upstreamModel
				usedThinking = modelalias.IsThinking(upstreamModel)
				upstreamBody := rewriteModelInBody(attemptBody, upstreamModel)
				upstreamBody = p.prepareDeepSeekBody(candidateRequest, upstreamModel, key, upstreamBody)
				if isTierRequest(r) {
					upstreamBody = p.prepareTierEffort(up, upstreamModel, upstreamBody)
				}
				upstreamRequest := candidateRequest
				if (fuzzy || exactRequestedModel(r) != "" || automaticVariantPlanFromContext(r.Context()).ownsAttempt(model)) && r.URL.Query().Get("model") != "" {
					upstreamRequest = candidateRequest.Clone(candidateRequest.Context())
					query := upstreamRequest.URL.Query()
					query.Set("model", upstreamModel)
					upstreamRequest.URL.RawQuery = query.Encode()
				}
				if fallback {
					upstreamRequest = upstreamRequest.WithContext(context.WithValue(upstreamRequest.Context(), responseStartDeadlineKey{}, vision.fallbackDeadline()))
				}
				if len(routes) > 1 || !strings.EqualFold(upstreamModel, model) {
					p.trace(r, "model_alias.attempt", map[string]any{
						"cycle": cycle, "upstream_id": up.ID, "requested_model": model,
						"upstream_model": upstreamModel, "alias_index": aliasIndex + 1, "alias_total": len(routes),
					})
				}
				fr, err = p.forwardOnce(up, typ, prefix, upstreamRequest, upstreamBody, &capture, w)
				// An upstream that cannot read the images of a model nobody declared
				// text-only is asked once more with notes instead of images; the
				// upstreams after it get the notes straight away.
				if err == nil && fr != nil && fr.visionRejected && vision != nil && !fallback && !stripped && !cfg.Models.VisionCapable(requestedModel) {
					summary.logImagesDropped(requestedModel, up.ID+" cannot read images")
					sendBody, stripped = vision.stripped, true
					attemptBody = prepareBody(sendBody)
					upstreamBody = rewriteModelInBody(attemptBody, upstreamModel)
					upstreamBody = p.prepareDeepSeekBody(candidateRequest, upstreamModel, key, upstreamBody)
					if isTierRequest(r) {
						upstreamBody = p.prepareTierEffort(up, upstreamModel, upstreamBody)
					}
					capture.Reset()
					fr, err = p.forwardOnce(up, typ, prefix, upstreamRequest, upstreamBody, &capture, w)
				}
				forwardFn := func(b []byte) (*forwardResult, error) {
					capture.Reset()
					b = rewriteModelInBody(b, upstreamModel)
					b = p.prepareDeepSeekBody(candidateRequest, upstreamModel, key, b)
					if isTierRequest(r) {
						b = p.prepareTierEffort(up, upstreamModel, b)
					}
					return p.forwardOnce(up, typ, prefix, upstreamRequest, b, &capture, w)
				}
				fixedFr, fixedErr, retried := p.retryWithReasoningBackfill(forwardFn, model, key, attemptBody, fr, err)
				if retried {
					fr, err = fixedFr, fixedErr
				}
				effortFr, effortErr, effortRetried := p.retryWithDefaultEffort(forwardFn, model, attemptBody, fr, err)
				if effortRetried {
					fr, err = effortFr, effortErr
				}
				if isTierRequest(r) {
					fr, err = p.retryWithoutTierEffort(forwardFn, up, upstreamModel, upstreamBody, fr, err)
					if p.rememberTierToolRejection(up, upstreamModel, upstreamBody, fr, err) {
						p.trace(r, "tier.agent_rejected", map[string]any{"upstream_id": up.ID, "model": upstreamModel, "reason": "tools_unsupported"})
					}
				} else if exactRequestedModel(r) == "" {
					toolsFr, toolsErr, toolsRetried := p.retryWithoutTools(forwardFn, model, attemptBody, fr, err)
					if toolsRetried {
						fr, err = toolsFr, toolsErr
					}
				}
				switch {
				case err != nil:
					tried = true
					if r.Context().Err() == nil {
						reason := "network error"
						if errors.Is(err, errResponseStartTimeout) {
							reason = "response start timeout"
						}
						summary.add(up.ID, reason)
					}
				case fr == nil:
				case fr.cooling:
					summary.add(up.ID, "cooling")
				default:
					tried = true
					if fr.status < 200 || fr.status >= 300 {
						reason := upstreamFailureReason(fr)
						if fr.visionRejected {
							reason = "vision"
						}
						summary.add(up.ID, reason)
					}
				}
				if err != nil {
					break
				}
				if fr.committed || (fr.status >= 200 && fr.status < 300) {
					if fr.streamFailed {
						break
					}
					p.rememberModelRoute(up, model, usedThinking, boost, upstreamModel)
					p.rememberModelRoute(up, model, !usedThinking, boost, upstreamModel)
					break
				}
				aliasFailure = nameRefused(fr) || modelDown(fr) || modelAccessDenied(fr)
				// "unknown model: claude-opus-4.6-thinking" is about the spelling: the
				// next one may be served here (conduit lists claude-opus-4.6).
				if aliasIndex+1 < len(routes) && !modelAccessDenied(fr) && (aliasFailure && !modelDown(fr) || nameRefused(fr) || fallback && fr.visionRejected) {
					p.trace(r, "model_alias.retry", map[string]any{
						"cycle": cycle, "upstream_id": up.ID, "failed_model": upstreamModel,
						"status": fr.status, "next_model": routes[aliasIndex+1],
					})
					capture.Reset()
					continue
				}
				break
			}
			release()
			allowance.pause()
			if errors.Is(context.Cause(r.Context()), errSearchSuperseded) {
				return true, tried
			}
			if fr == nil && err == nil {
				continue // the family's response-start allowance expired between routes
			}
			if err != nil {
				delete(rateLimited, requestRateKey(up, model))
			} else if fr != nil && !fr.localFailure && !fr.cooling {
				rateLimited[requestRateKey(up, model)] = fr.status == http.StatusTooManyRequests
			}
			if fr != nil && fr.committed && fr.streamFailed {
				p.Store.Add(key.ID, model, 0, 0, false)
				summary.answeredBy = up.ID
				// A client that hung up mid-answer broke nothing; an upstream that
				// cut its own stream goes last for this model for a while.
				if r.Context().Err() == nil {
					summary.streamBroke = true
					summary.logStreamBroke(model, up.ID, p.Health.Penalize(up, model, "the stream broke after the answer had started"))
				}
				return true, tried // Never fail over once any client bytes have been committed.
			}
			if err != nil {
				if r.Context().Err() != nil {
					p.trace(r, "route.cancelled", map[string]any{"cycle": cycle, "attempt": *totalAttempts})
					return true, tried
				}
				slowModelStart := errors.Is(err, errResponseStartTimeout)
				shortenedProbe := r.Context().Value(speculativeVariantProbeKey{}) != nil || r.Context().Value(lastResortDeadlineKey{}) != nil
				if slowModelStart {
					summary.markEndpointUnresponsive(up)
					if shortenedProbe {
						p.trace(r, "route.probe_slow_start", map[string]any{"upstream_id": up.ID, "model": model})
					} else {
						rest := p.Health.Penalize(up, model, "response start timeout")
						p.trace(r, "route.slow_start_rest", map[string]any{"upstream_id": up.ID, "model": model, "cooldown_ms": rest.Milliseconds()})
					}
				} else if vision != nil && !stripped || errors.Is(err, errEmptyStream) || errors.Is(err, errEmptyCompletion) || errors.Is(err, errUnexpectedResponseModel) || errors.Is(err, errUnconvertibleStream) || errors.Is(err, errStreamOpeningTooLarge) {
					p.Health.MarkFailure(up, model, routehealth.Model, 30*time.Second, "invalid or incomplete model output")
				} else {
					summary.markEndpointUnresponsive(up)
					p.Health.MarkFailure(up, model, routehealth.Global, 30*time.Second, "upstream connection failed")
				}
				p.trace(r, "attempt.error", map[string]any{"cycle": cycle, "attempt": *totalAttempts, "upstream_id": up.ID, "error": err.Error()})
				log.Printf("[aisense] upstream %s error: %v", up.ID, err)
				if fallback {
					skipFallback(up, 0, err.Error())
					continue
				}
				p.Store.Add(key.ID, model, 0, 0, false)
				capture.Reset()
				continue
			}
			if fr.committed || (fr.status >= 200 && fr.status < 300) {
				summary.answeredBy, summary.answeredModel = up.ID, requestedModel
				p.Health.MarkSuccess(up, model)
				p.trace(r, "health.transition", map[string]any{"upstream_id": up.ID, "model": model, "status": "available"})
				p.trace(r, "attempt.complete", map[string]any{
					"cycle": cycle, "attempt": *totalAttempts, "upstream_id": up.ID,
					"status": fr.status, "streaming": fr.committed, "upstream_model": usedRoute,
				})
				if !fr.committed {
					copyHeader(w.Header(), fr.header)
					w.WriteHeader(fr.status)
					w.Write(fr.body)
				}
				if r.Context().Err() != nil {
					return true, tried
				}
				if cfg.Usage.Enabled {
					u := extractUsage(typ, capture.Bytes())
					if !fr.committed {
						u = extractUsage(typ, fr.body)
					}
					p.Store.Add(key.ID, model, u.In, u.Out, true)
				} else {
					p.Store.Add(key.ID, model, 0, 0, true)
				}
				// Thinking-mode answers carry reasoning_content that some
				// providers require back on the next turn (reasoning.go).
				response := capture.Bytes()
				if !fr.committed {
					response = fr.body
				}
				p.rememberReasoningResponse(key, body, response)
				// Pin this working upstream for the model and track in used models for admin UI.
				p.recordUsedModel(model)
				p.setCachedUpstream(typ, model, up, fr.usedKey, usedRoute)
				p.touchKey(key)
				return true, tried
			}
			if terminalModelArtsModelError(fr) {
				// ModelArts.81009 is an explicit provider-side model/deployment
				// error. Do not hide it by returning a fallback model's answer.
				summary.logTerminal(model, up.ID, fr)
				copyHeader(w.Header(), fr.header)
				w.WriteHeader(fr.status)
				_, _ = w.Write(fr.body)
				p.Store.Add(key.ID, model, 0, 0, false)
				p.touchKey(key)
				return true, tried
			}
			if fr.localFailure && !fr.cooling {
				// A protocol-resolution failure is specific to this upstream
				// (e.g. an Anthropic-only base receiving a chat request it
				// cannot confirm, or a key rejected during capability probing),
				// not a defect in the client's request. Try the next eligible
				// upstream before surfacing the error.
				if fr.protocolUnsupported {
					p.trace(r, "attempt.protocol_unsupported", map[string]any{
						"cycle": cycle, "attempt": *totalAttempts, "upstream_id": up.ID, "model": model,
					})
					rest := p.Health.Penalize(up, model, "no compatible endpoint for this request")
					log.Printf("[aisense] %s %s via %s: no compatible endpoint for this request; trying the next upstream%s", summary.client, sanitizeLogField(model), up.ID, goesLast(rest))
					p.Store.Add(key.ID, model, 0, 0, false)
					capture.Reset()
					continue
				}
				if fallback {
					skipFallback(up, fr.status, errorSnippet(fr.body))
					continue
				}
				if deferrable(fr) {
					p.deferUpstreamRefusal(summary, requestedModel, model, up, fr)
					p.Store.Add(key.ID, model, 0, 0, false)
					capture.Reset()
					continue
				}
				summary.logTerminal(model, up.ID, fr)
				copyHeader(w.Header(), fr.header)
				w.WriteHeader(fr.status)
				w.Write(fr.body)
				return true, tried
			}
			if fr.cooling || retryableUpstreamFailure(fr) || credentialFailure(fr) || aliasFailure || fr.invalidAnswer || fr.notice != "" {
				if transientUpstreamFailure(fr) || modelDown(fr) {
					summary.retryAfter(time.Now())
				}
				if fr.cooling || credentialFailure(fr) {
					p.scheduleCredentialRetry(r, up, usedRoute, summary)
				}
				if !fr.cooling {
					summary.logResting(model, up.ID, fr)
					if credentialFailure(fr) {
						// Credential cooldowns remain scoped to the credential.
					} else if aliasFailure {
						p.Health.MarkFailure(up, model, routehealth.Model, 30*time.Second, upstreamFailureReason(fr))
					} else {
						if fr.status >= 500 && !fr.invalidAnswer && !upstreamerror.NamesTheMistake(fr.evidence()) {
							summary.markEndpointUnresponsive(up)
						}
						p.Health.MarkFailure(up, model, routehealth.Global, 30*time.Second, upstreamFailureReason(fr))
					}
				}
				if aliasFailure {
					p.forgetModelRoute(up, model)
				}
				p.Store.Add(key.ID, model, 0, 0, false)
				capture.Reset()
				continue
			}
			// A terminal response is never retried or cycled, except from a
			// vision fallback, which the client never asked for.
			if fallback {
				why := errorSnippet(fr.body)
				if fr.visionRejected {
					why = "cannot read images"
				}
				skipFallback(up, fr.status, why)
				continue
			}
			// A refusal may be this upstream's own limitation: the other upstreams
			// are asked first, and the client hears it only if none answers — or,
			// for a named field, once providers on other hosts agree.
			tier := isTierRequest(r)
			variantActive := automaticVariantPlanFromContext(r.Context()).ownsAttempt(model)
			if tier || variantActive || deferrable(fr) || summary.unconfirmed(up, fr) {
				p.deferUpstreamRefusal(summary, requestedModel, model, up, fr)
				p.Store.Add(key.ID, model, 0, 0, false)
				capture.Reset()
				continue
			}
			summary.logTerminal(model, up.ID, fr)
			copyHeader(w.Header(), fr.header)
			w.WriteHeader(fr.status)
			w.Write(fr.body)
			p.Store.Add(key.ID, model, 0, 0, false)
			p.touchKey(key)
			return true, tried
		}
		if r.Context().Err() != nil {
			return true, tried
		}
	}
	return false, tried
}

func (p *Proxy) deferUpstreamRefusal(summary *attemptSummary, requestedModel, model string, up *config.Upstream, fr *forwardResult) {
	var rest time.Duration
	if fr.status != http.StatusRequestEntityTooLarge {
		rest = p.Health.Penalize(up, model, "refused: "+errorSnippet(fr.evidence()))
	}
	summary.deferRefusal(requestedModel, up, fr, rest)
}

func (p *Proxy) touchKey(key *config.APIKey) {
	p.Cfg.Mutate(func(c *config.Config) {
		for _, k := range c.APIKeys {
			if k.ID == key.ID {
				k.LastUsed = time.Now()
			}
		}
	})
}
