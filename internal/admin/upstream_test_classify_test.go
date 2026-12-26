package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func TestMain(m *testing.M) {
	// Rate-limit retries keep their real pause in production; tests only
	// need the behavior, not the wait.
	testRateLimitWait = 10 * time.Millisecond
	os.Exit(m.Run())
}

// Bodies below are real provider replies observed by Test all (identifiers
// shortened). They pin the classifier to what providers actually send.
func TestClassifyRealProviderFailures(t *testing.T) {
	for _, tc := range []struct {
		name, model string
		status      int
		body        string
		tool        bool
		want        string
	}{
		// Explicit credential rejections.
		{"plain-invalid-key", "m", 401, `{"code":"x","message":"Invalid API key"}`, false, stateRejected},
		{"deepseek", "m", 401, `{"error":{"code":"invalid_request_error","message":"Authentication Fails, Your api key: ****amvs is invalid (request_id: 1)","param":null,"type":"authentication_error"}}`, false, stateRejected},
		{"new-api-zh", "m", 401, `{"error":{"code":"","message":"无效的令牌 (request id: 2026)","type":"new_api_error"}}`, false, stateRejected},
		{"new-api-disabled-token", "m", 401, `{"error":{"message":"该令牌状态不可用 (request id: 2026)","type":"new_api_error"}}`, false, stateRejected},
		{"new-api-en", "m", 401, `{"error":{"code":"","message":"Invalid token (request id: 2026)","type":"new_api_error"}}`, false, stateRejected},
		{"siliconflow", "m", 401, `{"code":20015,"data":null,"message":"Token is invalid."}`, false, stateRejected},
		{"openai", "m", 401, `{"error":{"code":"invalid_api_key","message":"Incorrect API key provided: sk-abc. You can find your API key at https://platform.openai.com/account/api-keys.","param":null,"type":"invalid_request_error"}}`, false, stateRejected},
		{"revoked", "m", 401, `{"error":{"code":"x","message":"Invalid or revoked API key.","type":"authentication_error"}}`, false, stateRejected},
		{"inactive", "m", 403, `{"error":{"message":"API key is inactive or expired","type":"invalid_request_error"}}`, false, stateRejected},
		{"indonesian", "m", 401, `{"error":{"message":"Bearer sk-x tidak dikenal atau nonaktif.","type":"invalid_request_error"}}`, false, stateRejected},
		{"alibaba", "m", 401, `{"error":{"code":"InvalidApiKey","message":"Invalid API-key provided. For details, see: https://www.alibabacloud.com/help/en/model-studio/error-code#apikey-error","type":"invalid_request_error"}}`, false, stateRejected},
		{"litellm", "m", 401, `{"error":{"message":"Authentication Error, Invalid proxy server token passed. Unable to find token in cache","type":"token_not_found_in_db","param":"key","code":"401"}}`, false, stateRejected},
		{"apikey-one-word", "m", 401, `{"code":"x","message":"invalid apikey","timestamp":"1"}`, false, stateRejected},
		{"zhipu", "m", 401, `{"error":{"code":"1000","message":"身份验证失败。"}}`, false, stateRejected},
		// Auth trouble that is not proof the key itself is dead.
		{"client-detection", "m", 401, `{"error":{"message":"unauthorized client detected, contact support"},"message":"UNAUTHENTICATED","success":false,"type":"unauthorized_client_error"}`, false, "unknown"},
		{"header-scheme", "m", 401, `{"error":{"message":"login fail: Please carry the API secret key in the 'X-Api-Key' field of the request header","type":"authentication_error"},"type":"error"}`, false, "unknown"},
		{"missing-key", "m", 401, `{"error":{"code":"x","message":"Missing Alysis key. Run alysis login.","type":"invalid_api_key"}}`, false, "unknown"},
		{"relayed-new-api", "m", 401, `{"error":{"code":"x","message":"Invalid API key","param":"","type":"bad_response_status_code"}}`, false, "unknown"},
		{"relayed-upstream", "m", 401, `{"error":{"message":"Upstream error 401: API key is invalid.","type":"upstream_error"}}`, false, "unknown"},
		{"missing-or-invalid", "m", 401, `{"error":"unauthorized","message":"missing or invalid server token (Authorization: Bearer)"}`, false, stateRejected},
		{"missing-bearer", "m", 401, `{"error":{"code":"missing_bearer","message":"Missing bearer token in header","type":"invalid_request_error"}}`, false, "unknown"},
		{"bare-unauthorized", "m", 401, `Unauthorized`, false, "unknown"},
		{"verify-wording", "m", 401, `{"error":{"message":"Unable to verify the request signature"}}`, false, "unknown"},
		{"free-tier-client", "m", 403, `{"error":{"message":"OpenCode's free tier can only be used from within OpenCode","type":"FreeTierError"},"type":"error"}`, false, stateLimited},
		{"ip-allowlist", "m", 403, `{"error":{"message":"IP address is not allowed for this API key","type":"Forbidden"}}`, false, "unknown"},
		{"no-key-supplied", "m", 401, `{"id":"x","message":"no api key supplied"}`, false, "unknown"},
		// Plan restrictions scoped to the tested model.
		{"zai-plan", "glm-5.3-flashx", 429, `{"error":{"code":"1311","message":"Your current subscription plan does not yet include access to GLM-5.3-FlashX"}}`, true, stateRestricted},
		{"zhipu-plan", "glm-5.3-flashx", 429, `{"error":{"code":"1311","message":"当前订阅套餐暂未开放GLM-5.3-FlashX权限"}}`, true, stateRestricted},
		{"ollama-free", "deepseek-v4-pro:0813", 402, `{"error":{"message":"this model is not included in your free usage, add usage credits to pay as you go","type":"api_error"}}`, false, stateRestricted},
		{"paid-model", "Doubao-1.5-pro-32k", 402, `{"error":{"message":"Model 'Doubao-1.5-pro-32k' requires an active subscription or a positive Pay-As-You-Go balance. Subscribe or top up, or pick a free model.","type":"paid_model_required"}}`, false, stateRestricted},
		{"credits-paid", "aion-labs/aion-2.0", 404, `{"code":"x","message":"Model 'aion-labs/aion-2.0' requires available credits. Your account balance is too low to use paid models — add credits or pick a free model.","status":404}`, false, stateRestricted},
		{"verified", "gpt-6-luna", 403, `{"error":{"message":"This model requires a verified account. Verify with Discord or Google in your dashboard to unlock it.","type":"permission_error"}}`, false, stateRestricted},
		{"plans-only", "claude-opus-4.5", 403, `{"error":{"message":"Claude Opus 4.5 is available on Elite and Enterprise plans only.","type":"plan_required"}}`, false, stateRestricted},
		{"premium", "claude-opus-4.6", 403, `{"error":{"message":"Access restricted. Deposit required to unlock premium models. (request id: 1)","type":"api_error"}}`, false, stateRestricted},
		{"not-activated", "deepseek-v4-1-flash-260910", 404, `{"error":{"message":"Your account 3002956209 has not activated the model deepseek-v4-1-flash-260910. Please activate the model service in the Ark Console.","type":"Not Found"}}`, false, stateRestricted},
		{"terms", "canopylabs/orpheus-arabic-saudi", 400, "{\"error\":{\"message\":\"The model `canopylabs/orpheus-arabic-saudi` requires terms acceptance. Please have the org admin accept the terms.\",\"type\":\"invalid_request_error\"}}", false, stateRestricted},
		// Account-wide limits.
		{"balance", "deepseek-flash", 402, `{"error":{"code":"invalid_request_error","message":"Insufficient Balance (request_id: 1)","type":"unknown_error"}}`, false, stateLimited},
		{"new-api-quota", "grok-4.5", 403, `{"error":{"message":"用户额度不足, 剩余额度: ＄0.000000 (request id: 1)","type":"new_api_error"}}`, false, stateLimited},
		{"subscription", "kimi-for-coding", 403, `{"error":{"message":"Your current subscription does not have access to Kimi Code right now. Upgrade your plan to keep coding with Kimi Code","type":"access_terminated_error"}}`, false, stateLimited},
		{"rpm", "m", 429, `{"error":{"message":"Rate limit reached — too many requests in a short time.","type":"rate_limit_exceeded"},"type":"error"}`, false, stateLimited},
		// Explicit missing models and deployments.
		{"nvidia-function", "01-ai/yi-large", 404, `{"detail":"Function '23bd454d': Not found for account 'abc'","status":404,"title":"Not Found"}`, false, "invalid"},
		{"ark", "deepseek-r1-250120", 404, `{"error":{"message":"The model or endpoint deepseek-r1-250120 does not exist or you do not have access to it. Request id: 1","type":"Not Found"}}`, false, "invalid"},
		{"not-found-error", "sensenova-u1.5-lite", 404, `{"error":{"message":"model is not found","param":"","type":"not_found_error"}}`, false, "invalid"},
		{"invalid-model-error", "DeepSeek-V4.1-Flash", 422, `{"error":{"message":"model not found: DeepSeek-V4.1-Flash","type":"invalid_model_error"}}`, false, "invalid"},
		{"detail", "gemma-4", 400, `{"detail":"Model not found"}`, false, "invalid"},
		{"end-of-life", "meta/llama-3.1-70b-instruct", 410, `{"error":{"message":"The model 'meta/llama-3.1-70b-instruct' has reached its end of life on 2026-08-26 and is no longer available.","type":"bad_response_status_code"}}`, false, "invalid"},
		{"azure-deployment", "ada", 404, `{"error":{"code":"DeploymentNotFound","message":"The API deployment for this resource does not exist. If you created the deployment within the last 5 minutes, please wait a moment and try again."}}`, false, "invalid"},
		{"no-channel", "z-ai/glm-5.3-free", 503, `{"error":{"code":"model_not_found","message":"No available channel for model z-ai/glm-5.3-free under group default (distributor)","type":"api_error"}}`, false, "invalid"},
		{"unknown-hosted", "claude-sonnet-5-5", 400, `{"error":{"code":"invalid_request_error","message":"Unknown hosted model.","type":"invalid_request_error"}}`, false, "invalid"},
		{"google-array", "models/aqa", 404, `[{"error":{"code":404,"message":"models/aqa is not found for API version v1main, or is not supported for generateContent.","status":"NOT_FOUND"}}]`, false, "invalid"},
		// Tool calling rejected (tool modes only).
		{"groq-tools", "allam-2-7b", 400, "{\"error\":{\"message\":\"`tool calling` is not supported with this model\",\"param\":\"tool calling\",\"type\":\"invalid_request_error\"}}", true, "invalid"},
		{"groq-tools-chat-mode", "allam-2-7b", 400, "{\"error\":{\"message\":\"`tool calling` is not supported with this model\",\"param\":\"tool calling\",\"type\":\"invalid_request_error\"}}", false, "unknown"},
		{"google-function-calling", "models/antigravity-preview", 400, `[{"error":{"code":400,"message":"Function calling is not enabled for models/antigravity-preview","status":"INVALID_ARGUMENT"}}]`, true, "invalid"},
		{"parallel-tool-calls-parameter", "m", 422, `{"id":"x","message":"unprocessable entity: parallel_tool_calls is not supported"}`, true, "unknown"},
		// Transient or ambiguous: retained.
		{"no-channel-retry", "kimi-k3", 500, `{"error":{"message":"分组 auto 下模型 kimi-k3 的可用渠道不存在（retry） (request id: 1)","type":"new_api_error"},"type":"error"}`, false, "unknown"},
		{"page-not-found", "m", 404, "404 page not found\n", false, "unknown"},
		{"worker-limit", "m", 503, `{"error":{"message":"ResourceExhausted: Worker local total request limit reached (34/32)","type":"Service Unavailable"}}`, false, "unknown"},
		{"relayed-500", "m", 400, `{"detail":"[{'error': {'code': 500, 'message': 'Internal error encountered.', 'status': 'INTERNAL'}}]"}`, false, "unknown"},
		{"missing-header", "m", 400, `{"error":{"message":"Request is missing x-opencode-session and cannot be routed efficiently.","type":"MissingSessionID"},"type":"error"}`, true, "unknown"},
		{"relay-failed", "m", 404, `{"error":{"message":"NVIDIA upstream request failed","type":"api_error"}}`, false, "unknown"},
		{"html", "m", 403, "<html><head><title>403 Forbidden</title></head><body>nginx</body></html>", false, "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got, reason := classifyProviderFailure(tc.status, []byte(tc.body), tc.model, tc.tool); got != tc.want {
				t.Fatalf("got %s (%s), want %s", got, reason, tc.want)
			}
		})
	}
}

