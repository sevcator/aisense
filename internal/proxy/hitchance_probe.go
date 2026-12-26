package proxy

import (
	"bytes"
	"io"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
	"aisense/internal/responsehistory"
)

// Probe metrics use real response output; capability/catalog checks with no
// model never train hitchance. Bodies are replayed unchanged to the caller.
type keyProbeBody struct {
	io.ReadCloser
	p                      *Proxy
	r                      *http.Request
	o                      *keyResponseObservation
	status, requestBytes   int
	contentType, operation string
	header                 http.Header
	buffer                 bytes.Buffer
	progress               streamProgress
	firstLatency           time.Duration
	stream, oversized      bool
	once                   sync.Once
}

func (b *keyProbeBody) Read(dst []byte) (int, error) {
	n, err := b.ReadCloser.Read(dst)
	if n > 0 {
		if b.buffer.Len()+n <= 1<<20 {
			b.buffer.Write(dst[:n])
		} else {
			b.oversized = true
		}
		if b.stream && b.firstLatency == 0 {
			if b.progress.feed(dst[:n]) == nil && b.progress.answer {
				b.o.mu.Lock()
				b.firstLatency = time.Since(b.o.lastSent)
				b.o.mu.Unlock()
			}
		}
	}
	if err != nil {
		b.finish(err)
	}
	return n, err
}

func (b *keyProbeBody) Close() error {
	err := b.ReadCloser.Close()
	b.finish(err)
	return err
}

func (b *keyProbeBody) finish(readErr error) {
	b.once.Do(func() {
		if b.oversized {
			return
		} // incomplete inspection is not a failed key
		raw := b.buffer.Bytes()
		useful := false
		if b.status >= 200 && b.status < 300 && !hasLogicalErrorEnvelope(raw) {
			reply := turnReplyFrom(b.contentType, raw, b.status)
			_, notice := cannedReply(b.contentType, raw, b.requestBytes)
			useful = !notice && responseModelMatches(raw, []string{b.o.model}) && (strings.TrimSpace(reply.text+reply.reasoning) != "" || len(reply.calls) > 0 || b.operation == "embeddings" && protocol.Successful(b.operation, raw))
			if b.stream {
				useful = useful && b.progress.answer
			}
		}
		if useful && (readErr == nil || readErr == io.EOF || b.stream && b.progress.answer) {
			latency := b.firstLatency
			if latency <= 0 {
				b.o.mu.Lock()
				latency = time.Since(b.o.lastSent)
				b.o.mu.Unlock()
			}
			b.p.acceptKeyResponse(b.o, latency)
			if readErr == io.EOF {
				usedKey := ""
				for _, key := range config.KeyResponseCredentials(b.o.up) {
					if config.KeyFingerprint(key) == b.o.fingerprint {
						usedKey = key
						break
					}
				}
				history, err := responsehistory.Begin(b.p.Cfg.Path(), responsehistory.Record{Upstream: b.o.up, Protocol: protocol.Format(b.operation), Model: b.o.model, UsedKey: usedKey, KeyFingerprint: b.o.fingerprint, Status: b.status, Headers: b.header, Endpoint: b.r.URL.String()})
				if err == nil {
					history.Write(raw)
					err = history.Commit(latency)
				}
				if err != nil {
					log.Printf("[aisense] could not save response history for upstream %s: %v", b.o.up.ID, err)
					b.p.trace(b.r, "response_history.save_error", map[string]any{"upstream_id": b.o.up.ID, "model": b.o.model, "error": err.Error()})
				}
			}
			return
		}
		b.p.finishKeyResponse(b.r, b.o, &forwardResult{status: b.status}, errEmptyCompletion)
	})
}

func (p *Proxy) observeProbeResponse(r *http.Request, o *keyResponseObservation, operation string, body []byte, resp *http.Response, err error) (*http.Response, error) {
	if o == nil {
		return resp, err
	}
	if err != nil || resp == nil {
		p.finishKeyResponse(r, o, nil, err)
		return resp, err
	}
	resp.Body = &keyProbeBody{ReadCloser: resp.Body, p: p, r: r, o: o, status: resp.StatusCode, requestBytes: len(body), contentType: resp.Header.Get("Content-Type"), header: resp.Header.Clone(), operation: operation,
		stream: strings.Contains(strings.ToLower(resp.Header.Get("Content-Type")), "text/event-stream"), progress: streamProgress{models: []string{o.model}}}
	return resp, err
}
