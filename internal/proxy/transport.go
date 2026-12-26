package proxy

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

type backgroundRequestKey struct{}
type availabilityRequestKey struct{}
type backgroundTimeoutKey struct{}

type backgroundTimeout struct {
	mu     sync.Mutex
	limit  time.Duration
	cancel context.CancelFunc
	timer  *time.Timer
	closed bool
}

// WithBackgroundRequest marks a context as background catalog/discovery traffic.
func WithBackgroundRequest(ctx context.Context) context.Context {
	return context.WithValue(ctx, backgroundRequestKey{}, true)
}

// WithAvailabilityRequest marks a context as an explicit availability scan.
func WithAvailabilityRequest(ctx context.Context) context.Context {
	return context.WithValue(WithBackgroundRequest(ctx), availabilityRequestKey{}, true)
}

// WithBackgroundRequestTimeout bounds a background request once network I/O begins.
func WithBackgroundRequestTimeout(ctx context.Context, limit time.Duration) (context.Context, context.CancelFunc) {
	if limit <= 0 {
		limit = 25 * time.Second
	}
	ctx, outerCancel := context.WithTimeout(WithBackgroundRequest(ctx), 2*time.Minute+limit)
	ctx, cancel := context.WithCancel(ctx)
	budget := &backgroundTimeout{limit: limit, cancel: cancel}
	ctx = context.WithValue(ctx, backgroundTimeoutKey{}, budget)
	return ctx, func() {
		budget.mu.Lock()
		budget.closed = true
		if budget.timer != nil {
			budget.timer.Stop()
		}
		budget.mu.Unlock()
		cancel()
		outerCancel()
	}
}

func armBackgroundTimeout(ctx context.Context) {
	budget, _ := ctx.Value(backgroundTimeoutKey{}).(*backgroundTimeout)
	if budget == nil {
		return
	}
	budget.mu.Lock()
	defer budget.mu.Unlock()
	if !budget.closed && budget.timer == nil && ctx.Err() == nil {
		budget.timer = time.AfterFunc(budget.limit, budget.cancel)
	}
}