func TestAccountLimitExcludesModelRestrictions(t *testing.T) {
	restricted := []byte(`{"error":{"message":"Your current subscription plan does not yet include access to GLM-5.3-FlashX"}}`)
	if accountLimited(429, restricted, "glm-5.3-flashx") {
		t.Fatal("a plan restriction for one model stopped the whole credential")
	}
	if !accountLimited(429, restricted, "") || !accountLimited(429, []byte(`{}`), "other-model") {
		t.Fatal("429 without a model-scoped explanation must stop the credential")
	}
	if !accountLimited(402, []byte(`{"error":{"message":"Insufficient Balance"}}`), "deepseek-flash") {
		t.Fatal("balance exhaustion must stop the credential")
	}
	if !pureRateLimit(429, []byte(`{"error":{"message":"Rate limit reached","type":"rate_limit_exceeded"}}`)) || pureRateLimit(429, []byte(`{"error":{"message":"Daily quota exceeded (100/100 requests today)"}}`)) {
		t.Fatal("per-minute limits and spent quotas were confused")
	}
}

func TestDisguisedFailuresInsideOrdinaryReplies(t *testing.T) {
	for _, tc := range []struct {
		name, text string
		tool       bool
		want       string
	}{
		{"gateway-tool-error", "三方请求失败: 400 {\"error\":{\"code\":\"ModelArts.81001\",\"message\":\"\\\"auto\\\" tool choice requires --enable-auto-tool-choice and --tool-call-parser to be set\",\"type\":\"BadRequestError\"}}", true, "invalid"},
		{"gateway-tool-error-chat-mode", "三方请求失败: 400 {\"error\":{\"code\":\"ModelArts.81001\",\"message\":\"\\\"auto\\\" tool choice requires --enable-auto-tool-choice\",\"type\":\"BadRequestError\"}}", false, "unknown"},
		{"gateway-rate-limit", "三方请求失败: 429 {\"error\":{\"code\":\"ModelArts.81101\",\"message\":\"Too many requests, the rate limit is 2 per second.\"}}", true, stateLimited},
		{"canned-balance", "⚠️ Insufficient balance. Please top up your account to continue using the API.", false, stateLimited},
		{"canned-retired", "Gemini 3.5 Flash is no longer available. Please switch to Gemini 3.7 Flash in the latest version of Antigravity.", true, "invalid"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, reason, ok := disguisedFailure(tc.text, "model", tc.tool)
			if !ok || state != tc.want {
				t.Fatalf("got %v %s (%s), want %s", ok, state, reason, tc.want)
			}
		})
	}
	for _, text := range []string{"probe-0123456789abcdef", "I'll calculate 4 + 5 and submit it.", "The only way to do great work is to love what you do.", "<think>the error was mine</think>probe-1"} {
		if state, _, ok := disguisedFailure(text, "model", true); ok {
			t.Fatalf("ordinary text classified as %s: %q", state, text)
		}
	}
	// A canned notice is recognized even when a gateway answers Chat with a
	// Messages-shaped body.
	p := modelTestProbe{reply: "probe-x"}
	body := `{"content":[{"text":"⚠️ Insufficient balance. Please top up your account to continue using the API.","type":"text"}],"type":"message","role":"assistant","stop_reason":"end_turn","usage":{"input_tokens":0,"output_tokens":0}}`
	if state, _ := p.validate(protocol.Chat, []byte(body)); state != stateLimited {
		t.Fatalf("cross-shaped canned balance reply: %s", state)
	}
}

