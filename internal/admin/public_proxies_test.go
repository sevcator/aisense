package admin

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aisense/internal/config"
)

func TestPublicProxyListAcceptsSupportedAddressFormsAndRejectsCredentials(t *testing.T) {
	list := strings.Join([]string{
		"127.0.0.1:8080",
		"socks5://127.0.0.2:1080",
		`http:\127.0.0.3:3128`,
		`https:\\127.0.0.4:443`,
		"http://user:pass@127.0.0.5:8080",
		"# comment",
		"invalid address",
	}, "\n")
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(list))
	}))
	defer source.Close()
	srv, cfg := testServer(t)
	body := fmt.Sprintf(`{"sources":[%q]}`, source.URL)
	req := httptest.NewRequest(http.MethodPost, "/admin/api/proxies/public/fetch", strings.NewReader(body))
	req.SetBasicAuth("admin", "correct-horse")
	res := httptest.NewRecorder()
	srv.Handle(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	for _, want := range []string{"http://127.0.0.1:8080", "socks5://127.0.0.2:1080", "http://127.0.0.3:3128", "https://127.0.0.4:443"} {
		if !strings.Contains(res.Body.String(), want) {
			t.Fatalf("missing %s in %s", want, res.Body.String())
		}
	}
	if strings.Contains(res.Body.String(), "127.0.0.5") {
		t.Fatalf("credentialed proxy must not be accepted: %s", res.Body.String())
	}
	if got := cfg.Get().Proxies.PublicSources; len(got) != 1 || got[0] != source.URL {
		t.Fatalf("saved sources = %#v", got)
	}
}

func TestAddProxiesRejectsCredentialsAndTagsPublic(t *testing.T) {
	srv, cfg := testServer(t)

	badReq := httptest.NewRequest(http.MethodPost, "/admin/api/proxies", strings.NewReader(`{"urls":["socks5://user:pass@1.2.3.4:1080"]}`))
	badReq.SetBasicAuth("admin", "correct-horse")
	badRes := httptest.NewRecorder()
	srv.Handle(badRes, badReq)
	if badRes.Code != http.StatusBadRequest {
		t.Fatalf("credentialed proxy status=%d body=%s, want 400", badRes.Code, badRes.Body.String())
	}

	okReq := httptest.NewRequest(http.MethodPost, "/admin/api/proxies", strings.NewReader(`{"urls":["http://1.2.3.4:8080","socks5://5.6.7.8:1080"]}`))
	okReq.SetBasicAuth("admin", "correct-horse")
	okRes := httptest.NewRecorder()
	srv.Handle(okRes, okReq)
	if okRes.Code != http.StatusOK {
		t.Fatalf("public proxy add status=%d body=%s", okRes.Code, okRes.Body.String())
	}
	got := cfg.Get().Proxies.List
	if len(got) != 2 || got[0].Source != "public" || got[1].Source != "public" {
		t.Fatalf("saved proxies = %#v", got)
	}
}

func TestPublicProxyCheckTagsOnlyWorkingCandidates(t *testing.T) {
	srv, cfg := testServer(t)
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(""))
	}))
	defer proxy.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Proxies.CheckURL = "http://example.test/"
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	body := fmt.Sprintf(`{"proxies":[%q,"http://127.0.0.1:1"],"add_working":true,"source":"public"}`, proxy.URL)
	req := httptest.NewRequest(http.MethodPost, "/admin/api/proxies/check", strings.NewReader(body))
	req.SetBasicAuth("admin", "correct-horse")
	res := httptest.NewRecorder()
	srv.Handle(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if got := cfg.Get().Proxies.List; len(got) != 1 || got[0].URL != proxy.URL || got[0].Source != "public" || !got[0].Working {
		t.Fatalf("saved proxies = %#v", got)
	}
}

func TestPruneDeadProxiesRemovesNonWorkingEntries(t *testing.T) {
	srv, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Proxies.List = []*config.ProxyEntry{
			{URL: "http://1.1.1.1:8080", Source: "public", Working: true},
			{URL: "http://2.2.2.2:8080", Source: "public", Working: false},
			{URL: "http://3.3.3.3:8080", Source: "public", Working: true, Excluded: true},
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/admin/api/proxies/prune", nil)
	req.SetBasicAuth("admin", "correct-horse")
	res := httptest.NewRecorder()
	srv.Handle(res, req)
	if res.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", res.Code, res.Body.String())
	}
	if got := cfg.Get().Proxies.List; len(got) != 1 || got[0].URL != "http://1.1.1.1:8080" {
		t.Fatalf("remaining proxies = %#v", got)
	}
}
