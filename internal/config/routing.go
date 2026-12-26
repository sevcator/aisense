package config

import (
	"encoding/json"
	"fmt"
)

// RoutingCfg contains request limits and model spelling preferences.
type RoutingCfg struct {
	ResponseStartTimeoutSeconds int  `json:"response_start_timeout_seconds"`
	RequestStartTimeoutSeconds  int  `json:"request_start_timeout_seconds"`
	StreamIdleTimeoutSeconds    int  `json:"stream_idle_timeout_seconds"`
	StreamResumeAttempts        int  `json:"stream_resume_attempts"`
	StreamResumeDelayMS         int  `json:"stream_resume_delay_ms"`
	UpstreamCacheTTLHours       int  `json:"upstream_cache_ttl_hours"` // legacy; verified history never expires
	StickyUpstreamTTLHours      int  `json:"sticky_upstream_ttl_hours"`
	ParallelUpstreams           int  `json:"parallel_upstreams"`
	ParallelDelayMS             int  `json:"parallel_delay_ms"`
	RemoveInvalidKeys           bool `json:"remove_invalid_keys"`
	QueueTargetRequests         bool `json:"queue_target_requests"`
}

func DefaultRouting() RoutingCfg {
	return RoutingCfg{ResponseStartTimeoutSeconds: 20, RequestStartTimeoutSeconds: 10, StreamIdleTimeoutSeconds: 60, StreamResumeAttempts: 1, StreamResumeDelayMS: 400, UpstreamCacheTTLHours: 24, StickyUpstreamTTLHours: 24, ParallelUpstreams: 2, ParallelDelayMS: 750}
}

func (c RoutingCfg) Validate() error {
	for _, field := range []struct {
		name            string
		value, min, max int
	}{
		{"response_start_timeout_seconds", c.ResponseStartTimeoutSeconds, 1, 120},
		{"request_start_timeout_seconds", c.RequestStartTimeoutSeconds, 0, 600},
		{"stream_idle_timeout_seconds", c.StreamIdleTimeoutSeconds, 0, 600},
		{"stream_resume_attempts", c.StreamResumeAttempts, 0, 10},
		{"stream_resume_delay_ms", c.StreamResumeDelayMS, 0, 5000},
		{"upstream_cache_ttl_hours", c.UpstreamCacheTTLHours, 1, 720},
		{"sticky_upstream_ttl_hours", c.StickyUpstreamTTLHours, 1, 720},
		{"parallel_upstreams", c.ParallelUpstreams, 1, 4},
		{"parallel_delay_ms", c.ParallelDelayMS, 50, 5000},
	} {
		if field.value < field.min || field.value > field.max {
			return fmt.Errorf("routing.%s must be %d..%d", field.name, field.min, field.max)
		}
	}
	return nil
}

// RoutingIdentity scopes runtime state to the endpoint and authentication context.
func (u *Upstream) RoutingIdentity() string {
	mode := u.AuthMode
	if mode == "" {
		mode = "swap"
	}
	b, _ := json.Marshal([]any{NormalizeBaseURL(u.BaseURL), mode, u.OAuth, u.UseProxy})
	return KeyFingerprint(string(b))
}
