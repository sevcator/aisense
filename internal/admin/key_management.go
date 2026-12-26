package admin

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/protocol"
)

const (
	keyManagementAPIBase = "/api/v1"
)

var (
	errManagementProviderNotFound = errors.New("provider not found")
	errManagementProviderExists   = errors.New("provider already exists for this base_url")
	errManagementKeyNotFound      = errors.New("API key not found")
)

type managementTestProxy interface {
	TestRequest(context.Context, *config.Upstream, string, string, []byte) (*http.Response, error)
}

func isKeyManagementAPIPath(path string) bool {
	return path == keyManagementAPIBase || strings.HasPrefix(path, keyManagementAPIBase+"/")
}

// keyManagementBearer accepts only the Authorization header. Tokens in URLs
// would be copied into browser history, access logs and referrer headers.
func keyManagementBearer(r *http.Request) string {
	values := r.Header.Values("Authorization")
	if len(values) != 1 {
		return ""
	}
	fields := strings.Fields(values[0])
	if len(fields) != 2 || !strings.EqualFold(fields[0], "Bearer") {
		return ""
	}
	return fields[1]
}

func managementTokenMatches(configured, supplied string) bool {
	if configured == "" || supplied == "" {
		return false
	}
	want := sha256.Sum256([]byte(configured))
	got := sha256.Sum256([]byte(supplied))
	return subtle.ConstantTimeCompare(want[:], got[:]) == 1
}

func keyManagementPermissionEnabled(p config.KeyManagementPermissions, permission string) bool {
	switch permission {
	case "add_api_keys":
		return p.AddAPIKeys
	case "test_api_keys":
		return p.TestAPIKeys
	case "delete_api_keys":
		return p.DeleteAPIKeys
	case "view_api_keys":
		return p.ViewAPIKeys
	case "create_aisense_api_keys":
		return p.CreateAISenseAPIKeys
	case "delete_aisense_api_keys":
		return p.DeleteAISenseAPIKeys
	case "view_aisense_api_keys":
		return p.ViewAISenseAPIKeys
	case "view_api_providers":
		return p.ViewAPIProviders
	case "create_api_providers":
		return p.CreateAPIProviders
	case "delete_api_providers":
		return p.DeleteAPIProviders
	case "change_aisense_config":
		return p.ChangeAISenseConfig
	default:
		return false
	}
}

func keyManagementAPIError(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]string{"error": message})
}

func decodeKeyManagementJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		keyManagementAPIError(w, http.StatusUnsupportedMediaType, "application/json required")
		return false
	}
	d := json.NewDecoder(http.MaxBytesReader(w, r.Body, limit))
	d.DisallowUnknownFields()
	if err := d.Decode(dst); err != nil {
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			keyManagementAPIError(w, http.StatusRequestEntityTooLarge, "request body too large")
		} else {
			keyManagementAPIError(w, http.StatusBadRequest, "invalid JSON")
		}
		return false
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		keyManagementAPIError(w, http.StatusBadRequest, "unexpected trailing JSON")
		return false
	}
	return true
}

func decodeAdminKeyManagementJSON(w http.ResponseWriter, r *http.Request, limit int64, dst any) bool {
	if !sameOrigin(r) {
		keyManagementAPIError(w, http.StatusForbidden, "same-origin request required")
		return false
	}
	return decodeKeyManagementJSON(w, r, limit, dst)
}

func requireKeyManagementPermission(w http.ResponseWriter, permissions config.KeyManagementPermissions, permission string) bool {
	if keyManagementPermissionEnabled(permissions, permission) {
		return true
	}
	keyManagementAPIError(w, http.StatusForbidden, "permission denied")
	return false
}

func writeKeyManagementMethodNotAllowed(w http.ResponseWriter, allowed string) {
	w.Header().Set("Allow", allowed)
	keyManagementAPIError(w, http.StatusMethodNotAllowed, "method not allowed")
}

func authenticateManagementRequest(cfg *config.Config, bearer string) (config.KeyManagementPermissions, string, bool) {
	if bearer == "" {
		return config.KeyManagementPermissions{}, "", false
	}
	if managementTokenMatches(cfg.Server.Admin.KeyManagementToken, bearer) {
		return cfg.Server.Admin.KeyManagementPermissions, "", true
	}
	for _, key := range cfg.APIKeys {
		if key != nil && key.Enabled && key.IsManagement() && managementTokenMatches(key.Key, bearer) {
			return key.EffectivePermissions(), key.ID, true
		}
	}
	return config.KeyManagementPermissions{}, "", false
}

