package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"aisense/internal/config"
)

// A provider can cut a live stream before its terminal frame: the socket
// closes, a read times out, an error event arrives mid-answer. When that
// happens after the client already received model output, the gateway
// resumes the same answer instead of leaving a half-finished reply:
//
//  1. Continuation on the same upstream: the request is re-sent with an
//     assistant turn carrying the partial answer already received and a
//     "continue from the exact point" instruction. The continuation streams
//     through bufio, so only the opening repetition is held back: complete
//     SSE frames are compared against the text the client already has and
//     dropped while they repeat it. The moment a frame carries new text the
//     whole frame is written and the stream continues live.
//  2. If the continuation fails or produces nothing new, the locally
//     synthesized terminal frame (finish frame + [DONE] / message_stop /
//     response.completed) closes the client's stream cleanly. This is the
//     last resort, never a silent truncation.
//
// Everything is protocol-specific: OpenAI chat chunks, Anthropic events, or
// Responses events.

const maxCaptureBytes = 4 << 20 // bounded copy of what the client received, for resume

// errStreamBroken marks a cut after the answer was committed to the client.
// The response was either resumed or closed cleanly by the resume path, so
// the caller must treat it as a committed result and never retry upstream.
var errStreamBroken = errors.New("upstream stream broke after the answer started")

const (
	wireProtocolOpenAI    = "openai"
	wireProtocolAnthropic = "anthropic"
	wireProtocolResponses = "responses"
)

// streamCaptureWriter tees the client's stream bytes into a bounded buffer so
// a broken upstream connection can be resumed from what the client actually
// received, not from what the proxy intended to send.
type streamCaptureWriter struct {
	http.ResponseWriter
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (w *streamCaptureWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	room := w.max - w.buf.Len()
	if room > 0 {
		if len(p) < room {
			w.buf.Write(p)
		} else {
			w.buf.Write(p[:room])
		}
	}
	w.mu.Unlock()
	return w.ResponseWriter.Write(p)
}

func (w *streamCaptureWriter) WriteHeader(code int) { w.ResponseWriter.WriteHeader(code) }

func (w *streamCaptureWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func (w *streamCaptureWriter) captured() []byte {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]byte(nil), w.buf.Bytes()...)
}

func (w *streamCaptureWriter) reset() {
	w.mu.Lock()
	w.buf.Reset()
	w.mu.Unlock()
}

// streamCaptureOf finds the capture writer inside any ResponseWriter
// wrappers installed along the request path.
func streamCaptureOf(w http.ResponseWriter) *streamCaptureWriter {
	for w != nil {
		if c, ok := w.(*streamCaptureWriter); ok {
			return c
		}
		u, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return nil
		}
		w = u.Unwrap()
	}
	return nil
}

// streamResumeState is carried in the request context while a streaming
// model is served. One resume per request; a continuation never resumes again.
type streamResumeState struct {
	used bool
}

type streamResumeKey struct{}

func withStreamResume(r *http.Request) (*http.Request, *streamResumeState) {
	state := &streamResumeState{}
	return r.WithContext(context.WithValue(r.Context(), streamResumeKey{}, state)), state
}

func blockStreamResume(ctx context.Context) context.Context {
	return context.WithValue(ctx, streamResumeKey{}, (*streamResumeState)(nil))
}

// streamResumeAllowed reports whether this request still has a resume budget.
func streamResumeAllowed(ctx context.Context) bool {
	if state, ok := ctx.Value(streamResumeKey{}).(*streamResumeState); ok {
		return state != nil && !state.used
	}
	return false
}

func consumeStreamResume(ctx context.Context) {
	if state, ok := ctx.Value(streamResumeKey{}).(*streamResumeState); ok && state != nil {
		state.used = true
	}
}

// wireProtocolOf detects which SSE protocol the client already received on
// the wire from its first bytes.
func wireProtocolOf(wire []byte) string {
	s := string(wire)
	switch {
	case strings.Contains(s, `"type":"message_start"`) || strings.Contains(s, `"type": "message_start"`):
		return wireProtocolAnthropic
	case strings.Contains(s, `"response.completed"`) || strings.Contains(s, `"response.output_text.delta"`) || strings.Contains(s, `"response.created"`):
		return wireProtocolResponses
	}
	return wireProtocolOpenAI
}

