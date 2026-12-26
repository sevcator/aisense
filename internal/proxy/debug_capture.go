package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Opt-in debugging records. Unlike response history (which is an encrypted
// permanent archive of successful provider answers), these files are plain JSON
// snapshots intended for diagnosing failures and abnormal model output.

const (
	maxDebugCaptureBody  = 64 << 20
	maxDebugAttemptBody  = 64 << 10
	debugResponsesFolder = "responses"
	debugLastFolder      = "last-responses"
)

type debugCaptureKey struct{}

type debugCapture struct {
	p   *Proxy
	typ string

	// origin/operation/upstreamID identify non-client traffic (admin tests,
	// model discovery, background probes) in the saved record.
	origin     string
	operation  string
	upstreamID string

	mu            sync.Mutex
	finished      bool
	recordAttempt bool
	requestError  string

	id        string
	startedAt time.Time
	endedAt   time.Time

	method  string
	path    string
	model   string
	headers http.Header
	ctx     context.Context

	input          bytes.Buffer
	inputBytes     int
	inputTruncated bool

	output          bytes.Buffer
	outputBytes     int
	outputTruncated bool

	status           int
	hasStatus        bool
	responseHeaders  http.Header
	responseStarted  time.Time
	attempts         []debugAttempt
	errors           []string
	anomalies        []string
	seenErrors       map[string]bool
	seenAnomalies    map[string]bool
	streamingChecked bool
}

type debugAttempt struct {
	UpstreamID    string    `json:"upstream_id,omitempty"`
	Model         string    `json:"model,omitempty"`
	Protocol      string    `json:"protocol,omitempty"`
	Status        int       `json:"status,omitempty"`
	SentAt        time.Time `json:"sent_at"`
	ReceivedAt    time.Time `json:"received_at"`
	DurationMS    int64     `json:"duration_ms"`
	StartLatency  float64   `json:"start_latency_ms,omitempty"`
	Error         string    `json:"error,omitempty"`
	ResponseBody  string    `json:"response_body,omitempty"`
	BodyTruncated bool      `json:"body_truncated,omitempty"`
	InvalidAnswer bool      `json:"invalid_answer,omitempty"`
	LocalFailure  bool      `json:"local_failure,omitempty"`
	StreamFailed  bool      `json:"stream_failed,omitempty"`
	Committed     bool      `json:"committed,omitempty"`
	Anomalies     []string  `json:"anomalies,omitempty"`
}

type debugReply struct {
	Text         string         `json:"text,omitempty"`
	Reasoning    string         `json:"reasoning,omitempty"`
	Model        string         `json:"model,omitempty"`
	FinishReason string         `json:"finish_reason,omitempty"`
	ToolCalls    []turnToolCall `json:"tool_calls,omitempty"`
	Error        string         `json:"error,omitempty"`
}

type debugRecord struct {
	Kind               string              `json:"kind"`
	Mode               string              `json:"mode,omitempty"`
	TraceID            string              `json:"trace_id,omitempty"`
	Origin             string              `json:"origin,omitempty"`
	Operation          string              `json:"operation,omitempty"`
	UpstreamID         string              `json:"upstream_id,omitempty"`
	Timestamp          time.Time           `json:"timestamp"`
	RequestSentAt      time.Time           `json:"request_sent_at"`
	ResponseReceivedAt time.Time           `json:"response_received_at"`
	DurationMS         int64               `json:"duration_ms"`
	Protocol           string              `json:"protocol"`
	Method             string              `json:"method"`
	Path               string              `json:"path"`
	Model              string              `json:"model,omitempty"`
	Status             int                 `json:"status"`
	Streaming          bool                `json:"streaming"`
	Input              string              `json:"input"`
	InputTruncated     bool                `json:"input_truncated,omitempty"`
	Output             string              `json:"output"`
	OutputTruncated    bool                `json:"output_truncated,omitempty"`
	RequestHeaders     map[string][]string `json:"request_headers,omitempty"`
	ResponseHeaders    map[string][]string `json:"response_headers,omitempty"`
	Anomalies          []string            `json:"anomalies,omitempty"`
	Errors             []string            `json:"errors,omitempty"`
	Attempts           []debugAttempt      `json:"attempts,omitempty"`
	Reply              *debugReply         `json:"reply,omitempty"`
	Dialogue           []any               `json:"dialogue,omitempty"`
}

func (p *Proxy) debugLastMode() string {
	if p == nil {
		return ""
	}
	switch strings.ToLower(strings.TrimSpace(p.DebugLast)) {
	case "all":
		return "all"
	case "auto", "true", "1", "yes", "on":
		return "auto"
	case "":
		return ""
	default:
		return strings.ToLower(strings.TrimSpace(p.DebugLast))
	}
}

func newDebugID() string {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err == nil {
		return hex.EncodeToString(buf)
	}
	return fmt.Sprintf("%x", time.Now().UnixNano())
}

func (p *Proxy) debugDirectory(name string) string {
	base := "."
	if p != nil && p.Cfg != nil {
		if path := strings.TrimSpace(p.Cfg.Path()); path != "" {
			base = filepath.Dir(path)
		}
	}
	if base == "" {
		base = "."
	}
	return filepath.Join(base, name)
}

func (p *Proxy) newDebugCapture(w http.ResponseWriter, r *http.Request, typ string) (*debugCapture, http.ResponseWriter) {
	if p == nil || !p.DebugErrors && p.debugLastMode() == "" {
		return nil, w
	}
	now := time.Now().UTC()
	c := &debugCapture{
		p:             p,
		typ:           typ,
		id:            newDebugID(),
		startedAt:     now,
		method:        r.Method,
		path:          r.URL.Path,
		model:         r.URL.Query().Get("model"),
		headers:       r.Header.Clone(),
		ctx:           r.Context(),
		seenErrors:    map[string]bool{},
		seenAnomalies: map[string]bool{},
	}
	if trace := traceFrom(r); trace != nil && trace.id != "" {
		c.id = trace.id
	}
	return c, &debugResponseWriter{ResponseWriter: w, cap: c}
}

// newOutboundDebugCapture records one provider request made outside the
// client listener (admin tests, key checks, catalog discovery and probes).
func (p *Proxy) newOutboundDebugCapture(ctx context.Context, typ, origin, upstreamID, operation, method, path, model string, headers http.Header, body []byte) *debugCapture {
	if p == nil || !p.DebugErrors && p.debugLastMode() == "" {
		return nil
	}
	now := time.Now().UTC()
	c := &debugCapture{
		p:             p,
		typ:           typ,
		origin:        origin,
		operation:     operation,
		upstreamID:    upstreamID,
		id:            newDebugID(),
		startedAt:     now,
		method:        method,
		path:          path,
		model:         model,
		headers:       headers.Clone(),
		ctx:           ctx,
		seenErrors:    map[string]bool{},
		seenAnomalies: map[string]bool{},
		recordAttempt: true,
	}
	if trace := debugTraceFromContext(ctx); trace != nil && trace.id != "" {
		c.id = trace.id
	}
	c.setInput(body)
	return c
}

func debugTraceFromContext(ctx context.Context) *traceContext {
	if ctx == nil {
		return nil
	}
	trace, _ := ctx.Value(traceContextKey{}).(*traceContext)
	return trace
}

func (c *debugCapture) setRequest(method, path string, headers http.Header, model string) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if method != "" {
		c.method = method
	}
	if path != "" {
		c.path = path
	}
	if headers != nil {
		c.headers = headers.Clone()
	}
	if model != "" {
		c.model = model
	}
	c.mu.Unlock()
}

