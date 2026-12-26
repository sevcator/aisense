package proxy

import (
	"fmt"
	"net/http"
	"testing"
	"time"
)

func TestProviderRateResetHints(t *testing.T) {
	now := time.Date(2026, 11, 2, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		header     http.Header
		body, text string
		want       time.Duration
	}{
		{"retry-seconds", http.Header{"Retry-After": {"25"}}, "", "", 25 * time.Second},
		{"retry-date", http.Header{"Retry-After": {now.Add(45 * time.Second).Format(http.TimeFormat)}}, "", "", 45 * time.Second},
		{"reset-duration", http.Header{"X-Ratelimit-Reset-Requests": {"1m30s"}}, "", "", 90 * time.Second},
		{"reset-epoch", http.Header{"X-Ratelimit-Reset": {fmt.Sprint(now.Add(time.Minute).Unix())}}, "", "", time.Minute},
		{"reset-epoch-ms", http.Header{"X-Ratelimit-Reset": {fmt.Sprint(now.Add(time.Minute).UnixMilli())}}, "", "", time.Minute},
		{"azure-ms", http.Header{"X-Ms-Retry-After-Ms": {"3200"}}, "", "", 3200 * time.Millisecond},
		{"body-seconds", nil, `{"error":{"retry_after":35}}`, "", 35 * time.Second},
		{"body-ms", nil, `{"error":{"retry_after_ms":3600000}}`, "", time.Hour},
		{"body-ms-string", nil, `{"error":{"retry_after_ms":"3600000"}}`, "", time.Hour},
		{"retry-info", nil, `{"error":{"details":[{"retryDelay":"12.5s"}]}}`, "", 12500 * time.Millisecond},
		{"text-seconds", nil, "", "Please try again in 32 seconds.", 32 * time.Second},
		{"text-minutes", nil, "", "Retry after 1.5 minutes", 90 * time.Second},
		{"longer-hint", http.Header{"Retry-After": {"3"}, "X-Ratelimit-Reset-Tokens": {"30s"}}, "", "", 30 * time.Second},
		{"explicit-zero", http.Header{"Retry-After": {"0"}}, "", "", 0},
		{"bounded", http.Header{"Retry-After": {"9223372036854775807"}}, "", "", maxProviderRatePause},
	} {
		t.Run(tc.name, func(t *testing.T) {
			delay, ok := providerRateDelay(tc.header, []byte(tc.body), tc.text, now)
			if !ok || delay != tc.want {
				t.Fatal("wrong reset delay", delay, tc.want, ok)
			}
		})
	}
	if _, ok := providerRateDelay(http.Header{"Retry-After": {"NaN"}, "X-Ratelimit-Reset": {"-5"}}, []byte(`{"error":{"retry_after":-1}}`), "", now); ok {
		t.Fatal("invalid reset hints were accepted")
	}
}

func TestExhaustedHeadersUseOnlyDepletedDimension(t *testing.T) {
	now := time.Now()
	header := http.Header{"X-Ratelimit-Remaining-Requests": {"0"}, "X-Ratelimit-Reset-Requests": {"5s"}, "X-Ratelimit-Remaining-Tokens": {"900"}, "X-Ratelimit-Reset-Tokens": {"60s"}}
	if delay, ok := exhaustedRateHeaders(header, now); !ok || delay != 5*time.Second {
		t.Fatal("a non-depleted token counter delayed a ready reset", delay, ok)
	}
	if delay, ok := exhaustedRateHeaders(http.Header{"X-Ratelimit-Remaining-Requests": {"0"}}, now); !ok || delay != time.Minute {
		t.Fatal("known zero capacity did not stop requests without a reset hint", delay, ok)
	}
	if _, ok := exhaustedRateHeaders(http.Header{"X-Ratelimit-Reset-Requests": {"30s"}}, now); ok {
		t.Fatal("a reset without a depleted counter delayed requests")
	}
	if delay, ok := exhaustedRateHeaders(http.Header{"X-Ratelimit-Remaining-Requests": {"0"}, "X-Ratelimit-Reset-Requests": {"0"}}, now); !ok || delay != 250*time.Millisecond {
		t.Fatal("an explicit immediate reset was replaced by an invented minute", delay, ok)
	}
}