// wireProtocolFromFormat maps a protocol.Format value to a wire protocol.
func wireProtocolFromFormat(format string) string {
	if format == wireProtocolAnthropic {
		return wireProtocolAnthropic
	}
	return wireProtocolOpenAI
}

// streamTerminalReport classifies the last complete SSE frames: whether the
// protocol terminator arrived and what finish reason the final delta carried.
type streamTerminalReport struct {
	complete bool
	finish   string
}

func streamTerminalReportOf(wire []byte) streamTerminalReport {
	var report streamTerminalReport
	for _, line := range strings.Split(string(wire), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		if payload == "" || strings.HasPrefix(payload, "[") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if choices, ok := ev["choices"].([]any); ok {
			for _, c := range choices {
				if finish := stringOf(asMap(c)["finish_reason"]); finish != "" {
					report.finish = finish
				}
			}
		}
		switch stringOf(ev["type"]) {
		case "message_stop", "response.completed", "response.failed", "response.incomplete":
			report.complete = true
		}
	}
	if bytes.Contains(wire, []byte("data: [DONE]")) {
		report.complete = true
	}
	return report
}

// interruptedFinish is the finish reason carried by a synthesized terminal
// frame. It tells clients the stream was closed by the gateway after an
// upstream cut, not by a natural stop; SDKs pass unknown reasons through.
const interruptedFinish = "interrupted"

// streamTerminalFrame builds the terminal frames the client expects for its
// wire protocol, given the final finish reason (or a default).
func streamTerminalFrame(wire []byte, finish string) []byte {
	if finish == "" {
		finish = interruptedFinish
	}
	switch wireProtocolOf(wire) {
	case wireProtocolAnthropic:
		delta, _ := json.Marshal(map[string]any{"type": "message_delta", "delta": map[string]any{"stop_reason": anthropicStopReason(finish), "stop_sequence": nil}})
		stopEv, _ := json.Marshal(map[string]any{"type": "message_stop"})
		out := append([]byte("event: message_delta\ndata: "), delta...)
		out = append(out, []byte("\n\nevent: message_stop\ndata: ")...)
		return append(out, append(stopEv, '\n', '\n')...)
	case wireProtocolResponses:
		ev, _ := json.Marshal(map[string]any{"type": "response.completed", "response": map[string]any{"status": "completed", "output": []any{}}})
		return append(append([]byte("event: response.completed\ndata: "), ev...), '\n', '\n')
	default:
		delta, _ := json.Marshal(map[string]any{"choices": []any{map[string]any{"index": 0, "delta": map[string]any{}, "finish_reason": finish}}})
		out := append([]byte("data: "), delta...)
		return append(out, []byte("\n\ndata: [DONE]\n\n")...)
	}
}

func anthropicStopReason(finish string) string {
	switch strings.ToLower(finish) {
	case "tool_calls", "function_call":
		return "tool_use"
	case "length", "max_tokens":
		return "max_tokens"
	case "content_filter", "refusal", "safety":
		return "refusal"
	case "incomplete":
		return "max_tokens"
	}
	return "end_turn"
}

// resumePrefixOverlap returns the length of the longest prefix of next that
// repeats the tail of existing (one char, one word, one sentence).
func resumePrefixOverlap(existing, next []byte) int {
	if len(existing) == 0 || len(next) == 0 {
		return 0
	}
	limit := min(len(existing), len(next))
	for n := limit; n > 0; n-- {
		if bytes.Equal(existing[len(existing)-n:], next[:n]) {
			return n
		}
	}
	return 0
}

const continuationPrompt = "Continue the previous assistant reply from the exact point where it stopped. " +
	"The client already received the partial text above. Do not repeat it, do not add a preamble or a new role. " +
	"Emit only the new text that completes the original answer, keeping the same language and format."