func (c *debugCapture) markSent() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if !c.finished {
		c.startedAt = time.Now().UTC()
	}
	c.mu.Unlock()
}

func (c *debugCapture) fail(err error) {
	if c == nil || err == nil {
		return
	}
	c.mu.Lock()
	if c.requestError == "" {
		c.requestError = err.Error()
	}
	c.mu.Unlock()
	c.addError(err.Error())
	c.addAnomaly("request_failed")
}

type debugCaptureBody struct {
	io.ReadCloser
	cap *debugCapture
}

func (b *debugCaptureBody) Read(p []byte) (int, error) {
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		b.cap.appendOutput(p[:n])
	}
	if err != nil {
		b.cap.finish(nil)
	}
	return n, err
}

func (b *debugCaptureBody) Close() error {
	err := b.ReadCloser.Close()
	b.cap.finish(nil)
	return err
}

// DebugHTTPClient wraps a plain HTTP client so outbound provider traffic
// outside the proxy listener (admin tests, key checks, catalog discovery and
// probes) uses the same debug capture rules as proxied client requests.
func (p *Proxy) DebugHTTPClient(client *http.Client) *http.Client {
	if p == nil || client == nil || !p.DebugErrors && p.debugLastMode() == "" {
		return client
	}
	if _, ok := client.Transport.(*debugRoundTripper); ok {
		return client
	}
	cp := *client
	if cp.Transport == nil {
		cp.Transport = http.DefaultTransport
	}
	cp.Transport = &debugRoundTripper{base: cp.Transport, p: p}
	return &cp
}

