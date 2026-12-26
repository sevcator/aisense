package routehealth

import (
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"aisense/internal/config"
	"aisense/internal/modelalias"
)

type Scope int

const (
	Global Scope = iota
	Model
)

type failure struct {
	Until time.Time
	Error string
	Model string
}

type entry struct {
	ID                string
	Identity          string
	InFlight          int
	LastSuccess       time.Time
	LastFailure       time.Time
	LastError         string
	NeedsRevalidation bool
	Global            failure
	Models            map[string]failure
	AuthIdentity      string

	Strikes      map[string]int      // penalties in a row, by model family
	Latency      map[string]*latency // useful startup time per exact upstream model
	Performance  map[string]config.ModelPerformance
	KeyResponses config.KeyResponseModels
}

type Manager struct {
	mu      sync.Mutex
	entries map[string]*entry
	cursors map[string]uint64
	now     func() time.Time
}

type ModelRecord struct {
	Model         string    `json:"model"`
	CooldownUntil time.Time `json:"cooldown_until"`
	LastError     string    `json:"last_error,omitempty"`
}

type Record struct {
	ID                string        `json:"id"`
	Status            string        `json:"status"`
	StatusReason      string        `json:"status_reason,omitempty"`
	InFlight          int           `json:"in_flight"`
	LastSuccessAt     *time.Time    `json:"last_success_at,omitempty"`
	LastFailureAt     *time.Time    `json:"last_failure_at,omitempty"`
	CooldownUntil     *time.Time    `json:"cooldown_until,omitempty"`
	LastError         string        `json:"last_error,omitempty"`
	UnavailableModels []ModelRecord `json:"unavailable_models,omitempty"`
}

func New() *Manager {
	return &Manager{entries: map[string]*entry{}, cursors: map[string]uint64{}, now: time.Now}
}

func identity(up *config.Upstream) string {
	if up == nil {
		return ""
	}
	endpoint := config.ExactEndpointIdentity(up)
	if endpoint == "" {
		endpoint = strings.ToLower(strings.TrimSpace(up.Type)) + "|" + strings.TrimSpace(up.BaseURL)
	}
	return up.ID + "|" + endpoint + "|" + up.RoutingIdentity()
}

func (m *Manager) ensure(up *config.Upstream) *entry {
	key := identity(up)
	e := m.entries[key]
	if e == nil {
		e = &entry{ID: up.ID, Identity: key, AuthIdentity: up.RoutingIdentity(), Models: map[string]failure{}}
		if h := up.Health; h != nil && h.Identity == up.RoutingIdentity() {
			e.KeyResponses = config.PruneKeyResponses(up, h.KeyResponses, m.now())
			for model, timing := range h.ModelPerformance {
				if len(e.Performance) >= config.MaxModelTimings {
					break
				}
				if config.ValidModelPerformance(timing, m.now()) {
					if e.Performance == nil {
						e.Performance = map[string]config.ModelPerformance{}
					}
					e.Performance[model] = timing
				}
			}
		}
		m.entries[key] = e
	}
	mergePersistedHealth(e, up)
	return e
}

// Restore observations after a restart without inventing a probe or reviving
// expired restrictions. Runtime observations newer than disk remain authoritative.
func mergePersistedHealth(e *entry, up *config.Upstream) {
	h := up.Health
	if h == nil || h.Identity != up.RoutingIdentity() {
		return
	}
	latest := e.LastSuccess
	if e.LastFailure.After(latest) {
		latest = e.LastFailure
	}
	persisted := time.Time{}
	if h.LastSuccessAt != nil {
		persisted = *h.LastSuccessAt
	}
	if h.LastFailureAt != nil && h.LastFailureAt.After(persisted) {
		persisted = *h.LastFailureAt
	}
	if !persisted.After(latest) {
		return
	}
	if h.LastSuccessAt != nil && h.LastSuccessAt.After(e.LastSuccess) {
		e.LastSuccess = *h.LastSuccessAt
	}
	if h.LastFailureAt != nil && h.LastFailureAt.After(e.LastFailure) {
		e.LastFailure = *h.LastFailureAt
	}
	e.NeedsRevalidation = h.Status != "available" || e.LastSuccess.IsZero()
}

func active(f failure, now time.Time) bool { return f.Until.After(now) }

func rank(e *entry, family string, now time.Time) int {
	if e == nil {
		return 1 // unknown
	}
	if active(e.Global, now) {
		return 3 // unavailable
	}
	modelFailure := e.Models[family]
	if active(modelFailure, now) {
		return 2 // degraded for this model
	}
	if e.LastSuccess.IsZero() {
		return 1
	}
	return 0
}

