package upstreamerror

import (
	"regexp"
	"time"
)

var minuteRateWindow = regexp.MustCompile(`(?i)(\b[rt]pm\b|per[ _-]+min(?:ute)?s?\b|(?:requests?|tokens?)/(?:min|minute)\b|每分钟)`)
var secondRateWindow = regexp.MustCompile(`(?i)(\b[rtq]ps\b|per[ _-]+second\b|(?:requests?|tokens?)/(?:s|sec|second)\b|每秒)`)
var hourRateWindow = regexp.MustCompile(`(?i)(per[ _-]+hour\b|(?:requests?|tokens?)/hour\b|每小时)`)
var financialQuota = regexp.MustCompile(`(?i)(credit|balance|billing|payment|funds?|arrearage|余额|欠费)`)
var longQuotaWindow = regexp.MustCompile(`(?i)(\b(daily|weekly|monthly)\b|per[ _-]+(day|week|month)|每天|每日|每周|每月)`)

// RateLimitWindow uses explicit dimensions in provider error fields. Without
// a reset hint, retrying an RPM/TPM rejection after two seconds is premature.
func RateLimitWindow(text string) time.Duration {
	if hourRateWindow.MatchString(text) {
		return time.Hour
	}
	if minuteRateWindow.MatchString(text) {
		return time.Minute
	}
	if secondRateWindow.MatchString(text) {
		return time.Second
	}
	return 0
}