type debugRoundTripper struct {
	base http.RoundTripper
	p    *Proxy
}

func (rt *debugRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if req == nil {
		return rt.base.RoundTrip(req)
	}
	body := debugReadRequestBody(req)
	typ := debugProtocolForHTTPRequest(req)
	path := ""
	if req.URL != nil {
		path = req.URL.Path
	}
	operation := strings.TrimPrefix(path, "/")
	model := modelFromBody(body)
	c := rt.p.newOutboundDebugCapture(req.Context(), typ, "http_client", "", operation, req.Method, path, model, req.Header, body)
	resp, err := rt.base.RoundTrip(req)
	if err != nil {
		c.fail(err)
		c.finish(nil)
		return nil, err
	}
	if resp == nil {
		c.fail(errors.New("empty upstream response"))
		c.finish(nil)
		return nil, nil
	}
	if resp.Request == nil {
		resp.Request = req
	}
	c.recordStatus(resp.StatusCode, resp.Header)
	if resp.Body == nil {
		resp.Body = http.NoBody
	}
	resp.Body = &debugCaptureBody{ReadCloser: resp.Body, cap: c}
	return resp, nil
}

func (rt *debugRoundTripper) CloseIdleConnections() {
	if closer, ok := rt.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func debugReadRequestBody(req *http.Request) []byte {
	if req == nil || req.Body == nil || req.Body == http.NoBody {
		return nil
	}
	if req.GetBody != nil {
		rc, err := req.GetBody()
		if err == nil {
			defer rc.Close()
			data, _ := io.ReadAll(io.LimitReader(rc, maxDebugCaptureBody+1))
			if len(data) > maxDebugCaptureBody {
				data = data[:maxDebugCaptureBody]
			}
			return data
		}
	}
	data, err := io.ReadAll(req.Body)
	if err != nil {
		return nil
	}
	_ = req.Body.Close()
	req.Body = io.NopCloser(bytes.NewReader(data))
	if len(data) > maxDebugCaptureBody {
		return data[:maxDebugCaptureBody]
	}
	return data
}

func debugProtocolForHTTPRequest(req *http.Request) string {
	if req == nil {
		return ""
	}
	path := ""
	if req.URL != nil {
		path = strings.ToLower(req.URL.Path)
	}
	if strings.HasSuffix(path, "/messages") || req.Header.Get("Anthropic-Version") != "" ||
		(req.Header.Get("X-Api-Key") != "" && req.Header.Get("Authorization") == "") {
		return "anthropic"
	}
	return "openai"
}

type debugResponseWriter struct {
	http.ResponseWriter
	cap *debugCapture
}

func (w *debugResponseWriter) WriteHeader(status int) {
	w.cap.recordStatus(status, w.Header())
	w.ResponseWriter.WriteHeader(status)
}

func (w *debugResponseWriter) Write(p []byte) (int, error) {
	if !w.cap.hasResponseStatus() {
		w.cap.recordStatus(http.StatusOK, w.Header())
	}
	n, err := w.ResponseWriter.Write(p)
	if n > 0 {
		w.cap.appendOutput(p[:n])
	}
	return n, err
}

func (w *debugResponseWriter) Flush() {
	if !w.cap.hasResponseStatus() {
		w.cap.recordStatus(http.StatusOK, w.Header())
	}
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *debugResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *debugResponseWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return http.NewResponseController(w.ResponseWriter).Hijack()
}

func (w *debugResponseWriter) Push(target string, opts *http.PushOptions) error {
	if p, ok := w.ResponseWriter.(http.Pusher); ok {
		return p.Push(target, opts)
	}
	return http.ErrNotSupported
}

func recordDebugAttempt(c *debugCapture, upstreamID, typ, model string, sent, received time.Time, fr *forwardResult, err error, captured []byte) {
	if c == nil {
		return
	}
	attempt := debugAttempt{
		UpstreamID: upstreamID,
		Model:      model,
		Protocol:   typ,
		SentAt:     sent.UTC(),
		ReceivedAt: received.UTC(),
	}
	if d := received.Sub(sent); d > 0 {
		attempt.DurationMS = d.Milliseconds()
	}
	if err != nil {
		attempt.Error = err.Error()
		attempt.Anomalies = append(attempt.Anomalies, "error: "+err.Error())
	}
	var body []byte
	failed := err != nil
	if fr != nil {
		attempt.Status = fr.status
		attempt.InvalidAnswer = fr.invalidAnswer
		attempt.LocalFailure = fr.localFailure
		attempt.StreamFailed = fr.streamFailed
		attempt.Committed = fr.committed
		if fr.startGuard != nil {
			attempt.StartLatency = float64(fr.startGuard.latency()) / float64(time.Millisecond)
		}
		if fr.localFailure {
			attempt.Anomalies = append(attempt.Anomalies, "local_failure")
		}
		if fr.invalidAnswer {
			attempt.Anomalies = append(attempt.Anomalies, "invalid_answer")
		}
		if fr.streamFailed {
			attempt.Anomalies = append(attempt.Anomalies, "stream_failed")
		}
		if fr.notice != "" {
			attempt.Anomalies = append(attempt.Anomalies, "provider_notice")
		}
		if fr.protocolUnsupported {
			attempt.Anomalies = append(attempt.Anomalies, "protocol_unsupported")
		}
		if fr.visionRejected {
			attempt.Anomalies = append(attempt.Anomalies, "vision_rejected")
		}
		if fr.status >= 300 {
			attempt.Anomalies = append(attempt.Anomalies, fmt.Sprintf("upstream_http_%d", fr.status))
			failed = true
		}
		if fr.invalidAnswer || fr.localFailure || fr.streamFailed {
			failed = true
		}
		if fr.committed && len(captured) > 0 {
			body = captured
		} else {
			body = fr.body
		}
		if fr.status >= 200 && fr.status < 300 && !fr.committed && len(body) > 0 && !fr.invalidAnswer {
			contentType := ""
			if fr.header != nil {
				contentType = fr.header.Get("Content-Type")
			}
			anomalies, _ := analyzeDebugOutput(typ, contentType, fr.status, body)
			attempt.Anomalies = append(attempt.Anomalies, anomalies...)
		}
	}
	if failed && len(body) > 0 {
		attempt.ResponseBody, attempt.BodyTruncated = debugClipBody(body, maxDebugAttemptBody)
	}
	c.addAttempt(attempt)
}

func debugCaptureFrom(ctx context.Context) *debugCapture {
	if ctx == nil {
		return nil
	}
	c, _ := ctx.Value(debugCaptureKey{}).(*debugCapture)
	return c
}

func (c *debugCapture) recordStatus(status int, header http.Header) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.hasStatus {
		return
	}
	c.hasStatus = true
	c.status = status
	c.responseHeaders = header.Clone()
	c.responseStarted = time.Now().UTC()
}

