package admin

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"aisense/internal/modelalias"
	"aisense/internal/upstreamerror"
)

// Probe states beyond valid/invalid/unknown/skipped. None of them blocks a
// route on its own: a rejected credential is judged across all of its
// requests, a limited credential stops, and a restricted route is retained.
const (
	stateRejected   = "rejected"
	stateLimited    = "limited"
	stateRestricted = "restricted"
)

var (
	htmlTitle = regexp.MustCompile(`(?is)<title[^>]*>(.{0,200}?)</title>`)

	// Explicit credential rejections seen from OpenAI-compatible gateways,
	// new-api/one-api forks, LiteLLM, DeepSeek, Alibaba, Google and others.
	// A bare 401/403 or "unauthorized" is not enough: an unexpected header
	// scheme looks exactly like that while the key itself may be fine.
	credentialRejectedText = regexp.MustCompile(`(?i)(invalid[ _-]?(api[ _-]?)?key\b|invalid[ _-]?apikey|incorrect api[ _-]?key|api[ _-]?key[^.\n]{0,40}\b(is invalid|invalid|not valid|revoked|expired|inactive|disabled|not found|does not exist|unknown)\b|invalid or revoked|inactive or expired|invalid[ _-]?(\w+[ _-])?token\b|token (is )?(invalid|expired|revoked|disabled)\b|token_not_found|invalid authentication|authentication fail|invalid x-api-key|invalid subscription key|api_key_invalid|api_key_service_blocked|consumer_suspended|has been suspended|unknown api key|无效的令牌|令牌[^\n]{0,20}(无效|过期|禁用|不可用|不存在|已删除)|身份验证失败|认证失败|鉴权失败|tidak dikenal atau nonaktif|invalid proxy server token)`)
	// Wording that makes a rejection ambiguous: relayed provider errors, a
	// missing or differently placed header, client/IP rules or billing.
	credentialRejectionVeto = regexp.MustCompile(`(?i)(upstream|bad_response_status_code|上游|三方|third[ -]party|provider|channel|渠道|client|ip address|whitelist|region|country|location|missing|not provided|no api key|please provide|carry|supplied|required|quota|credit|balance|billing|payment|rate limit|too many)`)

	// Plan, tier or account entitlement wording. Combined with a mention of
	// the tested model it restricts only that route; otherwise it is an
	// account-wide restriction comparable to a spent balance.
	entitlementText = regexp.MustCompile(`(?i)(subscription|\bplans?\b|\btier\b|upgrade|paid models?|free models?|premium|pay-as-you-go|verified|verify|terms acceptance|accept the terms|\bactivate|activated|not included|requires? (an? )?(active |positive )?(credits?|subscription|plan|balance|deposit|payment)|deposit|unlock|gift balance|eligible quota|labs? models?|enable them|套餐|订阅|权限|开通|激活|未开放)`)
	// Without a model in the message only plan/subscription wording speaks
	// about the whole account; "verify" or "activate" alone do not.
	accountPlanText = regexp.MustCompile(`(?i)(subscription|\bplans?\b|\btier\b|upgrade your|pay-as-you-go|deposit required|套餐|订阅)`)

	// Model names often contain dots ("llama-3.1-70b"), so the distance to the
	// verdict is bounded by length, not by sentence punctuation.
	modelMissingText = regexp.MustCompile(`(?i)(model[_ ]not[_ ]found|model[_ ]retired|deploymentnotfound|\bmodels?\b[^\n]{0,120}?\b(not found|does not exist|doesn't exist|not exist|no longer available|no longer supported|has been (retired|removed|deprecated|decommissioned)|reached its end of life|end of life|is retired|was retired|decommissioned)|reached its end of life|unknown model|invalid model\b|no such model|unknown hosted model|not found for account|deployment[^\n]{0,80}?(does not exist|not found)|no available channel|可用渠道不存在|无可用渠道|模型不存在|模型[^\n]{0,30}(不存在|已下线))`)
	modelMissingVeto = regexp.MustCompile(`(?i)(access denied|permission|forbidden|not authori[sz]ed|unauthori[sz]ed|authenticat|credential|api[ _-]?key\b|temporar|overload|capacity|busy|timed? ?out|try again later|region|country)`)

	toolUnsupportedText = regexp.MustCompile(`(?i)(tools?[ _]?(calling|use|calls?)?[^.\n]{0,40}(not supported|unsupported|not enabled|not available|isn't supported|is disabled)|function[ _]?call(ing|s)?[^.\n]{0,40}(not supported|unsupported|not enabled|not available|isn't supported|is disabled)|(does not|doesn't) support (tools|tool calling|tool use|function calling|functions)|unsupported (tool|function)[ _]?(calling|use|calls)?|auto"? tool choice requires|enable-auto-tool-choice|tool-call-parser)`)
	toolParameterVeto   = regexp.MustCompile(`(?i)(tool_choice|parallel_tool_calls|parameter|argument|\bfield|propert|schema|strict)`)

	nonChatText = regexp.MustCompile(`(?i)(not a chat|not supported on this endpoint|embedding|rerank|image generation|audio|video|unsupported modality|only supports? (embeddings?|images?|completions?))`)
	// A provider that insists on a client's own session or header cannot be
	// judged by a synthetic request.
	clientHeaderText = regexp.MustCompile(`(?i)(missing [^.\n]{0,20}\bx-[a-z0-9-]+|missing (client )?session|requires? (a )?(client )?session)`)

	// Short canned replies that stand in for an error. Only short texts
	// qualify: generated answers to the probe never look like this.
	cannedLimitText = regexp.MustCompile(`(?i)(insufficient (account )?(balance|credits?|funds|quota)|top ?up|recharge|out of credits|no credits|quota (is )?(exceeded|exhausted)|余额不足|额度不足|请充值)`)
	cannedModelText = regexp.MustCompile(`(?i)(no longer available|has been (deprecated|retired|discontinued)|is deprecated|please switch to|model[^\n]{0,80}?(not found|does not exist))`)
	// Busy or overload notices are transient: retried once, never a failure.
	cannedBusyText = regexp.MustCompile(`(?i)(负载过高|请稍后再试|稍后重试|服务繁忙|系统繁忙|请求过多|overloaded|server is busy|too busy|high demand|temporarily unavailable|try again later|please retry)`)

	// Spent credits or balance stop metered routes only; free routes of the
	// same credential can still answer.
	creditLimitText = regexp.MustCompile(`(?i)(insufficient (account )?(credits?|balance|funds)|never purchased credits|out of credits|no credits|not enough credits|credit balance|purchase (more )?credits|余额不足)`)
	// An aggregator's shared provider pool for one route, e.g. OpenRouter's
	// "<model> is temporarily rate-limited upstream".
	sharedPoolLimitText = regexp.MustCompile(`(?i)(rate[- ]limited upstream|upstream_provider_shared_pool)`)

	embeddedErrorPrefix = regexp.MustCompile(`(?is)^\s*(三方请求失败|请求失败|上游请求失败|upstream (request )?(error|failed)|api error|request failed|error)\s*[:：]?\s*(\d{3})?`)
	thinkBlock          = regexp.MustCompile(`(?is)<(think|thinking|reasoning)>.*?</(think|thinking|reasoning)>`)
)

