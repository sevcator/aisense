package proxy

import (
	"bytes"
	"encoding/json"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"aisense/internal/protocol"
	"aisense/internal/upstreamerror"
)

// A provider notice dressed up as an answer: HTTP 200, a short text and nothing
// else. api.bedrock.com.de answered client podarok's claude-opus-4.6 requests
// (2026-10-02) with
//
//	{"content":[{"text":"⚠️ Insufficient balance. Please top up your account to continue using the API.","type":"text"}],
//	 "id":"msg_balance_…","model":"claude-sonnet-4-6","stop_reason":"end_turn","usage":{"input_tokens":0,"output_tokens":0}}
//
// and with "⚠️ Rate limit exceeded — … Please wait 11 seconds and try again."
// Passed on, it is a fake answer to the client, and a success that keeps the
// upstream first in line: 407 requests in a row went there.

// cannedNoticeRunes is the longest answer still read as a notice.
const cannedNoticeRunes = 400

// cannedNotice is what providers say about the account, its limits or their
// own state.
var cannedNotice = regexp.MustCompile(`(?i)(insufficient (account )?(balance|credits?|funds|quota)|(balance|credits?) (is |are |has been |have been )?(insufficient|too low|exhausted|depleted|used up)|not enough (balance|credits?|quota)|top[ -]?up|recharge|out of credits|quota (is |has been )?(exceeded|exhausted|used up)|exceeded your (current )?quota|payment required|(subscription|plan) (has )?expired|trial (has )?(ended|expired)|rate[ -]?limit(ed| exceeded| reached)|too many requests|requests? per (second|minute|hour|day)|(wait|retry after|try again in) \d+ ?(s\b|sec|seconds?|m\b|min|minutes?)|try again later|temporarily unavailable|service unavailable|server is busy|overloaded|no available (channel|account|key|provider)|api key (is )?(invalid|expired|disabled|revoked)|invalid api key|account (has been |is )?(suspended|disabled|banned|deactivated)|余额不足|额度.{0,2}不足|请充值|请求过于频繁|频率限制|无可用渠道|负载已饱和|kunci[ _-]?api[^.\n]{0,80}(expired|habis|kedaluwarsa|tidak aktif|nonaktif|invalid|revoked|terblokir|diblokir)|masa aktif[^.\n]{0,80}(habis|expired|berakhir|selesai)|perpanjang (masa aktif|kunci|api key|langganan)|pemberitahuan pengguna)`)

// cannedMarker is how such notices tend to begin.
var cannedMarker = regexp.MustCompile(`(?i)^(⚠|❌|🚫|⛔|❗|‼|⏳|\[?error\b|错误)`)

// cannedID marks an answer id made up for a notice (msg_balance_…).
var cannedID = regexp.MustCompile(`(?i)(balance|quota|limit|error|insufficient|notice)`)

var noticeWait = regexp.MustCompile(`(?i)(?:wait|retry after|try again in) (\d+) ?(s\b|sec|seconds?|m\b|min|minutes?)`)

var noticeAuth = regexp.MustCompile(`(?i)(api key|account (has been |is )?(suspended|disabled|banned|deactivated)|kunci[ _-]?api[^.\n]{0,60}(expired|habis|kedaluwarsa|invalid|revoked)|masa aktif[^.\n]{0,60}(habis|expired|berakhir))`)