func TestCannedGatewayResponseDetector(t *testing.T) {
	// These are real responses observed from autoapp.biz.id and similar fake
	// gateways that return motivational quotes instead of real model output.
	positive := []string{
		"Live the life you have imagined.",
		"Your only limit is your mind.",
		"You are capable of amazing things.",
		"Every day is a new chance to grow stronger.",
		"Happiness is not something ready made, it comes from your own actions.",
		"Believe you can and you're halfway there.",
		"The secret of getting ahead is getting started.",
		"It always seems impossible until it's done.",
		"The future belongs to those who believe in the beauty of their dreams.",
		"Act as if what you do makes a difference. It does.",
		"Success is not final, failure is not fatal: it is the courage to continue.",
		"In the middle of every difficulty lies opportunity.",
		// Substring patterns for known gateway branding.
		"successfully processed prompt",
		"gateway status: operational",
		"9router gateway",
		// Case-insensitive variants.
		"YOUR ONLY LIMIT IS YOUR MIND",
		"every day is a new opportunity to grow",
	}
	for _, text := range positive {
		if !cannedGatewayResponse([]byte(text)) {
			t.Errorf("should have been detected as canned: %q", text)
		}
	}
	// Ordinary completions that must not trigger the detector.
	negative := []string{
		"probe-0123456789abcdef0123456789abcdef",
		"The capital of France is Paris.",
		"The only way to do great work is to love what you do.",
		"I will calculate 4 + 5 and submit the answer.",
		"Sure, I can help with that.",
		"",
	}
	for _, text := range negative {
		if cannedGatewayResponse([]byte(text)) {
			t.Errorf("false positive on legitimate text: %q", text)
		}
	}
	// Integration: fake gateway response must be caught by the probe validator.
	for _, fake := range []string{
		"Every day is a new chance to grow stronger.",
		"Happiness is not something ready made, it comes from your own actions.",
	} {
		p := modelTestProbe{reply: "probe-x"}
		body, _ := json.Marshal(map[string]any{
			"object":  "chat.completion",
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": fake}, "finish_reason": "stop"}},
		})
		if state, reason := p.validate(protocol.Chat, body); state != "invalid" {
			t.Errorf("probe did not catch fake gateway reply %q: got %s (%s)", fake, state, reason)
		}
	}
}