// handleKeyManagementAPI serves the scoped, bearer-authenticated integration
// API. It is intentionally separate from /admin/api, which remains session
// authenticated and grants full operator access.
func (s *Server) handleKeyManagementAPI(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Referrer-Policy", "no-referrer")
	cfg := s.Cfg.Get()
	permissions, mgmtKeyID, ok := authenticateManagementRequest(cfg, keyManagementBearer(r))
	if !ok {
		keyManagementAPIError(w, http.StatusUnauthorized, "authorization required")
		return
	}
	if mgmtKeyID != "" {
		now := time.Now()
		s.Cfg.Mutate(func(c *config.Config) {
			for _, k := range c.APIKeys {
				if k != nil && k.ID == mgmtKeyID {
					k.LastUsed = now
					return
				}
			}
		})
	}

	path := strings.TrimPrefix(r.URL.Path, keyManagementAPIBase)
	path = strings.TrimPrefix(path, "/")
	parts := []string{}
	if path != "" {
		parts = strings.Split(path, "/")
	}

	if len(parts) == 1 && parts[0] == "config" {
		if r.Method != http.MethodPatch {
			writeKeyManagementMethodNotAllowed(w, http.MethodPatch)
			return
		}
		if !requireKeyManagementPermission(w, permissions, "change_aisense_config") {
			return
		}
		s.changeAISenseConfig(w, r)
		return
	}

	if len(parts) == 1 && parts[0] == "providers" {
		switch r.Method {
		case http.MethodGet:
			if !requireKeyManagementPermission(w, permissions, "view_api_providers") {
				return
			}
			s.listManagementProviders(w)
		case http.MethodPost:
			if !requireKeyManagementPermission(w, permissions, "create_api_providers") {
				return
			}
			s.createManagementProvider(w, r)
		default:
			writeKeyManagementMethodNotAllowed(w, "GET, POST")
		}
		return
	}

	if len(parts) == 2 && parts[0] == "providers" {
		if r.Method != http.MethodDelete {
			writeKeyManagementMethodNotAllowed(w, http.MethodDelete)
			return
		}
		if !requireKeyManagementPermission(w, permissions, "delete_api_providers") {
			return
		}
		s.deleteManagementProvider(w, parts[1])
		return
	}

	if len(parts) == 3 && parts[0] == "providers" && parts[2] == "keys" {
		switch r.Method {
		case http.MethodGet:
			if !requireKeyManagementPermission(w, permissions, "view_api_keys") {
				return
			}
			s.listManagementProviderKeys(w, parts[1])
		case http.MethodPost:
			if !requireKeyManagementPermission(w, permissions, "add_api_keys") {
				return
			}
			s.addManagementProviderKeys(w, r, parts[1])
		case http.MethodDelete:
			if !requireKeyManagementPermission(w, permissions, "delete_api_keys") {
				return
			}
			s.deleteManagementProviderKey(w, r, parts[1])
		default:
			writeKeyManagementMethodNotAllowed(w, "GET, POST, DELETE")
		}
		return
	}

	if len(parts) == 3 && parts[0] == "providers" && parts[2] == "test" {
		if r.Method != http.MethodPost {
			writeKeyManagementMethodNotAllowed(w, http.MethodPost)
			return
		}
		if !requireKeyManagementPermission(w, permissions, "test_api_keys") {
			return
		}
		s.testManagementProviderKey(w, r, parts[1])
		return
	}

	if len(parts) == 1 && parts[0] == "aisense-keys" {
		switch r.Method {
		case http.MethodGet:
			if !requireKeyManagementPermission(w, permissions, "view_aisense_api_keys") {
				return
			}
			s.listManagementAISenseKeys(w)
		case http.MethodPost:
			if !requireKeyManagementPermission(w, permissions, "create_aisense_api_keys") {
				return
			}
			s.createManagementAISenseKey(w, r)
		default:
			writeKeyManagementMethodNotAllowed(w, "GET, POST")
		}
		return
	}

	if len(parts) == 2 && parts[0] == "aisense-keys" {
		if r.Method != http.MethodDelete {
			writeKeyManagementMethodNotAllowed(w, http.MethodDelete)
			return
		}
		if !requireKeyManagementPermission(w, permissions, "delete_aisense_api_keys") {
			return
		}
		s.deleteManagementAISenseKey(w, parts[1])
		return
	}

	keyManagementAPIError(w, http.StatusNotFound, "not found")
}

func (s *Server) keyManagementStatus(w http.ResponseWriter) {
	admin := s.Cfg.Get().Server.Admin
	tokenHint := ""
	if admin.KeyManagementToken != "" {
		n := min(len(admin.KeyManagementToken), len("aisense_mgmt_")+8)
		tokenHint = admin.KeyManagementToken[:n] + "…"
	}
	s.writeJSON(w, http.StatusOK, map[string]any{
		"configured":    admin.KeyManagementToken != "",
		"token_hint":    tokenHint,
		"permissions":   admin.KeyManagementPermissions,
		"api_base_path": keyManagementAPIBase,
	})
}

func newKeyManagementToken() (string, error) {
	var secret [32]byte
	if _, err := rand.Read(secret[:]); err != nil {
		return "", err
	}
	return "aisense_mgmt_" + hex.EncodeToString(secret[:]), nil
}

func (s *Server) generateKeyManagementToken(w http.ResponseWriter, r *http.Request) {
	var in struct{}
	if !decodeAdminKeyManagementJSON(w, r, 4096, &in) {
		return
	}
	token, err := newKeyManagementToken()
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "token generation failed"})
		return
	}
	if err := s.Cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementToken = token
		return nil
	}); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "token save failed"})
		return
	}
	// This is the only response containing the full token. It is never returned
	// by the status endpoint or included in config state.
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "token": token})
}

func (s *Server) revokeKeyManagementToken(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		s.writeJSON(w, http.StatusForbidden, map[string]string{"error": "same-origin request required"})
		return
	}
	if err := s.Cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementToken = ""
		for _, key := range c.APIKeys {
			if key != nil && key.ID == "aisense-management-legacy" {
				key.Enabled = false
			}
		}
		return nil
	}); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "token revoke failed"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func (s *Server) saveKeyManagementPermissions(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Permissions *config.KeyManagementPermissions `json:"permissions"`
	}
	if !decodeAdminKeyManagementJSON(w, r, 4096, &in) {
		return
	}
	if in.Permissions == nil {
		s.writeJSON(w, http.StatusBadRequest, map[string]string{"error": "permissions are required"})
		return
	}
	if err := s.Cfg.Update(func(c *config.Config) error {
		c.Server.Admin.KeyManagementPermissions = *in.Permissions
		return nil
	}); err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "permissions save failed"})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "permissions": *in.Permissions})
}

