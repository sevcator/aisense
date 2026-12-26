package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path"
	"reflect"
	"strings"
	"sync"
	"testing"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

// batchModelReply answers the randomized probe, never a legacy canned greeting.
func batchModelReply(w http.ResponseWriter, body map[string]any, op string) {
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(probeReplyBody(body, op))
}

func probeReplyBody(body map[string]any, op string) []byte {
	encoded, _ := json.Marshal(body)
	var request struct {
		Messages []struct {
			Role    string
			Content json.RawMessage
		}
		Tools []struct {
			Name     string
			Function struct{ Name string }
		}
	}
	if json.Unmarshal(encoded, &request) != nil {
		return []byte(`{}`)
	}
	var prompt string
	for _, message := range request.Messages {
		if message.Role != "user" {
			continue
		}
		candidate := ""
		if json.Unmarshal(message.Content, &candidate) != nil {
			var blocks []struct{ Type, Text string }
			if json.Unmarshal(message.Content, &blocks) != nil {
				return []byte(`{}`)
			}
			for _, block := range blocks {
				if block.Type == "text" {
					candidate += block.Text
				}
			}
		}
		if strings.HasPrefix(candidate, "Reply with exactly this string and nothing else: ") || strings.HasPrefix(candidate, "Calculate ") || strings.Contains(candidate, `"filePath"`) {
			prompt = candidate
		}
	}
	const prefix = "Reply with exactly this string and nothing else: "
	text, tool := "", ""
	var args map[string]string
	if strings.HasPrefix(prompt, prefix) {
		text = strings.TrimPrefix(prompt, prefix)
	} else {
		if len(request.Tools) == 0 {
			return []byte(`{}`)
		}
		tool = request.Tools[0].Name
		if tool == "" {
			tool = request.Tools[0].Function.Name
		}
		if tool == "complete_task" {
			var left, right int
			if _, err := fmt.Sscanf(prompt, "Calculate %d + %d.", &left, &right); err != nil {
				return []byte(`{}`)
			}
			fields := strings.Fields(prompt)
			args = map[string]string{"taskId": strings.TrimSuffix(fields[len(fields)-1], "."), "result": fmt.Sprint(left + right)}
		} else {
			var file struct{ FilePath, Content string }
			if json.Unmarshal([]byte(prompt[strings.LastIndexByte(prompt, '\n')+1:]), &file) != nil || file.FilePath == "" {
				return []byte(`{}`)
			}
			switch tool {
			case "write":
				args = map[string]string{"filePath": file.FilePath, "content": file.Content}
			case "apply_patch":
				patch := "*** Begin Patch\n*** Add File: " + file.FilePath + "\n"
				for _, line := range strings.Split(strings.TrimSuffix(file.Content, "\n"), "\n") {
					patch += "+" + line + "\n"
				}
				args = map[string]string{"patchText": patch + "*** End Patch"}
			default:
				return []byte(`{}`)
			}
		}
	}
	var reply map[string]any
	if op == protocol.Messages {
		block := map[string]any{"type": "text", "text": text}
		stop := "end_turn"
		if tool != "" {
			block = map[string]any{"type": "tool_use", "id": "tool-probe", "name": tool, "input": args}
			stop = "tool_use"
		}
		reply = map[string]any{"type": "message", "role": "assistant", "content": []any{block}, "stop_reason": stop}
	} else {
		message := map[string]any{"role": "assistant", "content": text}
		stop := "stop"
		if tool != "" {
			arguments, _ := json.Marshal(args)
			message["content"] = nil
			message["tool_calls"] = []any{map[string]any{"id": "call-probe", "type": "function", "function": map[string]any{"name": tool, "arguments": string(arguments)}}}
			stop = "tool_calls"
		}
		reply = map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"index": 0, "message": message, "finish_reason": stop}}}
	}
	encoded, _ = json.Marshal(reply)
	return encoded
}

