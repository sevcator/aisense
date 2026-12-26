package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestAvailabilityBatchRunsTenWorkers(t *testing.T) {
	want := 10
	entered := make(chan struct{}, 10)
	release := make(chan struct{})
	var releaseOnce sync.Once
	finish := func() { releaseOnce.Do(func() { close(release) }) }
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			io.WriteString(w, `{"data":[{"id":"gpt-5.5"}]}`)
			return
		}
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		entered <- struct{}{}
		select {
		case <-release:
			batchModelReply(w, body, protocol.Chat)
		case <-r.Context().Done():
		}
	}))
	defer api.Close()
	defer finish()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = nil
		for i := 0; i < 12; i++ {
			c.Upstreams = append(c.Upstreams, &config.Upstream{ID: fmt.Sprint(i), Enabled: true, AuthMode: "none", Type: "openai", BaseURL: fmt.Sprintf("%s/up-%d", api.URL, i), Models: []string{"gpt-5.5"}})
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	req := httptest.NewRequest("POST", "/", strings.NewReader(`{"read_only":true,"cache_responses":true,"checks":{"responses":true,"mode":"only_response","tier_models_only":true},"confirm":true}`)).WithContext(ctx)
	w := httptest.NewRecorder()
	done := make(chan struct{})
	go func() { defer close(done); s.testAllUpstreams(w, req) }()
	for range want {
		select {
		case <-entered:
		case <-ctx.Done():
			t.Fatal("workers failed to enter concurrent model checks")
		}
	}
	select {
	case <-entered:
		t.Fatal("worker limit exceeded")
	case <-time.After(50 * time.Millisecond):
	}
	finish()
	select {
	case <-done:
	case <-ctx.Done():
		t.Fatal("workers did not finish")
	}
	if w.Code != 200 || len(cfg.Get().CachedRoutes) != 12 {
		t.Fatalf("parallel scan lost verified combinations: status=%d cache=%d", w.Code, len(cfg.Get().CachedRoutes))
	}
}
