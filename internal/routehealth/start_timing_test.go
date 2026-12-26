package routehealth

import (
	"testing"
	"time"

	"aisense/internal/config"
)

func TestSuccessfulStartupTimingDoesNotFadeOrIncludePenalties(t *testing.T) {
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	up := &config.Upstream{ID: "up", BaseURL: "https://example.invalid"}

	if got := m.StartTiming(up, "m"); got.Samples != 0 {
		t.Fatal(got)
	}
	for i := 0; i < 3; i++ {
		m.RecordLatency(up, "m", 4*time.Second)
	}

	now = now.Add(30 * time.Minute)
	if got := m.StartTiming(up, "m"); got.Latency != 4*time.Second || got.Samples != 3 {
		t.Fatal(got)
	}
	now = now.Add(StartTimingTTL)
	if got := m.StartTiming(up, "m"); got.Samples != 3 || got.Latency != 4*time.Second {
		t.Fatalf("successful estimate expired %v", got)
	}
	m.RecordLatency(up, "m", 10*time.Second)
	if got := m.StartTiming(up, "m"); got.Samples != 4 || got.Latency != 5800*time.Millisecond {
		t.Fatalf("successful observations were not retained: %v", got)
	}
}

func TestRestoreStartupTimingValidatesBoundsAndAge(t *testing.T) {
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	up := &config.Upstream{ID: "up", BaseURL: "https://example.invalid"}
	for _, timing := range []StartTiming{
		{Latency: time.Second, Samples: 3, ObservedAt: now.Add(time.Minute)},
		{Latency: time.Second, Samples: 0, ObservedAt: now},
		{Latency: 0, Samples: 3, ObservedAt: now},
		{Latency: 10 * time.Minute, Samples: 3, ObservedAt: now},
		{Latency: time.Second, Samples: 3, ObservedAt: now, RecentMax: -time.Second},
		{Latency: time.Second, Samples: 3, ObservedAt: now, RecentMax: 10 * time.Minute},
	} {
		m.RestoreStartTiming(up, "m", timing)
		if got := m.StartTiming(up, "m"); got.Samples != 0 {
			t.Fatal(got)
		}
	}
	m.RestoreStartTiming(up, "m", StartTiming{Latency: time.Second, Samples: 3, ObservedAt: now})
	if got := m.StartTiming(up, "m"); got.Samples != 3 || got.Latency != time.Second {
		t.Fatal(got)
	}
}

func TestRecentSlowStartupSurvivesUntilReplacedByNewSamples(t *testing.T) {
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	up := &config.Upstream{ID: "up", BaseURL: "https://example.invalid"}
	m.RecordLatency(up, "m", 20*time.Second)
	for i := 0; i < 6; i++ {
		m.RecordLatency(up, "m", time.Second)
	}

	if got := m.StartTiming(up, "m"); got.RecentMax != 20*time.Second || got.Latency >= 5*time.Second || got.Samples != 7 {
		t.Fatalf("fast turns or failure erased successful slow startup: %+v", got)
	}
	for i := 0; i < 2; i++ {
		m.RecordLatency(up, "m", time.Second)
	}
	if got := m.StartTiming(up, "m"); got.RecentMax != time.Second {
		t.Fatalf("outlier survived eight later starts: %+v", got)
	}
	now = now.Add(StartTimingTTL + time.Second)
	if got := m.StartTiming(up, "m"); got.Samples != 9 || got.RecentMax != time.Second {
		t.Fatal(got)
	}
	m.RecordLatency(up, "m", 2*time.Second)
	if got := m.StartTiming(up, "m"); got.Samples != 10 || got.RecentMax != 2*time.Second {
		t.Fatal(got)
	}
}

func TestRestoredRecentMaximumIsBoundedAndIdentityScoped(t *testing.T) {
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	up := &config.Upstream{ID: "up", BaseURL: "https://example.invalid"}
	m.RestoreStartTiming(up, "m", StartTiming{Latency: time.Second, Samples: 6, ObservedAt: now, RecentMax: 20 * time.Second})
	if got := m.StartTiming(up, "m"); got.RecentMax != 20*time.Second || got.Latency != time.Second {
		t.Fatal(got)
	}
	changed := *up
	changed.BaseURL = "https://changed.invalid"
	if got := m.StartTiming(&changed, "m"); got.RecentMax != 0 || got.Samples != 0 {
		t.Fatal(got)
	}
	for i := 0; i < 8; i++ {
		m.RecordLatency(up, "m", time.Second)
	}
	if got := m.StartTiming(up, "m"); got.RecentMax != time.Second {
		t.Fatal(got)
	}
}
