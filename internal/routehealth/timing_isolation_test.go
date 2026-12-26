package routehealth

import (
	"path/filepath"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestTimingsAreIndependentForEndpointsAndExactModels(t *testing.T) {
	m := New()
	a, b := testUp("a", 10), testUp("b", 10)
	m.RecordLatency(a, "m", time.Second)
	m.RecordLatency(a, "m-thinking", 12*time.Second)
	m.RecordLatency(b, "m", 4*time.Second)
	m.RecordLatency(b, "m-thinking", 2*time.Second)
	for _, tc := range []struct {
		up    *config.Upstream
		model string
		want  time.Duration
	}{{a, "m", time.Second}, {a, "m-thinking", 12 * time.Second}, {b, "m", 4 * time.Second}, {b, "m-thinking", 2 * time.Second}} {
		if got := m.StartTiming(tc.up, tc.model); got.Latency != tc.want || got.Samples != 1 {
			t.Fatalf("%s/%s = %+v", tc.up.ID, tc.model, got)
		}
	}
	if got := m.StartTiming(a, "other"); got.Samples != 0 {
		t.Fatal("unrelated model inherited timing", got)
	}
	if got := m.Order([]*config.Upstream{b, a}, "m")[0]; got != a {
		t.Fatal("wrong endpoint for m", got.ID)
	}
	if got := m.Order([]*config.Upstream{a, b}, "m-thinking")[0]; got != b {
		t.Fatal("wrong endpoint for thinking", got.ID)
	}
}

func TestFirstOutputOrdersRoutesIndependentlyOfReasoningDuration(t *testing.T) {
	m := New()
	a, b := testUp("a", 10), testUp("b", 10)
	m.RecordLatency(a, "m", time.Second)
	m.RecordPerformance(a, "m", time.Second, time.Minute)
	m.RecordLatency(b, "m", 3*time.Second)
	m.RecordPerformance(b, "m", 3*time.Second, 4*time.Second)
	if got := m.Order([]*config.Upstream{b, a}, "m")[0]; got != a {
		t.Fatal("long thinking changed first-output ordering", got.ID)
	}
	if got := m.ModelTimings(a)["m"]; got.StartMS != 1000 || got.ReasoningMS != 59000 {
		t.Fatal(got)
	}
}

func TestStartupTimingPersistsBeforeStreamCompletion(t *testing.T) {
	cfg, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	up := &config.Upstream{ID: "up", BaseURL: "https://timing.invalid", AuthMode: "none", Enabled: true, Models: []string{"m", "m-thinking"}}
	if err := cfg.Update(func(c *config.Config) error { c.Upstreams = []*config.Upstream{up}; return nil }); err != nil {
		t.Fatal(err)
	}
	m := New()
	m.RecordLatency(up, "m", 20*time.Second)
	for i := 0; i < 3; i++ {
		m.RecordLatency(up, "m", time.Second)
	}
	m.RecordLatency(up, "m-thinking", 7*time.Second)
	if err := cfg.SavePerformance(m.PerformanceSnapshot()); err != nil {
		t.Fatal(err)
	}
	reloaded, err := config.Load(cfg.Path())
	if err != nil {
		t.Fatal(err)
	}
	fresh := New()
	saved := reloaded.Get().Upstreams[0]
	if got := fresh.StartTiming(saved, "m-thinking"); got.Latency != 7*time.Second || got.Samples != 1 {
		t.Fatal(got)
	}
	if got := fresh.StartTiming(saved, "m"); got.RecentMax != 20*time.Second || got.Samples != 4 {
		t.Fatal(got)
	}
	fresh.RecordLatency(saved, "m", time.Second)
	if got := fresh.StartTiming(saved, "m"); got.RecentMax != 20*time.Second {
		t.Fatal("restart erased recent slow thinking", got)
	}
	changed := *saved
	changed.BaseURL = "https://replacement.invalid"
	if got := fresh.StartTiming(&changed, "m"); got.Samples != 0 {
		t.Fatal("edited endpoint inherited timing", got)
	}
}

func TestTimingSnapshotsAreIndependentDuringConcurrentRequests(t *testing.T) {
	m := New()
	up := testUp("up", 10)
	var wg sync.WaitGroup
	for i := 0; i < 40; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			m.RecordLatency(up, "m", time.Second)
			m.PerformanceSnapshot()
			m.ModelTimings(up)
		}()
	}
	wg.Wait()
	if got := m.StartTiming(up, "m"); got.Samples != 40 || got.Latency != time.Second {
		t.Fatal(got)
	}
	snapshot := m.PerformanceSnapshot()
	delete(snapshot[up.ID].Models, "m")
	if got := m.StartTiming(up, "m"); got.Samples != 40 {
		t.Fatal("snapshot shared live state", got)
	}
}
