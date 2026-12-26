package admin

import (
	"context"
	"net/http"
	"strings"

	"aisense/internal/proxy"
)

// debugHTTPClientProvider is implemented by the runtime proxy adapter. Stubs
// and read-only test doubles keep compiling without it.
type debugHTTPClientProvider interface {
	DebugHTTPClient(*http.Client) *http.Client
}

type debugHTTPClientContextKey struct{}

type debugHTTPClientWrapper func(*http.Client) *http.Client

func (s *Server) debugHTTPClient(client *http.Client) *http.Client {
	if s == nil || client == nil {
		return client
	}
	if provider, ok := s.Proxy.(debugHTTPClientProvider); ok {
		if wrapped := provider.DebugHTTPClient(client); wrapped != nil {
			return wrapped
		}
	}
	if (s.DebugErrors || strings.TrimSpace(s.DebugLast) != "") && s.Cfg != nil {
		p := proxy.New(s.Cfg, nil)
		p.DebugErrors = s.DebugErrors
		p.DebugLast = s.DebugLast
		if wrapped := p.DebugHTTPClient(client); wrapped != nil {
			return wrapped
		}
	}
	return client
}

func (s *Server) debugHTTPClientWrapper() debugHTTPClientWrapper {
	if s == nil {
		return nil
	}
	if _, ok := s.Proxy.(debugHTTPClientProvider); ok {
		return s.debugHTTPClient
	}
	if s.DebugErrors || strings.TrimSpace(s.DebugLast) != "" {
		return s.debugHTTPClient
	}
	return nil
}

func withDebugHTTPClient(ctx context.Context, wrap debugHTTPClientWrapper) context.Context {
	if wrap == nil {
		return ctx
	}
	return context.WithValue(ctx, debugHTTPClientContextKey{}, wrap)
}

func debugHTTPClientFromContext(ctx context.Context, client *http.Client) *http.Client {
	if ctx == nil || client == nil {
		return client
	}
	wrap, _ := ctx.Value(debugHTTPClientContextKey{}).(debugHTTPClientWrapper)
	if wrap == nil {
		return client
	}
	if wrapped := wrap(client); wrapped != nil {
		return wrapped
	}
	return client
}
