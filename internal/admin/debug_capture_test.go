package admin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
	"aisense/internal/proxy"
)

type debugAdminProxyAdapter struct{ p *proxy.Proxy }

func (a debugAdminProxyAdapter) UsedModels() []string { return a.p.UsedModels() }

func (a debugAdminProxyAdapter) CachedUpstreams() []CachedRouteEntry { return nil }

func (a debugAdminProxyAdapter) TestRequest(ctx context.Context, up *config.Upstream, key, operation string, body []byte) (*http.Response, error) {
	return a.p.TestRequest(ctx, up, key, operation, body)
}

func (a debugAdminProxyAdapter) DebugHTTPClient(client *http.Client) *http.Client {
	return a.p.DebugHTTPClient(client)
}

type adminDebugRecord struct {
	Kind           string              `json:"kind"`
	Origin         string              `json:"origin"`
	Operation      string              `json:"operation"`
	UpstreamID     string              `json:"upstream_id"`
	Path           string              `json:"path"`
	Method         string              `json:"method"`
	Model          string              `json:"model"`
	Status         int                 `json:"status"`
	Input          string              `json:"input"`
	Output         string              `json:"output"`
	Errors         []string            `json:"errors"`
	Anomalies      []string            `json:"anomalies"`
	RequestHeaders map[string][]string `json:"request_headers"`
	Attempts       []json.RawMessage   `json:"attempts"`
}

func adminDebugFiles(t *testing.T, dir, folder string) []string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join(dir, folder, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func readAdminDebugRecord(t *testing.T, path string) adminDebugRecord {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var rec adminDebugRecord
	if err := json.Unmarshal(data, &rec); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return rec
}

func TestAdminTestAllModelsCapturesProviderSteps(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-ok"},{"id":"gpt-bad"}]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":"model not found on this protocol"}`)
		default:
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			if batchProbe(w, r, body) {
				return
			}
			if body["model"] == "gpt-bad" {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = io.WriteString(w, `{"error":{"message":"bad model exploded"}}`)
				return
			}
			batchModelReply(w, body, protocol.Chat)
		}
	}))
	defer api.Close()

	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.ModelDiscovery.AutoFixProblems = false
		c.Upstreams = []*config.Upstream{{
			ID: "up", Name: "up", Type: "openai", Enabled: true, BaseURL: api.URL,
			APIKeys: []string{"sk-test-all-secret"}, AuthMode: "swap", Models: []string{"gpt-ok"},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	p := proxy.New(cfg, nil)
	p.DebugErrors = true
	p.DebugLast = "all"
	s.Proxy = debugAdminProxyAdapter{p}
	s.DebugErrors = true
	s.DebugLast = "all"

	w := runBatch(t, s, `{"checks":{"responses":true},"read_only":true,"confirm":true}`)
	if w.Code != http.StatusOK {
		t.Fatalf("test-all status = %d body = %s", w.Code, w.Body.String())
	}
	dir := filepath.Dir(cfg.Path())

	errFiles := adminDebugFiles(t, dir, "responses")
	if len(errFiles) == 0 {
		t.Fatal("test-all provider failures were not captured in responses/")
	}
	foundBadModel := false
	for _, path := range errFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "sk-test-all-secret") {
			t.Fatalf("credential leaked into debug record %s", path)
		}
		rec := readAdminDebugRecord(t, path)
		if rec.Origin != "test_request" || len(rec.Attempts) == 0 {
			t.Fatalf("test-all debug record missing step metadata/attempts: %+v", rec)
		}
		if rec.Status == http.StatusBadRequest && rec.Model == "gpt-bad" && strings.Contains(rec.Output, "bad model exploded") {
			foundBadModel = true
			if rec.Operation != "chat/completions" || !strings.Contains(rec.Input, "gpt-bad") {
				t.Fatalf("bad model step metadata mismatch: %+v", rec)
			}
			if len(rec.Errors) == 0 || len(rec.Anomalies) == 0 {
				t.Fatalf("bad model step diagnostics missing: %+v", rec)
			}
			if got := rec.RequestHeaders["Authorization"]; len(got) == 0 || got[0] != "[redacted]" {
				t.Fatalf("test-all authorization header not redacted: %v", rec.RequestHeaders)
			}
		}
	}
	if !foundBadModel {
		t.Fatalf("responses/ did not include the failed gpt-bad model step: %v", errFiles)
	}

	lastFiles := adminDebugFiles(t, dir, "last-responses")
	if len(lastFiles) == 0 {
		t.Fatal("test-all steps were not captured in last-responses/ with debug-last=all")
	}
	foundCatalog := false
	for _, path := range lastFiles {
		rec := readAdminDebugRecord(t, path)
		if rec.Origin == "test_request" && strings.HasSuffix(rec.Path, "/models") && rec.Status == http.StatusOK && strings.Contains(rec.Output, "gpt-ok") {
			foundCatalog = true
		}
	}
	if !foundCatalog {
		t.Fatalf("last-responses/ did not include the catalog step: %v", lastFiles)
	}
}

func TestAdminDirectModelDiscoveryCapturesHTTPSteps(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/models"):
			if r.Header.Get("Authorization") != "Bearer discovery-secret" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, `{"data":[{"id":"discovered-model"}]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `{"error":{"message":"messages endpoint absent"}}`)
		default:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, `{"error":{"message":"messages must be an array"}}`)
		}
	}))
	defer api.Close()

	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.ModelDiscovery.AutoFixProblems = false
		c.Upstreams = []*config.Upstream{{
			ID: "direct", Enabled: true, Type: "openai", BaseURL: api.URL + "/v1",
			APIKeys: []string{"discovery-secret"}, AuthMode: "swap", Models: []string{"old-model"},
		}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	s.DebugErrors = true
	s.DebugLast = "all"

	res := s.discoverUpstreamModels(context.Background(), cfg.Get().Upstreams[0], cfg.Get().ModelDiscovery)
	if res.err != nil {
		t.Fatalf("direct discovery failed: %v", res.err)
	}
	dir := filepath.Dir(cfg.Path())
	lastFiles := adminDebugFiles(t, dir, "last-responses")
	if len(lastFiles) == 0 {
		t.Fatal("direct discovery HTTP steps were not captured")
	}
	foundModels := false
	for _, path := range lastFiles {
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), "discovery-secret") {
			t.Fatalf("credential leaked into direct discovery debug record %s", path)
		}
		rec := readAdminDebugRecord(t, path)
		if rec.Origin != "http_client" || rec.Method == "" || len(rec.Attempts) == 0 {
			t.Fatalf("direct discovery step metadata invalid: %+v", rec)
		}
		if strings.HasSuffix(rec.Path, "/v1/models") && rec.Status == http.StatusOK && strings.Contains(rec.Output, "discovered-model") {
			foundModels = true
		}
	}
	if !foundModels {
		t.Fatalf("direct discovery models GET missing from last-responses/: %v", lastFiles)
	}
	if len(adminDebugFiles(t, dir, "responses")) == 0 {
		t.Fatal("direct discovery probe failures were not captured in responses/")
	}
}