// providerErrorText returns the provider's own error wording in lower case:
// structured error fields (also inside array-wrapped envelopes), a plain-text
// body, or an HTML page title. Generated completions are never included.
func providerErrorText(body []byte) string {
	if len(body) > 1<<20 {
		return ""
	}
	text := upstreamerror.ErrorTextWithLimit(body, 1<<20)
	// The shared extractor stops at a plain-string "error" field and does not
	// know other gateways' field names; add their top-level wording as well.
	var object map[string]json.RawMessage
	if json.Unmarshal(body, &object) == nil && object != nil {
		for _, field := range []string{"message", "msg", "detail", "error_message", "error_msg", "errmsg", "error_description"} {
			var value string
			if json.Unmarshal(object[field], &value) == nil {
				if value = strings.ToLower(strings.TrimSpace(value)); value != "" && !strings.Contains(text, value) {
					text = strings.TrimSpace(text + " " + value)
				}
			}
		}
	}
	if text != "" {
		return text
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) > 0 && trimmed[0] == '[' {
		var items []json.RawMessage
		if json.Unmarshal(trimmed, &items) == nil {
			var parts []string
			for _, item := range items {
				if text := upstreamerror.ErrorTextWithLimit(item, 1<<20); text != "" {
					parts = append(parts, text)
				}
			}
			return strings.Join(parts, " ")
		}
	}
	if len(trimmed) > 0 && trimmed[0] == '<' {
		if m := htmlTitle.FindSubmatch(trimmed); m != nil {
			return strings.ToLower(strings.TrimSpace(html.UnescapeString(string(m[1]))))
		}
	}
	return ""
}