// TestRequest shares forwarding authentication, TLS and proxy selection, but
// never runs failover, HTTPS repair, usage accounting or config mutations.
func (p *Proxy) TestRequest(ctx context.Context, up *config.Upstream, key, operation string, body []byte) (resp *http.Response, err error) {
	if up.AuthMode == "passthrough" {
		return nil, fmt.Errorf("passthrough requires client credentials")
	}
	operation, query, _ := strings.Cut(operation, "?")
	method := http.MethodPost
	if operation == "models" {
		method = http.MethodGet
	}
	var debugRec *debugCapture
	debugDeferred := false
	defer func() {
		if debugRec == nil || debugDeferred {
			return
		}
		debugDeferred = true
		if err != nil {
			debugRec.fail(err)
		} else if resp == nil {
			debugRec.fail(fmt.Errorf("empty upstream response"))
		}
		debugRec.finish(nil)
	}()
	if p != nil && (p.DebugErrors || p.debugLastMode() != "") {
		typ := protocol.Format(operation)
		if operation == "models" && up.Type == "anthropic" {
			typ = "anthropic"
		}
		debugPath := protocol.Endpoint(up.BaseURL, operation)
		if target, parseErr := url.Parse(debugPath); parseErr == nil {
			debugPath = target.Path
		}
		debugRec = p.newOutboundDebugCapture(ctx, typ, "test_request", up.ID, operation, method, debugPath, "", nil, body)
	}
	r, err := http.NewRequestWithContext(ctx, method, protocol.Endpoint(up.BaseURL, operation), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if operation == "models" {
		r.URL.RawQuery = query
	}
	model := modelFromBody(body)
	release := func() {}
	parent, nested := ctx.Value(providerRateContextKey{}).(providerRateContext)
	if !nested || !parent.lease || parent.key != key || keyPoolIdentity(parent.up) != keyPoolIdentity(up) {
		release, err = p.acquireProbeCredential(ctx, up, key, model)
		if err != nil {
			return nil, err
		}
	}
	owned := true
	defer func() {
		if owned {
			release()
		}
	}()
	r = withProviderRateContext(r, up, key, model, true)
	// Catalog/capability traffic must not alter its parent's first-output clock.
	r = r.WithContext(context.WithValue(r.Context(), keyResponseObservationKey{}, (*keyResponseObservation)(nil)))
	format := protocol.Format(operation)
	var observation *keyResponseObservation
	if model != "" {
		observation = &keyResponseObservation{up: up, model: model, fingerprint: config.KeyFingerprint(key), probe: true}
		r = r.WithContext(context.WithValue(r.Context(), keyResponseObservationKey{}, observation))
	}
	if operation == "models" && up.Type == "anthropic" {
		format = "anthropic"
	}
	if p.providerSessionRequired(up) {
		r, err = withProviderSession(r, body, "probe\x00"+key)
		if err != nil {
			return nil, err
		}
	}
	req, err := p.buildUpstreamRequest(up, format, r, body, r.URL.String(), key, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept-Encoding", "identity")
	if debugRec != nil {
		debugRec.setRequest(req.Method, req.URL.Path, req.Header, model)
		debugRec.markSent()
	}
	client := p.httpClientFor(req.Context(), up.UseProxy)
	armBackgroundTimeout(req.Context())
	observation.sent()
	resp, err = p.providerHTTPDo(client, req)
	resp, err = p.repairTestSession(up, r, req, body, key, format, client, resp, err)
	resp, err = p.observeProbeResponse(r, observation, operation, body, resp, err)
	if err == nil && resp != nil {
		if resp.Body == nil {
			resp.Body = http.NoBody
		}
		resp.Body = &providerProbeBody{ReadCloser: resp.Body, p: p, up: up, key: key, model: model, status: resp.StatusCode, header: resp.Header, release: release}
		owned = false
		if debugRec != nil {
			debugRec.recordStatus(resp.StatusCode, resp.Header)
			resp.Body = &debugCaptureBody{ReadCloser: resp.Body, cap: debugRec}
			debugDeferred = true
		}
	}
	return resp, err
}

func (p *Proxy) CloseTestConnections() {
	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	for _, client := range p.clients {
		client.CloseIdleConnections()
	}
}

// ---------------------------------------------------------------------------
// proxy rotation

// workingProxies returns the public/free rotation pool (working, not excluded,
// without credentials).
func (p *Proxy) workingProxies() []*config.ProxyEntry {
	cfg := p.Cfg.Get()
	if !cfg.Proxies.Enabled {
		return nil
	}
	var out []*config.ProxyEntry
	for _, e := range cfg.Proxies.List {
		if e == nil || !e.Working || e.Excluded {
			continue
		}
		if parsed, err := url.Parse(strings.TrimSpace(e.URL)); err != nil || parsed.User != nil {
			continue
		}
		out = append(out, e)
	}
	return out
}

var (
	rrMu  sync.Mutex
	rrIdx int
	rrKey string // rotate counter per pool identity
)

// nextProxyEntry round-robins the working pool. Returns nil when no proxy.
func (p *Proxy) nextProxyEntry() *config.ProxyEntry {
	pool := p.workingProxies()
	if len(pool) == 0 {
		return nil
	}
	rrMu.Lock()
	key := fmt.Sprintf("%p", p)
	if key != rrKey {
		rrIdx = 0
		rrKey = key
	}
	selected := pool[rrIdx%len(pool)]
	rrIdx++
	rrMu.Unlock()
	return selected
}

// ---------------------------------------------------------------------------
// pooled HTTP clients
//
// The original implementation built a brand new *http.Client (and therefore a
// brand new *http.Transport, connection pool, and TLS session cache) on every
// single upstream request. That throws away keep-alive connections and forces
// a fresh TCP+TLS handshake per call — expensive under load. Clients are now
// cached per destination (direct, or per rotation-proxy URL) and reused for
// the lifetime of the process, so HTTP/1.1 keep-alive and HTTP/2 connection
// multiplexing actually kick in.

const (
	directClientKey = "\x00direct"
)

// httpClientFor returns a pooled *http.Client for either a direct connection
// or (when useProxy is set and the pool has an entry) a rotation proxy. The
// same round-robin selection as before is preserved — each call to
// nextProxyURL still advances the rotation index — but the resulting client
// is cached and its connections reused across requests to that same proxy.
func (p *Proxy) httpClientFor(ctx context.Context, useProxy bool) *http.Client {
	proxyURL := ""
	if useProxy && p.Cfg.Get().Proxies.Enabled {
		if entry := p.nextProxyEntry(); entry != nil {
			proxyURL = entry.URL
		}
	}
	return p.httpClientForRoute(proxyURL, "", p.Cfg.Get().ModelDiscovery.IgnoreCertErrors)
}

func (p *Proxy) httpClientForRoute(proxyURL, kind string, ignoreCertErrors bool) *http.Client {
	key := directClientKey
	if proxyURL != "" {
		key = kind + proxyURL
	}
	// cert-ignore toggles the TLS layer: keep a separate pooled client so a
	// runtime settings change can't reuse a client built for the other mode.
	if ignoreCertErrors {
		key = "insecure|" + key
	}

	p.clientMu.RLock()
	c := p.clients[key]
	p.clientMu.RUnlock()
	if c != nil {
		return c
	}

	p.clientMu.Lock()
	defer p.clientMu.Unlock()
	if c := p.clients[key]; c != nil {
		return c
	}
	tr := &http.Transport{
		DisableCompression:    true, // pass bodies byte-for-byte, keep Content-Encoding
		MaxIdleConns:          256,
		MaxIdleConnsPerHost:   64,
		MaxConnsPerHost:       0,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   15 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	if ignoreCertErrors {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	if proxyURL != "" {
		if parsed, err := url.Parse(proxyURL); err == nil {
			tr.Proxy = http.ProxyURL(parsed)
		}
	}
	c = &http.Client{Timeout: 15 * time.Minute, Transport: tr, CheckRedirect: protocol.NoRedirect}
	if p.clients == nil {
		p.clients = map[string]*http.Client{}
	}
	p.clients[key] = c
	return c
}

// ---------------------------------------------------------------------------
// oauth client_credentials token cache

type oauthToken struct {
	token  string
	expiry time.Time
}

type oauthCache struct {
	mu    sync.Mutex
	toks  map[string]oauthToken
	oauth map[string]*oauthToken
}

var oc = oauthCache{toks: map[string]oauthToken{}, oauth: map[string]*oauthToken{}}

func (p *Proxy) oauthBearer(ctx context.Context, up *config.Upstream) (string, error) {
	if up.OAuth == nil || up.OAuth.TokenURL == "" {
		return "", fmt.Errorf("upstream %s: oauth not configured", up.ID)
	}
	identity, _ := json.Marshal(up.OAuth)
	cacheKey := fmt.Sprintf("%x", sha256.Sum256(identity))
	oc.mu.Lock()
	t, ok := oc.toks[cacheKey]
	oc.mu.Unlock()
	if ok && time.Now().Before(t.expiry.Add(-30*time.Second)) {
		return t.token, nil
	}
	// fetch fresh token (client_credentials)
	form := url.Values{
		"grant_type":    {"client_credentials"},
		"client_id":     {up.OAuth.ClientID},
		"client_secret": {up.OAuth.ClientSecret},
	}
	if up.OAuth.Scope != "" {
		form.Set("scope", up.OAuth.Scope)
	}
	req, err := http.NewRequestWithContext(ctx, "POST", up.OAuth.TokenURL, strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	tr := &http.Transport{}
	if p.Cfg.Get().ModelDiscovery.IgnoreCertErrors {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true}
	}
	client := &http.Client{Timeout: 20 * time.Second, Transport: tr, CheckRedirect: protocol.NoRedirect}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode >= 300 {
		return "", fmt.Errorf("oauth token fetch HTTP %d: %s", resp.StatusCode, truncate(string(body), 300))
	}
	var tok struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.Unmarshal(body, &tok); err != nil || tok.AccessToken == "" {
		return "", fmt.Errorf("oauth token parse failed: %s", truncate(string(body), 200))
	}
	if tok.ExpiresIn <= 0 {
		tok.ExpiresIn = 300
	}
	oc.mu.Lock()
	if len(oc.toks) >= 2048 {
		for k := range oc.toks {
			delete(oc.toks, k)
			break
		}
	}
	oc.toks[cacheKey] = oauthToken{token: tok.AccessToken, expiry: time.Now().Add(time.Duration(tok.ExpiresIn) * time.Second)}
	oc.mu.Unlock()
	return tok.AccessToken, nil
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