// appendContinuationTurn appends the partial assistant answer and the resume
// instruction to the client's request body, preserving every other field.
// OpenAI chat and Anthropic messages share the "messages" array; the Responses
// API carries its conversation in "input" instead.
func appendContinuationTurn(body, partialText []byte) ([]byte, error) {
	if len(partialText) == 0 {
		return nil, fmt.Errorf("no partial text to resume from")
	}
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return nil, fmt.Errorf("resume needs a JSON object body")
	}
	if raw, ok := doc["messages"]; ok {
		var messages []json.RawMessage
		if json.Unmarshal(raw, &messages) != nil {
			return nil, fmt.Errorf("resume needs a messages array")
		}
		assistant, _ := json.Marshal(map[string]any{"role": "assistant", "content": string(partialText)})
		cont, _ := json.Marshal(map[string]any{"role": "user", "content": continuationPrompt})
		messages = append(messages, assistant, cont)
		joined, err := json.Marshal(messages)
		if err != nil {
			return nil, err
		}
		doc["messages"] = joined
		return json.Marshal(doc)
	}
	if raw, ok := doc["input"]; ok {
		var items []json.RawMessage
		// A plain string input becomes one user message item.
		var plain string
		if json.Unmarshal(raw, &plain) == nil {
			item, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": plain}}})
			items = append(items, item)
		} else if json.Unmarshal(raw, &items) != nil {
			return nil, fmt.Errorf("resume needs an input array")
		}
		assistant, _ := json.Marshal(map[string]any{"type": "message", "role": "assistant", "content": []any{map[string]any{"type": "output_text", "text": string(partialText)}}})
		cont, _ := json.Marshal(map[string]any{"type": "message", "role": "user", "content": []any{map[string]any{"type": "input_text", "text": continuationPrompt}}})
		items = append(items, assistant, cont)
		joined, err := json.Marshal(items)
		if err != nil {
			return nil, err
		}
		doc["input"] = joined
		return json.Marshal(doc)
	}
	return nil, fmt.Errorf("resume needs messages or input")
}

// resumeRequest re-sends the same model request with the partial answer
// appended and returns the continuation's response body stream. It preserves
// the upstream credential (trying alternate keys on the same upstream and then
// fallback upstreams serving the same model if needed) so swap-auth upstreams
// actually authenticate on resume.
func (p *Proxy) resumeRequest(ctx context.Context, up *config.Upstream, typ, prefix string, r *http.Request, body []byte, wire []byte, upstreamProtocol, upstreamKey string) (io.ReadCloser, bool) {
	if !wireProtocolMatchesFormat(wire, upstreamProtocol) {
		return nil, false
	}
	rep := streamReply(wire)
	partial := rep.text
	if strings.TrimSpace(partial) == "" {
		partial = rep.reasoning
	}
	resumed := body
	if strings.TrimSpace(partial) != "" {
		var err error
		resumed, err = appendContinuationTurn(body, []byte(partial))
		if err != nil {
			return nil, false
		}
	}
	cfg := p.Cfg.Get()
	if delay := time.Duration(cfg.Routing.StreamResumeDelayMS) * time.Millisecond; delay > 0 {
		timer := time.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, false
		case <-timer.C:
		}
	}

	model := modelFromBody(body)
	tryTarget := func(target *config.Upstream, key string) (io.ReadCloser, bool) {
		if target == nil {
			return nil, false
		}
		u := upstreamURL(target.BaseURL, prefix, r.URL.Path)
		if r.URL.RawQuery != "" {
			u += "?" + r.URL.RawQuery
		}
		req, err := p.buildUpstreamRequest(target, typ, r.Clone(blockStreamResume(ctx)), resumed, u, key, nil)
		if err != nil {
			return nil, false
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept-Encoding", "identity")
		resp, err := p.doWithResponseStartTimeout(req, target.UseProxy)
		if err != nil || resp == nil {
			return nil, false
		}
		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			resp.Body.Close()
			return nil, false
		}
		return resp.Body, true
	}

	// 1. Try the original upstream with its current key first, then any other
	// ready keys on the same upstream (e.g. if the first key hit 429).
	triedKeys := make(map[string]bool)
	if authMode(up) != "swap" {
		if rc, ok := tryTarget(up, ""); ok {
			return rc, true
		}
	} else {
		if upstreamKey != "" {
			triedKeys[upstreamKey] = true
			if rc, ok := tryTarget(up, upstreamKey); ok {
				return rc, true
			}
		}
		for _, k := range p.upstreamKeyOrder(up, model) {
			if triedKeys[k] {
				continue
			}
			triedKeys[k] = true
			if rc, ok := tryTarget(up, k); ok {
				return rc, true
			}
		}
	}

	// 2. If the original upstream cannot resume (e.g. outage or rate limit),
	// try other enabled upstreams that serve the same model.
	if model != "" {
		for _, cand := range cfg.Upstreams {
			if cand == nil || !cand.Enabled || (up != nil && cand.ID == up.ID) {
				continue
			}
			if !cand.ModelVisible(model) {
				continue
			}
			if authMode(cand) != "swap" {
				if rc, ok := tryTarget(cand, ""); ok {
					return rc, true
				}
				continue
			}
			for _, k := range p.upstreamKeyOrder(cand, model) {
				if rc, ok := tryTarget(cand, k); ok {
					return rc, true
				}
			}
		}
	}
	return nil, false
}

