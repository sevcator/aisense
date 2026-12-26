package main

import (
	"net/http"
	"sort"
	"strings"

	"aisense/internal/config"
)

// listenerSpec describes one configured HTTP listener before ports are merged.
// Several listeners may share a port; their handlers are then multiplexed by
// path so a single socket can serve OpenAI, Anthropic and the admin panel.
type listenerSpec struct {
	name    string
	kind    string // "openai", "anthropic" or "admin"
	port    int
	prefix  string
	handler http.Handler
}

// portListenerGroups returns the unique configured ports in ascending order
// together with the listeners assigned to each of them.
func portListenerGroups(specs []listenerSpec) ([]int, map[int][]listenerSpec) {
	groups := make(map[int][]listenerSpec)
	var ports []int
	for _, spec := range specs {
		if spec.handler == nil || spec.port <= 0 {
			continue
		}
		if _, ok := groups[spec.port]; !ok {
			ports = append(ports, spec.port)
		}
		groups[spec.port] = append(groups[spec.port], spec)
	}
	sort.Ints(ports)
	return ports, groups
}

func hasListenerOnPort(specs []listenerSpec, port int) bool {
	if port <= 0 {
		return false
	}
	for _, spec := range specs {
		if spec.handler != nil && spec.port == port {
			return true
		}
	}
	return false
}

func listenerGroupName(group []listenerSpec) string {
	names := make([]string, 0, len(group))
	for _, spec := range group {
		if spec.name != "" {
			names = append(names, spec.name)
		}
	}
	if len(names) == 0 {
		return "Listener"
	}
	return strings.Join(names, " + ")
}

// sharedListenerHandler multiplexes every listener configured on one port.
func sharedListenerHandler(group []listenerSpec) http.Handler {
	specs := append([]listenerSpec(nil), group...)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := routeSharedListener(specs, r)
		if h == nil {
			http.NotFound(w, r)
			return
		}
		h.ServeHTTP(w, r)
	})
}

func routeSharedListener(specs []listenerSpec, r *http.Request) http.Handler {
	var admin, openai, anthropic *listenerSpec
	for i := range specs {
		switch specs[i].kind {
		case "admin":
			admin = &specs[i]
		case "openai":
			openai = &specs[i]
		case "anthropic":
			anthropic = &specs[i]
		}
	}
	path := r.URL.Path

	if admin != nil {
		base := config.NormalizeAdminPath(admin.prefix)
		if base == "/" {
			if adminOwnsRootPath(path) {
				return admin.handler
			}
		} else if path == base || strings.HasPrefix(path, base+"/") {
			return admin.handler
		}
	}

	switch {
	case anthropic != nil && openai != nil:
		if requestForAnthropic(r) {
			return anthropic.handler
		}
		return openai.handler
	case anthropic != nil:
		return anthropic.handler
	case openai != nil:
		return openai.handler
	case admin != nil:
		// Single admin listener: keep its own handling (including the
		// non-matching path behavior of the configured admin base path).
		return admin.handler
	}
	return nil
}

// adminOwnsRootPath reports whether a request path belongs to the admin panel
// when the panel is mounted at "/". Other paths on a shared port are given to
// the API listeners. The panel's own API and UI live under these prefixes.
func adminOwnsRootPath(path string) bool {
	switch path {
	case "/", "/index.html", "/favicon.ico", "/admin":
		return true
	}
	return strings.HasPrefix(path, "/admin/") ||
		path == "/api/v1" || strings.HasPrefix(path, "/api/v1/")
}

// requestForAnthropic distinguishes Anthropic client traffic from OpenAI
// traffic when both listeners share a port. Anthropic-only message endpoints
// are unambiguous; shared model endpoints use the client's auth headers.
func requestForAnthropic(r *http.Request) bool {
	path := strings.ToLower(strings.TrimSuffix(r.URL.Path, "/"))
	if strings.HasSuffix(path, "/messages") || strings.Contains(path, "/messages/") {
		return true
	}
	if isSharedModelEndpointPath(path) && anthropicClientHeaders(r) {
		return true
	}
	return false
}

func isSharedModelEndpointPath(path string) bool {
	return strings.HasSuffix(path, "/models") ||
		strings.HasSuffix(path, "/model") ||
		strings.Contains(path, "/model/")
}

func anthropicClientHeaders(r *http.Request) bool {
	if r.Header.Get("Anthropic-Version") != "" || r.Header.Get("Anthropic-Beta") != "" {
		return true
	}
	return r.Header.Get("X-Api-Key") != "" && strings.TrimSpace(r.Header.Get("Authorization")) == ""
}