func TestProbeValidationToleratesFormattingButNotProse(t *testing.T) {
	p := modelTestProbe{reply: "probe-abc"}
	for text, want := range map[string]string{
		"probe-abc": "valid", "`probe-abc`": "valid", "\"probe-abc\"": "valid", "probe-abc.": "valid", "**probe-abc**": "valid",
		"<think>The user wants an echo.</think>\n\nprobe-abc": "valid",
		"Sure! probe-abc": "invalid", "probe-abcd": "invalid", "<think>only thinking</think>": "unknown",
	} {
		body, _ := json.Marshal(map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
		if state, reason := p.validate(protocol.Chat, body); state != want {
			t.Fatalf("%q: got %s (%s), want %s", text, state, reason, want)
		}
	}
	tool := modelTestProbe{reply: "probe-abc", tool: "complete_task", taskResult: "156"}
	for text, mock := range map[string]bool{
		"```json\n{\n  \"taskId\": \"probe-abc\",\n  \"result\": 156\n}\n```":                                      true,
		"<function_calls>\n<invoke name=\"complete_task\">\n<parameter name=\"taskId\">probe-abc</parameter>":      true,
		"call:complete_task{result:156,taskId:probe-abc}":                                                          true,
		"I will submit the result for probe-abc next.":                                                             false,
		"<think>I should call complete_task with {\"taskId\": \"probe-abc\"}</think>Let me inspect the directory.": false,
	} {
		body, _ := json.Marshal(map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
		turn := tool.inspect(protocol.Chat, body, "model")
		if turn.state != "invalid" || turn.mock != mock {
			t.Fatalf("%q: got %s mock=%t (%s), want mock=%t", text, turn.state, turn.mock, turn.reason, mock)
		}
	}
}

func TestDisguisedReplyEndsProbeAndRateLimitIsRetriedOnce(t *testing.T) {
	reply := func(text string) *http.Response {
		encoded, _ := json.Marshal(map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(encoded)))}
	}
	toolError := "三方请求失败: 400 {\"error\":{\"code\":\"ModelArts.81001\",\"message\":\"\\\"auto\\\" tool choice requires --enable-auto-tool-choice and --tool-call-parser to be set\",\"type\":\"BadRequestError\"}}"
	rateError := "三方请求失败: 429 {\"error\":{\"code\":\"ModelArts.81101\",\"message\":\"Too many requests, the rate limit is 2 per second.\"}}"
	requests := 0
	send := func(_ context.Context, _ string, _ []byte) (*http.Response, error) {
		requests++
		return reply(toolError), nil
	}
	if state, reason := testModelResponse(context.Background(), send, protocol.Chat, "qwen-vl", testToolCall); state != "invalid" || requests != 1 {
		t.Fatalf("disguised tool rejection continued the agent: %d requests, %s (%s)", requests, state, reason)
	}
	requests = 0
	send = func(_ context.Context, _ string, body []byte) (*http.Response, error) {
		requests++
		if requests == 1 {
			return reply(rateError), nil
		}
		var request struct{ Messages []struct{ Content string } }
		_ = json.Unmarshal(body, &request)
		return reply(strings.TrimPrefix(request.Messages[0].Content, "Reply with exactly this string and nothing else: ")), nil
	}
	if state, reason := testModelResponse(context.Background(), send, protocol.Chat, "qwen-vl", testOnlyResponse); state != "valid" || requests != 2 {
		t.Fatalf("disguised rate limit not retried once: %d requests, %s (%s)", requests, state, reason)
	}
	requests = 0
	send = func(_ context.Context, _ string, _ []byte) (*http.Response, error) {
		requests++
		return reply(rateError), nil
	}
	if state, _ := testModelResponse(context.Background(), send, protocol.Chat, "qwen-vl", testOnlyResponse); state != stateLimited || requests != 2 {
		t.Fatalf("persistent disguised rate limit: %d requests, %s", requests, state)
	}
	// A canned "model overloaded, try again later" reply is transient: one
	// retry, then inconclusive - never a failed agent or echo challenge.
	for _, mode := range []string{testOnlyResponse, testCreateFile} {
		requests = 0
		send = func(_ context.Context, _ string, _ []byte) (*http.Response, error) {
			requests++
			return reply("模型「Qwen/Qwen3-4B-Instruct-2507」的请求负载过高，请稍后再试。"), nil
		}
		if state, reason := testModelResponse(context.Background(), send, protocol.Chat, "Qwen/Qwen3-4B-Instruct-2507", mode); state != "unknown" || requests != 2 {
			t.Fatalf("%s: overload notice: %d requests, %s (%s)", mode, requests, state, reason)
		}
	}
}

