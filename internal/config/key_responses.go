package config

import (
	"math"
	"sort"
	"time"
)

const MaxKeyResponseSamples = 32
const MaxKeyResponseRoutes = 1024

// Zero ResponseMS means that the attempt failed before useful model output.
// Failed also marks broken streams that already produced a useful start.
// Only timestamps, durations and credential fingerprints are persisted.
type KeyResponseSample struct {
	AttemptAt  time.Time `json:"attempt_at"`
	ObservedAt time.Time `json:"observed_at"`
	ResponseMS float64   `json:"response_ms"`
	Failed     bool      `json:"failed,omitempty"`
}

type KeyResponseHistory struct {
	Samples []KeyResponseSample `json:"samples"`
}

type KeyResponseModels map[string]map[string]KeyResponseHistory

func LatestKeyResponseObservation(h KeyResponseHistory) time.Time {
	var latest time.Time
	for _, sample := range h.Samples {
		if sample.ObservedAt.After(latest) {
			latest = sample.ObservedAt
		}
	}
	return latest
}

func ValidKeyResponseSample(s KeyResponseSample, now time.Time) bool {
	return !s.AttemptAt.IsZero() && !s.ObservedAt.IsZero() && !s.AttemptAt.After(s.ObservedAt) &&
		!s.ObservedAt.After(now) &&
		!math.IsNaN(s.ResponseMS) && !math.IsInf(s.ResponseMS, 0) && s.ResponseMS >= 0 && s.ResponseMS <= 600_000
}

func CleanKeyResponseHistory(h KeyResponseHistory, now time.Time) KeyResponseHistory {
	out := KeyResponseHistory{}
	for _, s := range h.Samples {
		if ValidKeyResponseSample(s, now) {
			out.Samples = append(out.Samples, s)
		}
	}
	sort.SliceStable(out.Samples, func(i, j int) bool {
		a, b := out.Samples[i], out.Samples[j]
		if !a.AttemptAt.Equal(b.AttemptAt) {
			return a.AttemptAt.Before(b.AttemptAt)
		}
		return a.ObservedAt.Before(b.ObservedAt)
	})
	if len(out.Samples) > MaxKeyResponseSamples {
		out.Samples = out.Samples[len(out.Samples)-MaxKeyResponseSamples:]
	}
	return out
}

func CloneKeyResponses(in KeyResponseModels) KeyResponseModels {
	if in == nil {
		return nil
	}
	out := KeyResponseModels{}
	for model, keys := range in {
		out[model] = map[string]KeyResponseHistory{}
		for key, h := range keys {
			h.Samples = append([]KeyResponseSample(nil), h.Samples...)
			out[model][key] = h
		}
	}
	return out
}

func KeyResponseCredentials(up *Upstream) []string {
	if up == nil || up.AuthMode == "passthrough" {
		return nil
	}
	if up.AuthMode == "none" || up.AuthMode == "oauth" {
		return []string{""}
	}
	return NormalizeAPIKeys(up.APIKeys)
}

func ValidKeyResponseCredential(up *Upstream, fingerprint string) bool {
	for _, key := range KeyResponseCredentials(up) {
		if KeyFingerprint(key) == fingerprint {
			return true
		}
	}
	return false
}

func PruneKeyResponses(up *Upstream, in KeyResponseModels, now time.Time) KeyResponseModels {
	out := KeyResponseModels{}
	allowed := map[string]bool{}
	for _, key := range KeyResponseCredentials(up) {
		allowed[KeyFingerprint(key)] = true
	}
	type row struct {
		model, fingerprint string
		history            KeyResponseHistory
		observed           time.Time
	}
	var rows []row
	for model, keys := range in {
		if model == "" || !up.ModelVisible(model) {
			continue
		}
		for fingerprint, h := range keys {
			if !allowed[fingerprint] {
				continue
			}
			h = CleanKeyResponseHistory(h, now)
			if len(h.Samples) == 0 {
				continue
			}
			rows = append(rows, row{model, fingerprint, h, LatestKeyResponseObservation(h)})
		}
	}
	if len(rows) == 0 {
		return nil
	}
	if len(rows) > MaxKeyResponseRoutes {
		sort.Slice(rows, func(i, j int) bool {
			a, b := rows[i], rows[j]
			if !a.observed.Equal(b.observed) {
				return a.observed.After(b.observed)
			}
			if a.model != b.model {
				return a.model < b.model
			}
			return a.fingerprint < b.fingerprint
		})
		rows = rows[:MaxKeyResponseRoutes]
	}
	for _, row := range rows {
		if out[row.model] == nil {
			out[row.model] = map[string]KeyResponseHistory{}
		}
		out[row.model][row.fingerprint] = row.history
	}
	return out
}