func (c *debugCapture) hasResponseStatus() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.hasStatus
}

func (c *debugCapture) setInput(body []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.input.Reset()
	c.inputBytes = len(body)
	if len(body) > maxDebugCaptureBody {
		c.inputTruncated = true
		body = body[:maxDebugCaptureBody]
	}
	_, _ = c.input.Write(body)
	if c.model == "" {
		var obj struct {
			Model string `json:"model"`
		}
		if json.Unmarshal(body, &obj) == nil && obj.Model != "" {
			c.model = obj.Model
		}
	}
}

func (c *debugCapture) setModel(model string) {
	if c == nil || model == "" {
		return
	}
	c.mu.Lock()
	c.model = model
	c.mu.Unlock()
}

func (c *debugCapture) appendOutput(data []byte) {
	if c == nil || len(data) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.outputBytes += len(data)
	if c.output.Len() < maxDebugCaptureBody {
		room := maxDebugCaptureBody - c.output.Len()
		if len(data) > room {
			data = data[:room]
			c.outputTruncated = true
		}
		_, _ = c.output.Write(data)
	} else {
		c.outputTruncated = true
	}
}

func (c *debugCapture) addError(msg string) {
	if c == nil || msg == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenErrors == nil {
		c.seenErrors = map[string]bool{}
	}
	if !c.seenErrors[msg] {
		c.seenErrors[msg] = true
		c.errors = append(c.errors, msg)
	}
}