func TestModelProbeSchemaAndFreshPayloads(t *testing.T) {
	for _, tc := range []struct{ raw, mode, tool string }{
		{"provider/gpt-5", "", ""},
		{"claude-sonnet-4", testOnlyResponse, ""},
		{"claude-sonnet-4", testCreateFile, "write"},
		{"provider/GPT-5", testCreateFile, "apply_patch"},
		{"gpt-4.1", testCreateFile, "write"},
		{"gpt-4o", testCreateFile, "write"},
		{"gpt-oss-120b", testCreateFile, "write"},
		{"provider/gpt-5-oss", testCreateFile, "write"},
		{"opaque-model", testCreateFile, "write"},
	} {
		t.Run(tc.raw+"/"+tc.mode, func(t *testing.T) {
			seen := map[string]bool{}
			for retry := 0; retry < 3; retry++ {
				body, p := newModelTestProbe(tc.raw, tc.mode)
				var request map[string]any
				if err := json.Unmarshal(body, &request); err != nil {
					t.Fatal(err)
				}
				if request["model"] != tc.raw || request["stream"] != false || request["max_tokens"] != float64(2048) || p.tool != tc.tool {
					t.Fatalf("wrong probe schema: %s; probe=%+v", body, p)
				}
				if !strings.HasPrefix(p.reply, "probe-") || seen[p.reply] {
					t.Fatal("response challenge reused on retry")
				}
				seen[p.reply] = true
				messages := request["messages"].([]any)
				if tc.tool == "" {
					if len(messages) != 1 || messages[0].(map[string]any)["content"] != "Reply with exactly this string and nothing else: "+p.reply || request["tools"] != nil || p.filePath != "" || p.content != "" || p.patch != "" {
						t.Fatalf("response-only probe contains file/tool work: %s", body)
					}
				} else {
					if len(messages) != 2 || request["tool_choice"] != "auto" || !strings.HasPrefix(p.filePath, "/probe-workspace/agent-") || !strings.HasSuffix(p.content, "\n") || seen[p.filePath] || seen[p.content] {
						t.Fatalf("file path/content not fresh and complete: %+v", p)
					}
					seen[p.filePath], seen[p.content] = true, true
					switch path.Ext(p.filePath) {
					case ".txt", ".md", ".csv", ".tsv", ".rtf", ".json":
					default:
						t.Fatalf("unexpected file format: %s", p.filePath)
					}
					prompt := messages[1].(map[string]any)["content"].(string)
					var file map[string]string
					if err := json.Unmarshal([]byte(prompt[strings.LastIndexByte(prompt, '\n')+1:]), &file); err != nil || file["filePath"] != p.filePath || file["content"] != p.content {
						t.Fatal("file prompt does not preserve its JSON payload")
					}
					tools := request["tools"].([]any)
					if len(tools) != 3 {
						t.Fatal("probe must expose its requested action plus isolated glob/read tools")
					}
					definition := tools[0].(map[string]any)
					function := definition["function"].(map[string]any)
					schema := function["parameters"].(map[string]any)
					properties := schema["properties"].(map[string]any)
					required := []any{"filePath", "content"}
					if p.tool == "apply_patch" {
						required = []any{"patchText"}
					}
					if definition["type"] != "function" || function["name"] != p.tool || schema["type"] != "object" || schema["additionalProperties"] != false || !reflect.DeepEqual(schema["required"], required) || len(properties) != len(required) {
						t.Fatalf("wrong OpenCode tool schema: %#v", definition)
					}
					for _, key := range required {
						if properties[key.(string)].(map[string]any)["type"] != "string" {
							t.Fatal("tool arguments must be strings")
						}
					}
				}
				for _, op := range []string{protocol.Chat, protocol.Messages} {
					converted := body
					if op == protocol.Messages {
						var err error
						converted, err = protocol.Request(body, "openai")
						if err != nil {
							t.Fatal(err)
						}
					}
					if err := json.Unmarshal(converted, &request); err != nil {
						t.Fatal(err)
					}
					w := httptest.NewRecorder()
					batchModelReply(w, request, op)
					if state, reason := p.validate(op, w.Body.Bytes()); state != "valid" {
						t.Fatalf("%s fixture did not answer probe: %s: %s", op, state, reason)
					}
				}
			}
		})
	}
}

