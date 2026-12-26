package main

import (
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
)

func markerHandler(name string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(name))
	})
}

func serveShared(t *testing.T, group []listenerSpec, method, target string, headers map[string]string) string {
	t.Helper()
	req := httptest.NewRequest(method, target, nil)
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	sharedListenerHandler(group).ServeHTTP(rec, req)
	return rec.Body.String()
}

func TestPortListenerGroupsCombineSharedPorts(t *testing.T) {
	specs := []listenerSpec{
		{name: "openai", kind: "openai", port: 8080, handler: markerHandler("openai")},
		{name: "anthropic", kind: "anthropic", port: 8080, handler: markerHandler("anthropic")},
		{name: "admin", kind: "admin", port: 8082, handler: markerHandler("admin")},
		{name: "disabled", kind: "openai", port: 0, handler: markerHandler("disabled")},
	}
	ports, groups := portListenerGroups(specs)
	if !reflect.DeepEqual(ports, []int{8080, 8082}) {
		t.Fatalf("ports = %v, want [8080 8082]", ports)
	}
	if len(groups[8080]) != 2 || len(groups[8082]) != 1 {
		t.Fatalf("groups = %+v", groups)
	}
	if !hasListenerOnPort(specs, 8080) || hasListenerOnPort(specs, 9000) {
		t.Fatal("hasListenerOnPort mismatch")
	}
	if got := listenerGroupName(groups[8080]); !strings.Contains(got, "openai") || !strings.Contains(got, "anthropic") {
		t.Fatalf("group name = %q", got)
	}
}

func TestSharedListenerRoutesOpenAIAndAnthropic(t *testing.T) {
	group := []listenerSpec{
		{kind: "openai", port: 8080, prefix: "/v1", handler: markerHandler("openai")},
		{kind: "anthropic", port: 8080, prefix: "/v1", handler: markerHandler("anthropic")},
	}
	cases := []struct {
		name    string
		target  string
		headers map[string]string
		want    string
	}{
		{name: "openai chat", target: "/v1/chat/completions", want: "openai"},
		{name: "openai responses", target: "/v1/responses", want: "openai"},
		{name: "anthropic messages", target: "/v1/messages", want: "anthropic"},
		{name: "anthropic count tokens", target: "/v1/messages/count_tokens", want: "anthropic"},
		{name: "anthropic models by api key", target: "/v1/models", headers: map[string]string{"X-Api-Key": "secret"}, want: "anthropic"},
		{name: "anthropic models by version", target: "/v1/models", headers: map[string]string{"Anthropic-Version": "2023-06-01"}, want: "anthropic"},
		{name: "openai models by bearer", target: "/v1/models", headers: map[string]string{"Authorization": "Bearer secret"}, want: "openai"},
		{name: "models default openai", target: "/v1/models", want: "openai"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := serveShared(t, group, http.MethodGet, tc.target, tc.headers); got != tc.want {
				t.Fatalf("%s routed to %q, want %q", tc.target, got, tc.want)
			}
		})
	}
}

func TestSharedListenerRoutesAdminAndOpenAIOnSamePort(t *testing.T) {
	group := []listenerSpec{
		{kind: "openai", port: 8080, handler: markerHandler("openai")},
		{kind: "admin", port: 8080, prefix: "/", handler: markerHandler("admin")},
	}
	cases := []struct {
		target string
		want   string
	}{
		{target: "/", want: "admin"},
		{target: "/index.html", want: "admin"},
		{target: "/favicon.ico", want: "admin"},
		{target: "/admin/api/state", want: "admin"},
		{target: "/admin/flags/us.png", want: "admin"},
		{target: "/api/v1/keys", want: "admin"},
		{target: "/v1/chat/completions", want: "openai"},
		{target: "/v1/models", want: "openai"},
	}
	for _, tc := range cases {
		if got := serveShared(t, group, http.MethodGet, tc.target, nil); got != tc.want {
			t.Fatalf("%s routed to %q, want %q", tc.target, got, tc.want)
		}
	}
}

func TestSharedListenerRoutesAdminUnderCustomBasePath(t *testing.T) {
	group := []listenerSpec{
		{kind: "openai", port: 8080, handler: markerHandler("openai")},
		{kind: "admin", port: 8080, prefix: "/panel", handler: markerHandler("admin")},
	}
	cases := []struct {
		target string
		want   string
	}{
		{target: "/panel", want: "admin"},
		{target: "/panel/", want: "admin"},
		{target: "/panel/admin/api/state", want: "admin"},
		{target: "/v1/chat/completions", want: "openai"},
		{target: "/", want: "openai"},
		{target: "/panel-other", want: "openai"},
	}
	for _, tc := range cases {
		if got := serveShared(t, group, http.MethodGet, tc.target, nil); got != tc.want {
			t.Fatalf("%s routed to %q, want %q", tc.target, got, tc.want)
		}
	}
}

func TestSharedListenerRoutesAdminAndAnthropicOnSamePort(t *testing.T) {
	group := []listenerSpec{
		{kind: "anthropic", port: 8080, handler: markerHandler("anthropic")},
		{kind: "admin", port: 8080, prefix: "/", handler: markerHandler("admin")},
	}
	cases := []struct {
		target string
		want   string
	}{
		{target: "/admin/api/state", want: "admin"},
		{target: "/v1/messages", want: "anthropic"},
		{target: "/v1/chat/completions", want: "anthropic"},
	}
	for _, tc := range cases {
		if got := serveShared(t, group, http.MethodGet, tc.target, nil); got != tc.want {
			t.Fatalf("%s routed to %q, want %q", tc.target, got, tc.want)
		}
	}
}

func TestSharedListenerSingleAdminKeepsFallback(t *testing.T) {
	group := []listenerSpec{
		{kind: "admin", port: 8080, prefix: "/", handler: markerHandler("admin")},
	}
	if got := serveShared(t, group, http.MethodGet, "/anything", nil); got != "admin" {
		t.Fatalf("single admin listener routed to %q, want admin", got)
	}
}
