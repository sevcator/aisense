package upstreamerror

import (
	"testing"
	"time"
)

func TestMinuteQuotaIsTemporaryButAccountBalanceIsNot(t *testing.T) {
	for _, text := range []string{"Model TPM/RPM limit exceeded", "Quota exhausted for tokens per minute", "Requests per minute quota exceeded", "每分钟请求频率超限"} {
		if RateLimitWindow(text) != time.Minute || !RateLimitEvidence(429, text) || QuotaEvidence(429, text) {
			t.Fatal("a resetting minute window was treated as a spent account", text)
		}
	}
	for _, text := range []string{"Insufficient account balance; requests per minute cannot be purchased", "Daily quota exceeded", "Monthly token quota exhausted"} {
		if !QuotaEvidence(429, text) || RateLimitEvidence(429, text) {
			t.Fatal("a spent account was treated as a temporary minute window", text)
		}
	}
}
