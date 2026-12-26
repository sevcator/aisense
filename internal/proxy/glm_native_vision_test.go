package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"aisense/internal/config"
)

func TestGLMFlashImageRequestKeepsNativeModelAndImagesByDefault(t *testing.T) {
	var native, substitute atomic.Int32
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if modelFromBody(body) == "glm-5.3-flash" {
			native.Add(1)
		} else {
			substitute.Add(1)
		}
		if !strings.Contains(string(body), pngData) {
			t.Error("native Flash lost its image")
		}
		io.WriteString(w, `{"model":"glm-5.3-flash","choices":[{"message":{"role":"assistant","content":"red"}}]}`)
	}))
	defer api.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{{ID: "native", Enabled: true, AuthMode: "none", BaseURL: api.URL, Models: []string{"glm-5.3-flash", "glm-5v-turbo"}}}
	})
	w := askWithImage(p, "glm-5.3-flash", false)
	if w.Code != 200 || native.Load() != 1 || substitute.Load() != 0 {
		t.Fatalf("native Flash was substituted: status=%d native=%d substitute=%d", w.Code, native.Load(), substitute.Load())
	}
}

func TestGLMFlashImageRejectionTriesAnotherProviderWithoutDroppingImages(t *testing.T) {
	var refused, working atomic.Int32
	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		refused.Add(1)
		w.WriteHeader(400)
		io.WriteString(w, `{"error":{"message":"This provider cannot read images"}}`)
	}))
	defer bad.Close()
	good := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		var message map[string]json.RawMessage
		json.Unmarshal(body, &message)
		if modelFromBody(body) != "glm-5.3-flash" || !strings.Contains(string(message["messages"]), pngData) {
			t.Error("failover changed Flash or stripped the image")
		}
		working.Add(1)
		io.WriteString(w, okCompletion)
	}))
	defer good.Close()
	p, _ := newTestGateway(t, func(c *config.Config) {
		c.Upstreams = []*config.Upstream{
			{ID: "refusing", Enabled: true, AuthMode: "none", BaseURL: bad.URL, Models: []string{"glm-5.3-flash"}, Priority: 1},
			{ID: "working", Enabled: true, AuthMode: "none", BaseURL: good.URL, Models: []string{"glm-5.3-flash"}, Priority: 2},
		}
	})
	w := askWithImage(p, "glm-5.3-flash", false)
	if w.Code != 200 || refused.Load() != 1 || working.Load() != 1 {
		t.Fatalf("image refusal did not preserve native Flash failover: status=%d refused=%d working=%d", w.Code, refused.Load(), working.Load())
	}
}