// wireProtocolMatchesFormat reports whether the client's captured wire and
// the upstream stream format can safely share one terminal frame.
func wireProtocolMatchesFormat(wire []byte, upstreamProtocol string) bool {
	switch wireProtocolOf(wire) {
	case wireProtocolAnthropic:
		return upstreamProtocol == wireProtocolAnthropic
	case wireProtocolResponses:
		return upstreamProtocol == wireProtocolResponses
	case wireProtocolOpenAI:
		return upstreamProtocol == wireProtocolOpenAI
	}
	return false
}

// streamWireConsistent is the proto of the captured wire against the upstream
// format: the same check resumeRequest uses.
func streamWireConsistent(wire []byte, upstreamProtocol string) bool {
	return wireProtocolMatchesFormat(wire, upstreamProtocol)
}

// resumeStream writes the continuation of a broken stream to w. It returns
// the number of new bytes written and whether any new output appeared. When
// nothing new was produced the caller writes its terminal frame (last resort).
//
// The continuation may repeat the end of what the client already has, in
// whole words, sentences or just a delimiter. Text frames are checked against
// the delivered tail; frames whose text only repeats it are dropped. Non-text
// frames (role, finish, done) pass through, because a finish frame at the end
// of a duplicate continuation is still the terminator the client needs. A
// frame carrying new text ends the comparison and the rest streams live.
// requestExplicitSmallMaxTokens reports whether the client explicitly capped
// output to <= 512 tokens, in which case finish_reason="length" is expected
// and must not trigger automatic continuation.
func requestExplicitSmallMaxTokens(body []byte) bool {
	var doc map[string]json.RawMessage
	if json.Unmarshal(body, &doc) != nil {
		return false
	}
	for _, field := range []string{"max_tokens", "max_completion_tokens", "max_output_tokens"} {
		if raw, ok := doc[field]; ok {
			var n int
			if json.Unmarshal(raw, &n) == nil && n > 0 && n <= 512 {
				return true
			}
		}
	}
	return false
}

// frameIsLengthFinish reports whether an SSE frame ends the stream prematurely
// due to a provider output-token cap (finish_reason="length" or stop_reason="max_tokens").
func frameIsLengthFinish(frame []byte) bool {
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		if payload == "" || payload[0] != '{' {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if choices, ok := ev["choices"].([]any); ok {
			for _, c := range choices {
				cm := asMap(c)
				if strings.EqualFold(stringOf(cm["finish_reason"]), "length") {
					return true
				}
			}
		}
		if stringOf(ev["type"]) == "message_delta" {
			if strings.EqualFold(stringOf(asMap(ev["delta"])["stop_reason"]), "max_tokens") {
				return true
			}
		}
	}
	return false
}

// stripLengthFinishFromFrame clears finish_reason="length" from a frame that
// also carries text content so its text can be emitted before resuming.
// Returns (nil, false) if the frame carries no text content (and can be dropped).
func stripLengthFinishFromFrame(frame []byte) ([]byte, bool) {
	text, hasText := frameContinuationText(frame)
	if !hasText || text == "" {
		return nil, false
	}
	prefix, payload := splitSSEFrame(frame)
	if payload == "" {
		return nil, false
	}
	var ev map[string]any
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return nil, false
	}
	if choices, ok := ev["choices"].([]any); ok {
		for _, c := range choices {
			if cm := asMap(c); cm != nil && strings.EqualFold(stringOf(cm["finish_reason"]), "length") {
				cm["finish_reason"] = nil
			}
		}
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, false
	}
	out := append(append([]byte(nil), prefix...), data...)
	out = append(out, '\n', '\n')
	return out, true
}