func TestModelProbeFileFormats(t *testing.T) {
	for _, file := range []struct{ ext, content string }{
		{"txt", "Text with \"quotes\" and C:\\probe\n\nFinal line\n"},
		{"md", "# Probe\n\n| Item | Quantity |\n| --- | --- |\n| sample | 7 |\n"},
		{"csv", "item,quantity\n\"sample, quoted\",7\n"},
		{"tsv", "item\tquantity\nsample\t7\n"},
		{"rtf", "{\\rtf1\\ansi Probe\\par Sample: 7\\par}\n"},
		{"json", "{\"item\":\"sample\",\"quantity\":7,\"note\":\"line\\nnext\"}\n"},
	} {
		for _, tool := range []string{"write", "apply_patch"} {
			for _, op := range []string{protocol.Chat, protocol.Messages} {
				t.Run(file.ext+"/"+tool+"/"+op, func(t *testing.T) {
					p := modelTestProbe{tool: tool, filePath: "/probe-workspace/test." + file.ext, content: file.content}
					p.patch = "*** Begin Patch\n*** Add File: " + p.filePath + "\n+" + strings.ReplaceAll(strings.TrimSuffix(p.content, "\n"), "\n", "\n+") + "\n*** End Patch"
					payload, _ := json.Marshal(map[string]string{"filePath": p.filePath, "content": p.content})
					request := map[string]any{"messages": []any{map[string]any{"role": "user", "content": "Create the new file described by this JSON object.\n" + string(payload)}}, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": tool}}}}
					if state, reason := p.validate(op, probeReplyBody(request, op)); state != "valid" {
						t.Fatalf("format/whitespace did not round-trip: %s: %s", state, reason)
					}
				})
			}
		}
	}
}

func TestModelProbeOnlyResponseValidation(t *testing.T) {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		body, p := newModelTestProbe("opaque-model", testOnlyResponse)
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		for _, tc := range []struct{ name, want string }{
			{"exact", "valid"}, {"text-blocks", "valid"}, {"canned-metadata", "valid"},
			{"hello", "invalid"}, {"prose", "invalid"}, {"whitespace", "valid"}, {"canned-text", "invalid"},
			{"empty-text", "unknown"}, {"empty-envelope", "unknown"}, {"error-envelope", "unknown"},
			{"wrong-role", "unknown"}, {"unsupported-block", "unknown"},
			{"length", "unknown"}, {"max_tokens", "unknown"}, {"content_filter", "unknown"}, {"refusal", "unknown"}, {"pause_turn", "unknown"},
		} {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				var reply map[string]any
				_ = json.Unmarshal(probeReplyBody(request, op), &reply)
				message, stopContainer, stopKey := reply, reply, "stop_reason"
				if op == protocol.Chat {
					stopContainer = reply["choices"].([]any)[0].(map[string]any)
					message = stopContainer["message"].(map[string]any)
					stopKey = "finish_reason"
				}
				setText := func(text string) {
					message["content"] = text
					if op == protocol.Messages {
						message["content"] = []any{map[string]any{"type": "text", "text": text}}
					}
				}
				switch tc.name {
				case "text-blocks":
					message["content"] = []any{map[string]any{"type": "text", "text": p.reply[:6]}, map[string]any{"type": "text", "text": p.reply[6:]}}
				case "canned-metadata":
					reply["id"], reply["model"] = "9router Gateway", "Gateway status: Operational"
				case "hello":
					setText("hello")
				case "prose":
					setText("Here is the answer: " + p.reply)
				case "whitespace":
					setText(" \n" + p.reply + "\n")
				case "canned-text":
					setText("Successfully processed prompt; Gateway status: Operational")
				case "empty-text":
					setText("")
				case "empty-envelope":
					reply = map[string]any{}
				case "error-envelope":
					reply["error"] = map[string]any{"message": "not generated"}
				case "wrong-role":
					message["role"] = "user"
				case "unsupported-block":
					message["content"] = []any{map[string]any{"type": "image", "text": p.reply}}
				case "length", "max_tokens", "content_filter", "refusal", "pause_turn":
					stopContainer[stopKey] = tc.name
				}
				encoded, _ := json.Marshal(reply)
				if state, reason := p.validate(op, encoded); state != tc.want || reason == "" {
					t.Fatalf("got %s (%s), want %s", state, reason, tc.want)
				}
			})
		}
	}
}

