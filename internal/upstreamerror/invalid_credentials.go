package upstreamerror

import (
	"net/http"
	"regexp"
)

var invalidCredentialText = regexp.MustCompile(`(?i)(invalid[ _-]?(api[ _-]?)?key\b|incorrect api[ _-]?key|api[ _-]?key[^.\n]{0,40}\b(invalid|not valid|revoked|expired|inactive|disabled|not found|does not exist|unknown)\b|invalid or revoked|invalid[ _-]?(access[ _-]?)?token\b|token (is )?(invalid|expired|revoked|disabled)\b|token_not_found|api_key_invalid|unknown api key|无效的令牌|令牌[^\n]{0,20}(无效|过期|禁用|不存在|已删除))`)
var ambiguousCredentialText = regexp.MustCompile(`(?i)(upstream|bad_response_status_code|上游|三方|third[ -]party|provider|channel|渠道|\bmodel|permission|access denied|\bclient|\bip\b|whitelist|region|country|location|missing|not provided|no api key|please provide|carry|required|quota|credit|balance|billing|payment|rate[ _-]?limit|too many)`)

// InvalidCredentialEvidence is intentionally stricter than an auth retry.
// Bare 401/403, missing headers, shared-provider failures and model/account
// restrictions cannot permanently remove a configured credential.
func InvalidCredentialEvidence(status int, text string) bool {
	if status != http.StatusUnauthorized && status != http.StatusForbidden && status != http.StatusBadRequest {
		return false
	}
	return invalidCredentialText.MatchString(text) && !ambiguousCredentialText.MatchString(text) &&
		!QuotaEvidence(status, text) && !RateLimitEvidence(status, text)
}