// providerErrorCodes returns structured code/type tags in lower case, from
// the error object (also array-wrapped) or the top level.
func providerErrorCodes(body []byte) []string {
	var objects []map[string]json.RawMessage
	var one map[string]json.RawMessage
	if json.Unmarshal(body, &one) == nil && one != nil {
		objects = append(objects, one)
	} else {
		var many []map[string]json.RawMessage
		if json.Unmarshal(body, &many) == nil {
			objects = many
		}
	}
	var codes []string
	for _, object := range objects {
		var nested map[string]json.RawMessage
		if json.Unmarshal(object["error"], &nested) == nil && nested != nil {
			object = nested
		}
		// Google's "status" (INVALID_ARGUMENT for every 400) is deliberately
		// not a tag: it would hide explicit wording such as tool rejections.
		for _, field := range []string{"code", "type"} {
			var tag string
			if json.Unmarshal(object[field], &tag) == nil && tag != "" && !strings.EqualFold(tag, "error") {
				codes = append(codes, strings.ToLower(tag))
			}
		}
	}
	return codes
}

func hasCode(codes []string, wanted ...string) bool {
	for _, code := range codes {
		for _, w := range wanted {
			if code == w {
				return true
			}
		}
	}
	return false
}

// looseText lowers text and turns every run of punctuation into one space,
// so "Claude Opus 4.5" and "claude-opus-4.5" compare equal.
func looseText(s string) string {
	var b strings.Builder
	space := true
	for _, r := range strings.ToLower(s) {
		if unicode.IsLetter(r) || unicode.IsNumber(r) {
			b.WriteRune(r)
			space = false
		} else if !space {
			b.WriteByte(' ')
			space = true
		}
	}
	return strings.TrimSpace(b.String())
}

// mentionsModel reports whether an error speaks about one model rather than
// the whole account.
func mentionsModel(text, model string) bool {
	for _, phrase := range []string{"this model", "the model", "paid model", "free model", "premium model", "labs model", "requested model"} {
		if strings.Contains(text, phrase) {
			return true
		}
	}
	loose := " " + looseText(text) + " "
	for _, name := range []string{model, modelalias.BaseName(model)} {
		n := looseText(name)
		// Short names need word boundaries; longer ones may also sit inside
		// unspaced CJK text such as "暂未开放GLM-5.3-FlashX权限".
		if len(n) >= 3 && strings.Contains(loose, " "+n+" ") || len(n) >= 6 && strings.Contains(loose, n) {
			return true
		}
	}
	return false
}

// credentialRejected reports explicit evidence that the provider refused
// the credential itself, as opposed to a model, a plan or a header scheme.
func credentialRejected(status int, text string) bool {
	if text == "" || status >= 500 || status < 400 {
		return false
	}
	if status != 401 && status != 403 && !(status == 400 && (strings.Contains(text, "api_key_invalid") || strings.Contains(text, "api key not valid"))) {
		return false
	}
	// "missing or invalid token" answers a token that was sent and refused;
	// only a bare "missing" points at a header-placement problem.
	if !credentialRejectedText.MatchString(text) || credentialRejectionVeto.MatchString(strings.ReplaceAll(text, "missing or invalid", "invalid")) {
		return false
	}
	return !upstreamerror.QuotaEvidence(status, text) && !upstreamerror.RateLimitEvidence(status, text)
}

// modelRestricted reports a plan/entitlement restriction scoped to one model.
func modelRestricted(text, model string) bool {
	return text != "" && entitlementText.MatchString(text) && mentionsModel(text, model)
}

// accountLimited is the credential-wide stop signal: quota, billing, rate
// limits and account-level plan restrictions. Model-scoped restrictions are
// excluded so one paid model cannot hide every free model of the key.
func accountLimited(status int, body []byte, model string) bool {
	text := providerErrorText(body)
	if status >= 400 && model != "" && modelRestricted(text, model) {
		return false
	}
	if testRequestLimited(status, body) {
		return true
	}
	return (status == 401 || status == 403) && text != "" && accountPlanText.MatchString(text) && !credentialRejected(status, text)
}

// How far a quota or rate limit on one inference request reaches.
const (
	limitAccount = ""      // the whole credential
	limitRoute   = "route" // only the requested route; repeated, it means the credential
	limitPool    = "pool"  // an aggregator's shared provider pool for the route
	limitPaid    = "paid"  // metered routes; free routes may still answer
)