// cannedReply reports whether a successful answer is a provider notice and
// returns its text. The notice wording alone is not enough, since a model may
// well talk about balances: the answer must also be one no model produced — no
// prompt tokens counted, an id made up for it, or, when no usage was reported
// at all, a warning sign in front. requestBytes is the size of the client's
// request body; pass 0 when it is not available.
func cannedReply(contentType string, body []byte, requestBytes int) (string, bool) {
	reply := turnReplyFrom(contentType, body, http.StatusOK)
	text := strings.TrimSpace(reply.text)
	if text == "" || len(reply.calls) > 0 || strings.TrimSpace(reply.reasoning) != "" ||
		utf8.RuneCountInString(text) > cannedNoticeRunes {
		return "", false
	}
	isNotice := cannedNotice.MatchString(text)
	if !isNotice && requestBytes == 0 {
		return "", false
	}
	facts := answerFacts(body)
	if isNotice {
		switch {
		case facts.counted && facts.input == 0, cannedID.MatchString(facts.id):
			return text, true
		case !facts.counted && cannedMarker.MatchString(text):
			return text, true
		}
	}
	// Token plausibility: a large request with very few counted input tokens
	// means the upstream never processed it — it sent a canned short text
	// instead. import-modeloc-com sends motivational quotes as HTTP 200 with
	// ~300 input tokens for 500 KB+ requests.
	if requestBytes > 50*1024 && facts.counted && facts.input < 1000 {
		return text, true
	}
	return "", false
}

// replyFacts are what an answer says about itself.
type replyFacts struct {
	id      string
	counted bool    // it reported prompt tokens
	input   float64 // the largest prompt count it reported
}

func answerFacts(body []byte) replyFacts {
	var f replyFacts
	visit := func(ev map[string]any) {
		for _, holder := range []map[string]any{ev, asMap(ev["message"]), asMap(ev["response"])} {
			if id := stringOf(holder["id"]); id != "" && f.id == "" {
				f.id = id
			}
			usage := asMap(holder["usage"])
			total, counted := 0.0, false
			for _, k := range []string{"prompt_tokens", "input_tokens", "cache_read_input_tokens", "cache_creation_input_tokens"} {
				if n, ok := usage[k].(float64); ok {
					total += n
					counted = counted || k == "prompt_tokens" || k == "input_tokens"
				}
			}
			if counted {
				f.counted = true
				f.input = max(f.input, total)
			}
		}
	}
	var obj map[string]any
	if json.Unmarshal(bytes.TrimSpace(body), &obj) == nil {
		visit(obj)
		return f
	}
	for _, line := range strings.Split(string(body), "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		var ev map[string]any
		if json.Unmarshal([]byte(strings.TrimSpace(strings.TrimPrefix(line, "data:"))), &ev) == nil {
			visit(ev)
		}
	}
	return f
}

// cannedFailure is the failure a notice stands for, in the status its words
// mean, so the policy rests the key as it would for the real error: a spent
// balance as a spent balance, a rate limit for as long as the notice asks.
// It never deletes a key.
func cannedFailure(header http.Header, notice, typ string) *forwardResult {
	status := http.StatusServiceUnavailable
	switch {
	case upstreamerror.QuotaEvidence(0, notice):
		status = http.StatusPaymentRequired
	case upstreamerror.RateLimitEvidence(0, notice):
		status = http.StatusTooManyRequests
	case noticeAuth.MatchString(notice):
		status = http.StatusUnauthorized
	}
	evidence, _ := json.Marshal(map[string]any{"error": map[string]any{"message": notice, "type": "notice_as_answer"}})
	upstream := header.Clone()
	if upstream == nil {
		upstream = http.Header{}
	}
	if m := noticeWait.FindStringSubmatch(notice); m != nil {
		seconds, _ := strconv.Atoi(m[1])
		if strings.HasPrefix(strings.ToLower(m[2]), "m") {
			seconds *= 60
		}
		upstream.Set("Retry-After", strconv.Itoa(seconds))
	}
	return &forwardResult{
		status:           status,
		header:           http.Header{"Content-Type": []string{"application/json"}},
		body:             protocol.Error(evidence, typ),
		notice:           notice,
		upstreamEvidence: &upstreamEvidence{Status: status, Body: evidence, Header: upstream},
	}
}

// clientFormats are the answer formats of the operations aisense can convert.
var clientFormats = map[string]string{protocol.Chat: "openai", protocol.Messages: "anthropic"}

