package main

import (
	"context"
	"embed"
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"aisense/internal/admin"
	"aisense/internal/config"
	"aisense/internal/dubias"
	"aisense/internal/pricing"
	"aisense/internal/proxy"
	"aisense/internal/store"
)

//go:embed internal/ui/index.html
var uiHTML []byte

//go:embed internal/ui/login.html
var loginHTML []byte

//go:embed internal/ui/flags/*.png
var flagsFS embed.FS

// proxyInfoAdapter implements admin.ProxyInfo by wrapping *proxy.Proxy and
// converting proxy.CachedUpstreamEntry → admin.CachedRouteEntry.
type proxyInfoAdapter struct{ p *proxy.Proxy }

func (a proxyInfoAdapter) UsedModels() []string { return a.p.UsedModels() }

func (a proxyInfoAdapter) TestRequest(ctx context.Context, up *config.Upstream, key, operation string, body []byte) (*http.Response, error) {
	return a.p.TestRequest(ctx, up, key, operation, body)
}

func (a proxyInfoAdapter) DebugHTTPClient(client *http.Client) *http.Client {
	return a.p.DebugHTTPClient(client)
}

// Optional admin capability; ProxyInfo's existing read-only mocks stay valid.
func (a proxyInfoAdapter) ResetUpstreamKeys(up *config.Upstream) { a.p.ResetUpstreamKeys(up) }

func (a proxyInfoAdapter) UpstreamKeyCooldowns(up *config.Upstream) map[int]time.Time {
	return a.p.UpstreamKeyCooldowns(up)
}

func (a proxyInfoAdapter) ProviderRateReadyAt(up *config.Upstream, key, model string) time.Time {
	return a.p.ProviderRateReadyAt(up, key, model)
}

func (a proxyInfoAdapter) CachedUpstreams() []admin.CachedRouteEntry {
	snaps := a.p.CachedUpstreams()
	out := make([]admin.CachedRouteEntry, len(snaps))
	for i, s := range snaps {
		out[i] = admin.CachedRouteEntry{Type: s.Type, UpstreamID: s.UpstreamID, Model: s.Model, UpstreamModel: s.UpstreamModel, KeyFingerprint: s.KeyFingerprint, CachedAt: s.CachedAt}
	}
	return out
}

func newHTTPServer(addr string, handler http.Handler, ctx context.Context) *http.Server {
	return &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 30 * time.Second,
		IdleTimeout:       120 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
	}
}

func runAdminListener(ctx context.Context, cfg *config.Manager, handler http.Handler, cancel context.CancelFunc) {
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	serverErrors := make(chan error, 1)
	var srv *http.Server
	activePort := 0
	stop := func() {
		if srv == nil {
			return
		}
		shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
		_ = srv.Shutdown(shCtx)
		shCancel()
		srv = nil
		activePort = 0
	}
	start := func(port int) {
		srv = newHTTPServer(fmt.Sprintf("0.0.0.0:%d", port), handler, ctx)
		activePort = port
		go func(current *http.Server) {
			log.Printf("[aisense] Admin (web UI + API) listening on :%d", port)
			if err := current.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				serverErrors <- err
			}
		}(srv)
	}
	reconcile := func() {
		listener := cfg.Get().Server.Admin
		enabled := listener.Enabled && listener.Port > 0
		if srv != nil && (!enabled || activePort != listener.Port) {
			stop()
		}
		if srv == nil && enabled {
			start(listener.Port)
		}
	}
	reconcile()
	for {
		select {
		case <-ctx.Done():
			stop()
			return
		case err := <-serverErrors:
			log.Printf("[aisense] Admin (web UI + API) server error: %v", err)
			cancel()
			stop()
			return
		case <-ticker.C:
			reconcile()
		}
	}
}

func tierPricingEnabled(cfg *config.Config) bool {
	if !cfg.TierPricing.Enabled {
		return false
	}
	for _, up := range cfg.Upstreams {
		if up != nil && up.Enabled {
			return true
		}
	}
	return false
}

// normalizeDebugLastArgs allows --debug-last to be passed without a value
// (meaning auto) as well as with "--debug-last=all" or "--debug-last all".
func normalizeDebugLastArgs(args []string) []string {
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--debug-last" || arg == "-debug-last" {
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				out = append(out, arg+"=auto")
				continue
			}
			out = append(out, arg, args[i+1])
			i++
			continue
		}
		if arg == "--debug-last=" || arg == "-debug-last=" {
			out = append(out, arg+"auto")
			continue
		}
		out = append(out, arg)
	}
	return out
}

func debugLastModeFlag(value string, set bool) string {
	mode := strings.ToLower(strings.TrimSpace(value))
	switch mode {
	case "":
		if set {
			return "auto"
		}
		return ""
	case "true", "1", "yes", "on":
		return "auto"
	}
	return mode
}