// limitScope reads how far a limit reaches. Spent credits win over a model
// mention: a balance that names the model is still the account's balance.
func limitScope(status int, body []byte, model string) string {
	if model == "" || len(body) > 1<<20 {
		return limitAccount
	}
	text := providerErrorText(body)
	switch {
	case status == 402 || creditLimitText.MatchString(text):
		return limitPaid
	case sharedPoolLimitText.MatchString(text) || sharedPoolLimitText.Match(body):
		return limitPool
	case status == 429 && mentionsModel(text, model):
		return limitRoute
	}
	return limitAccount
}

// freeRouteName reports a route whose name marks it free of charge, as
// OpenRouter (":free") and several gateways ("-free") do.
func freeRouteName(id string) bool {
	lower := strings.ToLower(strings.TrimSpace(id))
	return strings.HasSuffix(lower, ":free") || strings.HasSuffix(lower, "-free")
}

// zeroPricing reports catalog pricing with free prompt and completion tokens.
func zeroPricing(item map[string]any) bool {
	pricing, ok := item["pricing"].(map[string]any)
	if !ok {
		return false
	}
	zero := func(v any) bool {
		switch value := v.(type) {
		case string:
			f, err := strconv.ParseFloat(strings.TrimSpace(value), 64)
			return err == nil && f == 0
		case float64:
			return value == 0
		}
		return false
	}
	return zero(pricing["prompt"]) && zero(pricing["completion"])
}

// pureRateLimit separates a per-minute limit, which clears by itself, from a
// spent quota or balance.
func pureRateLimit(status int, body []byte) bool {
	text := providerErrorText(body)
	return !upstreamerror.QuotaEvidence(status, text) && (status == 429 || upstreamerror.RateLimitEvidence(status, text))
}

// classifyProviderFailure reads a non-2xx inference reply. The order is
// deliberate: credential and limit signals speak about the account and win
// over model wording; parameter diagnostics win over tool wording; 5xx is
// never proof except for an explicit model_not_found code.
func classifyProviderFailure(status int, body []byte, model string, toolMode bool) (string, string) {
	text, codes := providerErrorText(body), providerErrorCodes(body)
	return classifyFailureText(status, text, codes, model, toolMode)
}

func classifyFailureText(status int, text string, codes []string, model string, toolMode bool) (string, string) {
	if credentialRejected(status, text) {
		return stateRejected, "credential rejected by the provider (explicit invalid/revoked key)"
	}
	if status >= 400 && modelRestricted(text, model) {
		return stateRestricted, "plan or entitlement restriction for this model; retained"
	}
	if status == 402 || status == 429 || text != "" && (upstreamerror.QuotaEvidence(status, text) || upstreamerror.RateLimitEvidence(status, text)) && status >= 400 {
		return stateLimited, "quota or rate limit (including daily/weekly limits); retained"
	}
	if (status == 401 || status == 403) && text != "" && accountPlanText.MatchString(text) {
		return stateLimited, "account plan or subscription restriction; retained"
	}
	if status == 405 || status == 501 {
		return "skipped", "operation not supported"
	}
	if status >= 500 {
		if hasCode(codes, "model_not_found") && modelMissingText.MatchString(text+" model_not_found") && !modelMissingVeto.MatchString(text) {
			return "invalid", "explicit model_not_found (no channel serves this model for the credential)"
		}
		return "unknown", "provider or gateway server error; retained"
	}
	if status == 401 || status == 403 {
		return "unknown", "authentication or permission failure without explicit key rejection; retained"
	}
	if status < 400 {
		return "unknown", "unrecognized response; retained"
	}
	if hasCode(codes, "unsupported_model_type", "unsupported_operation", "model_not_supported") {
		return "skipped", "unsupported model or operation"
	}
	if hasCode(codes, "validation_error", "request_validation_error", "invalid_argument", "unknown_parameter", "unsupported_parameter", "unknown_field", "unsupported_field", "extra_forbidden") {
		return "unknown", "request validation or unsupported parameter; retained"
	}
	if toolMode && (status == 400 || status == 404 || status == 422) {
		if hasCode(codes, "tools_not_supported", "tool_use_not_supported", "function_calling_not_supported") ||
			toolUnsupportedText.MatchString(text) && !toolParameterVeto.MatchString(text) && !strings.Contains(text, "tool_choice") {
			return "invalid", "tool calling rejected by model or gateway"
		}
	}
	if clientHeaderText.MatchString(text) || hasCode(codes, "missingsessionid") {
		return "unknown", "provider requires a client-specific header or session; retained"
	}
	if nonChatText.MatchString(text) && !hasCode(codes, "model_not_found", "model_retired") {
		return "skipped", "unsupported model modality"
	}
	explicit := hasCode(codes, "model_not_found", "model_retired", "deploymentnotfound") || modelMissingText.MatchString(text)
	if explicit && (status == 400 || status == 404 || status == 410 || status == 422) {
		if modelMissingVeto.MatchString(text) {
			return "unknown", "permission, quota or transient failure; retained"
		}
		return "invalid", "explicit model_not_found, retired model or missing deployment"
	}
	return "unknown", "ambiguous provider error; retained"
}