func resumeStream(w http.ResponseWriter, f http.Flusher, partial []byte, next io.Reader, continueOnLength bool) (int, bool) {
	reader := newSSEFrameReader(next)
	repeated := append([]byte(nil), partial...)
	emitted, newOutput, complete, truncatedLength := 0, false, false, false
	for {
		frame, err := reader.next()
		if len(frame) > 0 {
			if frameIsStreamError(frame) {
				// The continuation itself failed. Never forward its error
				// event to a client that already has a partial answer; stop
				// and let the caller close the stream cleanly.
				return emitted, complete
			}
			if continueOnLength && frameIsLengthFinish(frame) {
				truncatedLength = true
				if stripped, ok := stripLengthFinishFromFrame(frame); ok {
					frame = stripped
				} else {
					if err != nil {
						return emitted, false
					}
					continue
				}
			}
			if truncatedLength && streamTerminalReportOf(frame).complete {
				// Suppress [DONE] / message_stop after a length truncation so
				// the outer resume loop can request another continuation.
				return emitted, false
			}
			if streamTerminalReportOf(frame).complete {
				complete = true
			}
			drop := false
			if !newOutput {
				text, textFrame := frameContinuationText(frame)
				if textFrame && strings.TrimSpace(text) != "" {
					overlap := resumePrefixOverlap(repeated, []byte(text))
					repeated = append(repeated, text[overlap:]...)
					switch {
					case overlap == len(text):
						drop = true // entirely repeated
					case overlap > 0:
						// Partially repeated: rewrite the frame to carry only
						// the new suffix, so nothing already delivered is
						// sent twice.
						if rewritten, ok := trimFrameContinuationText(frame, overlap); ok {
							frame = rewritten
						}
						newOutput = true
					default:
						newOutput = true
					}
				}
			}
			if !drop {
				if _, werr := w.Write(frame); werr != nil {
					return emitted, complete
				}
				emitted += len(frame)
				f.Flush()
			}
		}
		if err != nil {
			return emitted, complete
		}
	}
}

// frameIsStreamError reports whether an SSE frame is an in-stream error
// event ({"error":...} or "type":"error" or an event: error line).
func frameIsStreamError(frame []byte) bool {
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "event:") {
			if strings.EqualFold(strings.TrimSpace(strings.TrimPrefix(line, "event:")), "error") {
				return true
			}
			continue
		}
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		payload := strings.TrimSpace(strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		if payload == "" || payload[0] != '{' {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(payload), &ev) != nil {
			continue
		}
		if ev["error"] != nil || strings.EqualFold(stringOf(ev["type"]), "error") {
			return true
		}
	}
	return false
}