type aisenseConfigModelDiscoveryPatch struct {
	Enabled                *bool `json:"enabled"`
	RefreshIntervalMinutes *int  `json:"refresh_interval_minutes"`
	Parallelism            *int  `json:"parallelism"`
	IgnoreCertErrors       *bool `json:"ignore_cert_errors"`
}

type aisenseConfigModelsPatch struct {
	AutomaticFallback    *bool                     `json:"automatic_fallback"`
	AutomaticVariants    *bool                     `json:"automatic_variants"`
	TextMatchPercentage  *int                      `json:"text_match_percentage"`
	ReasoningVariants    *bool                     `json:"reasoning_variants"`
	PreferOtherVariants  *bool                     `json:"prefer_other_variants"`
	FastMode             *bool                     `json:"fast_mode"`
	CodexVariants        *bool                     `json:"codex_variants"`
	DateVariants         *bool                     `json:"date_variants"`
	BadVariants          *bool                     `json:"bad_variants"`
	VariantOrder         []string                  `json:"variant_order"`
	CustomVariants       []string                  `json:"custom_variants"`
	VariantLevels        []modelalias.VariantLevel `json:"variant_levels"`
	TierIgnoredModels    []string                  `json:"tier_ignored_models"`
	TierAgentFilter      *bool                     `json:"tier_agent_filter"`
	TierAgentAllowModels []string                  `json:"tier_agent_allow_models"`
	VisionFallbacks      json.RawMessage           `json:"vision_fallbacks"`
}

type aisenseConfigTierPricingPatch struct {
	Enabled                *bool    `json:"enabled"`
	RefreshIntervalMinutes *int     `json:"refresh_interval_minutes"`
	Sources                []string `json:"sources"`
}

// aisenseConfigPatch deliberately omits server, proxies, upstreams, API keys,
// combos, and credentials. Those require operator access or their own scopes.
type aisenseConfigPatch struct {
	Routing             json.RawMessage                   `json:"routing"`
	AutoModelsDiscovery *bool                             `json:"auto_models_discovery"`
	Usage               *config.UsageCfg                  `json:"usage"`
	ModelDiscovery      *aisenseConfigModelDiscoveryPatch `json:"model_discovery"`
	Models              *aisenseConfigModelsPatch         `json:"models"`
	TierPricing         *aisenseConfigTierPricingPatch    `json:"tier_pricing"`
}

func (in aisenseConfigPatch) empty() bool {
	return len(in.Routing) == 0 &&
		in.AutoModelsDiscovery == nil &&
		in.Usage == nil &&
		in.ModelDiscovery == nil &&
		in.Models == nil &&
		in.TierPricing == nil
}

func decodePatchedRouting(raw json.RawMessage, current config.RoutingCfg) (config.RoutingCfg, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return current, errors.New("routing must be an object")
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&current); err != nil {
		return current, err
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return current, errors.New("unexpected trailing routing JSON")
	}
	if err := current.Validate(); err != nil {
		return current, err
	}
	return current, nil
}

func cloneAISenseVariantLevels(levels []modelalias.VariantLevel) []modelalias.VariantLevel {
	out := make([]modelalias.VariantLevel, len(levels))
	for i, level := range levels {
		out[i] = modelalias.VariantLevel{
			Suffixes: append([]string(nil), level.Suffixes...),
			Prefixes: append([]string(nil), level.Prefixes...),
			Enabled:  level.Enabled,
		}
	}
	return out
}

func decodeVisionFallbacks(raw json.RawMessage) (map[string][]string, error) {
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil, nil
	}
	var fallbacks map[string][]string
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&fallbacks); err != nil {
		return nil, err
	}
	var trailing any
	if err := d.Decode(&trailing); err != io.EOF {
		return nil, errors.New("unexpected trailing vision_fallbacks JSON")
	}
	if fallbacks == nil {
		return nil, errors.New("vision_fallbacks must be an object or null")
	}
	out := make(map[string][]string, len(fallbacks))
	for model, names := range fallbacks {
		model = strings.TrimSpace(model)
		if model == "" {
			return nil, errors.New("vision_fallbacks model names cannot be empty")
		}
		out[model] = normalizeStringList(names)
	}
	return out, nil
}

