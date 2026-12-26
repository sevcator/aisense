package admin

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"reflect"
	"sort"
	"time"

	"aisense/internal/config"
	"aisense/internal/modelalias"
	"aisense/internal/proxy"
)

// Live telemetry/cooldowns do not invalidate a catalog lookup. Identity, keys,
// catalog edits and operator settings still do; commit preserves current health.
func sameDiscoveryInput(a, b *config.Upstream) bool {
	if a == nil || b == nil {
		return a == b
	}
	left, right := *a, *b
	left.Health, right.Health = nil, nil
	return reflect.DeepEqual(left, right)
}

// Direct discovery retains protocol/root repair. Managed/delegated endpoints
// share runtime TLS/auth/proxy handling instead of being permanently skipped.
// Only catalog GETs run automatically: no billed inference or health success.
func (s *Server) discoverUpstreamModels(ctx context.Context, up *config.Upstream, md config.ModelDiscoveryCfg) modelRefreshResult {
	ctx = withDebugHTTPClient(ctx, s.debugHTTPClientWrapper())
	if !up.UseProxy && up.AuthMode != "oauth" && up.AuthMode != "passthrough" {
		return discoverUpstreamModels(ctx, up, md)
	}
	transport, ok := s.Proxy.(upstreamTestTransport)
	if !ok || up.AuthMode == "passthrough" {
		return modelRefreshResult{err: errors.New("runtime transport or client credentials unavailable; catalog retained")}
	}
	ctx, cancel := proxy.WithBackgroundRequestTimeout(ctx, 25*time.Second)
	defer cancel()
	keys := config.NormalizeAPIKeys(up.APIKeys)
	keyCount := len(keys)
	if up.AuthMode == "none" || up.AuthMode == "oauth" || len(keys) == 0 {
		keys = []string{""}
	}
	seen := map[string]bool{}
	validEmpty := false
	var last error
	for _, key := range keys {
		if ctx.Err() != nil {
			break
		}
		resp, err := transport.TestRequest(ctx, up, key, "models", nil)
		if err != nil {
			last = errors.New("runtime catalog request failed or timed out")
			continue
		}
		b, readErr := io.ReadAll(io.LimitReader(resp.Body, (4<<20)+1))
		resp.Body.Close()
		if readErr != nil || len(b) > 4<<20 {
			last = errors.New("runtime catalog read failed or exceeded limit")
			continue
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			last = fmt.Errorf("HTTP %d", resp.StatusCode)
			continue
		}
		var list upstreamModelList
		if json.Unmarshal(b, &list) != nil || list.Data == nil {
			last = errors.New("invalid runtime model catalog")
			continue
		}
		validEmpty = validEmpty || len(list.Data) == 0
		for _, id := range normalizeDiscoveredModels(list) {
			seen[id] = true
		}
		// One successful list is enough to explore an endpoint; do not multiply
		// catalog reads across a large credential pool before the next endpoint.
		if len(seen) > 0 {
			models := make([]string, 0, len(seen))
			for model := range seen {
				models = append(models, model)
			}
			sort.Strings(models)
			catalog := modelalias.Build(models, nil)
			if keyCount > 1 {
				// Catalog permissions can differ between pooled credentials. A
				// first-key list is partial evidence, not grounds to erase routes
				// already discovered or served using another credential.
				aliases := config.CloneModelAliases(up.ModelAliases)
				if aliases == nil {
					aliases = map[string][]string{}
				}
				for name, raw := range catalog.Aliases {
					aliases[name] = append(aliases[name], raw...)
				}
				catalog = modelalias.Build(append(append([]string(nil), up.Models...), catalog.Models...), aliases)
			}
			return modelRefreshResult{models: catalog.Models, modelAliases: catalog.Aliases, keyCount: keyCount, selectedBase: up.BaseURL, reachable: true}
		}
	}
	if validEmpty {
		return modelRefreshResult{validEmpty: true, models: []string{}, keyCount: keyCount, selectedBase: up.BaseURL, reachable: true, err: errors.New("no key returned a nonempty valid model list")}
	}
	if last == nil {
		last = errors.New("runtime discovery cancelled, deferred, or credentials are resting")
	}
	return modelRefreshResult{err: last, keyCount: keyCount}
}
