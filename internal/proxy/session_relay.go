package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

const sessionRequirementTTL = 24 * time.Hour
const maxSessionRequirements = 256
const sessionErrorLimit = 64 << 10

type sessionRequirement struct {
	identity string
	until    time.Time
}

// A relay may expose OpenCode's API under another hostname. Learn its header
// requirement only from an explicit missing-session diagnostic. Endpoint/auth
// changes and expiry discard the hint; no credentials or session IDs are saved.
func (p *Proxy) providerSessionRequired(up *config.Upstream) bool {
	if up == nil {
		return false
	}
	if openCodeEndpoint(up.BaseURL) {
		return true
	}
	p.sessionRequirementMu.RLock()
	hint, found := p.sessionRequirements[up.ID]
	p.sessionRequirementMu.RUnlock()
	return found && time.Now().Before(hint.until) && hint.identity == up.RoutingIdentity()
}

func (p *Proxy) rememberSessionRequirement(up *config.Upstream) {
	identity, now := up.RoutingIdentity(), time.Now()
	p.sessionRequirementMu.Lock()
	defer p.sessionRequirementMu.Unlock()
	if p.sessionRequirements == nil {
		p.sessionRequirements = map[string]sessionRequirement{}
	}
	for id, hint := range p.sessionRequirements {
		if !now.Before(hint.until) {
			delete(p.sessionRequirements, id)
		}
	}
	if _, exists := p.sessionRequirements[up.ID]; !exists && len(p.sessionRequirements) >= maxSessionRequirements {
		oldest, found := "", false
		var until time.Time
		for id, hint := range p.sessionRequirements {
			if !found || hint.until.Before(until) {
				oldest, until = id, hint.until
				found = true
			}
		}
		delete(p.sessionRequirements, oldest)
	}
	p.sessionRequirements[up.ID] = sessionRequirement{identity: identity, until: now.Add(sessionRequirementTTL)}
}

func missingProviderSession(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusUnprocessableEntity && status != http.StatusPreconditionRequired {
		return false
	}
	if len(body) > sessionErrorLimit || !json.Valid(body) {
		return false
	}
	text := upstreamerror.ErrorText(body)
	if !strings.Contains(text, "x-opencode-session") || upstreamerror.AuthenticationEvidence(status, text) || upstreamerror.QuotaEvidence(status, text) || upstreamerror.RateLimitEvidence(status, text) || strings.Contains(text, "free tier") {
		return false
	}
	typed := strings.NewReplacer("_", "", "-", "", " ", "").Replace(text)
	for _, restriction := range []string{"freetiererror", "freeusagelimiterror", "permissiondenied", "accessdenied", "authorizationerror"} {
		if strings.Contains(typed, restriction) {
			return false
		}
	}
	if strings.Contains(typed, "missingsessionid") {
		return true
	}
	return strings.Contains(text, "missing x-opencode-session") || strings.Contains(text, "x-opencode-session is required") ||
		strings.Contains(text, "header") && (strings.Contains(text, "missing") || strings.Contains(text, "required"))
}

// A buffered rejection is retried once using the same credential and startup
// allowance. An existing session is never replaced to work around a rejection.
func (p *Proxy) retryProviderSession(up *config.Upstream, typ, prefix string, r *http.Request, body []byte, capture *bytes.Buffer, w http.ResponseWriter, key string, alreadySent bool, fr *forwardResult, err error) (*forwardResult, error) {
	if err != nil || fr == nil || alreadySent || fr.localFailure || fr.committed || fr.cooling || !missingProviderSession(fr.status, fr.evidence()) || r.Context().Err() != nil || tierExpired(r) || upstreamStartExpired(r) {
		return fr, err
	}
	current := p.currentUpstream(up)
	model := modelFromBody(body)
	if model == "" {
		model = r.URL.Query().Get("model")
	}
	if current == nil || !credentialAllowed(current, key, model) {
		return fr, err
	}
	prepared, prepareErr := withProviderSession(r, body, requestSessionScope(r))
	if prepareErr != nil {
		return fr, nil // A malformed local identifier is not a provider/network failure.
	}
	p.rememberSessionRequirement(up)
	p.trace(r, "request.session_retry", map[string]any{"upstream_id": up.ID, "model": modelFromBody(body), "status": fr.status})
	if capture != nil {
		capture.Reset()
	}
	return p.forwardOnceWithKeyRequest(up, typ, prefix, prepared, body, capture, w, key)
}

// Test/probe traffic uses the same repair without changing configuration or
// losing an unmatched/oversized error body. The caller still owns the body.
func (p *Proxy) repairTestSession(up *config.Upstream, r, req *http.Request, body []byte, key, format string, client *http.Client, resp *http.Response, err error) (*http.Response, error) {
	if err != nil || resp == nil || req.Header.Get("X-Opencode-Session") != "" {
		return resp, err
	}
	status := resp.StatusCode
	// TestRequest normally returns at headers. Only inspect small, finite
	// success envelopes; streaming/open-ended answers must remain unbuffered.
	logical := status == http.StatusOK && resp.ContentLength > 0 && resp.ContentLength <= sessionErrorLimit &&
		strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "json")
	if !logical && status != 400 && status != 422 && status != 428 {
		return resp, err
	}
	original := resp.Body
	prefix, readErr := io.ReadAll(io.LimitReader(original, sessionErrorLimit+1))
	resp.Body = struct {
		io.Reader
		io.Closer
	}{Reader: &heldBody{prefix: prefix, err: readErr, body: original}, Closer: original}
	if logical {
		if !upstreamerror.HasErrorEnvelope(prefix) {
			return resp, err
		}
		status = logicalErrorStatus(prefix)
	}
	if readErr != nil || !missingProviderSession(status, prefix) || r.Context().Err() != nil {
		return resp, err
	}
	prepared, prepareErr := withProviderSession(r, body, "probe\x00"+key)
	if prepareErr != nil {
		return resp, nil
	}
	p.rememberSessionRequirement(up)
	retry, buildErr := p.buildUpstreamRequest(up, format, prepared, body, req.URL.String(), key, nil)
	if buildErr != nil {
		return resp, nil
	}
	retry.Header.Set("Content-Type", "application/json")
	retry.Header.Set("Accept-Encoding", "identity")
	resp.Body.Close()
	p.trace(r, "request.session_retry", map[string]any{"upstream_id": up.ID, "model": modelFromBody(body), "status": resp.StatusCode, "probe": true})
	responseObservation(r).sent()
	return p.providerHTTPDo(client, retry)
}
