package routehealth

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
)

func TestResponseHitchanceThresholds(t *testing.T) {
	for _, tc := range []struct {
		seconds     int
		score, next float64
	}{
		{10, 100, 90}, {15, 90, 85}, {20, 85, 80}, {25, 80, 75}, {30, 75, 70}, {35, 70, 65}, {40, 65, 60}, {45, 60, 55}, {50, 55, 50}, {100, 50, 20},
	} {
		boundary := time.Duration(tc.seconds) * time.Second
		if got := ResponseHitchance(boundary); got != tc.score {
			t.Fatalf("at %ds: %v, want %v", tc.seconds, got, tc.score)
		}
		if got := ResponseHitchance(boundary + time.Nanosecond); got != tc.next {
			t.Fatalf("after %ds: %v, want %v", tc.seconds, got, tc.next)
		}
	}
	if ResponseHitchance(0) != 0 || ResponseHitchance(-time.Second) != 0 {
		t.Fatal("invalid timing invented a score")
	}
}

func TestKeyHitchanceBrokenStreamRetainsOneTimingAndLosesPriority(t *testing.T) {
	up := &config.Upstream{ID: "up", BaseURL: "https://fixture.invalid", Enabled: true, AuthMode: "none", Models: []string{"m"}}
	m := New()
	at, fp := time.Now().Add(-time.Second), config.KeyFingerprint("")
	m.RecordKeyResponse(up, "m", fp, at, 200*time.Millisecond)
	m.RecordKeyResponse(up, "m", fp, at, 0)
	if score := m.KeyHitchance(up, "m", fp); score.Samples != 1 || score.AverageMS == nil || *score.AverageMS != 200 || score.Percent == nil || *score.Percent != 0 {
		t.Fatal("broken stream double-counted or retained a positive score", score)
	}
}

