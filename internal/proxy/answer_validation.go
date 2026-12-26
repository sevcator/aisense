package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strings"
	"unicode"

	"aisense/internal/protocol"
)

// An HTML frontend or login page is not a model answer.
// Validate the body, not its advertised Content-Type: real JSON responses are
// occasionally mislabeled text/plain, and HTML pages can be labeled JSON.
func invalidSuccessfulAnswer(fr *forwardResult, typ string) *forwardResult {
	if fr == nil || fr.committed || fr.status < 200 || fr.status >= 300 {
		return nil
	}
	trimmed := bytes.TrimSpace(fr.body)
	head := bytes.ToLower(trimmed[:min(len(trimmed), 1024)])
	html := bytes.HasPrefix(head, []byte("<!doctype")) || bytes.HasPrefix(head, []byte("<html")) ||
		strings.Contains(strings.ToLower(fr.header.Get("Content-Type")), "text/html") && !json.Valid(trimmed)
	if html {
		return invalidAnswerResult(fr.header, "upstream returned an HTML page instead of an API answer", typ)
	}
	if reason := invalidCompletionAnswer(fr.header.Get("Content-Type"), fr.body); reason != "" {
		return invalidAnswerResult(fr.header, reason, typ)
	}
	return nil
}

// invalidAnswerResult turns an unusable HTTP 200 body into a retryable gateway
// error so routing can fail over to another upstream instead of forwarding the
// text as if a model had produced it.
func invalidAnswerResult(header http.Header, reason, typ string) *forwardResult {
	evidence, _ := json.Marshal(map[string]any{"error": map[string]any{"type": "invalid_upstream_response", "message": reason}})
	return &forwardResult{
		invalidAnswer:    true,
		status:           http.StatusBadGateway,
		header:           http.Header{"Content-Type": []string{"application/json"}},
		body:             protocol.Error(evidence, typ),
		upstreamEvidence: &upstreamEvidence{Status: http.StatusBadGateway, Body: evidence, Header: header.Clone()},
	}
}

// Some upstreams relay another gateway's failure as an HTTP 200 assistant
// message, e.g. "三方请求失败: 401 {...\"type\":\"auth_error\"...}". That is an
// upstream error, not a model answer, so it must trigger normal failover.
var disguisedAnswerError = regexp.MustCompile(`(?is)^\s*(?:三方请求失败|请求失败|上游请求失败|third[- ]party request failed|upstream (?:request )?(?:failed|error))\s*[:：]?\s*(?:4\d\d|5\d\d)?\b.*$`)

func trimInvisibleSpace(s string) string {
	return strings.TrimFunc(s, func(r rune) bool {
		return unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r)
	})
}

func disguisedUpstreamError(text string) bool {
	t := trimInvisibleSpace(text)
	if t == "" || len(t) > 4096 {
		return false
	}
	lower := strings.ToLower(t)
	if strings.Contains(lower, "gitcode auth: token rejected") || strings.Contains(lower, "authentication error, gitcode auth") {
		if strings.HasPrefix(lower, "三方请求失败") || strings.HasPrefix(lower, "请求失败") ||
			strings.HasPrefix(lower, "上游请求失败") || strings.HasPrefix(lower, `{"error"`) ||
			strings.HasPrefix(lower, "authentication error,") || strings.HasPrefix(lower, `"error"`) {
			return true
		}
	}
	if !disguisedAnswerError.MatchString(t) {
		return false
	}
	return strings.Contains(lower, `"error"`) || strings.Contains(lower, "auth_error")
}

// looksLikeDisguisedErrorPrefix keeps the stream opening held while the first
// chunks still spell an upstream error. A relay may spread the message across
// several SSE frames or pause after the role frame; committing after the short
// hold window would otherwise leak the rest of the error to the client.
func looksLikeDisguisedErrorPrefix(text string) bool {
	t := strings.ToLower(trimInvisibleSpace(text))
	if t == "" || len([]rune(t)) > 512 || disguisedUpstreamError(t) {
		return false
	}
	for _, phrase := range []string{
		"三方请求失败", "请求失败", "上游请求失败",
		"third-party request failed", "third party request failed",
		"upstream request failed", "upstream request error",
		"upstream error", "upstream failed",
	} {
		// Either the held text already starts with a known error phrase, or
		// it is still only the first few characters of one ("三方请求").
		if strings.HasPrefix(t, phrase) || strings.HasPrefix(phrase, t) {
			return true
		}
	}
	return false
}

func invalidStreamOpening(reply turnReply) bool {
	if len(reply.calls) > 0 {
		return false
	}
	if disguisedUpstreamError(reply.text) {
		return true
	}
	return reply.text != "" && visibleRuneCount(reply.text) == 0 && visibleRuneCount(reply.reasoning) == 0
}

// visibleRuneCount ignores whitespace and invisible formatting characters
// (zero-width spaces/joiners, bidi marks, BOM). An upstream that answers with
// only U+200B has not answered at all; streaming that to a chat client can make
// delivery fail because the rendered message is empty.
func visibleRuneCount(s string) int {
	n := 0
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Cc, r) {
			continue
		}
		n++
	}
	return n
}

// completionReply parses only bodies that actually look like a completion
// answer: a JSON chat/message payload or completion-style SSE. Other successful
// JSON responses (model lists, embeddings, metadata) are left alone.
func completionReply(contentType string, raw []byte) (turnReply, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return turnReply{}, false
	}
	ct := strings.ToLower(contentType)
	if strings.Contains(ct, "event-stream") || bytes.HasPrefix(trimmed, []byte("data:")) || bytes.HasPrefix(trimmed, []byte("event:")) {
		if !streamLooksLikeCompletion(trimmed) {
			return turnReply{}, false
		}
		return streamReply(trimmed), true
	}
	var obj map[string]json.RawMessage
	if json.Unmarshal(trimmed, &obj) != nil || obj == nil {
		return turnReply{}, false
	}
	_, hasChoices := obj["choices"]
	_, hasContent := obj["content"]
	_, hasOutput := obj["output"]
	var typ string
	_ = json.Unmarshal(obj["type"], &typ)
	if !hasChoices && !hasContent && !hasOutput && !strings.EqualFold(typ, "message") && !strings.EqualFold(typ, "response") {
		return turnReply{}, false
	}
	return jsonReply(trimmed), true
}

func streamLooksLikeCompletion(raw []byte) bool {
	s := string(raw)
	for _, marker := range []string{
		`"choices"`, `"content_block"`, `"message_start"`, `"message_delta"`,
		`"response.output_text`, `"response.completed"`, `"response.incomplete"`, `"delta"`,
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// invalidCompletionAnswer returns a reason when a completion body is an
// upstream error disguised as text or an invisible-only answer. Genuinely empty
// completions (for example {"choices":[]} from a relay) are left to the
// existing response-shaping paths so protocol tests and custom endpoints keep
// their old behavior.
func invalidCompletionAnswer(contentType string, raw []byte) string {
	reply, ok := completionReply(contentType, raw)
	if !ok || len(reply.calls) > 0 {
		return ""
	}
	if disguisedUpstreamError(reply.text) {
		return "upstream returned an error message as the model answer"
	}
	if reply.text != "" && visibleRuneCount(reply.text) == 0 && visibleRuneCount(reply.reasoning) == 0 {
		return "upstream returned an invisible-only model answer"
	}
	return ""
}
