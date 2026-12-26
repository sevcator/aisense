package proxy

import (
	"aisense/internal/config"
	"aisense/internal/store"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
)

func credentialProxy(t *testing.T, url string, keys []string) *Proxy {
	t.Helper()
	dir := t.TempDir()
	cfg, err := config.Load(filepath.Join(dir, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	err = cfg.Update(func(c *config.Config) error {
		c.APIKeys = []*config.APIKey{{ID: "client", Key: "gateway-test-key", Enabled: true}}
		c.Upstreams = []*config.Upstream{{ID: "up", BaseURL: url, Enabled: true, AuthMode: "swap", Models: []string{"model"}, APIKeys: keys}}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	st, err := store.New(filepath.Join(dir, "usage.json"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(st.Close)
	return New(cfg, st)
}

func credentialRequest(p *Proxy) *httptest.ResponseRecorder {
	r := httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"model","messages":[]}`))
	r.Header.Set("Authorization", "Bearer gateway-test-key")
	w := httptest.NewRecorder()
	p.ServeOpenAI(w, r)
	return w
}
