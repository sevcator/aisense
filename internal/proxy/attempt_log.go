package proxy

import (
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"aisense/internal/config"
	"aisense/internal/upstreamerror"
)

// The server log must explain a failed request without ever holding a prompt, a
// credential or a response body: one line per failed attempt names the client,
// the upstream, the status and what the policy did about it. The only provider
// text kept is the short error message of a response that reached the client.

// sanitizeLogField replaces control bytes (CR, LF, and other C0/DEL bytes)
// with '?' before client-influenced text (e.g. a requested model name, which
// can carry arbitrary bytes via a JSON string escape) reaches a plain
// log.Printf call, so it can't forge or split a log line. p.trace()'s
// structured path already escapes these through JSON; the plain-text
// log.Printf calls below don't.
func sanitizeLogField(s string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return '?'
		}
		return r
	}, s)
}

func clientLabel(key *config.APIKey) string {
	if key == nil {
		return "-"
	}
	if key.Name != "" {
		return key.Name
	}
	return key.ID
}

// shortFingerprint is the leading part of the hash that names a key in the
// credential pool, without writing a raw credential to logs.
func shortFingerprint(key string) string {
	if key == "" {
		return "-"
	}
	return config.KeyFingerprint(key)[:8]
}

func errorSnippet(body []byte) string {
	text := strings.Join(strings.Fields(upstreamerror.ErrorText(body)), " ")
	if text == "" {
		return "(no error text)"
	}
	if len(text) > 160 {
		text = text[:160] + "…"
	}
	return text
}

func (a *attemptSummary) logResting(model, upstreamID string, fr *forwardResult) {
	if a == nil || fr == nil || fr.cooling {
		return
	}
	model = sanitizeLogField(model)
	log.Printf("[aisense] %s %s via %s key:%s HTTP %d: %s; trying the next route", a.client, model, upstreamID, shortFingerprint(fr.usedKey), fr.status, upstreamFailureReason(fr))
}

func (a *attemptSummary) logTerminal(model, upstreamID string, fr *forwardResult) {
	if a == nil || fr == nil {
		return
	}
	model = sanitizeLogField(model)
	a.answeredBy, a.errorStatus = upstreamID, fr.status
	log.Printf("[aisense] %s %s via %s key:%s HTTP %d returned to the client: %s%s", a.client, model, upstreamID, shortFingerprint(fr.usedKey), fr.status, errorSnippet(fr.body), a.shape())
}

// shape describes a request carrying images, or a large one, by counts and
// size only; the content itself never reaches the log.
func (a *attemptSummary) shape() string {
	if a == nil || a.images == 0 && a.bytes < 512<<10 {
		return ""
	}
	size := fmt.Sprintf("%d KB", a.bytes>>10)
	if a.bytes >= 1<<20 {
		size = fmt.Sprintf("%.1f MB", float64(a.bytes)/(1<<20))
	}
	if a.images == 0 {
		return " [" + size + "]"
	}
	return fmt.Sprintf(" [%d images, %s]", a.images, size)
}

func (a *attemptSummary) logVisionPlan(model string, fallbacks []string) {
	if a == nil || len(fallbacks) == 0 {
		return
	}
	log.Printf("[aisense] %s %s cannot read images; trying %s first%s", a.client, sanitizeLogField(model), strings.Join(fallbacks, ", "), a.shape())
}

func (a *attemptSummary) logVisionSkip(model, upstreamID string, status int, why string) {
	if a == nil {
		return
	}
	what := why
	if status != 0 {
		what = fmt.Sprintf("HTTP %d (%s)", status, why)
	}
	log.Printf("[aisense] %s %s via %s skipped for image requests: %s", a.client, sanitizeLogField(model), upstreamID, what)
}

// logUnrecognisedImages names where a request mentions images that no rule
// recognises as an image part, so the format can be added: paths only.
func (a *attemptSummary) logUnrecognisedImages(model string, paths []string) {
	if a == nil {
		return
	}
	log.Printf("[aisense] %s %s: the request mentions images at %s, but no image part was recognised there", a.client, sanitizeLogField(model), strings.Join(paths, ", "))
}

// logImagesDropped records the moment a model is asked without the images:
// either no vision fallback answered, or the upstream refused to read them.
func (a *attemptSummary) logImagesDropped(model, reason string) {
	if a == nil {
		return
	}
	log.Printf("[aisense] %s %s: %s; sending it without the %d images", a.client, sanitizeLogField(model), reason, a.images)
}

func (a *attemptSummary) logStreamBroke(model, upstreamID string, rest time.Duration) {
	if a == nil {
		return
	}
	log.Printf("[aisense] %s %s via %s: the stream broke after the response had started; the client got a partial answer%s",
		a.client, sanitizeLogField(model), upstreamID, goesLast(rest))
}

// logOutcome adds the lines a bare success never needs: a request that gave up
// is always recorded, one that was answered only when it was slow, had to walk
// past many upstreams, or carried images.
func (a *attemptSummary) logOutcome(model string, attempts int, r *http.Request) {
	if a == nil || a.started.IsZero() {
		return
	}
	model = sanitizeLogField(model)
	elapsed := time.Since(a.started).Round(100 * time.Millisecond)
	switch {
	case a.errorStatus != 0:
		// logTerminal already quoted the error; this line says what it cost.
		if attempts >= 2 || elapsed >= 20*time.Second {
			log.Printf("[aisense] %s %s ended with HTTP %d from %s after %d attempts in %s%s%s", a.client, model, a.errorStatus, a.answeredBy, attempts, elapsed, a.String(), a.shape())
		}
	case a.answeredBy != "":
		if attempts >= 6 || elapsed >= 20*time.Second || a.images > 0 {
			by := a.answeredBy
			if a.answeredModel != "" && a.answeredModel != model {
				by += " (" + sanitizeLogField(a.answeredModel) + ")"
			}
			log.Printf("[aisense] %s %s answered by %s after %d attempts in %s%s%s", a.client, model, by, attempts, elapsed, a.String(), a.shape())
		}
	case r != nil && r.Context().Err() != nil:
		log.Printf("[aisense] %s %s: the client gave up after %s and %d attempts; no upstream had answered%s%s", a.client, model, elapsed, attempts, a.String(), a.shape())
	}
}