// trimFrameContinuationText rewrites one text-bearing SSE frame so its text
// loses the first skip bytes (which repeat what the client already has).
// The frame's framing (event: line, data: prefix, trailing blank line) is
// preserved; only the JSON payload's text field changes. It reports false
// when the frame is not a text delta this function can rewrite.
func trimFrameContinuationText(frame []byte, skip int) ([]byte, bool) {
	text, ok := frameContinuationText(frame)
	if !ok || skip <= 0 || skip > len(text) {
		return nil, false
	}
	rest := text[skip:]
	// Never cut inside a UTF-8 rune.
	for len(rest) > 0 && rest[0]&0xC0 == 0x80 {
		rest = rest[1:]
	}
	if rest == "" {
		return nil, false
	}
	// Preserve the frame's event: line if any, and the data: prefix.
	prefix, payload := splitSSEFrame(frame)
	if payload == "" {
		return nil, false
	}
	var ev map[string]any
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return nil, false
	}
	// Replace the leading text (the repeated part) with only the new suffix.
	trimField := func(s string, n int) (string, int) {
		if s == "" || n <= 0 {
			return s, n
		}
		if n >= len(s) {
			return "", n - len(s)
		}
		r := s[n:]
		for len(r) > 0 && r[0]&0xC0 == 0x80 {
			r = r[1:]
		}
		return r, 0
	}
	rem := skip
	switch {
	case ev["choices"] != nil:
		choices, _ := ev["choices"].([]any)
		for _, c := range choices {
			delta := asMap(asMap(c)["delta"])
			if delta == nil {
				continue
			}
			if s := stringOf(delta["content"]); s != "" && rem > 0 {
				var trimmed string
				trimmed, rem = trimField(s, rem)
				delta["content"] = trimmed
			}
			if s := stringOf(delta["reasoning_content"]); s != "" && rem > 0 {
				var trimmed string
				trimmed, rem = trimField(s, rem)
				delta["reasoning_content"] = trimmed
			}
		}
	case stringOf(ev["type"]) == "content_block_delta":
		delta := asMap(ev["delta"])
		if delta != nil {
			if s := stringOf(delta["text"]); s != "" && rem > 0 {
				var trimmed string
				trimmed, rem = trimField(s, rem)
				delta["text"] = trimmed
			}
			if s := stringOf(delta["thinking"]); s != "" && rem > 0 {
				var trimmed string
				trimmed, rem = trimField(s, rem)
				delta["thinking"] = trimmed
			}
		}
	case strings.HasPrefix(stringOf(ev["type"]), "response."):
		ev["delta"] = rest
	default:
		return nil, false
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return nil, false
	}
	out := append(append([]byte(nil), prefix...), data...)
	out = append(out, '\n', '\n')
	return out, true
}