func TestModelProbeToolValidation(t *testing.T) {
	for _, raw := range []string{"claude-test", "provider/gpt-5"} {
		body, p := newModelTestProbe(raw, testCreateFile)
		var request map[string]any
		_ = json.Unmarshal(body, &request)
		expected := map[string]any{"filePath": p.filePath, "content": p.content}
		field := "filePath"
		if p.tool == "apply_patch" {
			expected, field = map[string]any{"patchText": p.patch}, "patchText"
		}
		arguments := func(change func(map[string]any)) string {
			values := map[string]any{}
			for key, value := range expected {
				values[key] = value
			}
			if change != nil {
				change(values)
			}
			encoded, _ := json.Marshal(values)
			return string(encoded)
		}
		correct := arguments(nil)
		key, _ := json.Marshal(field)
		value, _ := json.Marshal(expected[field])
		for _, op := range []string{protocol.Chat, protocol.Messages} {
			for _, tc := range []struct{ name, args, want string }{
				{"correct", correct, "valid"}, {"thinking", correct, "valid"}, {"canned-metadata", correct, "valid"},
				{"prose", correct, "invalid"}, {"mock-call", correct, "invalid"},
				{"wrong-tool", correct, "invalid"}, {"wrong-tool-case", correct, "invalid"},
				{"missing-id", correct, "invalid"}, {"blank-id", correct, "invalid"}, {"null-id", correct, "invalid"},
				{"extra-call", correct, "invalid"}, {"wrong-wire-type", correct, "invalid"},
				{"truncated-wrong-wire-type", correct, "unknown"},
				{"wrong-path", arguments(func(v map[string]any) {
					v[field] = strings.ReplaceAll(v[field].(string), p.filePath, p.filePath+".wrong")
				}), "invalid"},
				{"wrong-content", arguments(func(v map[string]any) {
					if p.tool == "write" {
						v["content"] = "x" + p.content
					} else {
						v[field] = strings.Replace(p.patch, "\n+", "\n+wrong", 1)
					}
				}), "invalid"},
				// The final newline and CRLF line endings are not file data errors.
				{"missing-final-newline-or-crlf", arguments(func(v map[string]any) {
					if p.tool == "write" {
						v["content"] = strings.TrimSuffix(p.content, "\n")
					} else {
						v[field] = strings.ReplaceAll(p.patch, "\n", "\r\n")
					}
				}), "valid"},
				{"crlf-content", arguments(func(v map[string]any) {
					if p.tool == "write" {
						v["content"] = strings.ReplaceAll(p.content, "\n", "\r\n")
					}
				}), "valid"},
				{"extra-field", arguments(func(v map[string]any) { v["extra"] = "unexpected" }), "invalid"},
				{"missing-field", arguments(func(v map[string]any) { delete(v, field) }), "invalid"},
				{"wrong-field-case", arguments(func(v map[string]any) { v[strings.ToUpper(field)] = v[field]; delete(v, field) }), "invalid"},
				{"null-field", arguments(func(v map[string]any) { v[field] = nil }), "invalid"},
				{"numeric-field", arguments(func(v map[string]any) { v[field] = 7 }), "invalid"},
				{"duplicate-field", strings.TrimSuffix(correct, "}") + "," + string(key) + ":" + string(value) + "}", "invalid"},
				{"null-arguments", "null", "invalid"}, {"array-arguments", "[]", "invalid"},
				{"trailing-object", correct + `{}`, "invalid"}, {"trailing-garbage", correct + `garbage`, "invalid"},
			} {
				t.Run(p.tool+"/"+op+"/"+tc.name, func(t *testing.T) {
					var reply map[string]any
					_ = json.Unmarshal(probeReplyBody(request, op), &reply)
					message := reply
					var call map[string]any
					if op == protocol.Chat {
						message = reply["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
						call = message["tool_calls"].([]any)[0].(map[string]any)
					} else {
						call = reply["content"].([]any)[0].(map[string]any)
					}
					function := call
					if op == protocol.Chat {
						function = call["function"].(map[string]any)
						function["arguments"] = tc.args
					} else {
						function["input"] = "__probe_arguments__"
					}
					want := tc.want
					switch tc.name {
					case "prose", "mock-call":
						text := "Created " + p.filePath
						if tc.name == "mock-call" {
							text = `{"name":"` + p.tool + `","arguments":` + correct + `}`
						}
						message["content"], message["tool_calls"] = text, nil
						if op == protocol.Messages {
							message["content"] = []any{map[string]any{"type": "text", "text": text}}
						}
					case "wrong-tool":
						function["name"] = "shell"
					case "wrong-tool-case":
						function["name"] = strings.ToUpper(p.tool)
					case "missing-id":
						delete(call, "id")
					case "blank-id":
						call["id"] = " \n"
					case "null-id":
						call["id"] = nil
					case "extra-call":
						if op == protocol.Chat {
							message["tool_calls"] = []any{call, call}
						} else {
							message["content"] = []any{call, call}
						}
					case "wrong-wire-type", "truncated-wrong-wire-type":
						if op == protocol.Chat {
							function["arguments"] = expected // OpenAI requires a JSON string, not an object.
						} else {
							function["input"] = correct // Anthropic requires an object, not a JSON string.
						}
						if tc.name == "truncated-wrong-wire-type" {
							if op == protocol.Chat {
								reply["choices"].([]any)[0].(map[string]any)["finish_reason"] = "length"
							} else {
								reply["stop_reason"] = "max_tokens"
							}
						}
					case "thinking":
						if op == protocol.Messages {
							message["content"] = []any{map[string]any{"type": "thinking"}, map[string]any{"type": "redacted_thinking"}, call}
						}
					case "canned-metadata":
						reply["model"] = "9router Gateway: successfully processed prompt"
					case "trailing-object", "trailing-garbage":
						if op == protocol.Messages {
							want = "unknown" // Trailing input also makes the outer Messages JSON malformed.
						}
					}
					encoded, _ := json.Marshal(reply)
					if op == protocol.Messages {
						encoded = []byte(strings.Replace(string(encoded), `"__probe_arguments__"`, tc.args, 1))
					}
					if state, reason := p.validate(op, encoded); state != want || reason == "" {
						t.Fatalf("got %s (%s), want %s", state, reason, want)
					}
				})
			}
		}
	}
}

func TestModelProbeResponseRoundTrip(t *testing.T) {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		for _, raw := range []string{"provider/gpt-5", "claude-test"} {
			for _, mode := range []string{testOnlyResponse, testToolCall, testCreateFile} {
				t.Run(op+"/"+raw+"/"+mode, func(t *testing.T) {
					seen := map[string]bool{}
					send := func(_ context.Context, gotOp string, body []byte) (*http.Response, error) {
						var request map[string]any
						if err := json.Unmarshal(body, &request); err != nil {
							t.Fatal(err)
						}
						if gotOp != op || request["model"] != raw || seen[string(body)] {
							t.Fatal("protocol/raw model changed or confirmation reused the prompt")
						}
						seen[string(body)] = true
						if mode == testCreateFile && op == protocol.Messages {
							tool := request["tools"].([]any)[0].(map[string]any)
							if tool["input_schema"] == nil || tool["function"] != nil || request["system"] == nil {
								t.Fatal("Messages request did not convert the OpenCode tool/system schema")
							}
						}
						w := httptest.NewRecorder()
						batchModelReply(w, request, op)
						return w.Result(), nil
					}
					for retry := 0; retry < 2; retry++ {
						if state, reason := testModelResponse(context.Background(), send, op, raw, mode); state != "valid" {
							t.Fatalf("round-trip failed: %s: %s", state, reason)
						}
					}
				})
			}
		}
	}
}