func (s *Server) changeAISenseConfig(w http.ResponseWriter, r *http.Request) {
	var in aisenseConfigPatch
	if !decodeKeyManagementJSON(w, r, 64<<10, &in) {
		return
	}
	if in.empty() {
		keyManagementAPIError(w, http.StatusBadRequest, "at least one supported aisense setting is required")
		return
	}
	if in.ModelDiscovery != nil {
		if in.ModelDiscovery.RefreshIntervalMinutes != nil &&
			(*in.ModelDiscovery.RefreshIntervalMinutes < 1 || *in.ModelDiscovery.RefreshIntervalMinutes > 525600) {
			keyManagementAPIError(w, http.StatusBadRequest, "model_discovery.refresh_interval_minutes must be between 1 and 525600")
			return
		}
		if in.ModelDiscovery.Parallelism != nil && (*in.ModelDiscovery.Parallelism < 1 || *in.ModelDiscovery.Parallelism > 32) {
			keyManagementAPIError(w, http.StatusBadRequest, "model_discovery.parallelism must be between 1 and 32")
			return
		}
	}
	if in.TierPricing != nil {
		if in.TierPricing.RefreshIntervalMinutes != nil &&
			(*in.TierPricing.RefreshIntervalMinutes < 15 || *in.TierPricing.RefreshIntervalMinutes > 525600) {
			keyManagementAPIError(w, http.StatusBadRequest, "tier_pricing.refresh_interval_minutes must be between 15 and 525600")
			return
		}
		if len(in.TierPricing.Sources) > 0 {
			validated, err := validateTierSources(in.TierPricing.Sources)
			if err != nil {
				keyManagementAPIError(w, http.StatusBadRequest, err.Error())
				return
			}
			in.TierPricing.Sources = validated
		}
	}
	if in.Models != nil && len(in.Models.VisionFallbacks) > 0 {
		if _, err := decodeVisionFallbacks(in.Models.VisionFallbacks); err != nil {
			keyManagementAPIError(w, http.StatusBadRequest, "invalid models.vision_fallbacks")
			return
		}
	}
	if in.Models != nil && in.Models.TextMatchPercentage != nil &&
		!modelalias.ValidTextMatchPercentage(*in.Models.TextMatchPercentage) {
		keyManagementAPIError(w, http.StatusBadRequest, "models.text_match_percentage must be between 90 and 100")
		return
	}
	if len(in.Routing) > 0 {
		if _, err := decodePatchedRouting(in.Routing, s.Cfg.Get().Routing); err != nil {
			keyManagementAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
	}

	err := s.Cfg.Update(func(c *config.Config) error {
		if len(in.Routing) > 0 {
			routing, err := decodePatchedRouting(in.Routing, c.Routing)
			if err != nil {
				return err
			}
			c.Routing = routing
		}
		if in.AutoModelsDiscovery != nil {
			c.AutoModelsDiscovery = *in.AutoModelsDiscovery
		}
		if in.Usage != nil {
			c.Usage = *in.Usage
		}
		if in.ModelDiscovery != nil {
			if in.ModelDiscovery.Enabled != nil {
				c.ModelDiscovery.Enabled = *in.ModelDiscovery.Enabled
			}
			if in.ModelDiscovery.RefreshIntervalMinutes != nil {
				c.ModelDiscovery.RefreshIntervalMinutes = *in.ModelDiscovery.RefreshIntervalMinutes
			}
			if in.ModelDiscovery.Parallelism != nil {
				c.ModelDiscovery.Parallelism = *in.ModelDiscovery.Parallelism
			}
			if in.ModelDiscovery.IgnoreCertErrors != nil {
				c.ModelDiscovery.IgnoreCertErrors = *in.ModelDiscovery.IgnoreCertErrors
			}
		}
		if in.Models != nil {
			applyAISenseModelsPatch(&c.Models, in.Models)
		}
		if in.TierPricing != nil {
			if in.TierPricing.Enabled != nil {
				c.TierPricing.Enabled = *in.TierPricing.Enabled
			}
			if in.TierPricing.RefreshIntervalMinutes != nil {
				c.TierPricing.RefreshIntervalMinutes = *in.TierPricing.RefreshIntervalMinutes
			}
			if in.TierPricing.Sources != nil {
				c.TierPricing.Sources = append([]string(nil), in.TierPricing.Sources...)
			}
		}
		return nil
	})
	if err != nil {
		s.writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	s.writeJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

func applyAISenseModelsPatch(dst *config.ModelsCfg, in *aisenseConfigModelsPatch) {
	if in.AutomaticFallback != nil {
		dst.AutomaticFallback = *in.AutomaticFallback
	}
	if in.AutomaticVariants != nil {
		dst.AutomaticVariants = *in.AutomaticVariants
	}
	if in.TextMatchPercentage != nil {
		dst.TextMatchPercentage = *in.TextMatchPercentage
	}
	if in.TierAgentFilter != nil {
		filter := *in.TierAgentFilter
		dst.TierAgentFilter = &filter
	}
	if in.TierAgentAllowModels != nil {
		dst.TierAgentAllowModels = normalizeStringList(in.TierAgentAllowModels)
	}
	if in.TierIgnoredModels != nil {
		dst.TierIgnoredModels = normalizeStringList(in.TierIgnoredModels)
	}
	if in.ReasoningVariants != nil {
		value := *in.ReasoningVariants
		dst.ReasoningVariants = &value
	}
	if in.PreferOtherVariants != nil {
		dst.PreferOtherVariants = *in.PreferOtherVariants
	}
	if in.FastMode != nil {
		dst.FastMode = *in.FastMode
	}
	if in.CodexVariants != nil {
		dst.CodexVariants = *in.CodexVariants
	}
	if in.DateVariants != nil {
		value := *in.DateVariants
		dst.DateVariants = &value
	}
	if in.BadVariants != nil {
		dst.BadVariants = *in.BadVariants
	}
	if in.VariantLevels != nil {
		dst.VariantLevels = cloneAISenseVariantLevels(in.VariantLevels)
		dst.ReasoningVariants = nil
		dst.PreferOtherVariants = false
		dst.FastMode = false
		dst.CodexVariants = false
		dst.DateVariants = nil
		dst.BadVariants = false
		dst.VariantOrder = nil
		dst.CustomVariants = nil
	} else {
		if in.VariantOrder != nil {
			dst.VariantOrder = normalizeStringList(in.VariantOrder)
		}
		if in.CustomVariants != nil {
			dst.CustomVariants = normalizeStringList(in.CustomVariants)
		}
	}
	if len(in.VisionFallbacks) > 0 {
		fallbacks, err := decodeVisionFallbacks(in.VisionFallbacks)
		if err == nil {
			dst.VisionFallbacks = fallbacks
		}
	}
}

func managementProviderBaseURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	u.User = nil
	u.RawQuery = ""
	u.ForceQuery = false
	u.Fragment = ""
	u.RawFragment = ""
	return u.String()
}

func managementProvider(cfg *config.Config, id string) *config.Upstream {
	for _, up := range cfg.Upstreams {
		if up != nil && up.ID == id {
			return up
		}
	}
	return nil
}

func (s *Server) listManagementProviders(w http.ResponseWriter) {
	cfg := s.Cfg.Get()
	providers := make([]map[string]any, 0, len(cfg.Upstreams))
	for _, up := range cfg.Upstreams {
		if up == nil {
			continue
		}
		providers = append(providers, map[string]any{
			"id":            up.ID,
			"name":          up.Name,
			"type":          up.Type,
			"base_url":      managementProviderBaseURL(up.BaseURL),
			"enabled":       up.Enabled,
			"models":        append([]string(nil), up.Models...),
			"api_key_count": len(config.NormalizeAPIKeys(up.APIKeys)),
		})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"providers": providers})
}

type managementProviderCreateInput struct {
	Name    string   `json:"name,omitempty"`
	BaseURL string   `json:"base_url"`
	Type    string   `json:"type,omitempty"`
	Models  []string `json:"models,omitempty"`
	Enabled *bool    `json:"enabled,omitempty"`
}

func (s *Server) createManagementProvider(w http.ResponseWriter, r *http.Request) {
	var in managementProviderCreateInput
	if !decodeKeyManagementJSON(w, r, 64<<10, &in) {
		return
	}
	in.BaseURL = config.NormalizeBaseURL(strings.TrimSpace(in.BaseURL))
	if in.BaseURL == "" || config.ValidateBaseURL(in.BaseURL) != nil {
		keyManagementAPIError(w, http.StatusBadRequest, "base_url must be an absolute HTTP(S) URL without credentials, query, or fragment")
		return
	}
	baseURL, err := url.Parse(in.BaseURL)
	if err != nil || baseURL.User != nil {
		keyManagementAPIError(w, http.StatusBadRequest, "base_url must not contain credentials")
		return
	}
	providerType := strings.ToLower(strings.TrimSpace(in.Type))
	switch providerType {
	case "", "auto":
		providerType = "auto"
	case "openai", "anthropic":
	default:
		keyManagementAPIError(w, http.StatusBadRequest, "type must be auto, openai, or anthropic")
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if len(in.Name) > 120 || strings.ContainsAny(in.Name, "\x00\r\n") {
		keyManagementAPIError(w, http.StatusBadRequest, "name must be at most 120 characters and contain no line breaks")
		return
	}
	enabled := true
	if in.Enabled != nil {
		enabled = *in.Enabled
	}
	models := normalizeStringList(in.Models)
	if len(models) == 0 {
		models = []string{"*"}
	}
	up := config.Upstream{
		Name:    in.Name,
		Type:    providerType,
		BaseURL: in.BaseURL,
		Models:  models,
		Enabled: enabled,
		// A provider created through this route carries no keys yet, so it must
		// not claim to swap a credential it does not have: ModelsVisible() hides
		// a swap upstream with an empty key pool, which leaves the new endpoint
		// invisible, uncached and unrouterable. A keyless provider is "none"
		// until the first key arrives (addManagementProviderKeys flips it back).
		AuthMode: "none",
		Priority: 10,
	}

	createdID := ""
	err = s.Cfg.Update(func(c *config.Config) error {
		identity := config.ExactEndpointIdentity(&up)
		for _, existing := range c.Upstreams {
			if identity != "" && config.ExactEndpointIdentity(existing) == identity {
				return errManagementProviderExists
			}
		}
		up.ID = uniqueUpstreamID(sanitizeImportID(up.BaseURL), c.Upstreams)
		if up.Name == "" {
			up.Name = up.ID
		}
		createdID = up.ID
		c.Upstreams = append(c.Upstreams, &up)
		return nil
	})
	if errors.Is(err, errManagementProviderExists) {
		keyManagementAPIError(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		keyManagementAPIError(w, http.StatusInternalServerError, "provider could not be saved")
		return
	}
	s.queueModelDiscovery([]string{createdID})
	s.writeJSON(w, http.StatusCreated, map[string]any{
		"ok": true,
		"provider": map[string]any{
			"id":            up.ID,
			"name":          up.Name,
			"type":          up.Type,
			"base_url":      managementProviderBaseURL(up.BaseURL),
			"models":        up.Models,
			"enabled":       up.Enabled,
			"auth_mode":     up.AuthMode,
			"api_key_count": 0,
		},
		"models_discovery_queued": true,
	})
}

// deleteManagementProvider removes one provider and its route cache. The
// management API creates providers but could never retire them, so a zero-key
// shell created by accident stayed in the panel forever. Credentials tied to
// the removed id are orphaned inside the sealed vault snapshot and ignored at
// load (applyCredentials iterates the public upstreams), so no vault rewrite is
// needed here.
func (s *Server) deleteManagementProvider(w http.ResponseWriter, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		keyManagementAPIError(w, http.StatusNotFound, "provider not found")
		return
	}
	found := false
	err := s.Cfg.Update(func(c *config.Config) error {
		out := make([]*config.Upstream, 0, len(c.Upstreams))
		for _, up := range c.Upstreams {
			if up != nil && up.ID == id {
				found = true
				continue
			}
			out = append(out, up)
		}
		if !found {
			return errManagementProviderNotFound
		}
		c.Upstreams = out
		kept := make([]config.CachedRoute, 0, len(c.CachedRoutes))
		for _, route := range c.CachedRoutes {
			if route.UpstreamID != id {
				kept = append(kept, route)
			}
		}
		c.CachedRoutes = kept
		return nil
	})
	switch {
	case errors.Is(err, errManagementProviderNotFound):
		keyManagementAPIError(w, http.StatusNotFound, err.Error())
	case err != nil:
		keyManagementAPIError(w, http.StatusInternalServerError, "provider could not be deleted")
	default:
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "provider_id": id})
	}
}

