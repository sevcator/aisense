package dubias

import (
	"path/filepath"
	"testing"
	"time"
)

func TestBuildVerdictMatchAndDeceptive(t *testing.T) {
	// Legitimate match: deepseek-v4.1-flash-bonus -> deepseek-v4.1-flash-1214 (99.8%) -> keep as is, mark GREEN.
	matchOut := &RunnerOutput{
		Decision:    "scored",
		UsedOutputs: 3,
		Candidates: []CandidateScore{
			{Model: "deepseek-v4.1-flash-1214", DisplayName: "DeepSeek V4.1 Flash", Probability: 99.8, Score: 0.95},
			{Model: "mistral-5-nano", DisplayName: "Mistral 5 Nano", Probability: 0.2, Score: 0.42},
		},
	}
	v := BuildVerdict("up-melon", "melon", "deepseek-v4.1-flash-bonus", "deepseek-v4.1-flash:bonus", matchOut, nil)
	if v.Status != StatusMatch || v.Color != ColorGreen {
		t.Fatalf("match verdict = %+v, want status=match color=green", v)
	}
	if v.DisplayLabel != "deepseek-v4.1-flash" {
		t.Fatalf("match display_label = %q, want deepseek-v4.1-flash", v.DisplayLabel)
	}
	vDate := BuildVerdict("up-melon", "melon", "deepseek-v4.1-flash-1214-bonus", "deepseek-v4.1-flash-1214:bonus", matchOut, nil)
	if vDate.Status != StatusMatch || vDate.Color != ColorGreen || vDate.DisplayLabel != "deepseek-v4.1-flash" {
		t.Fatalf("dated bonus verdict = %+v, want status=match color=green display_label=deepseek-v4.1-flash", vDate)
	}

	// Legitimate sub-variant: glm-5.3-flash-bonus -> glm-5.3-flashx -> match (GREEN).
	if !ModelsMatch("glm-5.3-flash-bonus", "glm-5.3-flashx") {
		t.Fatal("glm-5.3-flash-bonus should match glm-5.3-flashx")
	}
	// Legitimate date+bonus/free variants match their base or dated Dubias entries.
	for _, pair := range [][2]string{
		{"deepseek-v4.1-flash-1214-bonus", "deepseek-v4.1-flash-1214"},
		{"deepseek-v4.1-flash-1214-bonus", "deepseek-v4.1-flash"},
		{"deepseek-v4.1-flash-1017-free", "deepseek-v4.1-flash"},
		{"qwen3.8-max-0902-free", "qwen3.8-max"},
		{"deepseek-v4-pro-0813-free", "deepseek-v4-pro"},
	} {
		if !ModelsMatch(pair[0], pair[1]) {
			t.Fatalf("ModelsMatch(%q, %q) = false, want true", pair[0], pair[1])
		}
	}

	// Deceptive model: claude-fable-5.2 resembles deepseek-v4-pro (50%) / qwen-3.8-max (50%) -> YELLOW, "deepseek-v4-pro [claude-fable-5.2]".
	fakeOut := &RunnerOutput{
		Decision:    "scored",
		UsedOutputs: 3,
		Candidates: []CandidateScore{
			{Model: "deepseek-v4-pro", DisplayName: "DeepSeek V4 Pro", Probability: 50.0, Score: 0.88},
			{Model: "qwen-3.8-max", DisplayName: "Qwen 3.8 Max", Probability: 50.0, Score: 0.87},
		},
	}
	v2 := BuildVerdict("up-1", "TestGW", "claude-fable-5.2", "claude-fable-5.2", fakeOut, nil)
	if v2.Status != StatusDeceptive || v2.Color != ColorYellow {
		t.Fatalf("deceptive verdict = %+v, want status=deceptive color=yellow", v2)
	}
	if v2.DisplayLabel != "deepseek-v4-pro [claude-fable-5.2]" {
		t.Fatalf("deceptive display_label = %q, want %q", v2.DisplayLabel, "deepseek-v4-pro [claude-fable-5.2]")
	}
}

func TestDailyDubiasSchedulePolicy(t *testing.T) {
	now := time.Date(2026, 12, 24, 9, 0, 0, 0, time.UTC)

	// Known (scored) model -> re-check in 4 hours.
	known := &Verdict{Status: StatusMatch, RetryAttempts: 12, RetryPhase: 1}
	ApplySchedule(known, nil, now)
	if known.RetryAttempts != 0 || known.RetryPhase != 0 || !known.NextCheckAt.Equal(now.Add(4*time.Hour)) {
		t.Fatalf("known schedule = %+v, want 4h recheck and reset retries", known)
	}

	// Unknown / error model -> 30s retries up to 50 attempts, then 1h pause, then 30 attempts, then 1h pause.
	var prev *Verdict
	for attempt := 1; attempt <= 49; attempt++ {
		cur := &Verdict{Status: StatusError}
		ApplySchedule(cur, prev, now)
		if cur.RetryAttempts != attempt || cur.RetryPhase != 0 || !cur.NextCheckAt.Equal(now.Add(30*time.Second)) {
			t.Fatalf("initial attempt %d: got %+v", attempt, cur)
		}
		prev = cur
	}
	// 50th failure -> 1 hour pause, phase transitions to 1, attempts reset to 0.
	f50 := &Verdict{Status: StatusError}
	ApplySchedule(f50, prev, now)
	if f50.RetryAttempts != 0 || f50.RetryPhase != 1 || !f50.NextCheckAt.Equal(now.Add(1*time.Hour)) {
		t.Fatalf("50th failure should pause 1h: got %+v", f50)
	}
	prev = f50

	// Subsequent burst: 29 retries at 30s, then 30th failure pauses 1 hour again.
	for attempt := 1; attempt <= 29; attempt++ {
		cur := &Verdict{Status: StatusUnscorable}
		ApplySchedule(cur, prev, now)
		if cur.RetryAttempts != attempt || cur.RetryPhase != 1 || !cur.NextCheckAt.Equal(now.Add(30*time.Second)) {
			t.Fatalf("subsequent attempt %d: got %+v", attempt, cur)
		}
		prev = cur
	}
	f30 := &Verdict{Status: StatusError}
	ApplySchedule(f30, prev, now)
	if f30.RetryAttempts != 0 || f30.RetryPhase != 1 || !f30.NextCheckAt.Equal(now.Add(1*time.Hour)) {
		t.Fatalf("30th subsequent failure should pause 1h: got %+v", f30)
	}
}

func TestVerdictPersistenceAndReclassification(t *testing.T) {
	dir := t.TempDir()
	m := New(dir)
	m.SaveVerdict(&Verdict{
		UpstreamID:   "up-melon",
		Model:        "deepseek-v4.1-flash-bonus",
		Status:       StatusMatch,
		Color:        "red", // legacy red color should upgrade to green on reload
		DisplayLabel: "deepseek-v4.1-flash-bonus",
		Prediction:   "deepseek-v4.1-flash-1214",
		Confidence:   99.8,
	})
	m2 := New(filepath.Clean(dir))
	got := m2.Verdicts()
	if len(got) != 1 || got[0].Color != ColorGreen || got[0].Status != StatusMatch {
		t.Fatalf("reloaded verdicts = %+v, want color=green status=match", got)
	}
}
