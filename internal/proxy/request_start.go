package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"
)

var errRequestStartTimeout = errors.New("whole request response-start timeout")

type requestStartDeadlineKey struct{}

func requestStartTimeoutSeconds(configured, responseBase int, requestBytes int64) int {
	if configured < 0 {
		configured = 120
	}
	if configured == 0 || requestBytes < int64(largeRequestBytes) {
		return configured
	}
	// Large histories need a longer whole-search allowance so this global
	// deadline does not cut off the adaptive per-provider startup budget. The
	// adaptive allowance is capped at 120 seconds; a larger configured value
	// remains authoritative.
	adaptive := min(120, 2*responseStartSeconds(responseBase, requestBytes))
	return max(configured, adaptive)
}

// A positive cutoff limits total search time before output. Zero removes this
// total limit; the number of eligible routes and individual attempt timeouts
// still bound the search. The timer never truncates an active stream.
func (p *Proxy) withRequestStartTimeout(w http.ResponseWriter, r *http.Request, errFn func(http.ResponseWriter, int, string, string)) (http.ResponseWriter, *http.Request, func()) {
	configuredSeconds := p.Cfg.Get().Routing.RequestStartTimeoutSeconds
	requestBytes := int64(0)
	if summary := requestAttempts(r); summary != nil && summary.bytes > 0 {
		requestBytes = int64(summary.bytes)
	} else if r.ContentLength > 0 {
		requestBytes = r.ContentLength
	}
	seconds := requestStartTimeoutSeconds(configuredSeconds, p.Cfg.Get().Routing.ResponseStartTimeoutSeconds, requestBytes)
	if trace := traceFrom(r); trace != nil {
		trace.startTimeoutSeconds = seconds
	}
	if seconds == 0 {
		p.trace(r, "route.search_no_total_limit", nil)
		return w, r, func() {}
	}
	if seconds < 0 {
		seconds = 120
	}
	parent := r.Context()
	ctx, cancel := context.WithCancelCause(parent)
	guard := &responseStartGuard{cancel: func() { cancel(errRequestStartTimeout) }}
	writer := &requestStartWriter{ResponseWriter: w, guard: guard}
	ctx = context.WithValue(ctx, requestStartDeadlineKey{}, time.Now().Add(time.Duration(seconds)*time.Second))
	request := r.WithContext(ctx)
	guard.arm(time.Duration(seconds) * time.Second)
	return writer, request, func() {
		guard.started()
		if errors.Is(context.Cause(ctx), errRequestStartTimeout) && parent.Err() == nil && !writer.committed {
			fields := map[string]any{
				"timeout_seconds":            seconds,
				"configured_timeout_seconds": configuredSeconds,
				"request_bytes":              requestBytes,
			}
			if summary := requestAttempts(r); summary != nil {
				fields["failed_upstreams"] = len(summary.upstreams)
				fields["failure_reasons"] = summary.reasons
				fields["failure_summary"] = summary.String()
			}
			p.trace(request, "route.start_timeout", fields)
			message := "No upstream started a response within the routing time limit; retry or select a different model"
			if model := exactRequestedModel(r); model != "" {
				message = "Requested model " + model + " did not start a response within the routing time limit; no other model was used"
			}
			// SDKs may classify a 504 as throttling if its message lists a
			// different upstream's quota/rate failure. Keep the aggregate cause
			// unambiguous and leave individual reasons in diagnostic events.
			if summary := requestAttempts(r); summary != nil && len(summary.upstreams) > 0 {
				message += fmt.Sprintf(" (tried %d upstreams; see gateway logs for details)", len(summary.upstreams))
			}
			errFn(writer, http.StatusGatewayTimeout, "request_start_timeout", message)
		}
		cancel(nil)
	}
}

type requestStartWriter struct {
	http.ResponseWriter
	guard     *responseStartGuard
	committed bool
}

func (w *requestStartWriter) WriteHeader(status int) {
	if !w.committed {
		w.committed = true
		w.guard.started()
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *requestStartWriter) Write(data []byte) (int, error) {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	return w.ResponseWriter.Write(data)
}

func (w *requestStartWriter) Flush() {
	if !w.committed {
		w.WriteHeader(http.StatusOK)
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *requestStartWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