// splitSSEFrame returns the event: preamble (if any) and the joined data:
// payload of an SSE frame.
func splitSSEFrame(frame []byte) (prefix, payload string) {
	var pre, data []string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		switch {
		case strings.HasPrefix(line, "event:"):
			pre = append(pre, line+"\n")
		case strings.HasPrefix(line, "data:"):
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	preText := ""
	if len(pre) > 0 {
		preText = strings.Join(pre, "") + "data: "
	} else {
		preText = "data: "
	}
	return preText, strings.Join(data, "\n")
}

// frameContinuationText extracts the model text carried by one SSE frame.
// newText is true when the frame is a text-bearing delta frame of the
// protocol; non-text frames return ("", false).
func frameContinuationText(frame []byte) (string, bool) {
	var data []string
	for _, line := range strings.Split(string(frame), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if strings.HasPrefix(line, "data:") {
			data = append(data, strings.TrimPrefix(strings.TrimPrefix(line, "data:"), " "))
		}
	}
	payload := strings.TrimSpace(strings.Join(data, "\n"))
	if payload == "" || payload == "[DONE]" || strings.HasPrefix(payload, "[") {
		return "", false
	}
	var ev map[string]any
	if json.Unmarshal([]byte(payload), &ev) != nil {
		return "", false
	}
	if choices, ok := ev["choices"].([]any); ok {
		var text strings.Builder
		for _, c := range choices {
			delta := asMap(asMap(c)["delta"])
			text.WriteString(stringOf(delta["content"]))
			text.WriteString(stringOf(delta["reasoning_content"]))
			text.WriteString(stringOf(delta["reasoning"]))
		}
		return text.String(), text.Len() > 0
	}
	switch stringOf(ev["type"]) {
	case "content_block_delta":
		delta := asMap(ev["delta"])
		t := stringOf(delta["text"]) + stringOf(delta["thinking"])
		return t, t != ""
	case "response.output_text.delta", "response.reasoning_text.delta", "response.reasoning_summary_text.delta":
		t := stringOf(ev["delta"])
		return t, t != ""
	case "content_block_start":
		block := asMap(ev["content_block"])
		t := stringOf(block["text"]) + stringOf(block["thinking"])
		return t, t != ""
	}
	return "", false
}

// resumeOrTerminate resumes a stream that broke after the client received
// output, looping up to routing.stream_resume_attempts times until the
// response reaches a complete protocol terminator (handling repeated cuts,
// rate limits, or mid-stream error events). Only if all resume attempts fail
// does it fall back to sending a synthesized terminal frame.
func (p *Proxy) resumeOrTerminate(w http.ResponseWriter, fl http.Flusher, ctx context.Context, up *config.Upstream, typ, prefix string, r *http.Request, body []byte, wire []byte, upstreamProtocol, upstreamKey string) bool {
	if fl == nil {
		return false
	}
	if len(bytes.TrimSpace(wire)) == 0 {
		return false
	}
	report := streamTerminalReportOf(wire)
	if report.complete {
		return false // the client already received its terminator
	}
	finish := report.finish
	maxAttempts := p.Cfg.Get().Routing.StreamResumeAttempts
	if maxAttempts < 0 {
		maxAttempts = 0
	}
	capturedWriter := streamCaptureOf(w)
	totalEmitted := 0
	completed := false

	// 1) Keep resuming until the model emits a complete terminal frame or
	// the configured resume attempt budget is exhausted.
	if maxAttempts > 0 && streamResumeAllowed(ctx) && wireProtocolMatchesFormat(wire, upstreamProtocol) {
		consumeStreamResume(ctx)
		currentWire := wire
		for attempt := 0; attempt < maxAttempts; attempt++ {
			if ctx.Err() != nil {
				return false
			}
			if capturedWriter != nil {
				if latest := capturedWriter.captured(); len(latest) > 0 {
					currentWire = latest
				}
			}
			if curReport := streamTerminalReportOf(currentWire); curReport.complete {
				completed = true
				break
			} else if curReport.finish != "" {
				finish = curReport.finish
			}
			next, ok := p.resumeRequest(ctx, up, typ, prefix, r, body, currentWire, upstreamProtocol, upstreamKey)
			if !ok {
				continue
			}
			rep := streamReply(currentWire)
			partial := []byte(rep.text)
			if len(partial) == 0 {
				partial = []byte(rep.reasoning)
			}
			emitted, emittedComplete := resumeStream(w, fl, partial, next, !requestExplicitSmallMaxTokens(body))
			next.Close()
			totalEmitted += emitted
			if emittedComplete {
				completed = true
				break
			}
		}
		if completed {
			return true
		}
		if totalEmitted > 0 {
			sendStreamTerminal(w, fl, wire, finish)
			return true
		}
	}
	// 2) Last resort: close the stream cleanly with a terminal frame for the
	// client's protocol.
	return sendStreamTerminal(w, fl, wire, finish)
}

func sendStreamTerminal(w http.ResponseWriter, fl http.Flusher, wire []byte, finish string) bool {
	if finish == "" {
		finish = interruptedFinish
	}
	if _, err := w.Write(streamTerminalFrame(wire, finish)); err != nil {
		return false
	}
	fl.Flush()
	return true
}

// sseFrameReader reads complete SSE frames (terminated by a blank line) from
// a stream without loading the whole body into memory. A final frame without
// a trailing blank line is returned at EOF.
type sseFrameReader struct {
	r   io.Reader
	buf []byte
	pos int
	eof bool
}

func newSSEFrameReader(r io.Reader) *sseFrameReader {
	return &sseFrameReader{r: r}
}

func (s *sseFrameReader) next() ([]byte, error) {
	for {
		if i := bytes.Index(s.buf, []byte("\n\n")); i >= 0 {
			frame := append([]byte(nil), s.buf[:i+2]...)
			s.buf = s.buf[i+2:]
			return frame, nil
		}
		if i := bytes.Index(s.buf, []byte("\r\n\r\n")); i >= 0 {
			frame := append([]byte(nil), s.buf[:i+4]...)
			s.buf = s.buf[i+4:]
			return frame, nil
		}
		if s.eof {
			if len(s.buf) > 0 {
				frame := s.buf
				s.buf = nil
				return frame, io.EOF
			}
			return nil, io.EOF
		}
		chunk := make([]byte, 32<<10)
		n, err := s.r.Read(chunk)
		if n > 0 {
			s.buf = append(s.buf, chunk[:n]...)
		}
		if err != nil {
			s.eof = true
			if len(s.buf) == 0 {
				return nil, err
			}
			// Return what is buffered on the next loop turn.
			if n > 0 {
				continue
			}
		}
	}
}
