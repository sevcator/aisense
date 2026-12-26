package config

import (
	"fmt"
	"os"
	"testing"
	"time"
)

func TestKeyPerformanceKeepsNewestBoundedHistoryOnImport(t *testing.T) {
	now := time.Now()
	up := &Upstream{Enabled: true, AuthMode: "none", Models: []string{"*"}}
	fp, histories := KeyFingerprint(""), KeyResponseModels{}
	for i := 0; i < MaxKeyResponseRoutes+10; i++ {
		at := now.Add(-time.Duration(i+1) * time.Second)
		histories[fmt.Sprint(i)] = map[string]KeyResponseHistory{fp: {Samples: []KeyResponseSample{{AttemptAt: at, ObservedAt: at, ResponseMS: 500}}}}
	}
	got := PruneKeyResponses(up, histories, now)
	if len(got) != MaxKeyResponseRoutes || len(got["0"]) != 1 || len(got[fmt.Sprint(MaxKeyResponseRoutes)]) != 0 {
		t.Fatal("import did not retain the newest bounded route histories")
	}
}

func TestKeyPerformancePersistsWithoutSharingMutableHistory(t *testing.T) {
	m, path := healthPersistenceManager(t)
	up := m.Get().Upstreams[0]
	fingerprint := KeyFingerprint(up.APIKeys[0])
	now := time.Now()
	history := KeyResponseHistory{Samples: []KeyResponseSample{{AttemptAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Second), ResponseMS: 8000}}}
	snapshot := map[string]UpstreamPerformance{up.ID: {Identity: up.RoutingIdentity(), Keys: KeyResponseModels{"model": {fingerprint: history}}}}
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	history.Samples[0].ResponseMS = 99999
	cloned := cloneUpstreams(m.Get().Upstreams)
	cloned[0].Health.KeyResponses["model"][fingerprint].Samples[0].ResponseMS = 55555
	if got := m.Get().Upstreams[0].Health.KeyResponses["model"][fingerprint].Samples[0].ResponseMS; got != 8000 {
		t.Fatal("caller mutated the published response history", got)
	}
	reloaded, err := Load(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := reloaded.Get().Upstreams[0].Health.KeyResponses["model"][fingerprint].Samples; len(got) != 1 || got[0].ResponseMS != 8000 {
		t.Fatal("response history did not survive restart", got)
	}
	before, _ := os.ReadFile(path)
	if err := reloaded.SavePerformance(reloadedSnapshot(reloaded.Get().Upstreams[0])); err != nil {
		t.Fatal(err)
	}
	after, _ := os.ReadFile(path)
	if string(before) != string(after) {
		t.Fatal("unchanged response history rewrote configuration")
	}
}

func reloadedSnapshot(up *Upstream) map[string]UpstreamPerformance {
	return map[string]UpstreamPerformance{up.ID: {Identity: up.RoutingIdentity(), Keys: CloneKeyResponses(up.Health.KeyResponses)}}
}

func TestKeyPerformanceCannotRestoreDeletedKeysOrEditedEndpoint(t *testing.T) {
	for _, editEndpoint := range []bool{false, true} {
		t.Run(map[bool]string{false: "deleted-key", true: "edited-endpoint"}[editEndpoint], func(t *testing.T) {
			m, _ := healthPersistenceManager(t)
			up := m.Get().Upstreams[0]
			now := time.Now()
			snapshot := map[string]UpstreamPerformance{up.ID: {Identity: up.RoutingIdentity(), Keys: KeyResponseModels{"model": {KeyFingerprint(up.APIKeys[0]): {Samples: []KeyResponseSample{{AttemptAt: now.Add(-time.Minute), ObservedAt: now, ResponseMS: 8000}}}}}}}
			if err := m.SavePerformance(snapshot); err != nil {
				t.Fatal(err)
			}
			if err := m.Update(func(c *Config) error {
				if editEndpoint {
					c.Upstreams[0].BaseURL = "https://changed.invalid"
				} else {
					c.Upstreams[0].APIKeys = []string{"replacement"}
				}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			if err := m.SavePerformance(snapshot); err != nil {
				t.Fatal(err)
			}
			if h := m.Get().Upstreams[0].Health; h != nil && len(h.KeyResponses) > 0 {
				t.Fatal("stale history revived a deleted key or edited endpoint")
			}
		})
	}
}

func TestKeyPerformancePersistsLateResponseWithoutErasingNewerFailure(t *testing.T) {
	m, _ := healthPersistenceManager(t)
	up := m.Get().Upstreams[0]
	fp, now := KeyFingerprint(up.APIKeys[0]), time.Now()
	failed := KeyResponseSample{AttemptAt: now.Add(-10 * time.Second), ObservedAt: now.Add(-5 * time.Second), Failed: true}
	history := KeyResponseHistory{Samples: []KeyResponseSample{failed}}
	snapshot := map[string]UpstreamPerformance{up.ID: {Identity: up.RoutingIdentity(), Keys: KeyResponseModels{"model": {fp: history}}}}
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	history.Samples = []KeyResponseSample{{AttemptAt: now.Add(-time.Minute), ObservedAt: now.Add(-time.Second), ResponseMS: 12000}, failed}
	snapshot[up.ID].Keys["model"][fp] = history
	if err := m.SavePerformance(snapshot); err != nil {
		t.Fatal(err)
	}
	got := m.Get().Upstreams[0].Health.KeyResponses["model"][fp].Samples
	if len(got) != 2 || !got[1].Failed || got[0].ResponseMS != 12000 {
		t.Fatal("late observation was lost or replaced the newer failure", got)
	}
}
