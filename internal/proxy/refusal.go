package proxy

import (
	"log"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

// namedRefusalProof is how many providers, on different hosts, must name the
// same kind of mistake (a field, a parameter) before the client hears it.
// Providers disagree about fields: vLLM-based relays reject parameters
// ("extra inputs are not permitted") that other providers accept.
const namedRefusalProof = 3

// capabilityRefusal matches an upstream declining the shape of a request that
// other upstreams accept — a reasoning level it insists on, a feature it
// lacks — rather than a field the client got wrong. Z.ai's native endpoint, for
// example, answers "this model always engages in thinking and cannot be
// disabled; please use low, high, or max" while relays serve the same request.
var capabilityRefusal = regexp.MustCompile(`(?i)(always engages in thinking|thinking cannot be disabled|cannot be disabled; please use|please use low, high|reasoning cannot be disabled|does not support (disabling|turning off) (thinking|reasoning)|only supports (thinking|reasoning) mode)`)

// evidence is the provider's own answer: a converted error keeps the original.
func (fr *forwardResult) evidence() []byte {
	if fr.upstreamEvidence != nil {
		return fr.upstreamEvidence.Body
	}
	return fr.body
}

// An unnamed provider refusal may be specific to that provider.
func deferrable(fr *forwardResult) bool {
	if fr == nil || fr.committed || fr.status < 400 {
		return false
	}
	if fr.localFailure || fr.visionRejected || capabilityRefusal.MatchString(upstreamerror.ErrorText(fr.evidence())) {
		return true
	}
	return !upstreamerror.NamesTheMistake(fr.evidence())
}

// unconfirmed reports whether a refusal that names a field or parameter still
// waits for agreement: it is deferred like a bare refusal until providers on
// namedRefusalProof different hosts have said so.
func (a *attemptSummary) unconfirmed(up *config.Upstream, fr *forwardResult) bool {
	if a == nil || fr == nil || fr.committed || fr.status < 400 || fr.status >= 500 || !upstreamerror.NamesTheMistake(fr.evidence()) {
		return false
	}
	if a.namedBy == nil {
		a.namedBy = map[string]bool{}
	}
	a.namedBy[upstreamHost(up)] = true
	return len(a.namedBy) < namedRefusalProof
}

// upstreamHost names the provider behind an upstream: entries for one provider
// (z-ai, z-ai-2, …) share a host and count as one opinion.
func upstreamHost(up *config.Upstream) string {
	if u, err := url.Parse(strings.TrimSpace(up.BaseURL)); err == nil && u.Host != "" {
		return strings.ToLower(u.Host)
	}
	return up.ID
}

// goesLast says for how long a penalized route is asked after the others.
func goesLast(rest time.Duration) string {
	if rest <= 0 {
		return ""
	}
	return "; it goes last for this model for " + rest.Round(time.Second).String()
}

// deferRefusal keeps the first refusal for the client and leaves the refusing
// upstream out of the rest of this request.
func (a *attemptSummary) deferRefusal(model string, up *config.Upstream, fr *forwardResult, rest time.Duration) {
	if a.refused == nil {
		a.refused = map[string]bool{}
	}
	a.refused[up.ID+"|"+model] = true
	if a.deferred == nil {
		a.deferred, a.deferredBy, a.deferredModel = fr, up.ID, model
	}
	log.Printf("[aisense] %s %s via %s key:%s HTTP %d refused the request (%s); asking the other upstreams first%s",
		a.client, model, up.ID, shortFingerprint(fr.usedKey), fr.status, errorSnippet(fr.evidence()), goesLast(rest))
}

func (a *attemptSummary) refusedBy(upstreamID, model string) bool {
	return a != nil && a.refused[upstreamID+"|"+model]
}

// answerRefusal hands the client the first refusal once no other upstream
// answered.
func (a *attemptSummary) answerRefusal(w http.ResponseWriter) {
	fr := a.deferred
	a.logTerminal(a.deferredModel, a.deferredBy, fr)
	copyHeader(w.Header(), fr.header)
	w.WriteHeader(fr.status)
	w.Write(fr.body)
}