// stripThinking removes inline reasoning blocks that some providers put in
// the visible content ahead of the actual answer.
func stripThinking(text string) string {
	return strings.TrimSpace(thinkBlock.ReplaceAllString(text, ""))
}

// disguisedFailure recognizes a provider error returned as an ordinary
// assistant reply: an embedded error envelope, a canned balance notice, or a
// canned "model retired" notice. The caller only asks for replies without a
// structured tool call.
func disguisedFailure(text, model string, toolMode bool) (string, string, bool) {
	state, reason, _, ok := disguisedFailureDetail(text, model, toolMode)
	return state, reason, ok
}

// disguisedFailureDetail also reports whether a disguised limit is a pure
// per-second/minute rate limit that may clear after a short pause.
func disguisedFailureDetail(text, model string, toolMode bool) (string, string, bool, bool) {
	text = stripThinking(text)
	if text == "" || len(text) > 2000 {
		return "", "", false, false
	}
	lower := strings.ToLower(text)
	if m := embeddedErrorPrefix.FindStringSubmatch(text); m != nil || strings.Contains(lower, `{"error"`) || strings.Contains(lower, `"error":`) || strings.Contains(lower, `'error':`) || strings.Contains(lower, "error_code") {
		status := 400
		if m != nil && m[3] != "" {
			status, _ = strconv.Atoi(m[3])
		}
		embedded, codes := lower, []string(nil)
		if i := strings.IndexByte(text, '{'); i >= 0 {
			var raw json.RawMessage
			if json.NewDecoder(strings.NewReader(text[i:])).Decode(&raw) == nil {
				if t := providerErrorText(raw); t != "" {
					embedded = t
				}
				codes = providerErrorCodes(raw)
			}
		}
		if m == nil && len(codes) == 0 && !strings.Contains(lower, "error") {
			return "", "", false, false
		}
		if m == nil && len(text) > 600 {
			return "", "", false, false // A long answer quoting JSON is not an error dump.
		}
		state, reason := classifyFailureText(status, embedded, codes, model, toolMode)
		if state == "unknown" {
			reason = "provider error returned as assistant text; retained"
		}
		rateOnly := state == stateLimited && !upstreamerror.QuotaEvidence(status, embedded) && (status == 429 || upstreamerror.RateLimitEvidence(status, embedded))
		return state, reason + " (error returned as assistant text)", rateOnly, true
	}
	if len(text) <= 400 && cannedLimitText.MatchString(text) {
		return stateLimited, "canned balance/quota notice instead of generation; retained", false, true
	}
	if len(text) <= 300 && cannedBusyText.MatchString(text) {
		return "unknown", "provider busy or overloaded notice instead of generation; retained", true, true
	}
	if len(text) <= 400 && cannedModelText.MatchString(text) && !modelMissingVeto.MatchString(text) {
		return "invalid", "canned model-unavailable notice instead of generation", false, true
	}
	return "", "", false, false
}