func TestCatalogWithMetaRoutersIsStillComplete(t *testing.T) {
	for body, want := range map[string]string{
		`{"data":[{"id":"openrouter/auto"},{"id":"gpt-test"}]}`: "valid",
		`{"data":[{"id":"auto"},{"id":"*"}]}`:                   "unknown",
		`{"data":[{"id":""},{"id":"gpt-test"}]}`:                "unknown",
	} {
		send := func(context.Context, string, []byte) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		if _, got, reason := testCatalog(context.Background(), send); got != want {
			t.Fatalf("%s: got %s (%s), want %s", body, got, reason, want)
		}
	}
}

func TestCatalogHintsFromProviderMetadata(t *testing.T) {
	var items []map[string]any
	_ = json.Unmarshal([]byte(`[
		{"id":"chat-model","supported_endpoint_types":["openai","image-generation"]},
		{"id":"image-only","supported_endpoint_types":["image-generation"]},
		{"id":"dall-e-3-3.0","capabilities":{"chat_completion":false,"completion":false,"inference":true}},
		{"id":"gpt-4o","capabilities":{"chat_completion":true}},
		{"id":"codestral-embed","capabilities":{"completion_chat":false}},
		{"id":"auto-debug","available":false,"enabled":false},
		{"id":"painter","architecture":{"output_modalities":["image"]}},
		{"id":"writer","architecture":{"output_modalities":["text"]}}
	]`), &items)
	hints := catalogHints(items)
	want := map[string]string{"image-only": "nonchat", "dall-e-3-3.0": "nonchat", "codestral-embed": "nonchat", "auto-debug": "unavailable", "painter": "nonchat"}
	got := map[string]string{}
	for id, h := range hints {
		got[id] = "nonchat"
		if h.unavailable {
			got[id] = "unavailable"
		}
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestCredentialEvidenceRules(t *testing.T) {
	rejection := []byte(`{"error":{"message":"Invalid API key provided."}}`)
	completion := []byte(`{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hi"},"finish_reason":"stop"}]}`)
	newEvidence := func() *credentialEvidence { return &credentialEvidence{rejectedModels: map[string]bool{}} }

	ev := newEvidence()
	for i := 0; i < 2; i++ {
		ev.observe("probe", protocol.Chat, "", 401, rejection, true)
		ev.observe("catalog", "models", "", 401, rejection, true)
	}
	if !ev.rejected(0) {
		t.Fatal("probes and catalog that all refuse the key were not enough without models")
	}
	ev.observe("catalog", "models", "", 200, []byte(`{"data":[]}`), true)
	if ev.rejected(0) {
		t.Fatal("an accepted catalog request must clear probe-only rejection")
	}

	ev = newEvidence()
	ev.observe("catalog", "models", "", 200, []byte(`{"data":[{"id":"a"}]}`), true) // public catalog
	ev.observe("inference", protocol.Chat, "a", 401, rejection, true)
	ev.observe("inference", protocol.Chat, "a", 401, rejection, true)
	if ev.rejected(2) {
		t.Fatal("two refusals for one model are not enough while another model is untested")
	}
	if !ev.rejected(1) {
		t.Fatal("a single testable model refused twice is enough")
	}
	ev.observe("inference", protocol.Chat, "b", 401, rejection, true)
	if !ev.rejected(2) {
		t.Fatal("refusals across two models did not reject the key")
	}
	ev.observe("inference", protocol.Chat, "c", 200, completion, true)
	if ev.rejected(2) {
		t.Fatal("an accepted completion must clear the rejection")
	}
	ev = newEvidence()
	ev.observe("inference", protocol.Chat, "a", 401, rejection, true)
	ev.observe("inference", protocol.Chat, "b", 401, rejection, true)
	ev.observe("inference", protocol.Chat, "c", 404, []byte(`{"error":{"code":"model_not_found"}}`), true)
	if ev.rejected(3) {
		t.Fatal("a reply that got past authentication must clear the rejection")
	}
	ev = newEvidence()
	ev.observe("inference", protocol.Chat, "a", 503, []byte(`{"error":{"message":"Invalid API key"}}`), true)
	ev.observe("inference", protocol.Chat, "b", 502, rejection, true)
	if ev.rejections != 0 || ev.rejected(2) {
		t.Fatal("5xx replies are never credential evidence")
	}

	// OpenAI with a dead key on a wildcard upstream: the chat probe and the
	// catalog refuse it; /messages is missing and the alternate header style
	// is "missing bearer token" - both neutral, not acceptance.
	ev = newEvidence()
	ev.observe("probe", protocol.Chat, "", 401, []byte(`{"error":{"code":"invalid_api_key","message":"Incorrect API key provided: sk-x."}}`), true)
	ev.observe("probe", protocol.Messages, "", 404, nil, true)
	ev.observe("catalog", "models", "", 401, []byte(`{"error":{"code":"invalid_api_key","message":"Incorrect API key provided: sk-x."}}`), true)
	ev.observe("catalog", "models", "", 401, []byte(`{"error":{"message":"Missing bearer token in header"}}`), true)
	if !ev.rejected(0) {
		t.Fatal("explicit probe and catalog refusals with only neutral replies were not enough")
	}
	// Overloaded probes leave only the catalog: two refusals from one endpoint
	// without a chat probe stay inconclusive.
	ev = newEvidence()
	ev.observe("probe", protocol.Chat, "", 503, []byte(`{"error":{"message":"system cpu overloaded"}}`), true)
	ev.observe("probe", protocol.Messages, "", 503, []byte(`{"error":{"message":"system cpu overloaded"}}`), true)
	ev.observe("catalog", "models", "", 401, []byte(`{"error":{"message":"Invalid token (request id: 1)"}}`), true)
	ev.observe("catalog", "models", "", 401, []byte(`{"error":{"message":"Invalid token (request id: 2)"}}`), true)
	if ev.rejected(0) {
		t.Fatal("catalog-only refusals during an outage removed a key")
	}
	// "Missing or invalid" answers to an x-api-key header may only mean the
	// provider expected a bearer token; they never count against the key.
	ev = newEvidence()
	missingOrInvalid := []byte(`{"error":{"message":"the API key or AK/SK in the request is missing or invalid","type":"Unauthorized"}}`)
	ev.observe("probe", protocol.Messages, "", 401, missingOrInvalid, false)
	ev.observe("catalog", "models", "", 401, missingOrInvalid, false)
	ev.observe("inference", protocol.Messages, "a", 401, missingOrInvalid, false)
	ev.observe("inference", protocol.Messages, "b", 401, missingOrInvalid, false)
	if ev.rejections != 0 || ev.rejected(2) {
		t.Fatal("ambiguous x-api-key refusals removed a key")
	}
	ev.observe("probe", protocol.Chat, "", 401, missingOrInvalid, true)
	ev.observe("catalog", "models", "", 401, missingOrInvalid, true)
	if !ev.rejected(0) || ev.rejections != 2 {
		t.Fatal("bearer refusals with the same wording were not counted")
	}
	// A request-shape diagnostic from the probe suggests authentication passed.
	ev = newEvidence()
	ev.observe("probe", protocol.Chat, "", 400, []byte(`{"error":{"message":"messages: Invalid input: expected array"}}`), true)
	ev.observe("catalog", "models", "", 401, rejection, true)
	ev.observe("catalog", "models", "", 401, rejection, true)
	ev.observe("probe", protocol.Messages, "", 401, rejection, true)
	if ev.rejected(0) {
		t.Fatal("a probe that got past authentication must keep the key")
	}
}

func TestBatchRemovesOnlyExplicitlyRejectedCredential(t *testing.T) {
	var mu sync.Mutex
	inference := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		if key == "" {
			key = r.Header.Get("X-Api-Key")
		}
		if key == "dead-secret" {
			w.WriteHeader(401)
			_, _ = io.WriteString(w, `{"error":{"message":"Invalid API key provided.","type":"invalid_request_error"}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"},{"id":"gpt-b"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		inference[key]++
		mu.Unlock()
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"good-secret", "dead-secret"}, Models: []string{"gpt-a"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"rejected_keys":1`) || !strings.Contains(w.Body.String(), `"ok_count":1`) || strings.Contains(w.Body.String(), "dead-secret") {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	if up := cfg.Get().Upstreams[0]; !reflect.DeepEqual(up.APIKeys, []string{"good-secret"}) {
		t.Fatalf("wrong credentials retained: %v", up.APIKeys)
	}
	if inference["good-secret"] != 2 {
		t.Fatalf("healthy credential not fully tested: %v", inference)
	}
}

func TestBatchPublicCatalogDoesNotHideRejectedKey(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"},{"id":"gpt-b"},{"id":"gpt-c"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		seen[body["model"].(string)]++
		mu.Unlock()
		w.WriteHeader(401)
		_, _ = io.WriteString(w, `{"error":{"code":"invalid_api_key","message":"Incorrect API key provided: 40d854*****7922.","type":"authentication_error"}}`)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"dead"}, Models: []string{"gpt-a"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"tool_call"},"confirm":true}`)
	mu.Lock()
	defer mu.Unlock()
	// gpt-a is refused twice (confirmation), gpt-b once more; gpt-c is skipped.
	if w.Code != 200 || len(cfg.Get().Upstreams) != 0 || !reflect.DeepEqual(seen, map[string]int{"gpt-a": 2, "gpt-b": 1}) {
		t.Fatalf("rejected key not removed or tested too much: %v %s", seen, w.Body.String())
	}
}

func TestBatchKeepsKeyOnRelayedOrAmbiguousAuthErrors(t *testing.T) {
	for _, body := range []string{
		`{"error":{"code":"x","message":"Invalid API key (request id: 1)","type":"bad_response_status_code"}}`,
		`{"error":{"message":"unauthorized client detected, contact support"},"type":"unauthorized_client_error"}`,
		`Unauthorized`,
	} {
		api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/models") {
				_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"},{"id":"gpt-b"}]}`)
				return
			}
			var request map[string]any
			_ = json.NewDecoder(r.Body).Decode(&request)
			if batchProbe(w, r, request) {
				return
			}
			w.WriteHeader(401)
			_, _ = io.WriteString(w, body)
		}))
		s, cfg := testServer(t)
		if err := cfg.Update(func(c *config.Config) error {
			c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"maybe-good"}, Models: []string{"gpt-a"}}}
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		before := cfg.Get()
		w := runBatch(t, s, `{"tasks":{"delete_invalid":true},"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
		api.Close()
		if w.Code != 200 || cfg.Get() != before || !strings.Contains(w.Body.String(), `"unknown_count":1`) {
			t.Fatalf("%s: ambiguous auth error changed config: %s", body, w.Body.String())
		}
	}
}

func TestBatchModelPlanRestrictionDoesNotStopUpstream(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"glm-a"},{"id":"glm-b-flashx"},{"id":"glm-c"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		model := body["model"].(string)
		mu.Lock()
		seen[model]++
		mu.Unlock()
		if model == "glm-b-flashx" {
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"code":"1311","message":"Your current subscription plan does not yet include access to GLM-B-FlashX"}}`)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"glm-a"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"ignore_limited":true,"tasks":{"delete_invalid":true},"checks":{"responses":true,"mode":"tool_call"},"confirm":true}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok_count":1`) || !strings.Contains(w.Body.String(), `"ignored_count":0`) || !strings.Contains(w.Body.String(), `"restricted":1`) || seen["glm-c"] != 1 || seen["glm-b-flashx"] != 1 {
		t.Fatalf("plan restriction stopped or ignored a working upstream: %v %s", seen, w.Body.String())
	}
	if cfg.Get() != before {
		t.Fatal("a plan-restricted route was blocked or the credential removed")
	}
}

