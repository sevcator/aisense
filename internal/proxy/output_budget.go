package proxy

import (
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

type outputBudgetKey struct {
	route      tierEffortRoute
	credential string
}

type outputBudget struct {
	limit   int
	expires time.Time
}

func budgetKey(up *config.Upstream, model, key string) outputBudgetKey {
	return outputBudgetKey{tierEffortKey(up, model), config.KeyFingerprint(key)}
}

var affordableOutputPattern = regexp.MustCompile(`(?i)you requested up to ([0-9][0-9,]*) tokens, but can only afford ([0-9][0-9,]*)\b`)

// An omitted cap can reserve the provider's entire 131072-token output limit.
// Learn only an explicit quote that a smaller answer remains affordable.
// Explicit caller caps, exhausted accounts and committed output are unchanged.
func implicitOutputBudgetRetry(fr *forwardResult, body []byte) (limit, affordable int, ok bool) {
	if fr == nil || fr.committed || fr.localFailure || fr.status != http.StatusPaymentRequired || len(fr.evidence()) > 64<<10 {
		return 0, 0, false
	}
	if _, changed := withImplicitOutputLimit(body, 1); !changed {
		return 0, 0, false
	}
	match := affordableOutputPattern.FindStringSubmatch(upstreamerror.ErrorText(fr.evidence()))
	if len(match) != 3 {
		return 0, 0, false
	}
	requested, err := strconv.ParseInt(strings.ReplaceAll(match[1], ",", ""), 10, 32)
	if err != nil {
		return 0, 0, false
	}
	available, err := strconv.ParseInt(strings.ReplaceAll(match[2], ",", ""), 10, 32)
	if err != nil || requested <= available || available < 256 {
		return 0, 0, false
	}
	// Keep room for quotation/usage variation without increasing the provider's
	// proposed reservation. No prompt, tool or caller-supplied limit is removed.
	return int(min(16384, available*9/10)), int(available), true
}

func withImplicitOutputLimit(body []byte, limit int) ([]byte, bool) {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil || doc["messages"] == nil {
		return body, false
	}
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if _, explicit := doc[field]; explicit {
			return body, false
		}
	}
	value, _ := json.Marshal(limit)
	doc["max_tokens"] = value
	fixed, err := json.Marshal(doc)
	if err != nil {
		return body, false
	}
	return fixed, true
}

func (p *Proxy) prepareImplicitOutputBudget(up *config.Upstream, typ string, body []byte, key string) []byte {
	if typ != "openai" || authMode(up) == "passthrough" {
		return body
	}
	lookup := budgetKey(up, modelFromBody(body), key)
	value, found := p.implicitOutputBudgets.Load(lookup)
	if !found {
		return body
	}
	budget := value.(outputBudget)
	if !time.Now().Before(budget.expires) {
		p.implicitOutputBudgets.CompareAndDelete(lookup, value)
		return body
	}
	fixed, _ := withImplicitOutputLimit(body, budget.limit)
	return fixed
}