func main() {
	cfgPath := flag.String("config", "config.json", "path to config file")
	exportPath := flag.String("export-config", "", "write a readable copy of the config to this file and exit")
	shutdown := flag.Bool("shutdown", false, "request graceful shutdown of the local gateway and exit")
	debugFlag := flag.Bool("debug", false, "enable verbose debug tracing for routing, variants, upstreams, and pricing")
	debugErrors := flag.Bool("debug-errors", false, "save request inputs and outputs to the responses folder as JSON when an error or output anomaly is detected")
	debugLast := flag.String("debug-last", "", "save the full dialogue and debugging information to the last-responses folder (all or auto; default auto)")
	os.Args = normalizeDebugLastArgs(os.Args)
	flag.Parse()
	debugLastSet := false
	flag.Visit(func(f *flag.Flag) {
		if f.Name == "debug-last" {
			debugLastSet = true
		}
	})
	lastMode := debugLastModeFlag(*debugLast, debugLastSet)
	if lastMode != "" && lastMode != "all" && lastMode != "auto" {
		log.Fatalf("invalid --debug-last mode %q: use all or auto", *debugLast)
	}
	envDebug := strings.TrimSpace(os.Getenv("AISENSE_DEBUG"))
	debugMode := *debugFlag || envDebug == "1" || strings.EqualFold(envDebug, "true") || strings.EqualFold(envDebug, "yes")
	if *shutdown {
		if err := requestGatewayShutdown(context.Background(), *cfgPath); err != nil {
			log.Fatalf("shutdown: %v", err)
		}
		log.Println("[aisense] graceful shutdown requested")
		return
	}

	// Export combines readable settings with the protected credentials for a
	// manual transfer to another machine. The export itself is sensitive.
	if *exportPath != "" {
		plain, err := config.ExportFile(*cfgPath)
		if err != nil {
			log.Fatalf("export: %v", err)
		}
		if err := os.WriteFile(*exportPath, plain, 0o600); err != nil {
			log.Fatalf("export: %v", err)
		}
		log.Printf("[aisense] readable copy written to %s; it holds login credentials and every API key, so protect it and delete it when done", *exportPath)
		return
	}

	dir := filepath.Dir(*cfgPath)
	if dir != "" && dir != "." {
		_ = os.MkdirAll(dir, 0o755)
	}
	configLocation, err := filepath.Abs(*cfgPath)
	if err != nil {
		log.Fatalf("config path: %v", err)
	}
	_, statErr := os.Stat(*cfgPath)
	newConfig := os.IsNotExist(statErr)
	if statErr != nil && !newConfig {
		log.Fatalf("config: %v", statErr)
	}

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		log.Fatalf("config: %v\nKeep vault.key beside config.credentials.vault (or use --export-config) when moving the installation.", err)
	}
	if newConfig {
		log.Printf("[aisense] no config found at %s; created a new empty installation (0 upstreams, 0 client API keys)", configLocation)
	} else {
		log.Printf("[aisense] loaded config from %s (%d upstreams, %d client API keys)", configLocation, len(cfg.Get().Upstreams), len(cfg.Get().APIKeys))
	}

	// Session login uses admin credentials. Existing installations
	// migrate the old admin token into the password so they are not locked out;
	// new ones start with admin / admin.
	adminCfg := cfg.Get().Server.Admin
	if adminCfg.Username == "" || adminCfg.Password == "" {
		password := adminCfg.Password
		defaulted := password == "" && adminCfg.Token == ""
		freshPassword := password == "" // not the operator's own already-set value
		if password == "" {
			password = adminCfg.Token
		}
		if password == "" {
			password = config.DefaultAdminPassword
		}
		if freshPassword {
			// A brand-new (defaulted or token-migrated) password, stored here
			// for the first time: hash it now rather than writing it in
			// plaintext. An operator's own already-set Password is left
			// exactly as stored; login() migrates a legacy plaintext one to a
			// hash the first time it successfully verifies.
			if hashed, err := admin.HashPassword(password); err == nil {
				password = hashed
			}
		}
		username := adminCfg.Username
		if username == "" {
			username = "admin"
		}
		if err := cfg.Update(func(c *config.Config) error {
			c.Server.Admin.Username = username
			c.Server.Admin.Password = password
			c.Server.Admin.Token = ""
			return nil
		}); err != nil {
			log.Fatalf("persist admin credentials: %v", err)
		}
		if defaulted {
			log.Printf("[aisense] admin login set to the default password %q; change it in Settings", config.DefaultAdminPassword)
		} else if adminCfg.Token != "" {
			log.Printf("[aisense] admin auth migrated: username=%s, password is the previous admin token", username)
		}
	}

	// Migrate a legacy single management token from Server.Admin into APIKeys
	// so it is visible and editable alongside all other management keys in the
	// API Keys panel without breaking existing scripts.
	if legacyToken := cfg.Get().Server.Admin.KeyManagementToken; legacyToken != "" {
		if err := cfg.Update(func(c *config.Config) error {
			if c.Server.Admin.KeyManagementToken == "" {
				return nil
			}
			already := false
			for _, k := range c.APIKeys {
				if k != nil && k.Key == c.Server.Admin.KeyManagementToken {
					already = true
					break
				}
			}
			if !already {
				perms := c.Server.Admin.KeyManagementPermissions
				c.APIKeys = append(c.APIKeys, &config.APIKey{
					ID:          "aisense-management-legacy",
					Name:        "Management API",
					Key:         c.Server.Admin.KeyManagementToken,
					Type:        config.APIKeyTypeManagement,
					Enabled:     true,
					Permissions: &perms,
					CreatedAt:   time.Now(),
				})
			}
			c.Server.Admin.KeyManagementToken = ""
			return nil
		}); err != nil {
			log.Printf("[aisense] migrate legacy management token: %v", err)
		} else {
			log.Printf("[aisense] migrated management API token into API Keys")
		}
	}

	usagePath := filepath.Join(filepath.Dir(*cfgPath), "usage.json")
	if filepath.Dir(*cfgPath) == "." {
		usagePath = "usage.json"
	}
	st, err := store.New(usagePath)
	if err != nil {
		log.Fatalf("usage store: %v", err)
	}
	defer st.Close()

	cfg.Watch(2 * time.Second)

	// The auto-best/auto-cheap/free router uses live market pricing and
	// benchmark leaderboards (models.dev, OpenRouter, LiteLLM, SWE-bench, Aider).
	// The catalog refreshes in the background and survives restarts through a
	// JSON cache beside the config.
	prices := pricing.New(filepath.Join(filepath.Dir(*cfgPath), "tier-pricing.json"))
	prices.Enabled = func() bool { return tierPricingEnabled(cfg.Get()) }
	prices.Interval = func() time.Duration {
		return time.Duration(cfg.Get().TierPricing.RefreshIntervalMinutes) * time.Minute
	}
	prices.Sources = func() []string { return cfg.Get().TierPricing.Sources }
	prices.IgnoreCerts = func() bool { return cfg.Get().ModelDiscovery.IgnoreCertErrors }

	p := proxy.New(cfg, st)
	p.Pricing = prices
	p.DebugErrors = *debugErrors
	p.DebugLast = lastMode
	if *debugErrors {
		log.Printf("[aisense] error debug capture enabled (responses folder)")
	}
	if lastMode != "" {
		log.Printf("[aisense] last-dialogue debug capture enabled (mode=%s, last-responses folder)", lastMode)
	}
	if debugMode {
		p.Debug = true
		prices.Debug = func(event string, fields map[string]any) {
			b, err := json.Marshal(fields)
			if err != nil {
				log.Printf("[aisense:debug] event=pricing.%s fields=%v", event, fields)
				return
			}
			log.Printf("[aisense:debug] event=pricing.%s %s", event, string(b))
		}
		log.Printf("[aisense] debug mode enabled")
	}
	dubiasMgr := dubias.New(filepath.Dir(*cfgPath))
	p.Dubias = dubiasMgr

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	adm := &admin.Server{
		Cfg:         cfg,
		Store:       st,
		UI:          uiHTML,
		Login:       loginHTML,
		FlagsFS:     flagsFS,
		Health:      p.Health,
		Proxy:       proxyInfoAdapter{p},
		Pricing:     prices,
		Dubias:      dubiasMgr,
		Shutdown:    cancel,
		DebugErrors: *debugErrors,
		DebugLast:   lastMode,
	}

	// Automatically refresh auto-synced combos whenever updated benchmark or
	// pricing data arrives from the background catalog refresher.
	prices.OnRefresh = func() {
		if updated, err := adm.RefreshAutoCombos(); err != nil {
			log.Printf("[aisense] auto combo refresh failed: %v", err)
		} else if updated > 0 {
			log.Printf("[aisense] refreshed %d auto-synced combo(s) from updated model data", updated)
		}
	}

	// OpenAI listener
	openaiMux := http.NewServeMux()
	openaiMux.HandleFunc("/", p.ServeOpenAI)

	// Anthropic listener
	anthropicMux := http.NewServeMux()
	anthropicMux.HandleFunc("/", p.ServeAnthropic)

	go prices.Run(ctx)
	adm.StartModelDiscovery(ctx)
	go dubiasMgr.RunDailyCheck(
		ctx,
		func() bool { return cfg.Get().Dubias.DailyCheckEnabled() },
		func() []*config.Upstream { return cfg.Get().Upstreams },
	)
	// Also refresh auto-synced combos periodically in case upstream models
	// changed between catalog fetches.
	go func() {
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if updated, err := adm.RefreshAutoCombos(); err != nil {
					log.Printf("[aisense] periodic combo refresh failed: %v", err)
				} else if updated > 0 {
					log.Printf("[aisense] periodic combo refresh updated %d combo(s)", updated)
				}
			}
		}
	}()

	// Save startup timings periodically and at shutdown, including long-running streams.
	saveTimings := func() {
		if err := cfg.SavePerformance(p.Health.PerformanceSnapshot()); err != nil {
			log.Printf("[aisense] could not save response timings: %v", err)
		}
	}
	go func() {
		ticker := time.NewTicker(30 * time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				saveTimings()
			}
		}
	}()

	c := cfg.Get()
	var servers []*http.Server

	// Listener groups by port: listeners configured on the same port share one
	// socket and are multiplexed by path/protocol. OpenAI and Anthropic changes
	// still require a restart.
	protocolSpecs := make([]listenerSpec, 0, 2)
	if c.Server.OpenAI.Enabled && c.Server.OpenAI.Port > 0 {
		protocolSpecs = append(protocolSpecs, listenerSpec{
			name:    "OpenAI (chat/completions, /v1/*)",
			kind:    "openai",
			port:    c.Server.OpenAI.Port,
			prefix:  c.Server.OpenAI.Path,
			handler: openaiMux,
		})
	} else {
		log.Printf("[aisense] OpenAI (chat/completions, /v1/*) listener disabled")
	}
	if c.Server.Anthropic.Enabled && c.Server.Anthropic.Port > 0 {
		protocolSpecs = append(protocolSpecs, listenerSpec{
			name:    "Anthropic (/v1/messages)",
			kind:    "anthropic",
			port:    c.Server.Anthropic.Port,
			prefix:  c.Server.Anthropic.Path,
			handler: anthropicMux,
		})
	} else {
		log.Printf("[aisense] Anthropic (/v1/messages) listener disabled")
	}

	adminHandler := adm.Handler()
	if debugMode {
		baseAdmin := adminHandler
		adminHandler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			started := time.Now()
			baseAdmin.ServeHTTP(w, r)
			dur := time.Since(started)
			if r.Method != http.MethodGet || dur >= 50*time.Millisecond || !isQuietAdminPollPath(r.URL.Path) {
				log.Printf("[aisense:debug] event=admin.request method=%s path=%s remote=%s duration_ms=%d", r.Method, r.URL.Path, r.RemoteAddr, dur.Milliseconds())
			}
		})
	}

	adminShared := c.Server.Admin.Enabled && c.Server.Admin.Port > 0 && hasListenerOnPort(protocolSpecs, c.Server.Admin.Port)
	specs := append([]listenerSpec(nil), protocolSpecs...)
	if adminShared {
		specs = append(specs, listenerSpec{
			name:    "Admin (web UI + API)",
			kind:    "admin",
			port:    c.Server.Admin.Port,
			prefix:  c.Server.Admin.Path,
			handler: adminHandler,
		})
	}

	ports, groups := portListenerGroups(specs)
	for _, port := range ports {
		group := groups[port]
		name := listenerGroupName(group)
		srv := newHTTPServer(fmt.Sprintf("0.0.0.0:%d", port), sharedListenerHandler(group), ctx)
		servers = append(servers, srv)
		go func(srv *http.Server, name string, port int) {
			log.Printf("[aisense] %s listening on :%d", name, port)
			if err := srv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
				log.Printf("[aisense] %s server error on :%d: %v", name, port, err)
				cancel()
			}
		}(srv, name, port)
	}
	if adminShared {
		log.Printf("[aisense] Admin (web UI + API) shares port %d with a proxy listener; listener changes require restart", c.Server.Admin.Port)
	}

	adminDone := make(chan struct{})
	go func() {
		defer close(adminDone)
		if adminShared {
			// The admin handler is served by the shared listener above.
			<-ctx.Done()
			return
		}
		runAdminListener(ctx, cfg, adminHandler, cancel)
	}()

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	select {
	case <-sig:
	case <-ctx.Done():
	}
	log.Println("[aisense] shutting down")
	cancel()
	<-adminDone
	shCtx, shCancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer shCancel()
	for _, srv := range servers {
		_ = srv.Shutdown(shCtx)
	}
	saveTimings()
}

func isQuietAdminPollPath(path string) bool {
	return strings.HasSuffix(path, "/admin/api/upstreams/health") ||
		strings.HasSuffix(path, "/admin/api/upstreams/discovery") ||
		strings.HasSuffix(path, "/admin/api/stats") ||
		strings.Contains(path, "/admin/flags/")
}
