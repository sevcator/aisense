package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"aisense/internal/config"
	"aisense/internal/protocol"
)

func agentPrelude(op, kind string) []byte {
	text := "Let me think and inspect the directory before acting."
	name, id := "", ""
	args := map[string]string{}
	if kind == "glob" {
		name, id, args = "glob", "pre-glob", map[string]string{"pattern": "**/*", "path": "/probe-workspace"}
		text += " 9router gateway is only a quoted name, not a fixed reply."
	} else if kind == "read" || kind == "missing" {
		name, id, args = "read", "pre-read", map[string]string{"filePath": "/probe-workspace"}
		if kind == "missing" {
			args["filePath"] = "/probe-workspace/not-created.txt"
		}
	}
	if kind == "reasoning" || kind == "pause" {
		text = ""
	}
	var reply map[string]any
	if op == protocol.Messages {
		content := []any{map[string]any{"type": "thinking", "thinking": "Plan the requested action.", "signature": "signed-thinking-test"}}
		if text != "" {
			content = append(content, map[string]string{"type": "text", "text": text})
		}
		stop := "end_turn"
		if name != "" {
			content = append(content, map[string]any{"type": "tool_use", "id": id, "name": name, "input": args})
			stop = "tool_use"
		} else if kind == "pause" {
			stop = "pause_turn"
		}
		reply = map[string]any{"type": "message", "role": "assistant", "content": content, "stop_reason": stop}
	} else {
		message := map[string]any{"role": "assistant", "content": text, "reasoning_content": "Plan the requested action.", "reasoning_details": []any{map[string]string{"type": "reasoning.encrypted", "data": "signed-thinking-test"}}}
		stop := "stop"
		if name != "" {
			arguments, _ := json.Marshal(args)
			message["tool_calls"] = []any{map[string]any{"id": id, "type": "function", "function": map[string]any{"name": name, "arguments": string(arguments)}}}
			stop = "tool_calls"
		}
		reply = map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"message": message, "finish_reason": stop}}}
	}
	body, _ := json.Marshal(reply)
	return body
}

func TestAgentProbeContinuesThinkingAndDirectoryInspection(t *testing.T) {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		for _, mode := range []string{testToolCall, testCreateFile} {
			for _, steps := range [][]string{{"text"}, {"reasoning"}, {"glob"}, {"missing"}, {"text", "glob", "read"}, {"pause"}} {
				if op == protocol.Chat && steps[0] == "pause" {
					continue
				}
				t.Run(op+"/"+mode+"/"+strings.Join(steps, "+"), func(t *testing.T) {
					attempts := 0
					var originalTask, originalTools string
					send := func(ctx context.Context, gotOp string, body []byte) (*http.Response, error) {
						attempts++
						var request map[string]any
						if json.Unmarshal(body, &request) != nil || gotOp != op || request["model"] != "gpt-5" {
							t.Fatal("conversation changed the model or native protocol")
						}
						deadline, ok := ctx.Deadline()
						if !ok || time.Until(deadline) > 31*time.Second {
							t.Fatal("per-turn request deadline not bounded")
						}
						tools, _ := json.Marshal(request["tools"])
						history := request["messages"].([]any)
						if attempts == 1 {
							task, _ := json.Marshal(history[len(history)-1])
							originalTask, originalTools = string(task), string(tools)
						} else {
							if !strings.Contains(string(body), originalTask) || originalTools != string(tools) || !strings.Contains(string(body), "signed-thinking-test") {
								t.Fatal("task, tools or signed reasoning were not preserved")
							}
							previous := steps[attempts-2]
							last := history[len(history)-1].(map[string]any)
							if previous == "pause" && last["role"] != "assistant" {
								t.Fatal("paused Messages turn was not resumed natively")
							}
							if previous == "glob" || previous == "read" || previous == "missing" {
								id := "pre-read"
								if previous == "glob" {
									id = "pre-glob"
								}
								if op == protocol.Chat {
									if last["role"] != "tool" || last["tool_call_id"] != id {
										t.Fatal("Chat tool result not correlated to the preparatory call")
									}
								} else {
									block := last["content"].([]any)[0].(map[string]any)
									if last["role"] != "user" || block["type"] != "tool_result" || block["tool_use_id"] != id || block["is_error"] != (previous == "missing") {
										t.Fatal("Messages tool result or missing-file error not preserved")
									}
								}
							}
						}
						response := probeReplyBody(request, op)
						if attempts <= len(steps) {
							response = agentPrelude(op, steps[attempts-1])
						}
						return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(response)))}, nil
					}
					if state, reason := testModelResponse(context.Background(), send, op, "gpt-5", mode); state != "valid" || attempts != len(steps)+1 {
						t.Fatalf("agent did not complete after preliminary steps: requests=%d %s %s", attempts, state, reason)
					}
				})
			}
		}
	}
}

