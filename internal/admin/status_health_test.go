package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"aisense/internal/config"
)

func statusHealthServer(t testing.TB, up *config.Upstream) *Server {
	t.Helper()
	cfg, err := config.Load(filepath.Join(t.TempDir(), "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.Update(func(c *config.Config) error {
		c.Server.Admin.Username = "status-admin"
		c.Server.Admin.Password = "synthetic-test-password"
		c.ModelDiscovery.Enabled = false
		c.AutoModelsDiscovery = false
		c.Upstreams = []*config.Upstream{up}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	return &Server{Cfg: cfg}
}

func statusHealthUp() *config.Upstream {
	return &config.Upstream{ID: "up", Type: "openai", BaseURL: "https://synthetic.invalid/v1", AuthMode: "swap", APIKeys: []string{"synthetic-key"}, Models: []string{"model"}, Enabled: true}
}

func getStatusHealth(t *testing.T, s *Server) map[string]json.RawMessage {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/admin/api/upstreams/health", nil)
	r.SetBasicAuth("status-admin", "synthetic-test-password")
	w := httptest.NewRecorder()
	s.Handle(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("health HTTP %d: %s", w.Code, w.Body.String())
	}
	var response struct {
		Upstreams []map[string]json.RawMessage `json:"upstreams"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &response); err != nil {
		t.Fatal(err)
	}
	if len(response.Upstreams) != 1 {
		t.Fatalf("want one health record, got %s", w.Body.String())
	}
	return response.Upstreams[0]
}

func assertStatusHealth(t *testing.T, s *Server, status, reason string) map[string]json.RawMessage {
	t.Helper()
	rec := getStatusHealth(t, s)
	var gotStatus, gotReason string
	if err := json.Unmarshal(rec["status"], &gotStatus); err != nil {
		t.Fatal(err)
	}
	_ = json.Unmarshal(rec["status_reason"], &gotReason)
	if gotStatus != status || gotReason != reason {
		t.Fatalf("want %s (%s), got %s (%s): %s", status, reason, gotStatus, gotReason, rec)
	}
	return rec
}

func TestStatusHealthConfigurationEligibility(t *testing.T) {
	for _, tc := range []struct {
		name           string
		edit           func(*config.Upstream)
		status, reason string
	}{
		{"missing swap keys", func(up *config.Upstream) { up.APIKeys = nil }, "unavailable", "No usable API keys are configured for swap authentication."},
		{"blank swap keys", func(up *config.Upstream) { up.APIKeys = []string{"", "  "} }, "unavailable", "No usable API keys are configured for swap authentication."},
		{"no models", func(up *config.Upstream) { up.Models = nil }, "unavailable", "No usable model routes are configured."},
		{"all routes blocked", func(up *config.Upstream) { up.BlockedModels = []string{"*"} }, "unavailable", "No usable model routes are configured."},
		{"partial configured block", func(up *config.Upstream) {
			up.Models = []string{"model", "other"}
			up.BlockedModels = []string{"model"}
		}, "degraded", "Some credentials or model routes are restricted."},
		{"wildcard with configured block", func(up *config.Upstream) { up.Models = []string{"*"}; up.BlockedModels = []string{"model"} }, "degraded", "Some credentials or model routes are restricted."},
		{"none", func(up *config.Upstream) { up.AuthMode = "none"; up.APIKeys = nil }, "ready", "Eligible; inference availability has not been verified."},
		{"oauth", func(up *config.Upstream) { up.AuthMode = "oauth"; up.APIKeys = nil }, "ready", "Eligible; inference availability has not been verified."},
		{"passthrough", func(up *config.Upstream) { up.AuthMode = "passthrough"; up.APIKeys = nil }, "ready", "Eligible; inference availability has not been verified."},
		{"hidden is still routable", func(up *config.Upstream) { up.HiddenInvalid = true }, "ready", "Eligible; inference availability has not been verified."},
		{"disabled", func(up *config.Upstream) { up.Enabled = false; up.APIKeys = nil }, "disabled", "Disabled by configuration."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			up := statusHealthUp()
			tc.edit(up)
			s := statusHealthServer(t, up)
			rec := assertStatusHealth(t, s, tc.status, tc.reason)
			if _, ok := rec["last_success_at"]; ok {
				t.Fatal("configuration fabricated successful inference")
			}
		})
	}
}

func TestStatusHealthCatalogDiscoveryDoesNotVerifyInference(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1/models" {
			_, _ = w.Write([]byte(`{"data":[{"id":"model"}]}`))
			return
		}
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"messages required"}}`))
	}))
	defer api.Close()
	up := statusHealthUp()
	up.BaseURL = api.URL + "/v1"
	s := statusHealthServer(t, up)
	if _, err := s.refreshUpstreamModels(context.Background(), []string{"up"}); err != nil {
		t.Fatal(err)
	}
	rec := assertStatusHealth(t, s, "ready", "Eligible; inference availability has not been verified.")
	if _, ok := rec["last_success_at"]; ok {
		t.Fatal("catalog/protocol evidence fabricated successful inference")
	}
}

func BenchmarkStatusHealthSparseRestrictions(b *testing.B) {
	for _, size := range []int{100, 1000} {
		b.Run(fmt.Sprintf("keys_and_routes_%d", size), func(b *testing.B) {
			up := statusHealthUp()
			up.APIKeys, up.Models = nil, nil
			for i := 0; i < size; i++ {
				up.APIKeys = append(up.APIKeys, fmt.Sprintf("synthetic-key-%d", i))
				up.Models = append(up.Models, fmt.Sprintf("catalog-model-%d", i))
			}
			up.KeyBlockedModels = map[string][]string{config.KeyFingerprint(up.APIKeys[0]): {up.Models[0]}}
			s := statusHealthServer(b, up)
			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				if rec := s.upstreamHealth(); len(rec) != 1 || rec[0].Status != "degraded" {
					b.Fatal("sparse block must not exhaust catalog")
				}
			}
		})
	}
}

func TestStatusHealthReadinessContractAndAuthentication(t *testing.T) {
	s := statusHealthServer(t, statusHealthUp())
	w := httptest.NewRecorder()
	s.Handle(w, httptest.NewRequest(http.MethodGet, "/admin/api/upstreams/health", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("health bypassed authentication: %d", w.Code)
	}
	rec := assertStatusHealth(t, s, "ready", "Eligible; inference availability has not been verified.")
	if _, ok := rec["last_success_at"]; ok {
		t.Fatal("readiness fabricated successful inference")
	}
}
