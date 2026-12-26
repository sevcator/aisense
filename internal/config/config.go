package config

import (
	"aisense/internal/modelalias"
	"aisense/internal/vault"
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"os"
	pathpkg "path"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type ListenerCfg struct {
	Enabled bool   `json:"enabled"`
	Port    int    `json:"port"`
	Path    string `json:"path"`
}

type AdminCfg struct {
	Enabled                  bool                     `json:"enabled"`
	Port                     int                      `json:"port"`
	Path                     string                   `json:"path"`
	Username                 string                   `json:"username,omitempty"`
	Password                 string                   `json:"password,omitempty"`
	Token                    string                   `json:"token,omitempty"` // legacy: migrated to Password on startup
	KeyManagementToken       string                   `json:"key_management_token,omitempty"`
	KeyManagementPermissions KeyManagementPermissions `json:"key_management_permissions"`
	// TOTPSecret enables two-factor authentication for the admin panel when
	// non-empty (base32 RFC 6238 secret).
	TOTPSecret      string `json:"totp_secret,omitempty"`
	TOTPLastCounter int64  `json:"totp_last_counter,omitempty"`
}

// KeyManagementPermissions are the independent operations exposed by the
// scoped key-management API. All permissions default to false.
type KeyManagementPermissions struct {
	AddAPIKeys           bool `json:"add_api_keys"`
	TestAPIKeys          bool `json:"test_api_keys"`
	DeleteAPIKeys        bool `json:"delete_api_keys"`
	ViewAPIKeys          bool `json:"view_api_keys"`
	CreateAISenseAPIKeys bool `json:"create_aisense_api_keys"`
	DeleteAISenseAPIKeys bool `json:"delete_aisense_api_keys"`
	ViewAISenseAPIKeys   bool `json:"view_aisense_api_keys"`
	ViewAPIProviders     bool `json:"view_api_providers"`
	CreateAPIProviders   bool `json:"create_api_providers"`
	DeleteAPIProviders   bool `json:"delete_api_providers"`
	ChangeAISenseConfig  bool `json:"change_aisense_config"`
}

type ServerCfg struct {
	OpenAI    ListenerCfg `json:"openai"`
	Anthropic ListenerCfg `json:"anthropic"`
	Admin     AdminCfg    `json:"admin"`
}

type UsageCfg struct {
	Enabled bool `json:"enabled"`
}

// DubiasCfg controls automatic background Dubias model fingerprint checks.
type DubiasCfg struct {
	DailyCheck *bool `json:"daily_check,omitempty"`
}

func (c DubiasCfg) DailyCheckEnabled() bool {
	return c.DailyCheck == nil || *c.DailyCheck
}

type ModelDiscoveryCfg struct {
	Enabled                bool `json:"enabled"`
	RefreshIntervalMinutes int  `json:"refresh_interval_minutes"`
	Parallelism            int  `json:"parallelism"`
	// AutoFixProblems: on "The plain HTTP request was sent to HTTPS port"
	// errors, rewrite the upstream base_url from http:// to https:// (and
	// merge with an existing https twin — see fixUpstreamToHTTPS). A reachable
	// base whose path lists no models and serves no recognizable inference
	// operation also moves to another API root of the same host that lists
	// models with the same credentials (missing /v1, retired version, ...).
	AutoFixProblems bool `json:"auto_fix_problems"`
	// IgnoreCertErrors: skip TLS certificate verification for upstream
	// requests (model discovery, upstream test, proxy forwarding).
	IgnoreCertErrors bool `json:"ignore_cert_errors"`
}

// ModelsCfg controls model list presentation, variant routing and tier policy.
type ModelsCfg struct {
	// AutomaticFallback treats a named chat model as a preference and lets
	// another permitted agent model answer when its cached routes cannot.
	// Off by default to preserve exact model selection for other installations.
	AutomaticFallback bool `json:"automatic_fallback"`
	// AutomaticVariants picks the best healthy raw variant of a requested model
	// across all unfiltered upstream models (free, batch/long-context, effort,
	// coding/tools, speed, and healthy fallbacks) while preserving exact family.
	AutomaticVariants bool `json:"automatic_variants"`
	// TextMatchPercentage is the minimum unique fuzzy name match accepted by
	// routing and model-list presentation. Zero selects the default.
	TextMatchPercentage int   `json:"text_match_percentage,omitempty"`
	ReasoningVariants   *bool `json:"reasoning_variants,omitempty"`
	PreferOtherVariants bool  `json:"prefer_other_variants"`
	// FastMode hides "-fast" model variants from the model list and prefers
	// them over the regular model when one exists upstream.
	FastMode      bool  `json:"fast_mode"`
	CodexVariants bool  `json:"codex_variants"`
	DateVariants  *bool `json:"date_variants,omitempty"`
	BadVariants   bool  `json:"bad_variants"`
	// VariantOrder controls the category priority for variant routing and
	// presentation. Categories earlier in the list are preferred. Default:
	// ["original", "codex", "reasoning", "date", "other"].
	VariantOrder []string `json:"variant_order,omitempty"`
	// CustomVariants are additional suffix words treated as hideable variants.
	CustomVariants []string `json:"custom_variants,omitempty"`
	// VariantLevels replaces all legacy fields above when set.
	VariantLevels []modelalias.VariantLevel `json:"variant_levels,omitempty"`
	// TierIgnoredModels excludes exact names or * patterns from automatic
	// auto-best/auto-cheap routing, without disabling direct model requests.
	TierIgnoredModels []string `json:"tier_ignored_models,omitempty"`
	// TierAgentFilter defaults to true when absent. Manual admissions do not
	// override TierIgnoredModels.
	TierAgentFilter      *bool    `json:"tier_agent_filter,omitempty"`
	TierAgentAllowModels []string `json:"tier_agent_allow_models,omitempty"`
	// VisionFallbacks lists, per text-only model, the vision models that answer
	// its requests carrying images, in order; when none answers, the model
	// itself answers with the images replaced by a note. Absent or null uses
	// DefaultVisionFallbacks; {} turns the feature off.
	VisionFallbacks map[string][]string `json:"vision_fallbacks"`
}

// TierPricingCfg controls the online public tier & benchmark catalog behind
// the built-in "auto-best"/"auto-cheap"/"free" router. Data refreshes in the
// background so rankings follow current benchmarks and market prices.
type TierPricingCfg struct {
	Enabled                bool     `json:"enabled"`
	RefreshIntervalMinutes int      `json:"refresh_interval_minutes"`
	Sources                []string `json:"sources,omitempty"`
}

func (c ModelsCfg) EffectiveTextMatchPercentage() int {
	return modelalias.NormalizeTextMatchPercentage(c.TextMatchPercentage)
}

func (c ModelsCfg) Validate() error {
	if c.TextMatchPercentage != 0 && !modelalias.ValidTextMatchPercentage(c.TextMatchPercentage) {
		return fmt.Errorf("models.text_match_percentage must be %d..%d", modelalias.MinTextMatchPercentage, modelalias.MaxTextMatchPercentage)
	}
	return nil
}

// Missing reasoning_variants preserves the shipped effort-routing default.
// Missing date_variants defaults to true (date stamps hidden from the list).
func (c ModelsCfg) VariantOptions() modelalias.VariantOptions {
	matchPercentage := c.EffectiveTextMatchPercentage()
	if len(c.VariantLevels) > 0 {
		return modelalias.VariantOptions{
			Levels:              c.VariantLevels,
			TextMatchPercentage: matchPercentage,
			AutomaticVariants:   c.AutomaticVariants,
		}
	}
	return modelalias.VariantOptions{
		Reasoning:           c.ReasoningVariants == nil || *c.ReasoningVariants,
		Other:               c.PreferOtherVariants,
		Fast:                c.FastMode,
		Codex:               c.CodexVariants,
		Date:                c.DateVariants == nil || *c.DateVariants,
		Bad:                 c.BadVariants,
		Order:               c.VariantOrder,
		Custom:              c.CustomVariants,
		TextMatchPercentage: matchPercentage,
		AutomaticVariants:   c.AutomaticVariants,
	}
}

type Upstream struct {
	Health        *UpstreamHealth     `json:"health,omitempty"`
	ID            string              `json:"id"`
	Name          string              `json:"name"`
	Type          string              `json:"type"` // legacy identity hint, not a protocol filter
	BaseURL       string              `json:"base_url"`
	APIKeys       []string            `json:"api_keys,omitempty"`
	Models        []string            `json:"models"`
	ModelAliases  map[string][]string `json:"model_aliases,omitempty"`
	BlockedModels []string            `json:"blocked_models,omitempty"`
	// AllowedModels is the whitelist counterpart of BlockedModels: when set,
	// only these model patterns are visible and routable on this upstream.
	AllowedModels []string `json:"allowed_models,omitempty"`
	HiddenInvalid bool     `json:"hidden_invalid,omitempty"`
	// Fingerprinted credentials map to exact raw routes, not entire model families.
	KeyBlockedModels map[string][]string `json:"key_blocked_models,omitempty"`
	Priority         int                 `json:"priority"`
	Enabled          bool                `json:"enabled"`
	FailCodes        []int               `json:"-"` // retired; ignored on disk and never emitted or routed
	// AuthMode: "swap" (use api_key), "passthrough" (keep client auth as-is),
	// "none" (no auth), "oauth" (fetch bearer via client_credentials).
	AuthMode string    `json:"auth_mode,omitempty"`
	OAuth    *OAuthCfg `json:"oauth,omitempty"`
	UseProxy bool      `json:"use_proxy,omitempty"`

	ModelsRefreshedAt  time.Time `json:"models_refreshed_at,omitempty"`
	ModelsRefreshError string    `json:"models_refresh_error,omitempty"`
}

// UnmarshalJSON accepts the legacy singular api_key field while keeping
// api_keys as the only canonical field emitted by json.Marshal.
func (u *Upstream) UnmarshalJSON(data []byte) error {
	type plain Upstream
	var in struct {
		*plain
		LegacyAPIKey string `json:"api_key"`
	}
	in.plain = (*plain)(u)
	if err := json.Unmarshal(data, &in); err != nil {
		return err
	}
	u.APIKeys = NormalizeAPIKeys(append(u.APIKeys, in.LegacyAPIKey))
	return nil
}

type OAuthCfg struct {
	TokenURL     string `json:"token_url"`
	ClientID     string `json:"client_id,omitempty"`
	ClientSecret string `json:"client_secret,omitempty"`
	Scope        string `json:"scope,omitempty"`
}

type ProxyEntry struct {
	URL       string    `json:"url"`
	Source    string    `json:"source,omitempty"`
	Working   bool      `json:"working"`
	Excluded  bool      `json:"excluded"`
	Country   string    `json:"country,omitempty"`
	City      string    `json:"city,omitempty"`
	Region    string    `json:"region,omitempty"`
	IP        string    `json:"ip,omitempty"`
	LatencyMS int64     `json:"latency_ms"`
	Error     string    `json:"error,omitempty"`
	LastCheck time.Time `json:"last_check,omitempty"`
}

type ProxyCfg struct {
	Enabled          bool          `json:"enabled"`
	CheckURL         string        `json:"check_url"` // exit-IP canary
	ExcludeCountries []string      `json:"exclude_countries"`
	PublicSources    []string      `json:"public_sources,omitempty"`
	List             []*ProxyEntry `json:"list"`
}

const (
	APIKeyTypeUse        = "use"
	APIKeyTypeManagement = "management"
)

type APIKey struct {
	ID            string   `json:"id"`
	Name          string   `json:"name"`
	Key           string   `json:"key,omitempty"`
	Type          string   `json:"type,omitempty"` // "use" (default) or "management"
	Enabled       bool     `json:"enabled"`
	AllowedModels []string `json:"allowed_models"`
	// BlockedModels is the blacklist counterpart of AllowedModels: a matching
	// model is refused for this key even when whitelists would allow it.
	BlockedModels []string                  `json:"blocked_models,omitempty"`
	RPM           int                       `json:"rpm"`
	RPD           int                       `json:"rpd"`
	TPD           int                       `json:"tpd"`
	Permissions   *KeyManagementPermissions `json:"permissions,omitempty"`
	CreatedAt     time.Time                 `json:"created_at"`
	LastUsed      time.Time                 `json:"last_used,omitempty"`
}

func (k *APIKey) IsManagement() bool {
	return k != nil && strings.EqualFold(strings.TrimSpace(k.Type), APIKeyTypeManagement)
}

func (k *APIKey) EffectiveType() string {
	if k.IsManagement() {
		return APIKeyTypeManagement
	}
	return APIKeyTypeUse
}

func (k *APIKey) EffectivePermissions() KeyManagementPermissions {
	if k == nil || k.Permissions == nil {
		return KeyManagementPermissions{}
	}
	return *k.Permissions
}

type Config struct {
	CredentialsRevision string            `json:"credentials_revision,omitempty"`
	Routing             RoutingCfg        `json:"routing"`
	AutoModelsDiscovery bool              `json:"auto_models_discovery"`
	Server              ServerCfg         `json:"server"`
	Usage               UsageCfg          `json:"usage"`
	ModelDiscovery      ModelDiscoveryCfg `json:"model_discovery"`
	Models              ModelsCfg         `json:"models"`
	TierPricing         TierPricingCfg    `json:"tier_pricing"`
	Dubias              DubiasCfg         `json:"dubias"`
	Proxies             ProxyCfg          `json:"proxies"`
	Upstreams           []*Upstream       `json:"upstreams"`
	APIKeys             []*APIKey         `json:"api_keys"`
	CachedRoutes        []CachedRoute     `json:"cached_routes,omitempty"`
	// Combos are user-made model names that stand for an ordered list of models.
	Combos []*ModelCombo `json:"combos,omitempty"`
}

// DefaultAdminPassword is the admin panel password of a fresh install. It is
// filled in at start-up, not in Default(), so an old admin token still migrates.
const DefaultAdminPassword = "admin"

func Default() *Config {
	dailyDubias := true
	return &Config{
		Routing: DefaultRouting(),
		Server: ServerCfg{
			OpenAI:    ListenerCfg{Enabled: true, Port: 8080, Path: "/v1"},
			Anthropic: ListenerCfg{Enabled: true, Port: 8081, Path: "/v1"},
			Admin:     AdminCfg{Enabled: true, Port: 8082, Path: "/", Username: "admin"},
		},
		Usage: UsageCfg{
			Enabled: true,
		},
		ModelDiscovery: ModelDiscoveryCfg{Enabled: true, RefreshIntervalMinutes: 60, AutoFixProblems: true, Parallelism: 8},
		Models:         ModelsCfg{TextMatchPercentage: modelalias.DefaultTextMatchPercentage},
		TierPricing:    TierPricingCfg{Enabled: true, RefreshIntervalMinutes: 60},
		Dubias:         DubiasCfg{DailyCheck: &dailyDubias},
		Proxies: ProxyCfg{
			Enabled:          false,
			CheckURL:         "https://api.ipify.org",
			ExcludeCountries: []string{},
			List:             []*ProxyEntry{},
		},
		Upstreams: []*Upstream{},
		APIKeys:   []*APIKey{},
	}
}

type Manager struct {
	path   string
	mu     sync.RWMutex
	cfg    *Config
	active atomic.Pointer[Config]
	// lastWritten is the plain text of the file as this process last wrote it.
	// Observations that change nothing then cost no encryption and no disk write.
	lastWritten []byte
}

func Load(path string) (*Manager, error) {
	m := &Manager{path: path}
	// Services and containers may have no home directory; keep the key beside
	// the config there rather than refusing to start.
	if dir := filepath.Dir(path); dir != "" {
		vault.SetFallbackKeyDir(dir)
	}
	cfg := Default()
	loaded, wasSealed := false, false
	var original []byte
	if b, sealed, err := readConfig(path, cfg); err == nil {
		loaded, wasSealed, original = true, sealed, b

	} else {
		if !os.IsNotExist(err) {
			// Never treat an unreadable file as empty: that could overwrite keys.
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
		if _, vaultErr := os.Stat(credentialsPath(path)); vaultErr == nil {
			return nil, fmt.Errorf("settings file %s is missing but its credential store exists; restore the settings file before starting", path)
		} else if !os.IsNotExist(vaultErr) {
			return nil, fmt.Errorf("check credentials for %s: %w", path, vaultErr)
		}
		if err := m.persist(cfg); err != nil {
			return nil, err
		}
	}
	cfg.Server.Admin.Enabled = true
	cfg.Server.Admin.Path = NormalizeAdminPath(cfg.Server.Admin.Path)
	normalizeModelDiscovery(&cfg.ModelDiscovery)
	normalizeTierPricing(&cfg.TierPricing)
	normalizeUpstreams(cfg)
	cfg.Combos = NormalizeCombos(cfg.Combos)
	if err := cfg.Routing.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.Models.Validate(); err != nil {
		return nil, err
	}
	if err := ValidateCombos(cfg.Combos); err != nil {
		return nil, err
	}
	if loaded {
		public, _, err := splitCredentials(cfg)
		if err != nil {
			return nil, err
		}
		canonical, _ := json.MarshalIndent(public, "", "  ")
		// Legacy sealed and plaintext files are migrated to split storage.
		if wasSealed || cfg.CredentialsRevision == "" || !bytes.Equal(bytes.TrimSpace(original), bytes.TrimSpace(canonical)) {
			if err := m.persist(cfg); err != nil {
				return nil, err
			}
		} else {
			m.lastWritten = canonical
		}
	}
	m.cfg = cfg
	m.active.Store(cfg)
	return m, nil
}

func (m *Manager) Get() *Config { return m.active.Load() }

// Path is the absolute location of the settings file in use by this process.
func (m *Manager) Path() string {
	absolute, err := filepath.Abs(m.path)
	if err != nil {
		return m.path
	}
	return absolute
}

// ReadFile returns a complete logical config, including credentials. Tools
// must treat this result as sensitive and use WriteFile to save it again.
func ReadFile(path string) ([]byte, error) {
	cfg := Default()
	if _, _, err := readConfig(path, cfg); err != nil {
		return nil, err
	}
	return json.MarshalIndent(cfg, "", "  ")
}

// ExportFile produces a self-contained plaintext config for transfer. The
// destination must create its own credential generation and vault.
func ExportFile(path string) ([]byte, error) {
	cfg := Default()
	if _, _, err := readConfig(path, cfg); err != nil {
		return nil, err
	}
	cfg.CredentialsRevision = ""
	return json.MarshalIndent(cfg, "", "  ")
}

// WriteFile splits a complete logical config into readable settings and the
// encrypted credential store. It atomically replaces each file in order.
func WriteFile(path string, plain []byte) error {
	var cfg Config
	if err := json.Unmarshal(plain, &cfg); err != nil {
		return err
	}
	_, err := writeSplit(path, &cfg, nil)
	return err
}

func (m *Manager) persist(cfg *Config) error {
	plain, err := writeSplit(m.path, cfg, m.lastWritten)
	if err != nil {
		return err
	}
	m.lastWritten = plain
	return nil
}

// Update applies a mutation under lock, persists, and atomically publishes.
func (m *Manager) Update(fn func(*Config) error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur := m.cfg
	next := *cur // shallow copy
	next.Upstreams = cloneUpstreams(cur.Upstreams)
	next.APIKeys = cloneAPIKeys(cur.APIKeys)
	next.Proxies = cloneProxies(cur.Proxies)
	next.Combos = cloneCombos(cur.Combos)
	if err := fn(&next); err != nil {
		return err
	}
	if err := next.Routing.Validate(); err != nil {
		return err
	}
	if err := next.Models.Validate(); err != nil {
		return err
	}
	next.Combos = NormalizeCombos(next.Combos)
	if err := ValidateCombos(next.Combos); err != nil {
		return err
	}
	next.Server.Admin.Enabled = true
	next.Server.Admin.Path = NormalizeAdminPath(next.Server.Admin.Path)
	normalizeModelDiscovery(&next.ModelDiscovery)
	normalizeTierPricing(&next.TierPricing)
	normalizeUpstreams(&next)
	if err := m.persist(&next); err != nil {
		return err
	}
	m.cfg = &next
	m.active.Store(&next)
	return nil
}

// Mutate applies an in-memory-only mutation (no disk persist). Used for
// hot counters like last_used.
func (m *Manager) Mutate(fn func(*Config)) {
	m.mu.Lock()
	defer m.mu.Unlock()
	next := *m.cfg
	next.Upstreams = cloneUpstreams(m.cfg.Upstreams)
	next.APIKeys = cloneAPIKeys(m.cfg.APIKeys)
	next.Proxies = cloneProxies(m.cfg.Proxies)
	next.Combos = cloneCombos(m.cfg.Combos)
	fn(&next)
	next.Server.Admin.Enabled = true
	next.Server.Admin.Path = NormalizeAdminPath(next.Server.Admin.Path)
	normalizeModelDiscovery(&next.ModelDiscovery)
	normalizeTierPricing(&next.TierPricing)
	normalizeUpstreams(&next)
	m.cfg = &next
	m.active.Store(&next)
}

// Watch polls file mtime and reloads when the file changed on disk.
func (m *Manager) Watch(interval time.Duration) {
	go func() {
		var last time.Time
		if st, err := os.Stat(m.path); err == nil {
			last = st.ModTime()
		}
		t := time.NewTicker(interval)
		defer t.Stop()
		for range t.C {
			func() {
				// Serialize the entire disk read through publication with Update.
				// Locking only publication can resurrect keys from a stale file.
				m.mu.Lock()
				defer m.mu.Unlock()
				st, err := os.Stat(m.path)
				if err != nil || !st.ModTime().After(last) {
					return
				}
				last = st.ModTime()
				cfg := *Default()
				_, _, err = readConfig(m.path, &cfg)
				if err != nil {
					log.Printf("[config] reload rejected: %v", err)
					return
				}
				if err := cfg.Routing.Validate(); err != nil {
					log.Printf("[config] routing reload rejected: %v", err)
					return
				}
				if err := cfg.Models.Validate(); err != nil {
					log.Printf("[config] models reload rejected: %v", err)
					return
				}
				cfg.Server.Admin.Enabled = true
				cfg.Server.Admin.Path = NormalizeAdminPath(cfg.Server.Admin.Path)
				normalizeModelDiscovery(&cfg.ModelDiscovery)
				normalizeTierPricing(&cfg.TierPricing)
				normalizeUpstreams(&cfg)
				m.cfg = &cfg
				m.active.Store(&cfg)
				m.lastWritten = nil // the file no longer matches our last write
			}()
		}
	}()
}

// normalizeUpstreamURLs repairs base_urls that were saved with a wrapper
// (OmniRoute paste format @url:`https://host:port/v1`, stray quotes/backticks).
func normalizeUpstreams(cfg *Config) {
	kept := cfg.Upstreams[:0]
	for _, up := range cfg.Upstreams {
		if up == nil {
			continue
		}
		if cleaned := NormalizeBaseURL(up.BaseURL); cleaned != up.BaseURL {
			up.BaseURL = cleaned
		}
		if up.Health != nil && up.Health.Identity != up.RoutingIdentity() {
			up.Health = nil
		}
		up.APIKeys = NormalizeAPIKeys(up.APIKeys)
		up.Models, up.ModelAliases = modelalias.Normalize(up.Models, up.ModelAliases)
		if up.Health != nil && up.Health.KeyResponses != nil {
			up.Health.KeyResponses = PruneKeyResponses(up, up.Health.KeyResponses, time.Now())
		}
		kept = append(kept, up)
	}
	cfg.Upstreams = kept
	cfg.Upstreams, _, _ = ConsolidateExactUpstreams(cfg.Upstreams)
	normalizeCachedRoutes(cfg)
}

func cloneUpstreams(in []*Upstream) []*Upstream {
	out := make([]*Upstream, 0, len(in))
	for _, up := range in {
		if up == nil {
			out = append(out, nil)
			continue
		}
		cp := *up
		if up.Health != nil {
			health := *up.Health
			if health.LastSuccessAt != nil {
				value := *health.LastSuccessAt
				health.LastSuccessAt = &value
			}
			if health.LastFailureAt != nil {
				value := *health.LastFailureAt
				health.LastFailureAt = &value
			}
			health.ModelPerformance = cloneModelPerformance(health.ModelPerformance)
			health.KeyResponses = CloneKeyResponses(health.KeyResponses)
			cp.Health = &health
		}
		cp.APIKeys = append([]string(nil), up.APIKeys...)
		cp.Models = append([]string(nil), up.Models...)
		cp.ModelAliases = CloneModelAliases(up.ModelAliases)
		cp.BlockedModels = append([]string(nil), up.BlockedModels...)
		cp.KeyBlockedModels = CloneModelAliases(up.KeyBlockedModels)
		cp.FailCodes = append([]int(nil), up.FailCodes...)
		if up.OAuth != nil {
			oauth := *up.OAuth
			cp.OAuth = &oauth
		}
		out = append(out, &cp)
	}
	return out
}

func cloneAPIKeys(in []*APIKey) []*APIKey {
	out := make([]*APIKey, len(in))
	for i, key := range in {
		if key == nil {
			continue
		}
		copy := *key
		copy.AllowedModels = append([]string(nil), key.AllowedModels...)
		copy.BlockedModels = append([]string(nil), key.BlockedModels...)
		if key.Permissions != nil {
			perms := *key.Permissions
			copy.Permissions = &perms
		}
		out[i] = &copy
	}
	return out
}

func cloneProxies(in ProxyCfg) ProxyCfg {
	out := in
	out.ExcludeCountries = append([]string(nil), in.ExcludeCountries...)
	out.PublicSources = append([]string(nil), in.PublicSources...)
	out.List = make([]*ProxyEntry, len(in.List))
	for i, proxy := range in.List {
		if proxy != nil {
			copy := *proxy
			out.List[i] = &copy
		}
	}
	return out
}

func CloneModelAliases(in map[string][]string) map[string][]string {
	if in == nil {
		return nil
	}
	out := make(map[string][]string, len(in))
	for model, aliases := range in {
		out[model] = append([]string(nil), aliases...)
	}
	return out
}

func normalizeModelDiscovery(cfg *ModelDiscoveryCfg) {
	cfg.Parallelism = cfg.Workers()
	if cfg.RefreshIntervalMinutes <= 0 {
		cfg.RefreshIntervalMinutes = 60
	}
	// HTTP/HTTPS auto-detection is a default behavior, not a user-facing toggle.
	cfg.AutoFixProblems = true
}

// normalizeTierPricing keeps the refresh cadence inside a polite band and
// cleans configured source URLs.
func normalizeTierPricing(cfg *TierPricingCfg) {
	if cfg.RefreshIntervalMinutes < 15 {
		cfg.RefreshIntervalMinutes = 60
	}
	if len(cfg.Sources) > 0 {
		seen := make(map[string]bool, len(cfg.Sources))
		cleaned := make([]string, 0, len(cfg.Sources))
		for _, src := range cfg.Sources {
			src = strings.TrimSpace(src)
			if src == "" || seen[src] {
				continue
			}
			seen[src] = true
			cleaned = append(cleaned, src)
		}
		cfg.Sources = cleaned
	}
}

// NormalizeAdminPath returns a clean absolute URL path for the admin panel.
func NormalizeAdminPath(value string) string {
	value = strings.TrimSpace(value)
	if value == "" {
		return "/"
	}
	if strings.ContainsAny(value, "?#\\") || strings.ContainsRune(value, 0) {
		return "/"
	}
	if !strings.HasPrefix(value, "/") {
		value = "/" + value
	}
	value = pathpkg.Clean(value)
	if value == "." || value == "" {
		return "/"
	}
	return value
}