func (s *Server) listManagementProviderKeys(w http.ResponseWriter, id string) {
	up := managementProvider(s.Cfg.Get(), id)
	if up == nil {
		keyManagementAPIError(w, http.StatusNotFound, errManagementProviderNotFound.Error())
		return
	}
	keys := config.NormalizeAPIKeys(up.APIKeys)
	s.writeJSON(w, http.StatusOK, map[string]any{"provider_id": up.ID, "keys": keys})
}

type managementProviderKeysInput struct {
	Key  string   `json:"key,omitempty"`
	Keys []string `json:"keys,omitempty"`
}

func normalizeManagementKeys(keys []string) ([]string, error) {
	for _, key := range keys {
		if len(key) > 4096 || strings.ContainsAny(key, "\x00\r\n") {
			return nil, errors.New("API keys must be at most 4096 characters and contain no line breaks")
		}
	}
	keys = config.NormalizeAPIKeys(keys)
	if len(keys) == 0 {
		return nil, errors.New("at least one API key is required")
	}
	if len(keys) > 100 {
		return nil, errors.New("at most 100 API keys can be changed at once")
	}
	return keys, nil
}

func (s *Server) addManagementProviderKeys(w http.ResponseWriter, r *http.Request, id string) {
	var in managementProviderKeysInput
	if !decodeKeyManagementJSON(w, r, 64<<10, &in) {
		return
	}
	keys := append([]string(nil), in.Keys...)
	if in.Key != "" {
		keys = append(keys, in.Key)
	}
	keys, err := normalizeManagementKeys(keys)
	if err != nil {
		keyManagementAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	added, total := 0, 0
	flipped := false
	err = s.Cfg.Update(func(c *config.Config) error {
		up := managementProvider(c, id)
		if up == nil {
			return errManagementProviderNotFound
		}
		before := config.NormalizeAPIKeys(up.APIKeys)
		up.APIKeys = config.NormalizeAPIKeys(append(append([]string(nil), before...), keys...))
		added = len(up.APIKeys) - len(before)
		total = len(up.APIKeys)
		// The provider was created keyless ("none") so it stayed visible: the
		// first key turns it into a swapping upstream. Without this flip the
		// key sits in the pool and is never sent, and a provider created before
		// the create-route fix stays stuck on its empty pool forever.
		if total > 0 && (up.AuthMode == "" || up.AuthMode == "none") {
			up.AuthMode = "swap"
			flipped = true
		}
		return nil
	})
	if errors.Is(err, errManagementProviderNotFound) {
		keyManagementAPIError(w, http.StatusNotFound, err.Error())
		return
	}
	if err != nil {
		keyManagementAPIError(w, http.StatusInternalServerError, "API keys could not be saved")
		return
	}
	// The catalog is fetched per credential, so a provider that only just got
	// its first key has nothing cached yet: refresh it now instead of waiting
	// for the periodic sweep (up to an hour, or five minutes on the error path).
	if added > 0 || flipped {
		s.queueModelDiscovery([]string{id})
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider_id": id, "added": added, "api_key_count": total})
}

func (s *Server) deleteManagementProviderKey(w http.ResponseWriter, r *http.Request, id string) {
	var in managementProviderKeysInput
	if !decodeKeyManagementJSON(w, r, 8192, &in) {
		return
	}
	key := strings.TrimSpace(in.Key)
	if key == "" || in.Keys != nil {
		keyManagementAPIError(w, http.StatusBadRequest, "exactly one key is required")
		return
	}
	if len(key) > 4096 || strings.ContainsAny(key, "\x00\r\n") {
		keyManagementAPIError(w, http.StatusBadRequest, "invalid API key")
		return
	}
	removed, total := false, 0
	err := s.Cfg.Update(func(c *config.Config) error {
		up := managementProvider(c, id)
		if up == nil {
			return errManagementProviderNotFound
		}
		out := make([]string, 0, len(up.APIKeys))
		for _, candidate := range config.NormalizeAPIKeys(up.APIKeys) {
			if candidate == key {
				removed = true
				continue
			}
			out = append(out, candidate)
		}
		if !removed {
			return errManagementKeyNotFound
		}
		up.APIKeys = out
		total = len(out)
		// A swap upstream with an empty key pool is invisible (ModelsVisible
		// returns false), so removing the last key would silently drop the
		// provider from routing and from catalog caching. Mirror the create
		// route: without keys the endpoint is keyless again.
		if total == 0 && up.AuthMode == "swap" {
			up.AuthMode = "none"
		}
		return nil
	})
	switch {
	case errors.Is(err, errManagementProviderNotFound):
		keyManagementAPIError(w, http.StatusNotFound, err.Error())
	case errors.Is(err, errManagementKeyNotFound):
		keyManagementAPIError(w, http.StatusNotFound, err.Error())
	case err != nil:
		keyManagementAPIError(w, http.StatusInternalServerError, "API key could not be deleted")
	default:
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "provider_id": id, "deleted": true, "api_key_count": total})
	}
}

