package proxy

import (
	"aisense/internal/upstreamerror"
	"encoding/json"
	"net/http"
	"strings"
)

type upstreamEvidence struct {
	Status int
	Body   []byte
	Header http.Header
}

// terminalModelArtsModelError preserves ModelArts' explicit invalid-model
// response. Treating this deployment/configuration error as a retryable model
// spelling miss can silently return a different provider's answer instead.
func terminalModelArtsModelError(fr *forwardResult) bool {
	if fr == nil || fr.committed || fr.status < 400 || fr.status >= 500 {
		return false
	}
	var payload struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
		ErrorCode string `json:"error_code"`
	}
	if json.Unmarshal(fr.evidence(), &payload) != nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(payload.Error.Code), "ModelArts.81009") ||
		strings.EqualFold(strings.TrimSpace(payload.ErrorCode), "ModelArts.81009")
}

func retryableUpstreamStatus(status int) bool {
	return status == 401 || status == 402 || status == 403 || status == 404 || status == 408 || status == 409 || status == 425 || status == 429 || status >= 500
}

func retryableUpstreamFailure(fr *forwardResult) bool {
	return fr != nil && retryableUpstreamStatus(fr.status) && (fr.status >= 500 || !upstreamerror.NamesTheMistake(fr.evidence()))
}

// Keep account limits and explicit model/request refusals separate from
// transient provider failures; their retry and cooldown scopes differ.
func transientUpstreamFailure(fr *forwardResult) bool {
	if fr == nil || fr.committed || fr.localFailure || fr.cooling || fr.invalidAnswer {
		return false
	}
	if fr.status != 408 && fr.status != 409 && fr.status != 425 && fr.status < 500 {
		return false
	}
	return !credentialFailure(fr) && !nameRefused(fr) && !modelDown(fr) && !modelAccessDenied(fr) && !upstreamerror.NamesTheMistake(fr.evidence())
}
// isGenericScriptUserAgent reports whether ua is a generic HTTP library
// User-Agent that Cloudflare-fronted upstreams commonly reject with Error 1010.
func isGenericScriptUserAgent(ua string) bool {
	low := strings.ToLower(strings.TrimSpace(ua))
	for _, prefix := range []string{"python-urllib/", "python-requests/", "curl/", "go-http-client/", "wget/"} {
		if strings.HasPrefix(low, prefix) {
			return true
		}
	}
	return false
}

// isCloudflareUserAgentBlock reports whether fr is a Cloudflare Error 1010
// browser-signature / User-Agent WAF rejection rather than a bad API key.
func isCloudflareUserAgentBlock(fr *forwardResult) bool {
	if fr == nil || fr.status != 403 {
		return false
	}
	low := strings.ToLower(string(fr.evidence()))
	return strings.Contains(low, "browser_signature_banned") ||
		(strings.Contains(low, "cloudflare") && (strings.Contains(low, "error 1010") || strings.Contains(low, `"error_code":1010`)))
}

func credentialFailure(fr *forwardResult) bool {
	if fr == nil || fr.localFailure || fr.cooling || nameRefused(fr) || modelDown(fr) || modelAccessDenied(fr) || isCloudflareUserAgentBlock(fr) {
		return false
	}
	if upstreamerror.NamesTheMistake(fr.evidence()) {
		return false
	}
	text := upstreamerror.ErrorText(fr.evidence())
	return upstreamerror.AuthenticationEvidence(fr.status, text) || fr.status == 402 || fr.status == 403 || fr.status == 429 || upstreamerror.QuotaEvidence(fr.status, text) || upstreamerror.RateLimitEvidence(fr.status, text)
}
func upstreamFailureReason(fr *forwardResult) string {
	if fr.cooling {
		return "cooling"
	}
	if fr.invalidAnswer {
		return "invalid response"
	}
	if fr.credentialIssue == issueQuota {
		return "quota exhausted"
	}
	if fr.credentialIssue == issueModelAccess {
		return "model access denied"
	}
	if fr.credentialIssue == issueAccountAccess {
		return "account access denied"
	}
	if temporaryRateLimit(fr) {
		return "rate limit"
	}
	if upstreamerror.NamesTheMistake(fr.evidence()) {
		return "request refused"
	}
	text := upstreamerror.ErrorText(fr.evidence())
	if upstreamerror.QuotaEvidence(fr.status, text) {
		return "quota exhausted"
	}
	if upstreamerror.RateLimitEvidence(fr.status, text) {
		return "rate limit"
	}
	if modelDown(fr) || nameRefused(fr) {
		return "model unavailable"
	}
	if fr.status == 429 {
		return "rate limit"
	}
	if isCloudflareUserAgentBlock(fr) {
		return "waf user-agent blocked"
	}
	if upstreamerror.AuthenticationEvidence(fr.status, text) || fr.status == 403 {
		return "authentication failed"
	}
	if fr.status == 402 {
		return "quota exhausted"
	}
	if fr.status >= 500 {
		return "upstream error"
	}
	return "request refused"
}
