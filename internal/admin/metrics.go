package admin

import (
	"fmt"
	"net/http"
	"runtime"
	"sort"
	"strings"
	"time"

	"aisense/internal/config"
)

var processStart = time.Now()

// metrics renders a Prometheus text-exposition-format (v0.0.4) snapshot so
// an operator can point a Prometheus server (or anything else that scrapes
// that format) at the gateway. It introduces no new counters of its own: it
// only reads state other admin endpoints (stats, usage, upstreams/health)
// already expose, via Store, the health manager and the live config.
// Reachable at GET /admin/api/metrics under the existing admin auth gate
// (session cookie, or HTTP Basic when 2FA is off — the same as every other
// /admin/api/* route), so a scrape config needs no new credential.
func (s *Server) metrics(w http.ResponseWriter, r *http.Request) {
	cfg := s.Cfg.Get()
	var b strings.Builder
	help := func(name, kind, text string) {
		fmt.Fprintf(&b, "# HELP %s %s\n# TYPE %s %s\n", name, text, name, kind)
	}

	var reqs, errs, tin, tout int64
	if s.Store != nil {
		for _, v := range s.Store.Snapshot() {
			reqs += v.Requests
			errs += v.Errors
			tin += v.TokensIn
			tout += v.TokensOut
		}
	}
	help("aisense_requests_total", "counter", "Proxy requests recorded since the process started or stats were last cleared.")
	fmt.Fprintf(&b, "aisense_requests_total %d\n", reqs)
	help("aisense_request_errors_total", "counter", "Proxy requests recorded as failed.")
	fmt.Fprintf(&b, "aisense_request_errors_total %d\n", errs)
	help("aisense_tokens_in_total", "counter", "Prompt tokens recorded across all keys and models.")
	fmt.Fprintf(&b, "aisense_tokens_in_total %d\n", tin)
	help("aisense_tokens_out_total", "counter", "Completion tokens recorded across all keys and models.")
	fmt.Fprintf(&b, "aisense_tokens_out_total %d\n", tout)

	activeKeys := 0
	for _, k := range cfg.APIKeys {
		if k.Enabled {
			activeKeys++
		}
	}
	help("aisense_keys_total", "gauge", "Configured client API keys, by whether they are enabled.")
	fmt.Fprintf(&b, "aisense_keys_total{state=\"enabled\"} %d\n", activeKeys)
	fmt.Fprintf(&b, "aisense_keys_total{state=\"disabled\"} %d\n", len(cfg.APIKeys)-activeKeys)

	if s.Store != nil && len(cfg.APIKeys) > 0 {
		keys := append([]*config.APIKey{}, cfg.APIKeys...)
		sort.Slice(keys, func(i, j int) bool { return keys[i].ID < keys[j].ID })
		help("aisense_key_tokens_today", "gauge", "Tokens (prompt+completion) a key has used so far today.")
		for _, k := range keys {
			in, out := s.Store.DayTokens(k.ID)
			fmt.Fprintf(&b, "aisense_key_tokens_today{key=\"%s\"} %d\n", metricLabel(apiKeyLabel(k)), in+out)
		}
	}

	enabledUp := 0
	for _, up := range cfg.Upstreams {
		if up.Enabled {
			enabledUp++
		}
	}
	help("aisense_upstreams_total", "gauge", "Configured upstreams, by whether they are enabled.")
	fmt.Fprintf(&b, "aisense_upstreams_total{state=\"enabled\"} %d\n", enabledUp)
	fmt.Fprintf(&b, "aisense_upstreams_total{state=\"disabled\"} %d\n", len(cfg.Upstreams)-enabledUp)

	records := s.healthManager().Snapshot(cfg.Upstreams)
	help("aisense_upstream_healthy", "gauge", "1 if the upstream's latest known status is ready or available, 0 if degraded, unavailable or disabled.")
	help("aisense_upstream_in_flight", "gauge", "Requests currently in flight to the upstream.")
	for _, rec := range records {
		healthy := 0
		if rec.Status == "ready" || rec.Status == "available" {
			healthy = 1
		}
		label := metricLabel(rec.ID)
		fmt.Fprintf(&b, "aisense_upstream_healthy{upstream=\"%s\",status=\"%s\"} %d\n", label, metricLabel(rec.Status), healthy)
		fmt.Fprintf(&b, "aisense_upstream_in_flight{upstream=\"%s\"} %d\n", label, rec.InFlight)
	}

	help("aisense_cached_routes_total", "gauge", "Learned (upstream, model, credential) routes retained on disk.")
	fmt.Fprintf(&b, "aisense_cached_routes_total %d\n", len(cfg.CachedRoutes))

	help("aisense_goroutines", "gauge", "Live goroutines in the aisense process.")
	fmt.Fprintf(&b, "aisense_goroutines %d\n", runtime.NumGoroutine())
	help("aisense_uptime_seconds", "gauge", "Seconds since this process started.")
	fmt.Fprintf(&b, "aisense_uptime_seconds %.0f\n", time.Since(processStart).Seconds())

	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	_, _ = w.Write([]byte(b.String()))
}

// metricLabel escapes a label value per the Prometheus text exposition
// format (backslash, double-quote and newline are the only bytes that
// format treats specially). Several of the values passed through it — a
// key's display name, an upstream ID — are operator-supplied free text, not
// a fixed enum, so this is defensive rather than merely decorative.
// apiKeyLabel names a key for a metric label without ever using its secret
// value: its configured display name, falling back to its (non-secret) ID.
func apiKeyLabel(k *config.APIKey) string {
	if k == nil {
		return "-"
	}
	if k.Name != "" {
		return k.Name
	}
	return k.ID
}

func metricLabel(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return s
}