type managementTestKeyInput struct {
	Key      string `json:"key"`
	Model    string `json:"model,omitempty"`
	Protocol string `json:"protocol,omitempty"`
	Confirm  bool   `json:"confirm,omitempty"`
}

func (s *Server) testManagementProviderKey(w http.ResponseWriter, r *http.Request, id string) {
	var in managementTestKeyInput
	if !decodeKeyManagementJSON(w, r, 8192, &in) {
		return
	}
	in.Key = strings.TrimSpace(in.Key)
	in.Model = strings.TrimSpace(in.Model)
	if in.Key == "" || len(in.Key) > 4096 || strings.ContainsAny(in.Key, "\x00\r\n") {
		keyManagementAPIError(w, http.StatusBadRequest, "a valid key is required")
		return
	}
	if len(in.Model) > 200 || strings.ContainsAny(in.Model, "\x00\r\n") {
		keyManagementAPIError(w, http.StatusBadRequest, "invalid model")
		return
	}
	if in.Model != "" && !in.Confirm {
		keyManagementAPIError(w, http.StatusBadRequest, "confirm must be true for a model response test; provider usage may be billed")
		return
	}
	up := managementProvider(s.Cfg.Get(), id)
	if up == nil {
		keyManagementAPIError(w, http.StatusNotFound, errManagementProviderNotFound.Error())
		return
	}
	if up.AuthMode == "oauth" || up.AuthMode == "passthrough" {
		keyManagementAPIError(w, http.StatusBadRequest, "this provider does not use a stored API key")
		return
	}
	wireProtocol, _, err := managementTestProtocol(up.Type, in.Protocol)
	if err != nil {
		keyManagementAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.testMu.TryLock() {
		keyManagementAPIError(w, http.StatusConflict, "another provider test is running")
		return
	}
	defer s.testMu.Unlock()

	tester, ok := s.Proxy.(managementTestProxy)
	if !ok {
		keyManagementAPIError(w, http.StatusServiceUnavailable, "provider testing is unavailable")
		return
	}
	testUpstream := *up
	testUpstream.APIKeys = []string{in.Key}
	testUpstream.AuthMode = "swap"
	testUpstream.Type = wireProtocol
	in.Protocol = wireProtocol

	ctx, cancel := context.WithTimeout(r.Context(), testRequestTimeout)
	defer cancel()
	started := time.Now()
	if in.Model == "" {
		s.testManagementProviderCatalog(w, ctx, tester, &testUpstream, in.Key, started)
		return
	}
	s.testManagementProviderModel(w, ctx, tester, &testUpstream, in, started)
}

func managementTestProtocol(providerType, requested string) (string, string, error) {
	wireProtocol := strings.ToLower(strings.TrimSpace(requested))
	if wireProtocol == "" {
		wireProtocol = strings.ToLower(strings.TrimSpace(providerType))
	}
	switch wireProtocol {
	case "", "auto", "openai":
		return "openai", protocol.Chat, nil
	case "anthropic":
		return "anthropic", protocol.Messages, nil
	default:
		return "", "", errors.New("protocol must be openai or anthropic")
	}
}

func (s *Server) testManagementProviderCatalog(w http.ResponseWriter, ctx context.Context, tester managementTestProxy, up *config.Upstream, key string, started time.Time) {
	resp, err := tester.TestRequest(ctx, up, key, "models", nil)
	if err != nil {
		s.writeJSON(w, http.StatusOK, map[string]any{"status": "unknown", "provider_id": up.ID, "detail": "provider request failed or timed out", "elapsed_ms": time.Since(started).Milliseconds()})
		return
	}
	defer resp.Body.Close()
	body, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
	result := map[string]any{
		"status":      managementTestHTTPStatus(resp.StatusCode),
		"provider_id": up.ID,
		"http_status": resp.StatusCode,
		"elapsed_ms":  time.Since(started).Milliseconds(),
	}
	if readErr != nil || len(body) > 4<<20 || ctx.Err() != nil {
		result["status"] = "unknown"
		result["detail"] = "provider response could not be read"
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		var catalog struct {
			Data  []map[string]any `json:"data"`
			Error json.RawMessage  `json:"error"`
		}
		if json.Unmarshal(body, &catalog) == nil && catalog.Data != nil && (len(catalog.Error) == 0 || string(catalog.Error) == "null") {
			result["status"] = "valid"
			result["model_count"] = len(normalizeDiscoveredModels(upstreamModelList{Data: catalog.Data}))
			result["detail"] = "provider returned a model catalog"
		} else {
			result["status"] = "unknown"
			result["detail"] = "provider response was not a recognized model catalog"
		}
	} else {
		result["detail"] = "provider did not return a successful model catalog"
	}
	s.writeJSON(w, http.StatusOK, result)
}

func managementTestHTTPStatus(status int) string {
	switch {
	case status >= 200 && status < 300:
		return "unknown"
	case status == http.StatusUnauthorized:
		return "rejected"
	case status == http.StatusForbidden:
		return "denied"
	case status == http.StatusTooManyRequests:
		return "rate_limited"
	default:
		return "unknown"
	}
}

func (s *Server) testManagementProviderModel(w http.ResponseWriter, ctx context.Context, tester managementTestProxy, up *config.Upstream, in managementTestKeyInput, started time.Time) {
	wireProtocol, operation, err := managementTestProtocol(up.Type, in.Protocol)
	if err != nil {
		keyManagementAPIError(w, http.StatusBadRequest, err.Error())
		return
	}

	body, probe := newModelTestProbe(in.Model, testOnlyResponse)
	resp, err := tester.TestRequest(ctx, up, in.Key, operation, body)
	if err != nil {
		s.writeJSON(w, http.StatusOK, map[string]any{
			"status": "unknown", "provider_id": up.ID, "model": in.Model,
			"protocol": wireProtocol, "detail": "provider request failed or timed out",
			"elapsed_ms": time.Since(started).Milliseconds(),
		})
		return
	}
	defer resp.Body.Close()
	responseBody, readErr := io.ReadAll(io.LimitReader(resp.Body, (1<<20)+1))
	result := map[string]any{
		"status":      managementTestHTTPStatus(resp.StatusCode),
		"provider_id": up.ID,
		"model":       in.Model,
		"protocol":    wireProtocol,
		"http_status": resp.StatusCode,
		"elapsed_ms":  time.Since(started).Milliseconds(),
	}
	if readErr != nil || len(responseBody) > 1<<20 || ctx.Err() != nil {
		result["status"] = "unknown"
		result["detail"] = "provider response could not be read"
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		status, reason := probe.validate(operation, responseBody)
		result["status"] = status
		result["detail"] = reason
	} else {
		result["detail"] = "provider did not return a successful model response"
	}
	s.writeJSON(w, http.StatusOK, result)
}

func (s *Server) listManagementAISenseKeys(w http.ResponseWriter) {
	cfg := s.Cfg.Get()
	keys := make([]*config.APIKey, 0, len(cfg.APIKeys))
	for _, key := range cfg.APIKeys {
		if key != nil && !key.IsManagement() {
			keys = append(keys, key)
		}
	}
	s.writeJSON(w, http.StatusOK, map[string]any{"keys": keys})
}

type managementAISenseKeyInput struct {
	Name          string   `json:"name"`
	Enabled       *bool    `json:"enabled,omitempty"`
	AllowedModels []string `json:"allowed_models,omitempty"`
	BlockedModels []string `json:"blocked_models,omitempty"`
	RPM           int      `json:"rpm,omitempty"`
	RPD           int      `json:"rpd,omitempty"`
	TPD           int      `json:"tpd,omitempty"`
}

func newManagementAISenseKey() (string, string, error) {
	var idBytes [12]byte
	var keyBytes [24]byte
	if _, err := rand.Read(idBytes[:]); err != nil {
		return "", "", err
	}
	if _, err := rand.Read(keyBytes[:]); err != nil {
		return "", "", err
	}
	return "aisense-" + hex.EncodeToString(idBytes[:]), "sk-" + hex.EncodeToString(keyBytes[:]), nil
}

func (s *Server) createManagementAISenseKey(w http.ResponseWriter, r *http.Request) {
	var in managementAISenseKeyInput
	if !decodeKeyManagementJSON(w, r, 16<<10, &in) {
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	if in.Name == "" || len(in.Name) > 120 {
		keyManagementAPIError(w, http.StatusBadRequest, "name is required and must be at most 120 characters")
		return
	}
	if in.RPM < 0 || in.RPD < 0 || in.TPD < 0 {
		keyManagementAPIError(w, http.StatusBadRequest, "rate and token limits cannot be negative")
		return
	}
	id, secret, err := newManagementAISenseKey()
	if err != nil {
		keyManagementAPIError(w, http.StatusInternalServerError, "API key generation failed")
		return
	}
	key := &config.APIKey{
		ID:            id,
		Name:          in.Name,
		Key:           secret,
		Type:          config.APIKeyTypeUse,
		Enabled:       in.Enabled == nil || *in.Enabled,
		AllowedModels: normalizeStringList(in.AllowedModels),
		BlockedModels: normalizeStringList(in.BlockedModels),
		RPM:           in.RPM,
		RPD:           in.RPD,
		TPD:           in.TPD,
		CreatedAt:     time.Now(),
	}
	if err := s.Cfg.Update(func(c *config.Config) error {
		for _, existing := range c.APIKeys {
			if existing != nil && existing.ID == key.ID {
				return errors.New("generated API key ID collision")
			}
		}
		c.APIKeys = append(c.APIKeys, key)
		return nil
	}); err != nil {
		keyManagementAPIError(w, http.StatusInternalServerError, "API key could not be saved")
		return
	}
	s.writeJSON(w, http.StatusCreated, map[string]any{"ok": true, "key": key})
}

func (s *Server) deleteManagementAISenseKey(w http.ResponseWriter, id string) {
	id = strings.TrimSpace(id)
	if id == "" {
		keyManagementAPIError(w, http.StatusBadRequest, "id is required")
		return
	}
	removed := false
	err := s.Cfg.Update(func(c *config.Config) error {
		out := make([]*config.APIKey, 0, len(c.APIKeys))
		for _, key := range c.APIKeys {
			if key != nil && key.ID == id && !key.IsManagement() {
				removed = true
				continue
			}
			out = append(out, key)
		}
		if !removed {
			return errManagementKeyNotFound
		}
		c.APIKeys = out
		return nil
	})
	switch {
	case errors.Is(err, errManagementKeyNotFound):
		keyManagementAPIError(w, http.StatusNotFound, "aisense API key not found")
	case err != nil:
		keyManagementAPIError(w, http.StatusInternalServerError, "aisense API key could not be deleted")
	default:
		s.writeJSON(w, http.StatusOK, map[string]any{"ok": true, "deleted": true, "id": id})
	}
}
