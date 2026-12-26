package routehealth

import (
	"testing"
	"time"

	"aisense/internal/config"
)

func TestLatencyEWMA(t *testing.T) {
	m := New()
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }
	up := &config.Upstream{ID: "a", BaseURL: "https://a.test", Enabled: true, Models: []string{"*"}}

	m.RecordLatency(up, "gpt-4", 2*time.Second)
	got := m.LatencyMs(up)
	if got < 1900 || got > 2100 {
		t.Fatalf("first observation should be ~2000ms, got %f", got)
	}

	m.RecordLatency(up, "gpt-4", 1*time.Second)
	got = m.LatencyMs(up)
	if got < 1200 || got > 1800 {
		t.Fatalf("after blending a 1s observation, expected ~1300-1700ms, got %f", got)
	}
}

func TestLatencyDoesNotBecomeFasterWithAge(t *testing.T) {
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	up := testUp("up", 10)
	m.RecordLatency(up, "m", 10*time.Second)
	now = now.Add(30 * time.Minute)
	if got := m.LatencyMs(up); got != 10000 {
		t.Fatalf("aging changed measured latency: %f", got)
	}
	now = now.Add(StartTimingTTL)
	if got := m.LatencyMs(up); got != 10000 {
		t.Fatalf("retained measurement changed with age: %f", got)
	}
}

func TestMeasuredLatencyPrecedesUnknown(t *testing.T) {
	m := New()
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	fast := &config.Upstream{ID: "fast", BaseURL: "https://fast.test", Priority: 10, Enabled: true, Models: []string{"*"}}
	slow := &config.Upstream{ID: "slow", BaseURL: "https://slow.test", Priority: 10, Enabled: true, Models: []string{"*"}}
	unknown := &config.Upstream{ID: "unknown", BaseURL: "https://unknown.test", Priority: 10, Enabled: true, Models: []string{"*"}}

	m.RecordLatency(fast, "gpt-4", 500*time.Millisecond)
	m.RecordLatency(slow, "gpt-4", 5*time.Second)

	order := m.Order([]*config.Upstream{slow, fast, unknown}, "gpt-4")
	if order[0].ID != "fast" {
		t.Fatalf("unknown latency should sort first (gets a chance), got %s", order[0].ID)
	}
	if order[1].ID != "slow" {
		t.Fatalf("fast should be second, got %s", order[1].ID)
	}
	if order[2].ID != "unknown" {
		t.Fatalf("slow should be last, got %s", order[2].ID)
	}
}

func TestLatencyNeverOverridesPriority(t *testing.T) {
	m := New()
	now := time.Date(2025, 1, 1, 0, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return now }

	highPrioritySlow := &config.Upstream{ID: "high", BaseURL: "https://high.test", Priority: 1, Enabled: true, Models: []string{"*"}}
	lowPriorityFast := &config.Upstream{ID: "low", BaseURL: "https://low.test", Priority: 5, Enabled: true, Models: []string{"*"}}

	m.RecordLatency(highPrioritySlow, "gpt-4", 10*time.Second)
	m.RecordLatency(lowPriorityFast, "gpt-4", 100*time.Millisecond)

	order := m.Order([]*config.Upstream{lowPriorityFast, highPrioritySlow}, "gpt-4")
	if order[0].ID != "high" {
		t.Fatalf("priority should win over latency, got %s first", order[0].ID)
	}
}