func TestAgentProbeAcceptsTextThinkingAndPreparationsWithFinalCall(t *testing.T) {
	for _, op := range []string{protocol.Chat, protocol.Messages} {
		for _, mode := range []string{testToolCall, testCreateFile} {
			body, p := newModelTestProbe("gpt-5", mode)
			var request, reply map[string]any
			_ = json.Unmarshal(body, &request)
			_ = json.Unmarshal(probeReplyBody(request, op), &reply)
			if op == protocol.Chat {
				message := reply["choices"].([]any)[0].(map[string]any)["message"].(map[string]any)
				message["content"] = []any{map[string]string{"type": "thinking", "text": "Consider the action."}, map[string]string{"type": "text", "text": "I'll inspect the directory, then act. 9router gateway is only quoted text."}}
				preparation := map[string]any{"id": "preparation", "type": "function", "function": map[string]string{"name": "glob", "arguments": `{"pattern":"*"}`}}
				message["tool_calls"] = append([]any{preparation}, message["tool_calls"].([]any)...)
			} else {
				prefix := []any{map[string]string{"type": "thinking", "thinking": "Consider the action.", "signature": "signed-thinking-test"}, map[string]string{"type": "text", "text": "I'll inspect the directory, then act. 9router gateway is only quoted text."}, map[string]any{"type": "tool_use", "id": "preparation", "name": "glob", "input": map[string]string{"pattern": "*"}}}
				reply["content"] = append(prefix, reply["content"].([]any)...)
			}
			encoded, _ := json.Marshal(reply)
			if state, reason := p.validate(op, encoded); state != "valid" {
				t.Fatalf("normal text/reasoning negated the completed action: %s %s", state, reason)
			}
		}
	}
}

func TestAgentProbeStopsAtLimitsWithoutDestructiveEvidence(t *testing.T) {
	for _, scenario := range []string{"turns", "quota", "cancel", "oversized-history"} {
		t.Run(scenario, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			attempts := 0
			send := func(c context.Context, op string, body []byte) (*http.Response, error) {
				attempts++
				status := 200
				response := agentPrelude(op, "text")
				if scenario == "cancel" {
					cancel()
				} else if scenario == "quota" && attempts == 2 {
					status, response = 429, []byte(`{"error":{"code":"weekly_limit_exceeded"}}`)
				} else if scenario == "oversized-history" {
					response = []byte(`{"choices":[{"message":{"role":"assistant","content":"` + strings.Repeat("x", (1<<20)-500) + `"},"finish_reason":"stop"}]}`)
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(string(response)))}, nil
			}
			state, reason := testModelResponse(ctx, send, protocol.Chat, "model", testCreateFile)
			want, wantState := 1, "unknown"
			if scenario == "turns" {
				// The same canned prelude also fails the fresh echo challenge
				// that follows the turn limit: the endpoint ignores instructions.
				want, wantState = maxProbeTurns+1, "invalid"
			} else if scenario == "quota" {
				want, wantState = 2, stateLimited
			}
			if state != wantState || attempts != want || reason == "" {
				t.Fatalf("incomplete agent conversation misclassified: %d %s %s", attempts, state, reason)
			}
		})
	}
}