// assistantText extracts generated text and whether any tool call exists
// from either wire shape, so disguised errors are found even when a gateway
// answers Chat with a Messages body.
func assistantText(body []byte) (string, bool, bool) {
	var reply struct {
		Choices []struct {
			Message *struct {
				Content   json.RawMessage `json:"content"`
				ToolCalls []any           `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
		Content []struct {
			Type, Text string
		} `json:"content"`
		Type string `json:"type"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return "", false, false
	}
	if len(reply.Choices) > 0 && reply.Choices[0].Message != nil {
		message := reply.Choices[0].Message
		var text string
		if json.Unmarshal(message.Content, &text) != nil {
			var blocks []struct{ Type, Text string }
			if json.Unmarshal(message.Content, &blocks) == nil {
				for _, block := range blocks {
					if block.Type == "text" {
						text += block.Text
					}
				}
			}
		}
		return text, len(message.ToolCalls) > 0, true
	}
	if len(reply.Content) > 0 {
		var text string
		tools := false
		for _, block := range reply.Content {
			switch block.Type {
			case "text":
				text += block.Text
			case "tool_use":
				tools = true
			}
		}
		return text, tools, true
	}
	return "", false, false
}

// inferenceAccepted is positive evidence that a credential was accepted and
// the operation exists: a recognizable completion envelope.
func inferenceAccepted(op string, status int, body []byte) bool {
	if status < 200 || status >= 300 || upstreamerror.HasErrorEnvelopeWithLimit(body, 1<<20) {
		return false
	}
	var reply struct {
		Type    string            `json:"type"`
		Content []json.RawMessage `json:"content"`
		Choices []struct {
			Message map[string]json.RawMessage `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(body, &reply) != nil {
		return false
	}
	if op == "messages" {
		return reply.Type == "message" && len(reply.Content) > 0
	}
	return len(reply.Choices) > 0 && len(reply.Choices[0].Message) > 0
}

// requestModel reads the probe's model name; capability probes send null.
func requestModel(body []byte) string {
	var request struct {
		Model *string `json:"model"`
	}
	if json.Unmarshal(body, &request) != nil || request.Model == nil {
		return ""
	}
	return *request.Model
}

// catalogHint is what a catalog entry says about one model besides its id.
type catalogHint struct {
	nonChat     bool
	unavailable bool
	free        bool // zero prompt and completion pricing
	reason      string
}

// catalogHints reads optional metadata that several gateways publish:
// endpoint types (new-api), output modalities (OpenRouter style), Azure
// capabilities and lifecycle, or explicit availability flags.
func catalogHints(items []map[string]any) map[string]catalogHint {
	hints := map[string]catalogHint{}
	for _, item := range items {
		id, _ := item["id"].(string)
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		var h catalogHint
		if types, ok := item["supported_endpoint_types"].([]any); ok && len(types) > 0 {
			chat := false
			for _, t := range types {
				s, _ := t.(string)
				switch strings.ToLower(s) {
				case "openai", "anthropic", "gemini", "openai-response", "chat", "messages", "claude":
					chat = true
				}
			}
			if !chat {
				h = catalogHint{nonChat: true, reason: "catalog endpoint types exclude chat"}
			}
		}
		if t, _ := item["type"].(string); t != "" {
			switch strings.ToLower(t) {
			case "embedding", "embeddings", "image", "images", "audio", "speech", "rerank", "moderation", "video":
				h = catalogHint{nonChat: true, reason: "catalog type is " + strings.ToLower(t)}
			}
		}
		outputs := func(value any) {
			list, ok := value.([]any)
			if !ok || len(list) == 0 {
				return
			}
			for _, entry := range list {
				if s, _ := entry.(string); strings.EqualFold(s, "text") {
					return
				}
			}
			h = catalogHint{nonChat: true, reason: "catalog output modalities exclude text"}
		}
		outputs(item["output_modalities"])
		if architecture, ok := item["architecture"].(map[string]any); ok {
			outputs(architecture["output_modalities"])
		}
		if modalities, ok := item["modalities"].(map[string]any); ok {
			outputs(modalities["output"])
		}
		if caps, ok := item["capabilities"].(map[string]any); ok {
			if chat, ok := caps["chat_completion"].(bool); ok && !chat {
				if completion, _ := caps["completion"].(bool); !completion {
					h = catalogHint{nonChat: true, reason: "catalog capabilities exclude chat completion"}
				}
			}
			if chat, ok := caps["completion_chat"].(bool); ok && !chat {
				h = catalogHint{nonChat: true, reason: "catalog capabilities exclude chat completion"}
			}
		}
		if available, ok := item["available"].(bool); ok && !available {
			h.unavailable, h.reason = true, "catalog marks the model unavailable"
		}
		if enabled, ok := item["enabled"].(bool); ok && !enabled {
			h.unavailable, h.reason = true, "catalog marks the model disabled"
		}
		h.free = zeroPricing(item)
		if h.nonChat || h.unavailable || h.free {
			hints[id] = h
		}
	}
	return hints
}

func describeCount(n int, one, many string) string {
	if n == 1 {
		return "1 " + one
	}
	return fmt.Sprintf("%d %s", n, many)
}