// fitAnswer makes a complete answer the one the client asked for. An upstream
// may answer a chat request in Messages format (or the reverse), or ignore
// "stream": true and send one JSON document, which a client reading a stream
// sees as empty ("Provider returned an empty stream with no finish_reason").
// Anything it cannot read is left as it came.
func fitAnswer(op string, stream bool, fr *forwardResult) {
	want := clientFormats[op]
	have := answerFormat(fr.body)
	if want == "" || have == "" {
		return
	}
	body := fr.body
	if have != want {
		converted, err := protocol.Response(body, have)
		if err != nil {
			return
		}
		body = converted
	}
	if stream {
		if events, err := protocol.Synthesize(body, want); err == nil {
			body = events
			fr.header.Set("Content-Type", "text/event-stream")
			fr.header.Set("Cache-Control", "no-cache")
		}
	}
	if !bytes.Equal(body, fr.body) {
		fr.body = body
		for _, k := range []string{"Content-Length", "Content-Encoding", "ETag", "Content-MD5", "Digest"} {
			fr.header.Del(k)
		}
	}
}

// answerFormat tells a chat completion from a Messages response.
func answerFormat(body []byte) string {
	var m struct {
		Object  string            `json:"object"`
		Type    string            `json:"type"`
		Choices []json.RawMessage `json:"choices"`
		Content []json.RawMessage `json:"content"`
	}
	if json.Unmarshal(body, &m) != nil {
		return ""
	}
	switch {
	case len(m.Choices) > 0 && (m.Object == "" || m.Object == "chat.completion"):
		return "openai"
	case m.Type == "message" && m.Content != nil:
		return "anthropic"
	}
	return ""
}

// modelNameRefusal is an upstream saying it does not know the model name it
// was sent.
var modelNameRefusal = regexp.MustCompile(`(?i)(unknown model|model[_ ]not[_ ]found|model .{0,80}not found|no such model|invalid model|not a valid model|model .{0,80}(does not|doesn't) exist|unsupported model|model .{0,80}not supported|unable to determine provider for model|no available channel)`)

// A paid-plan or model-permission rejection is not a spelling problem. Keys
// still get their normal eligibility-checked attempts (another key may have
// access), but exhausting those keys must not restart the same search for
// every alias, especially when each request needs a Tor rotation. The existing
// credential readiness and key-limit policy is not changed here.
var modelAccessRefusal = regexp.MustCompile(`(?i)(model.{0,160}(requires?.{0,160}(paid|subscription|credit|balance|membership|plan)|not included|not allowed|permission denied|access denied)|(?:paid|subscription|membership).{0,80}(?:required|needed).{0,80}(?:access|use).{0,80}models?|(?:do not|don't|does not|doesn't) have (?:permission|access).{0,80}model)`)

func modelAccessDenied(fr *forwardResult) bool {
	if fr != nil && fr.credentialIssue == issueModelAccess {
		return true
	}
	if fr == nil || fr.committed || fr.status < 400 || fr.status >= 500 || fr.localFailure {
		return false
	}
	return modelAccessRefusal.MatchString(upstreamerror.ErrorText(fr.evidence()))
}

// modelDown reports a provider saying that a model it knows cannot be served
// there now ("Upstream request failed: Model is unavailable."): its other
// spellings and the upstream's other keys get the same answer. A missing Azure
// deployment is about the name, so other spellings stay worth a try.
func modelDown(fr *forwardResult) bool {
	if fr == nil {
		return false
	}
	text := upstreamerror.ErrorText(fr.evidence())
	if retiredModel(fr) {
		return true
	}
	return upstreamerror.ModelDown(text) && !strings.Contains(text, "deployment")
}

// nameRefused reports a refusal of the model name that was sent ("unknown
// model: claude-opus-4.6-thinking", "… is not a valid model id"). The same
// upstream may serve the model under its next spelling, which a refusal read as
// the client's mistake would otherwise never try.
func nameRefused(fr *forwardResult) bool {
	if fr == nil || fr.committed || fr.status < 400 || fr.status >= 500 || fr.localFailure {
		return false
	}
	return modelNameRefusal.MatchString(upstreamerror.ErrorText(fr.evidence()))
}