func TestModelProbeExplicitErrors(t *testing.T) {
	for _, tc := range []struct {
		status               int
		body, response, file string
	}{
		{404, `{"error":{"code":"model_not_found"}}`, "invalid", "invalid"},
		{410, `{"error":{"type":"model_retired"}}`, "invalid", "invalid"},
		{400, `{"error":{"message":"tool calling is not supported"}}`, "unknown", "invalid"},
		{422, `{"error":{"message":"unsupported function calling"}}`, "unknown", "invalid"},
		{400, `{"error":{"code":"unsupported_operation"}}`, "skipped", "skipped"},
		{400, `{"error":{"message":"not a chat model; embedding only"}}`, "skipped", "skipped"},
		{404, `{"error":{"code":"model_not_found","message":"access denied"}}`, "unknown", "unknown"},
		{403, `{"error":{"message":"tool calling is not supported"}}`, "unknown", "unknown"},
		{200, `{"error":{"code":"model_not_found"}}`, "unknown", "unknown"},
		{405, `{}`, "skipped", "skipped"}, {501, `{}`, "skipped", "skipped"},
	} {
		for _, mode := range []string{testOnlyResponse, testCreateFile} {
			t.Run(fmt.Sprintf("%d/%s/%s", tc.status, tc.body, mode), func(t *testing.T) {
				send := func(context.Context, string, []byte) (*http.Response, error) {
					return &http.Response{StatusCode: tc.status, Body: io.NopCloser(strings.NewReader(tc.body))}, nil
				}
				want := tc.response
				if mode == testCreateFile {
					want = tc.file
				}
				if state, reason := testModelResponse(context.Background(), send, protocol.Chat, "opaque-model", mode); state != want || reason == "" {
					t.Fatalf("got %s (%s), want %s", state, reason, want)
				}
			})
		}
	}
}