type candidate struct {
	up        *config.Upstream
	health    int
	latencyMs int
	wildcard  bool
	inFlight  int
	tie       int
}

// WildcardOnly reports whether up reaches model only through a "*" entry, not
// by listing it.
func WildcardOnly(up *config.Upstream, model string) bool {
	explicit := make([]string, 0, len(up.Models))
	hasWildcard := false
	for _, advertised := range up.Models {
		if strings.TrimSpace(advertised) == "*" {
			hasWildcard = true
			continue
		}
		explicit = append(explicit, advertised)
	}
	if !hasWildcard {
		return false
	}
	return len(modelalias.Candidates(explicit, up.ModelAliases, model, true)) == 0
}

// Order compares current health, explicit priority, exact-model startup time,
// and load. The cursor advances once per call to distribute equivalent routes.
func (m *Manager) Order(ups []*config.Upstream, model string) []*config.Upstream {
	if len(ups) < 2 {
		return append([]*config.Upstream(nil), ups...)
	}
	family := modelalias.FamilyKey(model)
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	ids := make([]string, 0, len(ups))
	for _, up := range ups {
		ids = append(ids, up.ID)
	}
	sort.Strings(ids)
	cursor := int(m.cursors[family] % uint64(len(ids)))
	m.cursors[family]++
	ties := make(map[string]int, len(ids))
	for i, id := range ids {
		ties[id] = (i - cursor + len(ids)) % len(ids)
	}
	items := make([]candidate, 0, len(ups))
	for _, up := range ups {
		e := m.ensure(up) // restore identity-scoped model/endpoint evidence on the first route
		inFlight := 0
		if e != nil {
			inFlight = e.InFlight
		}
		items = append(items, candidate{
			up: up, health: rank(e, family, now),
			latencyMs: latencyScore(e, model, now),
			wildcard:  WildcardOnly(up, model), inFlight: inFlight, tie: ties[up.ID],
		})
	}
	sort.SliceStable(items, func(i, j int) bool {
		a, b := items[i], items[j]
		if a.health != b.health {
			return a.health < b.health
		}
		if a.up.Priority != b.up.Priority {
			return a.up.Priority < b.up.Priority
		}
		if a.latencyMs != b.latencyMs {
			return a.latencyMs < b.latencyMs
		}
		if a.wildcard != b.wildcard {
			return !a.wildcard
		}
		if a.inFlight != b.inFlight {
			return a.inFlight < b.inFlight
		}
		return a.tie < b.tie
	})
	out := make([]*config.Upstream, len(items))
	for i := range items {
		out[i] = items[i].up
	}
	return out
}

// Begin accounts for one complete upstream visit. The returned function is
// idempotent and must remain active for the lifetime of a streaming response.
func (m *Manager) Begin(up *config.Upstream) func() {
	m.mu.Lock()
	e := m.ensure(up)
	e.InFlight++
	m.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			m.mu.Lock()
			if current := m.entries[e.Identity]; current != nil && current.InFlight > 0 {
				current.InFlight--
			}
			m.mu.Unlock()
		})
	}
}

func (m *Manager) InFlight(up *config.Upstream) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if e := m.entries[identity(up)]; e != nil {
		return e.InFlight
	}
	return 0
}

func safeError(message string) string {
	message = strings.Join(strings.Fields(message), " ")
	if len(message) > 240 {
		message = message[:240]
		// A byte-offset cut can land inside a multi-byte rune (upstream error
		// text is frequently non-ASCII); trim the broken trailing bytes back
		// to the last complete rune instead of leaving invalid UTF-8.
		for len(message) > 0 {
			r, size := utf8.DecodeLastRuneInString(message)
			if r != utf8.RuneError || size != 1 {
				break
			}
			message = message[:len(message)-1]
		}
	}
	return message
}

func (m *Manager) MarkSuccess(up *config.Upstream, model string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.ensure(up)
	family := modelalias.FamilyKey(model)
	e.LastSuccess = now
	e.NeedsRevalidation = false
	e.Global = failure{}
	delete(e.Models, family)
	delete(e.Strikes, family)
	if len(e.Models) == 0 {
		e.LastError = ""
	}
}

// MarkVerified records inference verified outside live routing, such as an
// upstream test, at the time it was observed. A failure observed after it or
// an active endpoint cooldown wins; model cooldowns are left to live traffic.
// Nothing is persisted: a restart returns the upstream to its stored status.
func (m *Manager) MarkVerified(up *config.Upstream, at time.Time) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	if up == nil || at.IsZero() || at.After(now) {
		return false
	}
	e := m.ensure(up)
	if e.LastFailure.After(at) || active(e.Global, now) {
		return false
	}
	if at.After(e.LastSuccess) {
		e.LastSuccess = at
	}
	e.NeedsRevalidation = false
	return true
}