func (c *debugCapture) addAnomaly(msg string) {
	if c == nil || msg == "" {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seenAnomalies == nil {
		c.seenAnomalies = map[string]bool{}
	}
	if !c.seenAnomalies[msg] {
		c.seenAnomalies[msg] = true
		c.anomalies = append(c.anomalies, msg)
	}
}

func (c *debugCapture) addAttempt(a debugAttempt) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.attempts = append(c.attempts, a)
	c.mu.Unlock()
	for _, anomaly := range a.Anomalies {
		c.addAnomaly(anomaly)
	}
	if a.Error != "" {
		c.addError(a.Error)
	}
	if a.Status >= 300 || a.InvalidAnswer || a.LocalFailure {
		c.addError(fmt.Sprintf("upstream %s returned HTTP %d", a.UpstreamID, a.Status))
	}
	if a.LocalFailure {
		c.addAnomaly("local_failure")
	}
	if a.InvalidAnswer {
		c.addAnomaly("invalid_answer")
	}
	if a.StreamFailed {
		c.addAnomaly("stream_failed")
		c.addError("response stream failed after it started")
	}
}

func (c *debugCapture) appendProbeAttempt(status int, output []byte) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if len(c.attempts) > 0 {
		c.mu.Unlock()
		return
	}
	sent := c.startedAt
	received := c.responseStarted
	if received.IsZero() {
		received = c.endedAt
	}
	attempt := debugAttempt{
		UpstreamID: c.upstreamID,
		Model:      c.model,
		Protocol:   c.typ,
		Status:     status,
		SentAt:     sent.UTC(),
		ReceivedAt: received.UTC(),
		Error:      c.requestError,
		Anomalies:  append([]string(nil), c.anomalies...),
	}
	if d := received.Sub(sent); d > 0 {
		attempt.DurationMS = d.Milliseconds()
	}
	failed := status >= 300 || c.requestError != "" || len(attempt.Anomalies) > 0
	c.mu.Unlock()
	if failed && len(output) > 0 {
		attempt.ResponseBody, attempt.BodyTruncated = debugClipBody(output, maxDebugAttemptBody)
	}
	c.addAttempt(attempt)
}