func TestModelProbeBatchConfirmationAndRecovery(t *testing.T) {
	for _, tc := range []struct {
		name, mode                string
		dual, unconfirmed, retain bool
		chatCalls, messageCalls   int
	}{
		{"fake-response", testOnlyResponse, false, false, false, 2, 0},
		// A claim without a call, repeated after the turn limit and in the fresh
		// echo challenge, is an endpoint that ignores instructions.
		{"prose-file", testCreateFile, false, false, false, 2 * (maxProbeTurns + 1), 0},
		{"unsupported-tools", testCreateFile, false, false, false, 2, 0},
		{"malformed-chat", testCreateFile, false, false, false, 2, 0},
		{"malformed-both", testCreateFile, true, false, false, 2, 2},
		{"confirmation-recovers", testCreateFile, false, false, true, 2, 0},
		{"messages-recovers", testCreateFile, true, false, true, 2, 1},
		// An inconclusive schema probe and only error replies: never confirmed.
		{"unconfirmed-native", testCreateFile, false, true, true, 1, 0},
		// A recognized completion proves the protocol even when the schema
		// probe was inconclusive, so its malformed call can be confirmed.
		{"confirmed-by-completion", testCreateFile, false, true, false, 2, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, cfg := testServer(t)
			var mu sync.Mutex
			calls, seen := map[string]int{}, map[string]bool{}
			api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if strings.HasSuffix(r.URL.Path, "/models") {
					_, _ = io.WriteString(w, `{"data":[{"id":"provider/gpt-5"}]}`)
					return
				}
				var body map[string]any
				_ = json.NewDecoder(r.Body).Decode(&body)
				op := protocol.Chat
				if strings.HasSuffix(r.URL.Path, "/messages") {
					op = protocol.Messages
				}
				if body["messages"] == nil {
					switch {
					case op == protocol.Messages && !tc.dual:
						w.WriteHeader(404)
					case tc.unconfirmed:
						w.WriteHeader(401)
					default:
						w.WriteHeader(400)
						_, _ = io.WriteString(w, `{"error":{"message":"messages must be an array"}}`)
					}
					return
				}
				encoded, _ := json.Marshal(body)
				mu.Lock()
				calls[op]++
				attempt := calls[op]
				if seen[string(encoded)] {
					t.Error("confirmation reused its probe request")
				}
				seen[string(encoded)] = true
				mu.Unlock()
				if len(cfg.Get().Upstreams) != 1 {
					t.Error("upstream removed before confirmations completed")
				}
				if tc.name == "confirmation-recovers" && attempt == 2 || tc.name == "messages-recovers" && op == protocol.Messages {
					batchModelReply(w, body, op)
					return
				}
				if tc.name == "unsupported-tools" {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, `{"error":{"message":"tool calling is not supported"}}`)
				} else if tc.name == "unconfirmed-native" {
					w.WriteHeader(400)
					_, _ = io.WriteString(w, `{"error":{"code":"model_not_found"}}`)
				} else if tc.name == "fake-response" || tc.name == "prose-file" {
					_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"message":{"role":"assistant","content":"hello, I created the file"},"finish_reason":"stop"}]}`)
				} else if op == protocol.Chat {
					_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"bad-call","type":"function","function":{"name":"apply_patch","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
				} else {
					_, _ = io.WriteString(w, `{"type":"message","role":"assistant","content":[{"type":"tool_use","id":"bad-call","name":"apply_patch","input":{}}],"stop_reason":"tool_use"}`)
				}
			}))
			defer api.Close()
			if err := cfg.Update(func(c *config.Config) error {
				c.Upstreams = []*config.Upstream{{ID: "probe", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"editor-model"}}}
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			before := cfg.Get()
			w := runBatch(t, s, fmt.Sprintf(`{"checks":{"responses":true,"mode":%q},"confirm":true}`, tc.mode))
			mu.Lock()
			defer mu.Unlock()
			if w.Code != 200 || calls[protocol.Chat] != tc.chatCalls || calls[protocol.Messages] != tc.messageCalls || (len(cfg.Get().Upstreams) == 1) != tc.retain {
				t.Fatalf("incorrect confirmation/recovery: calls=%v, %d %s", calls, w.Code, w.Body.String())
			}
			if tc.retain && cfg.Get() != before {
				t.Fatal("recovered or unconfirmed model changed config")
			}
		})
	}
}

func TestModelProbeBatchRawModelAndKeyIsolation(t *testing.T) {
	var mu sync.Mutex
	calls := map[string]int{}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"a/gpt-5"},{"id":"b/gpt-5"},{"id":"claude-test"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
		raw := body["model"].(string)
		mu.Lock()
		calls[key+"/"+raw]++
		mu.Unlock()
		if key == "mixed" && raw == "a/gpt-5" {
			_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"bad-call","type":"function","function":{"name":"apply_patch","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
			return
		}
		batchModelReply(w, body, protocol.Chat)
	}))
	defer api.Close()
	s, cfg := testServer(t)
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "probe", Enabled: true, BaseURL: api.URL, APIKeys: []string{"mixed", "healthy"}, Models: []string{"editor-model"}, ModelAliases: map[string][]string{"editor-model": {"a/gpt-5", "b/gpt-5"}}, BlockedModels: []string{"existing-family"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get().Upstreams[0]
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"create_file"},"confirm":true}`)
	if w.Code != 200 || len(cfg.Get().Upstreams) != 1 {
		t.Fatalf("mixed upstream removed: %d %s", w.Code, w.Body.String())
	}
	up := cfg.Get().Upstreams[0]
	want := *before
	want.KeyBlockedModels = map[string][]string{config.KeyFingerprint("mixed"): {"a/gpt-5"}}
	if !reflect.DeepEqual(up, &want) || up.KeyModelBlocked("mixed", "b/gpt-5") || up.KeyModelBlocked("healthy", "a/gpt-5") {
		t.Fatalf("raw/key isolation or original catalog lost: %+v", up)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, key := range []string{"mixed", "healthy"} {
		for _, raw := range []string{"a/gpt-5", "b/gpt-5", "claude-test"} {
			want := 1
			if key == "mixed" && raw == "a/gpt-5" {
				want = 2
			}
			if calls[key+"/"+raw] != want {
				t.Fatalf("wrong per-pair confirmation count: %v", calls)
			}
		}
	}
}