func (m *Manager) MarkFailure(up *config.Upstream, model string, scope Scope, duration time.Duration, message string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	e := m.ensure(up)
	f := failure{Until: now.Add(duration), Error: safeError(message)}
	e.LastFailure = now
	e.NeedsRevalidation = true
	e.LastError = f.Error
	if scope == Model {
		f.Model = modelalias.DisplayName(model)
		e.Models[modelalias.FamilyKey(model)] = f
	} else {
		e.Global = f
	}
}

func status(e *entry, now time.Time) string {
	if e == nil {
		return "ready"
	}
	if active(e.Global, now) {
		return "unavailable"
	}
	for _, f := range e.Models {
		if active(f, now) {
			return "degraded"
		}
	}
	if e.LastSuccess.IsZero() || e.NeedsRevalidation {
		return "ready"
	}
	return "available"
}

func (m *Manager) Snapshot(ups []*config.Upstream) []Record {
	// Identify which upstreams have active per-model failure maps under a brief
	// lock, then run modelalias.Build outside the mutex so admin health polls
	// never stall hot proxy routing paths.
	needAllowed := make([]*config.Upstream, 0, len(ups))
	m.mu.Lock()
	for _, up := range ups {
		key := identity(up)
		e := m.entries[key]
		if e != nil || up.Health != nil && up.Health.Identity == up.RoutingIdentity() {
			e = m.ensure(up)
		}
		if e != nil && len(e.Models) > 0 {
			needAllowed = append(needAllowed, up)
		}
	}
	m.mu.Unlock()

	type allowedCatalog struct {
		wildcard bool
		families map[string]bool
	}
	allowedByKey := make(map[string]allowedCatalog, len(needAllowed))
	for _, up := range needAllowed {
		allowed := map[string]bool{}
		wildcard := false
		catalog := modelalias.Build(up.Models, up.ModelAliases)
		for _, model := range catalog.Models {
			if model == "*" {
				wildcard = true
			}
			allowed[modelalias.FamilyKey(model)] = true
			for _, raw := range catalog.Aliases[model] {
				allowed[modelalias.FamilyKey(raw)] = true
			}
		}
		allowedByKey[identity(up)] = allowedCatalog{wildcard: wildcard, families: allowed}
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	live := map[string]bool{}
	out := make([]Record, 0, len(ups))
	for _, up := range ups {
		key := identity(up)
		live[key] = true
		e := m.entries[key]
		if e != nil || up.Health != nil && up.Health.Identity == up.RoutingIdentity() {
			e = m.ensure(up)
		}
		record := Record{ID: up.ID, Status: "ready", StatusReason: "Eligible; inference availability has not been verified."}
		if !up.Enabled {
			record.Status = "disabled"
		} else if e != nil {
			if len(e.Models) > 0 {
				cat, hasCat := allowedByKey[key]
				if !hasCat {
					// Rare race: a model failure arrived between the two locks.
					// Keep any active failure entries until the next snapshot.
					for family, f := range e.Models {
						if !active(f, now) {
							delete(e.Models, family)
						}
					}
				} else {
					for family, f := range e.Models {
						if !active(f, now) || !cat.wildcard && !cat.families[family] {
							delete(e.Models, family)
						}
					}
				}
			}
			record.Status = status(e, now)
			record.InFlight = e.InFlight
			if !e.LastSuccess.IsZero() {
				value := e.LastSuccess
				record.LastSuccessAt = &value
			}
			if !e.LastFailure.IsZero() {
				value := e.LastFailure
				record.LastFailureAt = &value
			}
			if record.Status == "degraded" || record.Status == "unavailable" {
				record.LastError = e.LastError
			}
			if active(e.Global, now) {
				value := e.Global.Until
				record.CooldownUntil = &value
			}
			for family, f := range e.Models {
				if active(f, now) {
					model := f.Model
					if model == "" {
						model = family
					}
					record.UnavailableModels = append(record.UnavailableModels, ModelRecord{Model: model, CooldownUntil: f.Until, LastError: f.Error})
				}
			}
			sort.Slice(record.UnavailableModels, func(i, j int) bool { return record.UnavailableModels[i].Model < record.UnavailableModels[j].Model })
		}
		switch record.Status {
		case "disabled":
			record.StatusReason = "Disabled by configuration."
		case "available":
			record.StatusReason = "Successful inference observed."
		case "degraded":
			record.StatusReason = "Some models have active runtime failures."
		case "unavailable":
			record.StatusReason = "Endpoint failure cooldown is active."
		}
		out = append(out, record)
	}
	for key := range m.entries {
		if !live[key] {
			delete(m.entries, key)
		}
	}
	return out
}