func (c *debugCapture) finish(r *http.Request) {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.finished {
		c.mu.Unlock()
		return
	}
	c.finished = true
	c.endedAt = time.Now().UTC()
	ctx := c.ctx
	c.mu.Unlock()

	c.mu.Lock()
	status := c.status
	output := append([]byte(nil), c.output.Bytes()...)
	contentType := ""
	if c.responseHeaders != nil {
		contentType = c.responseHeaders.Get("Content-Type")
	}
	c.mu.Unlock()

	anomalies, stopped := analyzeDebugOutput(c.typ, contentType, status, output)
	// A client that closes after it already received its stream terminator
	// cancels the request context as part of normal shutdown. Only a
	// cancellation that cut an unfinished answer is an anomaly; a completed
	// stream is recorded as a normal response.
	if ctx != nil && ctx.Err() != nil && !stopped {
		anomalies = append(anomalies, "request_cancelled")
	}
	for _, anomaly := range anomalies {
		c.addAnomaly(anomaly)
	}
	if status >= 400 {
		c.addError(fmt.Sprintf("http_status_%d", status))
	}
	if !stopped && status == 0 && len(output) == 0 {
		c.addAnomaly("no_response")
	}
	if c.recordAttempt {
		c.appendProbeAttempt(status, output)
	}

	c.mu.Lock()
	mode := c.p.debugLastMode()
	record := c.buildRecordLocked("error", "")
	needErrors := c.p.DebugErrors && (len(c.errors) > 0 || len(c.anomalies) > 0)
	needLast := mode == "all" || (mode == "auto" && stopped && c.isDialogue())
	c.mu.Unlock()

	if needErrors {
		record.Kind = "error"
		dir := c.p.debugDirectory(debugResponsesFolder)
		name := record.Timestamp.UTC().Format("20060102-150405.000000000") + "-" + c.id + ".json"
		if err := writeDebugRecord(dir, name, record); err != nil {
			log.Printf("[aisense] could not save error debug record: %v", err)
		}
	}
	if needLast {
		record.Kind = "last"
		record.Mode = mode
		dir := c.p.debugDirectory(debugLastFolder)
		name := "last.json"
		if mode == "all" {
			name = record.Timestamp.UTC().Format("20060102-150405.000000000") + "-" + c.id + ".json"
		}
		if err := writeDebugRecord(dir, name, record); err != nil {
			log.Printf("[aisense] could not save last debug record: %v", err)
		}
	}
}

func (c *debugCapture) isDialogue() bool {
	if c == nil {
		return false
	}
	path := strings.ToLower(c.path)
	return strings.HasSuffix(path, "/completions") || strings.HasSuffix(path, "/messages") ||
		strings.HasSuffix(path, "/responses") || strings.Contains(path, "/completions/")

}

func (c *debugCapture) buildRecordLocked(kind, mode string) debugRecord {
	ended := c.endedAt
	if ended.IsZero() {
		ended = time.Now().UTC()
	}
	duration := ended.Sub(c.startedAt)
	if duration < 0 {
		duration = 0
	}
	input := c.input.Bytes()
	output := c.output.Bytes()
	status := c.status
	contentType := ""
	if c.responseHeaders != nil {
		contentType = c.responseHeaders.Get("Content-Type")
	}
	streaming := debugIsStreaming(contentType, output)
	rec := debugRecord{
		Kind:               kind,
		Mode:               mode,
		TraceID:            c.id,
		Origin:             c.origin,
		Operation:          c.operation,
		UpstreamID:         c.upstreamID,
		Timestamp:          ended,
		RequestSentAt:      c.startedAt,
		ResponseReceivedAt: ended,
		DurationMS:         duration.Milliseconds(),
		Protocol:           c.typ,
		Method:             c.method,
		Path:               c.path,
		Model:              c.model,
		Status:             status,
		Streaming:          streaming,
		Input:              string(input),
		InputTruncated:     c.inputTruncated,
		Output:             string(output),
		OutputTruncated:    c.outputTruncated,
		RequestHeaders:     sanitizeDebugHeaders(c.headers),
		ResponseHeaders:    sanitizeDebugHeaders(c.responseHeaders),
		Anomalies:          append([]string(nil), c.anomalies...),
		Errors:             append([]string(nil), c.errors...),
		Attempts:           append([]debugAttempt(nil), c.attempts...),
	}
	sort.Strings(rec.Anomalies)
	sort.Strings(rec.Errors)
	reply := turnReplyFrom(contentType, output, status)
	rec.Reply = &debugReply{
		Text:         reply.text,
		Reasoning:    reply.reasoning,
		Model:        reply.model,
		FinishReason: reply.finish,
		ToolCalls:    append([]turnToolCall(nil), reply.calls...),
		Error:        reply.err,
	}
	rec.Dialogue = debugDialogue(input, reply, status)
	return rec
}