func TestModelProbeBatchRequestContractAndScope(t *testing.T) {
	s, cfg := testServer(t)
	for _, body := range []string{
		`{"checks":{"responses":true,"mode":"create_file"}}`,
		`{"checks":{"responses":true,"mode":"ONLY_RESPONSE"},"confirm":true}`,
		`{"checks":{"responses":true,"mode":"other"},"confirm":true}`,
		`{"checks":{"mode":"create_file"},"confirm":true}`,
		`{"checks":{"responses":true,"include_disabled":true},"confirm":true}`,
	} {
		if w := runBatch(t, s, body); w.Code != 400 {
			t.Fatalf("invalid response contract accepted: %s: %d", body, w.Code)
		}
	}
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"opaque-model"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if !batchProbe(w, r, body) {
			batchModelReply(w, body, protocol.Chat)
		}
	}))
	defer api.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "on", Enabled: true, BaseURL: api.URL + "/on"}, {ID: "off", Enabled: false, BaseURL: api.URL + "/off"}, {ID: "other", Enabled: true, BaseURL: api.URL + "/other"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	for _, tc := range []struct {
		body string
		ids  []string
	}{
		{`{"checks":{"responses":true},"confirm":true}`, []string{"on", "other"}},
		{`{"ids":["off"],"checks":{"responses":true},"confirm":true}`, nil},
		{`{"ids":[" off "],"include_disabled":true,"checks":{"responses":true},"confirm":true}`, []string{"off"}},
		{`{"ids":["on"],"include_disabled":true,"checks":{"responses":true},"confirm":true}`, []string{"on"}},
	} {
		w := runBatch(t, s, tc.body)
		var summary struct {
			Checks  struct{ Mode string }
			Results []struct{ ID string }
		}
		if err := json.Unmarshal(w.Body.Bytes(), &summary); err != nil || w.Code != 200 || summary.Checks.Mode != testOnlyResponse {
			t.Fatalf("mode was not normalized: %d %s", w.Code, w.Body.String())
		}
		got := map[string]bool{}
		for _, result := range summary.Results {
			got[result.ID] = true
		}
		if len(got) != len(tc.ids) || cfg.Get() != before {
			t.Fatalf("scope changed config or wrong count: %s", w.Body.String())
		}
		for _, id := range tc.ids {
			if !got[id] {
				t.Fatalf("scope missed %s: %s", id, w.Body.String())
			}
		}
	}
}