func TestBatchCannedBalanceReplyIsALimit(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"claude-a"},{"id":"claude-b"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		_, _ = io.WriteString(w, `{"content":[{"text":"⚠️ Insufficient balance. Please top up your account to continue using the API.","type":"text"}],"id":"msg_balance","role":"assistant","stop_reason":"end_turn","type":"message","usage":{"input_tokens":0,"output_tokens":0}}`)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"claude-a"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"ignore_limited":true,"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	if w.Code != 200 || cfg.Get() != before || !strings.Contains(w.Body.String(), `"ignored_count":1`) {
		t.Fatalf("canned balance notice treated as a model failure: %s", w.Body.String())
	}
}

func TestBatchRechecksFailuresOnceProtocolIsConfirmed(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"a-missing"},{"id":"b-good"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body["messages"] == nil {
			// Inconclusive schema probe: the model is checked first.
			if strings.HasSuffix(r.URL.Path, "/messages") {
				w.WriteHeader(404)
				return
			}
			w.WriteHeader(400)
			_, _ = io.WriteString(w, `{"error":{"message":"model field is required"}}`)
			return
		}
		model := body["model"].(string)
		mu.Lock()
		seen[model]++
		mu.Unlock()
		if model == "a-missing" {
			w.WriteHeader(404)
			_, _ = io.WriteString(w, `{"error":{"code":"model_not_found","message":"model is not found"}}`)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"a-missing"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	mu.Lock()
	defer mu.Unlock()
	up := cfg.Get().Upstreams[0]
	if w.Code != 200 || seen["a-missing"] != 2 || seen["b-good"] != 1 || !up.KeyModelBlocked("fixture-key", "a-missing") || up.KeyModelBlocked("fixture-key", "b-good") || len(up.APIKeys) != 1 {
		t.Fatalf("early failure not re-checked after the protocol was proven: %v %s", seen, w.Body.String())
	}
}

func TestBatchTimeoutMemoAndUnresponsiveEndpoint(t *testing.T) {
	previous := testRequestTimeout
	testRequestTimeout = 60 * time.Millisecond
	defer func() { testRequestTimeout = previous }()
	for _, tc := range []struct {
		name    string
		keys    int
		catalog string
		want    map[string]int
	}{
		// A route that times out for two credentials is not retried for more.
		{"memo", 4, `{"data":[{"id":"fast"},{"id":"slow"}]}`, map[string]int{"fast": 4, "slow": 2}},
		// Five consecutive timeouts stop the remaining routes of the endpoint.
		{"unresponsive", 1, `{"data":[{"id":"slow-1"},{"id":"slow-2"},{"id":"slow-3"},{"id":"slow-4"},{"id":"slow-5"},{"id":"slow-6"},{"id":"slow-7"}]}`, map[string]int{"slow-1": 1, "slow-2": 1, "slow-3": 1, "slow-4": 1, "slow-5": 1}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			seen := map[string]int{}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/models") {
					_, _ = io.WriteString(w, tc.catalog)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if batchProbe(w, r, body) {
					return
				}
				model := body["model"].(string)
				mu.Lock()
				seen[model]++
				mu.Unlock()
				if strings.HasPrefix(model, "slow") {
					<-r.Context().Done()
					return
				}
				batchModelReply(w, body, protocol.Chat)
			}))
			defer api.Close()
			s, cfg := testServer(t)
			keys := []string{}
			for i := 0; i < tc.keys; i++ {
				keys = append(keys, fmt.Sprintf("key-%d", i))
			}
			if err := cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: keys, Models: []string{"fast"}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := cfg.Get()
			w := runBatch(t, s, `{"tasks":{"delete_invalid":true},"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
			mu.Lock()
			defer mu.Unlock()
			if w.Code != 200 || !reflect.DeepEqual(seen, tc.want) || cfg.Get() != before {
				t.Fatalf("timeouts retried without bound or changed config: %v %s", seen, w.Body.String())
			}
		})
	}
}

func TestBatchRetriesPerMinuteRateLimitOnce(t *testing.T) {
	var mu sync.Mutex
	calls := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		calls++
		first := calls == 1
		mu.Unlock()
		if first {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(429)
			_, _ = io.WriteString(w, `{"error":{"message":"Rate limit reached","type":"rate_limit_exceeded"}}`)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"gpt-a"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"ignore_limited":true,"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	if w.Code != 200 || calls != 2 || !strings.Contains(w.Body.String(), `"ok_count":1`) || !strings.Contains(w.Body.String(), `"limited_keys":0`) {
		t.Fatalf("per-minute limit not retried: calls=%d %s", calls, w.Body.String())
	}
}

func TestBatchTasksForFullyRejectedUpstream(t *testing.T) {
	for _, tc := range []struct{ name, tasks, want string }{
		{"no-task", `{}`, "removed"},
		{"delete", `{"delete_invalid":true}`, "removed"},
		{"disable", `{"disable_invalid":true}`, "disabled"},
		{"hide", `{"hide_invalid":true}`, "hidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(401)
				_, _ = io.WriteString(w, `{"code":"x","message":"Invalid API key"}`)
			}))
			defer api.Close()
			s, cfg := testServer(t)
			if err := cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"dead-a", "dead-b"}, Models: []string{"*"}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			w := runBatch(t, s, `{"tasks":`+tc.tasks+`,"checks":{"responses":true,"mode":"tool_call"},"confirm":true}`)
			if w.Code != 200 || !strings.Contains(w.Body.String(), `"fail_count":1`) || !strings.Contains(w.Body.String(), `"rejected_keys":2`) {
				t.Fatalf("%d %s", w.Code, w.Body.String())
			}
			ups := cfg.Get().Upstreams
			switch tc.want {
			case "removed":
				if len(ups) != 0 {
					t.Fatal("fully rejected upstream retained")
				}
			case "disabled", "hidden":
				// Reversible tasks keep the credentials so the user can review them.
				if len(ups) != 1 || len(ups[0].APIKeys) != 2 || ups[0].Enabled != (tc.want == "hidden") || ups[0].HiddenInvalid != (tc.want == "hidden") {
					t.Fatalf("task not applied reversibly: %+v", ups)
				}
			}
		})
	}
}

func TestListModeRemovesRejectedKeysOnlyWithDeleteTask(t *testing.T) {
	for _, task := range []string{"", "delete_invalid"} {
		t.Run("task="+task, func(t *testing.T) {
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ") == "dead" || r.Header.Get("X-Api-Key") == "dead" {
					w.WriteHeader(401)
					_, _ = io.WriteString(w, `{"error":{"message":"Invalid token (request id: 1)","type":"new_api_error"}}`)
					return
				}
				if strings.HasSuffix(r.URL.Path, "/models") {
					_, _ = io.WriteString(w, `{"data":[{"id":"gpt-a"}]}`)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				if !batchProbe(w, r, body) {
					t.Error("list mode made an inference request")
				}
			}))
			defer api.Close()
			s, cfg := testServer(t)
			if err := cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"good", "dead"}, Models: []string{"gpt-a"}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			body := `{"checks":{"models":true,"mode":"list_models"}}`
			if task != "" {
				body = `{"tasks":{"` + task + `":true},"checks":{"models":true,"mode":"list_models"},"confirm":true}`
			}
			w := runBatch(t, s, body)
			keys := cfg.Get().Upstreams[0].APIKeys
			want := []string{"good", "dead"}
			if task != "" {
				want = []string{"good"}
			}
			if w.Code != 200 || !reflect.DeepEqual(keys, want) || !strings.Contains(w.Body.String(), `"rejected_keys":1`) {
				t.Fatalf("keys=%v %s", keys, w.Body.String())
			}
		})
	}
}

func TestBatchUnavailableCatalogEntriesAreSkipped(t *testing.T) {
	var mu sync.Mutex
	seen := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"grade-b","available":true},{"id":"grade-c-debug","available":false,"enabled":false},{"id":"painter","supported_endpoint_types":["image-generation"]}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		mu.Lock()
		seen[body["model"].(string)]++
		mu.Unlock()
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"grade-b"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"only_response"},"confirm":true}`)
	mu.Lock()
	defer mu.Unlock()
	if w.Code != 200 || !reflect.DeepEqual(seen, map[string]int{"grade-b": 1}) || !strings.Contains(w.Body.String(), `"skipped":2`) {
		t.Fatalf("catalog metadata ignored: %v %s", seen, w.Body.String())
	}
}
