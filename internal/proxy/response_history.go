package proxy

import (
	"context"
	"log"
	"net/http"

	"aisense/internal/config"
	"aisense/internal/responsehistory"
)

type responseHistoryKey struct{}

type responseHistoryAttempt struct {
	p               *Proxy
	r               *http.Request
	up              *config.Upstream
	typ, model, key string
	writer          *responsehistory.Writer
	err             error
}

func (h *responseHistoryAttempt) begin(resp *http.Response) {
	if h == nil {
		return
	}
	h.writer.Abort()
	h.writer = nil
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return
	}
	record := responsehistory.Record{
		Upstream: h.up, Protocol: h.typ, Model: h.model, UsedKey: h.key,
		KeyFingerprint: config.KeyFingerprint(h.key), Status: resp.StatusCode, Headers: resp.Header.Clone(),
	}
	if resp.Request != nil && resp.Request.URL != nil {
		record.Endpoint = resp.Request.URL.String()
	}
	h.writer, h.err = responsehistory.Begin(h.p.Cfg.Path(), record)
}

func (h *responseHistoryAttempt) finish(fr *forwardResult, err error) {
	if h == nil {
		return
	}
	if err == nil && fr != nil && fr.status >= 200 && fr.status < 300 && !fr.localFailure && !fr.invalidAnswer && !fr.streamFailed {
		if h.writer != nil {
			h.err = h.writer.Commit(fr.startGuard.latency())
		}
	} else {
		h.writer.Abort()
	}
	if h.err != nil {
		log.Printf("[aisense] could not save response history for upstream %s: %v", h.up.ID, h.err)
		h.p.trace(h.r, "response_history.save_error", map[string]any{"upstream_id": h.up.ID, "model": h.model, "error": h.err.Error()})
	}
}

func responseHistoryOf(ctx context.Context) *responseHistoryAttempt {
	h, _ := ctx.Value(responseHistoryKey{}).(*responseHistoryAttempt)
	return h
}