func TestModelProbeBatchQuotaStopsCredential(t *testing.T) {
	for _, stage := range []struct {
		name     string
		requests int
	}{{"schema-chat", 1}, {"schema-messages", 2}, {"catalog", 3}, {"inference-after-invalid", 6}} {
		for _, status := range []int{400, 403, 429, 200} {
			for _, period := range []string{"daily", "weekly"} {
				for _, withHealthy := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/%d/%s/healthy=%t", stage.name, status, period, withHealthy), func(t *testing.T) {
						var mu sync.Mutex
						counts, inference := map[string]int{}, map[string]int{}
						stopped := false
						api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
							key := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
							if key == "" {
								key = r.Header.Get("X-Api-Key")
							}
							catalog := strings.HasSuffix(r.URL.Path, "/models")
							var body map[string]any
							if !catalog {
								_ = json.NewDecoder(r.Body).Decode(&body)
							}
							schema := !catalog && body["messages"] == nil
							op := protocol.Chat
							if strings.HasSuffix(r.URL.Path, "/messages") {
								op = protocol.Messages
							}
							mu.Lock()
							defer mu.Unlock()
							counts[key]++
							if key == "limited" && stopped {
								t.Error("another upstream request was sent after this credential hit a limit")
							}
							if !catalog && !schema {
								inference[key+"/"+body["model"].(string)]++
							}
							limited := key == "limited" && (stage.name == "schema-chat" && schema && op == protocol.Chat ||
								stage.name == "schema-messages" && schema && op == protocol.Messages ||
								stage.name == "catalog" && catalog ||
								stage.name == "inference-after-invalid" && !schema && !catalog && body["model"] == "b-limited")
							if limited {
								stopped = true
								w.WriteHeader(status)
								_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]any{"code": "quota_exceeded", "message": period + " request limit reached"}})
								return
							}
							if catalog {
								_, _ = io.WriteString(w, `{"data":[{"id":"a-bad"},{"id":"b-limited"},{"id":"c-later"}]}`)
							} else if schema {
								batchProbe(w, r, body)
							} else if key == "limited" && body["model"] == "a-bad" {
								_, _ = io.WriteString(w, `{"object":"chat.completion","choices":[{"message":{"role":"assistant","tool_calls":[{"id":"bad-call","type":"function","function":{"name":"write","arguments":"{}"}}]},"finish_reason":"tool_calls"}]}`)
							} else {
								batchModelReply(w, body, op)
							}
						}))
						defer api.Close()
						s, cfg := testServer(t)
						keys := []string{"limited"}
						if withHealthy {
							keys = append(keys, "healthy")
						}
						if err := cfg.Update(func(c *config.Config) error {
							c.Upstreams = []*config.Upstream{{ID: "probe", Enabled: true, BaseURL: api.URL, APIKeys: keys, Models: []string{"editor-model"}, KeyBlockedModels: map[string][]string{config.KeyFingerprint("limited"): {"original-block"}}}}
							return nil
						}); err != nil {
							t.Fatal(err)
						}
						before := cfg.Get()
						w := runBatch(t, s, `{"tasks":{"delete_invalid":true},"checks":{"models":true,"responses":true,"mode":"create_file"},"confirm":true}`)
						var summary struct {
							Changed int
							Results []struct {
								LimitedKeys int `json:"limited_keys"`
								InvalidKeys int `json:"invalid_keys"`
								Blocked     int
							}
						}
						if err := json.Unmarshal(w.Body.Bytes(), &summary); err != nil || w.Code != 200 || len(summary.Results) != 1 {
							t.Fatalf("invalid quota batch result: %d %s", w.Code, w.Body.String())
						}
						result := summary.Results[0]
						if cfg.Get() != before || summary.Changed != 0 || result.LimitedKeys != 1 || result.InvalidKeys != 0 || result.Blocked != 0 {
							t.Fatalf("quota credential removed/blocked or prior failures not discarded: %s", w.Body.String())
						}
						mu.Lock()
						defer mu.Unlock()
						if counts["limited"] != stage.requests || withHealthy && counts["healthy"] != 6 {
							t.Fatalf("quota did not stop only its key: requests=%v", counts)
						}
						if stage.name == "inference-after-invalid" && (inference["limited/a-bad"] != 2 || inference["limited/b-limited"] != 1 || inference["limited/c-later"] != 0) {
							t.Fatalf("bad pair not confirmed first, limiter retried, or later model called: %v", inference)
						}
					})
				}
			}
		}
	}
}

func TestModelProbeLimitEvidenceIgnoresGeneratedText(t *testing.T) {
	for _, tc := range []struct {
		status int
		body   string
		want   bool
	}{
		{200, `{"choices":[{"message":{"content":"daily and weekly quota examples"}}]}`, false},
		{200, `{"model":"daily quota","content":[{"type":"text","text":"weekly limit"}]}`, false},
		{403, `{"error":{"message":"permission denied"}}`, false},
		{400, `{"error":{"message":"messages must be an array"}}`, false},
		{429, `{}`, true}, {402, `{}`, true},
	} {
		if got := testRequestLimited(tc.status, []byte(tc.body)); got != tc.want {
			t.Fatalf("%d %s: limit=%t, want %t", tc.status, tc.body, got, tc.want)
		}
	}
}