func debugIsStreaming(contentType string, output []byte) bool {
	if strings.Contains(strings.ToLower(contentType), "text/event-stream") {
		return true
	}
	trimmed := bytes.TrimSpace(output)
	return bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:"))
}

func debugDialogue(input []byte, reply turnReply, status int) []any {
	var parts []any
	var obj map[string]any
	if json.Unmarshal(input, &obj) == nil && obj != nil {
		if messages, ok := obj["messages"].([]any); ok {
			parts = append(parts, messages...)
		} else if messages, ok := obj["input"].([]any); ok {
			parts = append(parts, messages...)
		} else if text, ok := obj["input"].(string); ok && strings.TrimSpace(text) != "" {
			parts = append(parts, map[string]any{"role": "user", "content": text})
		}
	}
	assistant := map[string]any{"role": "assistant", "content": reply.text}
	if reply.reasoning != "" {
		assistant["reasoning"] = reply.reasoning
	}
	if reply.finish != "" {
		assistant["finish_reason"] = reply.finish
	}
	if len(reply.calls) > 0 {
		assistant["tool_calls"] = reply.calls
	}
	if reply.err != "" {
		assistant["error"] = reply.err
	}
	if status >= 400 && reply.text == "" && reply.err == "" {
		assistant["content"] = ""
	}
	parts = append(parts, assistant)
	return parts
}

func sanitizeDebugHeaders(header http.Header) map[string][]string {
	if len(header) == 0 {
		return nil
	}
	out := make(map[string][]string, len(header))
	for key, values := range header {
		lower := strings.ToLower(key)
		switch lower {
		case "authorization", "proxy-authorization", "x-api-key", "api-key", "x-goog-api-key", "cookie", "set-cookie":
			out[key] = []string{"[redacted]"}
		default:
			out[key] = append([]string(nil), values...)
		}
	}
	return out
}

func writeDebugRecord(dir, name string, record debugRecord) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	data, err := json.MarshalIndent(record, "", "  ")
	if err != nil {
		return err
	}
	data = append(data, '\n')
	tmp := filepath.Join(dir, "."+name+".tmp-"+newDebugID())
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	dst := filepath.Join(dir, name)
	if err := os.Rename(tmp, dst); err != nil {
		// Windows does not always replace an existing destination atomically.
		_ = os.Remove(dst)
		if err2 := os.Rename(tmp, dst); err2 != nil {
			_ = os.Remove(tmp)
			return err2
		}
	}
	return nil
}

func debugClipBody(data []byte, limit int) (string, bool) {
	if len(data) <= limit {
		return string(data), false
	}
	return string(data[:limit]), true
}

