package proxy

import (
	"encoding/json"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const maxProviderRatePause = 24 * time.Hour

var retryDelayText = regexp.MustCompile(`(?i)(?:try again|retry|wait)\s+(?:(?:after|in|for)\s+)?([0-9]+(?:\.[0-9]+)?)\s*(milliseconds?|ms|seconds?|secs?|s|minutes?|mins?|m|hours?|h)\b`)
var keyWideRateText = regexp.MustCompile(`(?i)(all models|account[ -]wide|organization[ -]wide|per (?:api[ _-]?)?key\b|for (?:this|your) (?:api[ _-]?)?key\b)`)

func boundedRateDuration(seconds float64) (time.Duration, bool) {
	if math.IsNaN(seconds) || math.IsInf(seconds, 0) || seconds < 0 {
		return 0, false
	}
	return time.Duration(min(seconds, maxProviderRatePause.Seconds()) * float64(time.Second)), true
}

func rateDelayValue(raw string) (time.Duration, bool) {
	raw = strings.TrimSpace(raw)
	if number, err := strconv.ParseFloat(raw, 64); err == nil {
		return boundedRateDuration(number)
	}
	duration, err := time.ParseDuration(raw)
	if err != nil || duration < 0 {
		return 0, false
	}
	return min(duration, maxProviderRatePause), true
}

func rateResetValue(raw string, now time.Time) (time.Duration, bool) {
	if at, err := http.ParseTime(raw); err == nil {
		return min(max(0, at.Sub(now)), maxProviderRatePause), true
	}
	if at, err := time.Parse(time.RFC3339, raw); err == nil {
		return min(max(0, at.Sub(now)), maxProviderRatePause), true
	}
	if number, err := strconv.ParseFloat(strings.TrimSpace(raw), 64); err == nil && number >= 1e9 && !math.IsInf(number, 0) {
		if number >= 1e12 {
			number /= 1000
		}
		return boundedRateDuration(max(0, number-float64(now.UnixNano())/float64(time.Second)))
	}
	return rateDelayValue(raw)
}

func providerRateDelay(header http.Header, body []byte, text string, now time.Time) (time.Duration, bool) {
	var delay time.Duration
	found := false
	add := func(value time.Duration, ok bool) {
		if ok {
			delay, found = max(delay, value), true
		}
	}
	if raw := header.Get("Retry-After"); raw != "" {
		if value, ok := rateDelayValue(raw); ok {
			add(value, true)
		} else if at, err := http.ParseTime(raw); err == nil {
			add(min(max(0, at.Sub(now)), maxProviderRatePause), true)
		}
	}
	for _, name := range []string{"RateLimit-Reset", "X-RateLimit-Reset", "X-RateLimit-Reset-Requests", "X-RateLimit-Reset-Tokens"} {
		if raw := header.Get(name); raw != "" {
			add(rateResetValue(raw, now))
		}
	}
	if raw := header.Get("X-Ms-Retry-After-Ms"); raw != "" {
		if value, err := strconv.ParseFloat(raw, 64); err == nil {
			add(boundedRateDuration(value / 1000))
		}
	}
	for _, match := range retryDelayText.FindAllStringSubmatch(text, -1) {
		number, _ := strconv.ParseFloat(match[1], 64)
		unit := strings.ToLower(match[2])
		switch {
		case unit == "ms" || strings.HasPrefix(unit, "millisecond"):
			number /= 1000
		case unit == "m" || strings.HasPrefix(unit, "min"):
			number *= 60
		case unit == "h" || strings.HasPrefix(unit, "hour"):
			number *= 3600
		}
		add(boundedRateDuration(number))
	}
	if len(body) <= 64<<10 {
		var document any
		if json.Unmarshal(body, &document) == nil {
			var visit func(any, int)
			visit = func(value any, depth int) {
				if depth > 5 {
					return
				}
				switch node := value.(type) {
				case []any:
					for _, child := range node {
						visit(child, depth+1)
					}
				case map[string]any:
					for field, child := range node {
						name := strings.ToLower(strings.ReplaceAll(field, "_", ""))
						if name == "retryafter" || name == "retryafterseconds" || name == "retrydelay" || name == "resetafter" || name == "resetafterseconds" || name == "retryafterms" || name == "resetafterms" {
							var duration time.Duration
							var ok bool
							switch raw := child.(type) {
							case string:
								if number, err := strconv.ParseFloat(raw, 64); err == nil && strings.HasSuffix(name, "ms") {
									duration, ok = boundedRateDuration(number / 1000)
								} else {
									duration, ok = rateDelayValue(raw)
								}
							case float64:
								if strings.HasSuffix(name, "ms") {
									raw /= 1000
								}
								duration, ok = boundedRateDuration(raw)
							}
							add(duration, ok)
						}
						if field == "error" || field == "details" || field == "metadata" || field == "data" {
							visit(child, depth+1)
						}
					}
				}
			}
			visit(document, 0)
		}
	}
	return delay, found
}

func exhaustedRateHeaders(header http.Header, now time.Time) (time.Duration, bool) {
	var delay time.Duration
	found := false
	for _, pair := range [][2]string{
		{"X-RateLimit-Remaining-Requests", "X-RateLimit-Reset-Requests"},
		{"X-RateLimit-Remaining-Tokens", "X-RateLimit-Reset-Tokens"},
		{"X-RateLimit-Remaining", "X-RateLimit-Reset"},
		{"RateLimit-Remaining", "RateLimit-Reset"},
	} {
		remaining, err := strconv.ParseFloat(strings.TrimSpace(header.Get(pair[0])), 64)
		if err != nil || remaining != 0 {
			continue
		}
		if value, ok := rateResetValue(header.Get(pair[1]), now); ok {
			delay, found = max(delay, max(250*time.Millisecond, value)), true
		} else {
			// Zero capacity is still a useful stop signal when a provider omits
			// its reset header. Recheck after a quiet minute, not immediately.
			delay, found = max(delay, time.Minute), true
		}
	}
	return delay, found
}

func rateIsKeyWide(header http.Header, text string, model string) bool {
	return model == "" || keyWideRateText.MatchString(text) || strings.EqualFold(header.Get("X-RateLimit-Scope"), "key") || strings.EqualFold(header.Get("X-RateLimit-Scope"), "account")
}

func rateRestFor(state *upstreamKeyPoolState, model, key string) rateLimitRest {
	rest := state.rateLimits[rateModelKey(model, key)]
	global := state.rateLimits[rateModelKey("", key)]
	rest.until = maxTime(rest.until, global.until, state.rateOverflowUntil)
	rest.observedAt = maxTime(rest.observedAt, global.observedAt)
	rest.serialUntil = maxTime(rest.serialUntil, global.serialUntil)
	return rest
}