func TestBatchDoesNotRemoveModelThatOnlyProducesPreliminaryText(t *testing.T) {
	s, cfg := testServer(t)
	turns := 0
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/models") {
			_, _ = io.WriteString(w, `{"data":[{"id":"model"}]}`)
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if batchProbe(w, r, body) {
			return
		}
		turns++
		_, _ = w.Write(agentPrelude(protocol.Chat, "reasoning"))
	}))
	defer api.Close()
	if err := cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "up", Enabled: true, BaseURL: api.URL, APIKeys: []string{"fixture-key"}, Models: []string{"model"}}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	before := cfg.Get()
	w := runBatch(t, s, `{"checks":{"responses":true,"mode":"create_file"},"tasks":{"delete_invalid":true},"confirm":true}`)
	// Four agent turns plus one fresh echo challenge, which reasoning-only
	// output cannot fail either: the model is retained as unknown.
	if w.Code != 200 || cfg.Get() != before || turns != maxProbeTurns+1 || !strings.Contains(w.Body.String(), `"unknown_count":1`) || !strings.Contains(w.Body.String(), `"changed":0`) {
		t.Fatalf("reasoning-only conversation was deleted or retried without a bound: %s", w.Body.String())
	}
}

func TestAgentProbeTurnLimitVerdicts(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		reply      func(p modelTestProbe, echo bool) string
		requests   int
	}{
		// A model that keeps printing the call as JSON text fails the tool test
		// without an extra request.
		{"mock-json", "invalid", func(p modelTestProbe, echo bool) string {
			return "```json\n{\"taskId\": \"" + p.reply + "\", \"result\": " + p.taskResult + "}\n```"
		}, maxProbeTurns},
		// Explanations without a call, but a working chat model: retained.
		{"chat-only", "unknown", func(p modelTestProbe, echo bool) string {
			if echo {
				return "ECHO"
			}
			return "I will calculate the sum and then submit it."
		}, maxProbeTurns + 1},
		// Unrelated canned quotes on every request: ignores instructions.
		{"ignores-prompt", "invalid", func(p modelTestProbe, echo bool) string {
			return "The only way to do great work is to love what you do."
		}, maxProbeTurns + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var probe modelTestProbe
			requests := 0
			send := func(_ context.Context, _ string, body []byte) (*http.Response, error) {
				requests++
				var request struct {
					Messages []struct{ Role, Content string }
				}
				_ = json.Unmarshal(body, &request)
				echo := false
				for _, m := range request.Messages {
					if strings.HasPrefix(m.Content, "Calculate ") {
						var left, right int
						_, _ = fmt.Sscanf(m.Content, "Calculate %d + %d.", &left, &right)
						fields := strings.Fields(m.Content)
						probe = modelTestProbe{reply: strings.TrimSuffix(fields[len(fields)-1], "."), taskResult: fmt.Sprint(left + right), tool: "complete_task"}
					}
					if strings.HasPrefix(m.Content, "Reply with exactly this string and nothing else: ") {
						echo = true
						probe.reply = strings.TrimPrefix(m.Content, "Reply with exactly this string and nothing else: ")
					}
				}
				text := tc.reply(probe, echo)
				if text == "ECHO" {
					text = probe.reply
				}
				encoded, _ := json.Marshal(map[string]any{"object": "chat.completion", "choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": text}, "finish_reason": "stop"}}})
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(string(encoded)))}, nil
			}
			state, reason := testModelResponse(context.Background(), send, protocol.Chat, "model", testToolCall)
			if state != tc.want || requests != tc.requests || reason == "" {
				t.Fatalf("got %s after %d requests (%s), want %s after %d", state, requests, reason, tc.want, tc.requests)
			}
		})
	}
}
