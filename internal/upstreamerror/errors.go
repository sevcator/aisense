package upstreamerror

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
)

var authenticationText = regexp.MustCompile(`(?i)(invalid_api_key|authentication_error|authentication failed|invalid (api[ _-]?key|authentication credentials)|api[ _-]?key (is )?(invalid|expired|revoked|disabled))`)

// AuthenticationEvidence reads provider error fields, never request content.
func AuthenticationEvidence(status int, text string) bool {
	return status == http.StatusUnauthorized || authenticationText.MatchString(text)
}

// ErrorText extracts bounded error fields without reading completion content.
func ErrorText(body []byte) string {
	return ErrorTextWithLimit(body, 64<<10)
}

// ErrorTextWithLimit shares recursive error extraction with bounded admin probes.
// Normal forwarding retains its smaller evidence budget through ErrorText.
func ErrorTextWithLimit(body []byte, limit int) string {
	if len(body) > limit {
		return "" // Never turn a bounded/truncated structured response into text.
	}
	// Reuse the envelope parser used by forwarding. Incomplete or synthetic
	// SSE never falls back to plain text evidence.
	if payloads, sse := sseErrorPayloads(body, limit); sse {
		var evidence []string
		for _, payload := range payloads {
			evidence = append(evidence, ErrorTextWithLimit(payload, limit))
		}
		return strings.Join(evidence, " ")
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) == nil && obj != nil {
		var values []string
		var extract func(json.RawMessage, int)
		extract = func(b json.RawMessage, depth int) {
			if depth > 5 {
				return
			}
			var s string
			if json.Unmarshal(b, &s) == nil {
				values = append(values, s)
				return
			}
			var o map[string]json.RawMessage
			if json.Unmarshal(b, &o) != nil {
				return
			}
			for _, k := range []string{"error", "message", "msg", "detail", "title", "code", "type", "reason"} {
				if v, ok := o[k]; ok {
					extract(v, depth+1)
				}
			}
		}
		if e, ok := obj["error"]; ok {
			extract(e, 0)
		} else {
			for _, k := range []string{"message", "msg", "detail", "title", "code", "type"} {
				if v, ok := obj[k]; ok {
					extract(v, 0)
				}
			}
		}
		return strings.ToLower(strings.Join(values, " "))
	}
	text := strings.TrimSpace(string(body))
	// A truncated JSON document or an HTML login/WAF page is not proof of invalidity.
	if strings.HasPrefix(text, "{") || strings.HasPrefix(text, "[") || strings.HasPrefix(text, "<") {
		return ""
	}
	return strings.ToLower(text)
}

var (
	rateLimitTextRe      = regexp.MustCompile(`(?i)(rate[ _-]?limit|too many requests|\b[rt]p[ms]\b|(tokens?|requests?) per (minute|second)|per[ _-]minute|throttl|slow down|too many concurrent|concurrency limit|请求过于频繁|频率|限流|速率)`)
	quotaTextRe          = regexp.MustCompile(`(?i)(arrearage|good standing|account overdue|overdue payment|overdue balance|quota|credit|balance|billing|payment|insufficient|funds|\b(daily|weekly|monthly)\b|per (day|week|month)|额度|余额|每(日|天|周|月)|使用上限|重置)`)
	concurrencyTextRe    = regexp.MustCompile(`(?i)(too many concurrent|concurrency limit|concurrent requests?|并发请求|并发数)`)
	exhaustedQuotaTextRe = regexp.MustCompile(`(?i)(insufficient|exhausted|depleted|not enough (credit|balance|fund)|out of (credit|fund)|payment required|不足|耗尽|用尽|欠费)`)
)

// RateLimitEvidence tells a rate limit (requests or tokens per minute, "too many
// requests") from a spent quota or balance: the first clears by itself within a
// minute, the second does not.
func RateLimitEvidence(status int, text string) bool {
	if QuotaEvidence(status, text) {
		return false
	}
	return status == http.StatusTooManyRequests || rateLimitTextRe.MatchString(text) || concurrencyTextRe.MatchString(text)
}

func QuotaEvidence(status int, text string) bool {
	// Concurrency-limit notices may explain that adding balance increases the
	// allowed parallelism. A mention of balance there is not a spent account.
	// Actual exhaustion and payment-required statuses remain quota evidence.
	if status != http.StatusPaymentRequired && concurrencyTextRe.MatchString(text) && !exhaustedQuotaTextRe.MatchString(text) {
		return false
	}
	if status != http.StatusPaymentRequired && RateLimitWindow(text) > 0 && !longQuotaWindow.MatchString(text) && !(financialQuota.MatchString(text) && exhaustedQuotaTextRe.MatchString(text)) {
		return false
	}
	return status == http.StatusPaymentRequired || quotaTextRe.MatchString(strings.ReplaceAll(text, "_", " "))
}

var (
	// modelDownText is a provider saying that a model it knows cannot be served
	// there now: opencode's 400 "Upstream request failed: Model is unavailable."
	// (type server_error), omniroute's "model 'glm-5.3-flash' is not available in
	// the active live catalog", Azure's 404 DeploymentNotFound.
	modelDownText = regexp.MustCompile(`model\b.{0,80}?\b(is|are)\s+(currently\s+|temporarily\s+)?(unavailable|not available)|deploymentnotfound|deployment for this resource does not exist`)
	// accountText is wording about the caller's plan or access: another key may
	// well have it, so credentials remain eligible for other models.
	accountText = regexp.MustCompile(`\b(your|plan|tier|account|subscription|access|permission|entitle)`)
)

// ModelDown reports a provider saying a model cannot be served there right now.
// That is about the route, not the request: the model rests on that upstream
// and the walk goes on, as for a model the upstream does not list. Read as a
// request error, opencode's answer reached Hermes as a final 400 while other
// routes were only resting (2026-10-02).
func ModelDown(text string) bool {
	return modelDownText.MatchString(text) && !accountText.MatchString(text)
}