func TestKeyHitchanceHonorsBlocksAndDisabledEndpoints(t *testing.T) {
	up := &config.Upstream{ID: "up", BaseURL: "https://fixture.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"a", "b"}, Models: []string{"m"}}
	m := New()
	for _, key := range up.APIKeys {
		m.RecordKeyResponse(up, "m", config.KeyFingerprint(key), time.Now().Add(-time.Second), time.Second)
	}
	up.KeyBlockedModels = map[string][]string{config.KeyFingerprint("a"): {"m"}}
	if score := m.ModelHitchance(up, "m"); score.Percent == nil || *score.Percent != 50 || score.RestrictedKeys != 1 || score.AliveKeys != 1 {
		t.Fatal("blocked key inflated the model's score", score)
	}
	up.Enabled = false
	if score := m.KeyHitchance(up, "m", config.KeyFingerprint("b")); score.Percent == nil || *score.Percent != 0 || score.AliveKeys != 0 {
		t.Fatal("disabled endpoint retained a positive key score", score)
	}
}

func TestKeyHitchanceConcurrentObservationsRemainBounded(t *testing.T) {
	up := &config.Upstream{ID: "up", BaseURL: "https://fixture.invalid", Enabled: true, AuthMode: "swap", Models: []string{"m"}}
	for i := 0; i < 16; i++ {
		up.APIKeys = append(up.APIKeys, fmt.Sprint(i))
	}
	m := New()
	var wg sync.WaitGroup
	attemptBase := time.Now().Add(-time.Second)
	for _, key := range up.APIKeys {
		wg.Add(1)
		go func(key string) {
			defer wg.Done()
			for j := 0; j < 80; j++ {
				attempted := attemptBase.Add(time.Duration(j) * time.Nanosecond)
				m.RecordKeyResponse(up, "m", config.KeyFingerprint(key), attempted, time.Second)
				m.KeyHitchances(up, "m")
			}
		}(key)
	}
	wg.Wait()
	snapshot := m.PerformanceSnapshot()
	for _, h := range snapshot[up.ID].Keys["m"] {
		if len(h.Samples) != config.MaxKeyResponseSamples {
			t.Fatal("concurrent history lost its bound", len(h.Samples))
		}
	}
	h := snapshot[up.ID].Keys["m"][config.KeyFingerprint("0")]
	h.Samples[0].ResponseMS = 99999
	if score := m.ModelHitchance(up, "m"); score.AverageMS == nil || *score.AverageMS != 1000 || score.AliveKeys != 16 {
		t.Fatal("performance snapshot shared mutable samples", score)
	}
}

func TestKeyHitchanceUsesArithmeticMeanAndEveryConfiguredKey(t *testing.T) {
	up := &config.Upstream{ID: "endpoint", BaseURL: "https://fixture.invalid", Enabled: true, AuthMode: "swap", APIKeys: []string{"fast", "slow"}, Models: []string{"m", "other"}}
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	fast, slow := config.KeyFingerprint("fast"), config.KeyFingerprint("slow")
	m.RecordKeyResponse(up, "m", fast, now.Add(-30*time.Second), 8*time.Second)
	m.RecordKeyResponse(up, "m", fast, now.Add(-20*time.Second), 16*time.Second)
	s := m.KeyHitchance(up, "m", fast)
	if s.Percent == nil || *s.Percent != 90 || s.AverageMS == nil || *s.AverageMS != 12000 {
		t.Fatalf("wrong arithmetic mean: %+v", s)
	}
	model := m.ModelHitchance(up, "m")
	if model.Percent == nil || *model.Percent != 45 || model.TotalKeys != 2 || model.UnknownKeys != 1 {
		t.Fatalf("untested keys inflated the endpoint score: %+v", model)
	}
	m.RecordKeyResponse(up, "m", slow, now.Add(-10*time.Second), 0)
	model = m.ModelHitchance(up, "m")
	if *model.Percent != 45 || model.FailedKeys != 1 || model.AliveKeys != 1 {
		t.Fatal("failed key did not contribute zero")
	}
	m.RecordKeyResponse(up, "m", fast, now.Add(-time.Second), 0)
	if score := m.ModelHitchance(up, "m"); score.Percent == nil || *score.Percent != 0 || score.AliveKeys != 0 {
		t.Fatal("no living keys must mean zero hitchance")
	}
	if score := m.KeyHitchance(up, "other", fast); score.Percent != nil {
		t.Fatal("one model trained another")
	}
	changed := *up
	changed.BaseURL = "https://changed.invalid"
	if score := m.KeyHitchance(&changed, "m", fast); score.Percent != nil {
		t.Fatal("endpoint edit inherited old timing")
	}
}

func TestKeyHitchanceWindowExpiryAndLateResponse(t *testing.T) {
	up := &config.Upstream{ID: "up", BaseURL: "https://fixture.invalid", Enabled: true, AuthMode: "none", Models: []string{"m"}}
	m := New()
	now := time.Now()
	m.now = func() time.Time { return now }
	fingerprint := config.KeyFingerprint("")
	for i := 0; i < 40; i++ {
		m.RecordKeyResponse(up, "m", fingerprint, now.Add(-time.Duration(100-i)*time.Second), time.Second)
	}
	if s := m.KeyHitchance(up, "m", fingerprint); s.Samples != config.MaxKeyResponseSamples {
		t.Fatal("history was not bounded")
	}
	m.RecordKeyResponse(up, "m", fingerprint, now.Add(-2*time.Second), 0)
	// An older request arriving late must not erase a newer request's failure.
	now = now.Add(time.Second)
	m.RecordKeyResponse(up, "m", fingerprint, now.Add(-20*time.Second), 10*time.Second)
	if s := m.KeyHitchance(up, "m", fingerprint); s.Percent == nil || *s.Percent != 0 {
		t.Fatal("late success erased a newer failure")
	}
	m.RecordKeyResponse(up, "m", fingerprint, now, 2*time.Second)
	if s := m.KeyHitchance(up, "m", fingerprint); s.Percent == nil || *s.Percent != 100 {
		t.Fatal("a new successful probe did not recover the key")
	}
	now = now.Add(config.PerformanceTTL + time.Second)
	if s := m.KeyHitchance(up, "m", fingerprint); s.Percent == nil || *s.Percent != 100 {
		t.Fatal("successful timing expired without a new observation")
	}
	if ResponseHitchance(101*time.Second) != 20 {
		t.Fatal("slow valid responses lost their minimum score")
	}
}
