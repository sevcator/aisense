package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"aisense/internal/config"
)

func TestDeepSeekImportedToolHistoryKeepsToolsAndDisablesImplicitThinking(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	body := []byte(`{"model":"deepseek-v4-flash","reasoning_effort":"medium","metadata":{"large":9007199254740993},"tools":[{"type":"function","function":{"name":"read_file"}}],"messages":[{"role":"user","content":"old task"},{"role":"assistant","content":null,"tool_calls":[{"id":"c1","type":"function","function":{"name":"read_file","arguments":"{}"}}]},{"role":"tool","tool_call_id":"c1","content":"old result"},{"role":"user","content":"continue"}]}`)
	for _, model := range []string{"deepseek-v4-flash", "deepseek/deepseek-v4-flash", "deepseek-v4.1-flash", "deepseek-v4-pro-0813", "deepseek-flash"} {
		fixed := p.prepareDeepSeekBody(r, model, key, body)
		var original, result map[string]json.RawMessage
		json.Unmarshal(body, &original)
		json.Unmarshal(fixed, &result)
		if !bytes.Equal(result["thinking"], []byte(`{"type":"disabled"}`)) {
			t.Fatalf("%s did not disable implicit thinking", model)
		}
		for _, field := range []string{"messages", "tools", "reasoning_effort", "metadata"} {
			var a, b any
			json.Unmarshal(original[field], &a)
			json.Unmarshal(result[field], &b)
			ab, _ := json.Marshal(a)
			bb, _ := json.Marshal(b)
			if !bytes.Equal(ab, bb) {
				t.Fatalf("changed %s", field)
			}
		}
		if !bytes.Contains(fixed, []byte("9007199254740993")) || bytes.Contains(fixed, []byte("reasoning_content")) {
			t.Fatal("numeric metadata changed or reasoning was fabricated")
		}
	}
	for _, thinking := range []string{`{"type":"enabled"}`, `{"type":"disabled"}`, `{"custom":true}`} {
		explicit := bytes.Replace(body, []byte(`"metadata":`), []byte(`"thinking":`+thinking+`,"metadata":`), 1)
		if !bytes.Equal(p.prepareDeepSeekBody(r, "deepseek-v4-flash", key, explicit), explicit) {
			t.Fatal("explicit thinking control changed")
		}
	}
	if !bytes.Equal(p.prepareDeepSeekBody(r, "mimo-v2-flash", key, body), body) {
		t.Fatal("unrelated model changed")
	}
}

func TestDeepSeekKnownHistoryRestoresReasoningBeforeFirstAttempt(t *testing.T) {
	p := protocolGateway(t)
	key := p.Cfg.Get().APIKeys[0]
	request := []byte(`{"messages":[{"role":"user","content":"hello"}]}`)
	p.rememberReasoningResponse(key, request, []byte(`{"choices":[{"message":{"content":"reply","reasoning_content":"ACTUAL"}}]}`))
	body := []byte(`{"tools":[{"type":"function","function":{"name":"read_file"}}],"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"reply"},{"role":"user","content":"continue"}]}`)
	fixed := p.prepareDeepSeekBody(httptest.NewRequest("POST", "/v1/chat/completions", nil), "deepseek-v4-flash", key, body)
	if !bytes.Contains(fixed, []byte(`"reasoning_content":"ACTUAL"`)) || bytes.Contains(fixed, []byte("thinking")) {
		t.Fatal("known history lost reasoning or disabled thinking")
	}
}

func TestDeepSeekForcedToolChoiceUsesSupportedMode(t *testing.T) {
	p := protocolGateway(t)
	r := httptest.NewRequest("POST", "/v1/chat/completions", nil)
	for _, choice := range []string{`"required"`, `{"type":"function","function":{"name":"read_file"}}`} {
		body := []byte(`{"tools":[{"type":"function","function":{"name":"read_file"}}],"tool_choice":` + choice + `,"messages":[{"role":"user","content":"use the tool"}]}`)
		fixed := p.prepareDeepSeekBody(r, "deepseek-v4-flash", p.Cfg.Get().APIKeys[0], body)
		if !bytes.Contains(fixed, []byte(`"thinking":{"type":"disabled"}`)) {
			t.Fatal("forced choice retained incompatible implicit thinking")
		}
		value, _ := decodeJSONValue(fixed)
		original, _ := decodeJSONValue(body)
		a, _ := json.Marshal(asMap(value)["tool_choice"])
		b, _ := json.Marshal(asMap(original)["tool_choice"])
		if !bytes.Equal(a, b) {
			t.Fatal("tool choice changed")
		}
	}
}

func TestDeepSeekLongImportedAgentConversationWorksAfterRestart(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		value, _ := decodeJSONValue(body)
		doc := asMap(value)
		if asMap(doc["thinking"])["type"] != "disabled" || len(asSlice(doc["tools"])) != 1 || len(asSlice(doc["messages"])) != 282 {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"type":"invalid_request_error","message":"The reasoning_content in the thinking mode must be passed back to the API."}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		io.WriteString(w, "data: {\"choices\":[{\"index\":0,\"delta\":{\"tool_calls\":[{\"index\":0,\"id\":\"call1\",\"type\":\"function\",\"function\":{\"name\":\"read_file\",\"arguments\":\"{}\"}}]},\"finish_reason\":\"tool_calls\"}]}\n\ndata: [DONE]\n\n")
	}))
	defer server.Close()
	p := protocolGateway(t)
	if err := p.Cfg.Update(func(c *config.Config) error {
		c.Upstreams = []*config.Upstream{{ID: "deepseek", Enabled: true, Type: "openai", BaseURL: server.URL, Models: []string{"deepseek-v4-flash"}, AuthMode: "none"}}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	messages := []any{map[string]any{"role": "user", "content": "old coding task"}}
	for i := 0; i < 140; i++ {
		messages = append(messages, map[string]any{"role": "assistant", "content": "old reply"}, map[string]any{"role": "user", "content": strings.Repeat("diagnostic context ", 200)})
	}
	messages = append(messages, map[string]any{"role": "user", "content": "continue"})
	body, _ := json.Marshal(map[string]any{"model": "deepseek-v4-flash", "stream": true, "reasoning_effort": "medium", "messages": messages, "tools": []any{map[string]any{"type": "function", "function": map[string]any{"name": "read_file", "parameters": map[string]any{"type": "object", "properties": map[string]any{}}}}}})
	if len(body) < 384<<10 {
		t.Fatal("fixture is not a full agent history")
	}
	w := protocolRequest(p, "openai", string(body))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "[DONE]") {
		t.Fatalf("long history failed: %d", w.Code)
	}
}
