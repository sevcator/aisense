package proxy

import (
	"bytes"
	"encoding/json"
	"log"
	"net/http"
	"time"

	"aisense/internal/config"
)

// A tier shares its response-start budget across one concrete model family.
// The deadline does not cancel a response that has already started streaming.
type tierRoutingKey struct{}

func isTierRequest(r *http.Request) bool {
	return r.Context().Value(tierRoutingKey{}) != nil
}

func tierDeadline(r *http.Request) (time.Time, bool) {
	return allowanceDeadline(r.Context().Value(tierRoutingKey{}))
}

func tierExpired(r *http.Request) bool {
	deadline, ok := tierDeadline(r)
	return ok && !time.Now().Before(deadline)
}

// Tiers have a discovered catalog: speculative synonyms and wildcard-only
// providers must not consume the budget ahead of advertised working routes.
func advertisedTierRoutes(up *config.Upstream, candidates []string) []string {
	advertised := map[string]bool{}
	for _, model := range up.Models {
		if model == "*" {
			continue
		}
		routes := up.ModelAliases[model]
		if len(routes) == 0 {
			routes = []string{model}
		}
		for _, raw := range routes {
			advertised[raw] = true
		}
	}
	out := candidates[:0]
	for _, raw := range candidates {
		if advertised[raw] {
			out = append(out, raw)
		}
	}
	return out
}

type tierEffortRoute struct {
	upstream, identity, model string
}

func tierEffortKey(up *config.Upstream, raw string) tierEffortRoute {
	return tierEffortRoute{up.ID, up.RoutingIdentity(), raw}
}

// A tier selects the concrete model, so an optional reasoning hint can be
// omitted when that exact route explicitly rejects the field. Tools and
// conversation history must remain intact for agent requests.
func effortUnsupportedError(body []byte) bool {
	if len(body) == 0 || len(body) > 64<<10 {
		return false
	}
	lower := bytes.ToLower(body)
	if !bytes.Contains(lower, []byte("reasoning_effort")) {
		return false
	}
	for _, marker := range []string{"not supported", "unsupported", "does not support", "extra_forbidden", "extra inputs are not permitted", "unknown parameter", "unrecognized"} {
		if bytes.Contains(lower, []byte(marker)) {
			return true
		}
	}
	return false
}

func withoutEffort(body []byte) []byte {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return body
	}
	if _, ok := doc["reasoning_effort"]; !ok {
		return body
	}
	delete(doc, "reasoning_effort")
	out, err := json.Marshal(doc)
	if err != nil {
		return body
	}
	return out
}

func (p *Proxy) prepareTierEffort(up *config.Upstream, raw string, body []byte) []byte {
	if _, rejected := p.tierEffortRejected.Load(tierEffortKey(up, raw)); rejected {
		return withoutEffort(body)
	}
	return body
}

func (p *Proxy) retryWithoutTierEffort(forward func([]byte) (*forwardResult, error), up *config.Upstream, raw string, body []byte, fr *forwardResult, err error) (*forwardResult, error) {
	if err != nil || fr == nil || fr.committed || fr.status != http.StatusBadRequest || !effortUnsupportedError(fr.evidence()) {
		return fr, err
	}
	fixed := withoutEffort(body)
	if bytes.Equal(fixed, body) {
		return fr, err
	}
	p.tierEffortRejected.Store(tierEffortKey(up, raw), true)
	log.Printf("[aisense] %s via %s: tier route rejects reasoning_effort; retrying without that hint", raw, up.ID)
	return forward(fixed)
}