func analyzeDebugOutput(typ, contentType string, status int, output []byte) (anomalies []string, stopped bool) {
	trimmed := bytes.TrimSpace(output)
	streaming := debugIsStreaming(contentType, output)
	if streaming {
		var progress streamProgress
		progress.continuous = true
		if err := progress.feed(output); err != nil {
			anomalies = append(anomalies, "stream_protocol_error: "+err.Error())
		}
		if !progress.complete && !progress.terminal {
			// Accept a final terminal frame even if the sender omitted the last
			// blank-line delimiter.
			_ = progress.feed([]byte("\n\n"))
		}
		if !progress.complete && !progress.terminal {
			anomalies = append(anomalies, "stream_incomplete")
		}
		if streamDebugHasErrorEvent(output) {
			anomalies = append(anomalies, "stream_error")
		}
		reply := streamReply(output)
		if reply.finish == "" {
			if !progress.complete && !progress.terminal {
				// stream_incomplete already explains the missing finish signal.
			} else {
				anomalies = append(anomalies, "missing_finish_reason")
			}
		} else {
			finish := strings.ToLower(reply.finish)
			switch {
			case finish == "length" || finish == "max_tokens" || finish == "max_output_tokens":
				anomalies = append(anomalies, "truncated")
			case finish == "content_filter" || finish == "refusal" || finish == "safety":
				anomalies = append(anomalies, "content_filtered")
			case finish == "incomplete":
				anomalies = append(anomalies, "incomplete_response")
			case finish == "interrupted":
				// The gateway synthesized this terminator after the upstream
				// cut the stream: the client's stream is closed, but the
				// generation was not a normal stop.
				anomalies = append(anomalies, "stream_interrupted")
			}
		}
		if strings.TrimSpace(reply.text) == "" && strings.TrimSpace(reply.reasoning) == "" && len(reply.calls) == 0 {
			anomalies = append(anomalies, "empty_content")
		}
		stopped = status >= 200 && status < 300 && (progress.complete || progress.terminal) && !strings.EqualFold(reply.finish, "interrupted")
		return anomalies, stopped
	}

	if len(trimmed) == 0 {
		anomalies = append(anomalies, "empty_output")
		return anomalies, false
	}
	if !json.Valid(trimmed) {
		anomalies = append(anomalies, "invalid_json")
		return anomalies, false
	}
	var obj map[string]any
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		anomalies = append(anomalies, "invalid_json_object")
		return anomalies, false
	}
	if hasLogicalErrorEnvelope(trimmed) {
		anomalies = append(anomalies, "error_envelope")
	}
	reply := jsonReply(trimmed)
	success := status >= 200 && status < 300
	if success {
		if _, hasChoices := obj["choices"]; hasChoices {
			choices := asSlice(obj["choices"])
			if len(choices) == 0 {
				anomalies = append(anomalies, "empty_choices")
			} else {
				if reply.finish == "" {
					anomalies = append(anomalies, "missing_finish_reason")
				}
				if strings.TrimSpace(reply.text) == "" && strings.TrimSpace(reply.reasoning) == "" && len(reply.calls) == 0 {
					anomalies = append(anomalies, "empty_content")
				}
			}
		} else if kind, _ := obj["type"].(string); kind == "message" {
			if reply.finish == "" {
				anomalies = append(anomalies, "missing_stop_reason")
			}
			if strings.TrimSpace(reply.text) == "" && strings.TrimSpace(reply.reasoning) == "" && len(reply.calls) == 0 {
				anomalies = append(anomalies, "empty_content")
			}
		} else if _, hasOutput := obj["output"]; hasOutput {
			responseStatus := strings.ToLower(stringOf(obj["status"]))
			if responseStatus != "" && responseStatus != "completed" {
				anomalies = append(anomalies, "incomplete_response: "+responseStatus)
			}
			if strings.TrimSpace(reply.text) == "" && strings.TrimSpace(reply.reasoning) == "" && len(reply.calls) == 0 {
				anomalies = append(anomalies, "empty_content")
			}
		}
		if reply.finish != "" {
			finish := strings.ToLower(reply.finish)
			switch {
			case finish == "length" || finish == "max_tokens" || finish == "max_output_tokens":
				anomalies = append(anomalies, "truncated")
			case finish == "content_filter" || finish == "refusal" || finish == "safety":
				anomalies = append(anomalies, "content_filtered")
			}
		}
	}
	stopped = success
	return anomalies, stopped
}

func streamDebugHasErrorEvent(data []byte) bool {
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "event:") {
			event := strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "event:")))
			if event == "error" {
				return true
			}
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if payload == "" || payload == "[DONE]" {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if ev["error"] != nil || strings.EqualFold(stringOf(ev["type"]), "error") || strings.EqualFold(stringOf(ev["type"]), "response.failed") {
			return true
		}
	}
	return false
}
